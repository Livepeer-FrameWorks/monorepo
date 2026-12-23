// Opens a deployed Chartroom, Foredeck or Logbook in headless Chromium, or reads
// what Bridge tells agents, and fails when it uses the address of another
// FrameWorks deployment.
//
// usage: node web-addresses.mjs chartroom|foredeck|logbook|bridge
//   BRIDGE_URL, CHARTROOM_URL, FOREDECK_URL, LOGBOOK_URL, STACK_ROOT_DOMAIN: the target
//   (`frameworks cluster stack-target`)
//   WEB_LOGIN_EMAIL, WEB_LOGIN_PASSWORD: the account the chartroom and logbook
//   checks sign in

import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

// Hosts of the project itself, linked from every cluster.
const PROJECT_WIDE = new Set(["forum.frameworks.network"]);

/** Whether host belongs to a FrameWorks deployment other than the target. */
export function foreignHost(host, root) {
  const within = (domain) => host === domain || host.endsWith(`.${domain}`);
  return within("frameworks.network") && !within(root) && !PROJECT_WIDE.has(host);
}

const HOST = /(?:[a-z0-9-]+\.)*frameworks\.network(?![\w-])/gi;

/** Every other deployment's host a served text names, mailboxes aside. */
export function foreignHostsIn(text, root) {
  const hosts = [...text.matchAll(HOST)]
    .filter((match) => text[match.index - 1] !== "@")
    .map((match) => match[0].toLowerCase());
  return [...new Set(hosts)].filter((host) => foreignHost(host, root)).sort();
}

/**
 * Chromium's --host-resolver-rules for a browser that reaches only the target
 * and the Turnstile widget. A page built for another deployment would otherwise
 * send it the login this check types, and the check reads the addresses a page
 * asks for, which it sees without an answer.
 */
export function resolverRules(root) {
  const reachable = [root, `*.${root}`, "challenges.cloudflare.com", "*.challenges.cloudflare.com"];
  return ["MAP * ~NOTFOUND", ...reachable.map((host) => `EXCLUDE ${host}`)];
}

// watchRequests records every address the page asks for, including requests the
// browser blocks and WebSockets.
function watchRequests(page) {
  const urls = [];
  page.on("request", (request) => urls.push(request.url()));
  page.on("websocket", (socket) => urls.push(socket.url()));
  return urls;
}

function assertNoForeignRequest(urls, root) {
  const foreign = urls.filter((url) => foreignHost(new URL(url).hostname, root));
  assert.deepEqual([...new Set(foreign)], [], "requests to another FrameWorks deployment");
}

const isAPI = (url) => /^\/(auth|graphql|mcp)(\/|$)/.test(new URL(url).pathname);

function assertAPIOnBridge(urls, target) {
  assertNoForeignRequest(urls, target.root);
  const bridge = new URL(target.bridge).host;
  const api = urls.filter(isAPI);
  const elsewhere = api.filter((url) => new URL(url).host !== bridge);
  assert.deepEqual([...new Set(elsewhere)], [], `API requests not sent to ${bridge}`);
  assert(api.some((url) => new URL(url).pathname === "/auth/login"));
  return `signed in; ${api.length} API requests, all to ${bridge}`;
}

/** Submits a filled-in login form and checks the answer to POST /auth/login. */
async function submitLogin(page, submit, urls, target) {
  const deadline = Date.now() + 60_000;
  let answer;
  // The page refuses to submit until Turnstile has answered.
  while (!answer && Date.now() < deadline) {
    const response = page
      .waitForResponse(
        (r) => new URL(r.url()).pathname === "/auth/login" && r.request().method() === "POST",
        { timeout: 5_000 }
      )
      .catch(() => undefined);
    await submit.click({ timeout: 10_000 });
    answer = await response;
    assertNoForeignRequest(urls, target.root);
  }
  assert(answer, "the page never got an answer to POST /auth/login");
  assert.equal(answer.status(), 200, "POST /auth/login");
}

async function logoutAndClose(page, target) {
  await page
    .evaluate(
      (url) => fetch(url, { method: "POST", credentials: "include" }),
      `${target.bridge}/auth/logout`
    )
    .catch(() => {});
  await page.close();
}

/** Signs in through the login page and checks where every request went. */
export async function checkChartroom(context, target, { email, password }) {
  const page = await context.newPage();
  const urls = watchRequests(page);
  try {
    // The page looks for a session once it runs, which shows whose Bridge it
    // calls before the login is typed.
    const firstCall = page.waitForRequest((request) => isAPI(request.url()), { timeout: 30_000 });
    await Promise.all([firstCall, page.goto(`${target.chartroom}/login`, { waitUntil: "load" })]);
    assertNoForeignRequest(urls, target.root);
    await page.locator("#email").pressSequentially(email);
    await page.locator("#password").pressSequentially(password);
    // Only present when the cluster runs without Turnstile.
    const human = page.locator("#human");
    if (await human.isVisible()) await human.click();
    const submit = page.locator('button[type="submit"][form="login-form"]');
    await submitLogin(page, submit, urls, target);
    await page.waitForURL((url) => !url.pathname.endsWith("/login"), { timeout: 30_000 });
    await page.waitForResponse(
      (r) => new URL(r.url()).pathname === "/graphql" && r.request().method() === "POST" && r.ok(),
      { timeout: 30_000 }
    );
    await page.waitForLoadState("load");
    return assertAPIOnBridge(urls, target);
  } finally {
    await logoutAndClose(page, target);
  }
}

/**
 * Lists every address of another deployment in the pages as served, in their
 * links once they run, and in the files.
 */
async function foreignAddresses(page, target, site, { pages, files }) {
  const problems = [];
  let links = 0;
  for (const path of pages) {
    const response = await page.goto(site + path, { waitUntil: "load" });
    assert.equal(response.status(), 200, path);
    const source = await response.text();
    for (const host of foreignHostsIn(source, target.root))
      problems.push(`${path} source: ${host}`);
    const canonical = /<link rel="canonical" href="([^"]+)"/.exec(source)?.[1];
    if (canonical !== site + path) problems.push(`${path} canonical: ${canonical}`);
    if (path === "/" && !source.includes(`href="${target.chartroom}`)) {
      problems.push(`/ source has no link to ${target.chartroom}`);
    }
    // The running page renders links of its own, such as Foredeck's sign-in link.
    await page.waitForFunction(() => document.querySelectorAll("a[href^='http']").length > 0);
    const hrefs = await page.locator("a[href]").evaluateAll((all) => all.map((a) => a.href));
    links += hrefs.length;
    for (const href of new Set(hrefs)) {
      const { protocol, hostname } = new URL(href);
      if (/^https?:$/.test(protocol) && foreignHost(hostname, target.root)) {
        problems.push(`${path} link: ${href}`);
      }
    }
  }
  for (const path of files) {
    const text = await page.evaluate(async (url) => {
      const response = await fetch(url);
      return response.ok ? response.text() : `HTTP ${response.status}`;
    }, site + path);
    if (/^HTTP \d+$/.test(text)) problems.push(`${path}: ${text}`);
    for (const host of foreignHostsIn(text, target.root)) problems.push(`${path}: ${host}`);
  }
  const summary = `${pages.length} pages, ${links} links and ${files.length} files name only ${target.root}`;
  return { problems, summary };
}

const FOREDECK = {
  pages: ["/", "/pricing", "/network", "/contact", "/abuse"],
  files: ["/sitemap.xml", "/robots.txt", "/SKILL.md", "/.well-known/mcp.json"],
};

/** Checks Foredeck's HTML as served, and its links and requests once it runs. */
export async function checkForedeck(context, target) {
  const page = await context.newPage();
  const urls = watchRequests(page);
  try {
    const { problems, summary } = await foreignAddresses(page, target, target.foredeck, FOREDECK);
    assert.deepEqual(problems, [], "Foredeck names another FrameWorks deployment");
    assertNoForeignRequest(urls, target.root);
    return summary;
  } finally {
    await page.close();
  }
}

// Not the generated reference pages: they print the software's own defaults,
// which name the hosted platform on every cluster.
const LOGBOOK = {
  pages: ["/", "/builders/quick-start/", "/builders/encoder-setup/", "/agents/overview/", "/blog/"],
  files: ["/sitemap-index.xml", "/sitemap-0.xml", "/blog/rss.xml", "/robots.txt", "/SKILL.md"],
};

/** Checks Logbook's pages like Foredeck's, then signs in from the page header. */
export async function checkLogbook(context, target, { email, password }) {
  const page = await context.newPage();
  const urls = watchRequests(page);
  try {
    const { problems, summary } = await foreignAddresses(page, target, target.logbook, LOGBOOK);
    assert.deepEqual(problems, [], "Logbook names another FrameWorks deployment");

    // The assistant's GraphQL socket opens only when a question is sent, which
    // costs a model call, so its address is read instead.
    const socket = await page.evaluate(
      () => globalThis.__FRAMEWORKS_RUNTIME_CONFIG__?.site?.graphqlWsUrl
    );
    const expected = `${target.bridge.replace(/^http/, "ws")}/graphql/ws`;
    assert.equal(socket, expected, "the assistant's GraphQL address");

    // As on the login page: whose Bridge it calls shows before the login is typed.
    const firstCall = page.waitForRequest((request) => isAPI(request.url()), { timeout: 30_000 });
    await Promise.all([firstCall, page.goto(`${target.logbook}/`, { waitUntil: "load" })]);
    assertNoForeignRequest(urls, target.root);
    // The mobile menu holds a second one, hidden at this width.
    const wrapper = page.locator(".docs-auth-wrapper").filter({ visible: true }).first();
    await wrapper.getByRole("button", { name: "Sign in" }).click();
    const form = wrapper.locator("form");
    await form.locator('input[type="email"]').pressSequentially(email);
    await form.locator('input[type="password"]').pressSequentially(password);
    // Only present when the cluster runs without Turnstile.
    const human = form.locator('input[name="human_check"][value="human"]');
    if (await human.isVisible()) await human.click();
    await submitLogin(page, form.locator('button[type="submit"]'), urls, target);
    await wrapper.locator(".docs-auth-btn--user").waitFor({ timeout: 30_000 });
    return `${summary}; ${assertAPIOnBridge(urls, target)}`;
  } finally {
    await logoutAndClose(page, target);
  }
}

const BRIDGE_FILES = [
  "/.well-known/mcp.json",
  "/.well-known/oauth-protected-resource",
  "/.well-known/did.json",
  "/.well-known/security.txt",
  "/SKILL.md",
  "/skill.json",
  "/heartbeat.md",
  "/llms.txt",
];

/** Reads an MCP resource or prompt from Bridge as the owner of token. */
async function callMCP(base, token, method, params) {
  let session;
  const send = async (message) => {
    const response = await fetch(`${base}/mcp`, {
      method: "POST",
      headers: {
        authorization: `Bearer ${token}`,
        "content-type": "application/json",
        accept: "application/json, text/event-stream",
        ...(session && { "mcp-session-id": session }),
      },
      body: JSON.stringify({ jsonrpc: "2.0", ...message }),
      signal: AbortSignal.timeout(30_000),
    });
    session ??= response.headers.get("mcp-session-id") ?? undefined;
    const text = await response.text();
    if (!response.ok) throw new Error(`HTTP ${response.status}: ${text.slice(0, 200)}`);
    return text;
  };
  await send({
    id: 1,
    method: "initialize",
    params: {
      protocolVersion: "2025-06-18",
      capabilities: {},
      clientInfo: { name: "stack-addresses", version: "1" },
    },
  });
  await send({ method: "notifications/initialized" });
  const text = await send({ id: 2, method, params });
  if (!text.includes('"result"')) throw new Error(text.slice(0, 200));
  return text;
}

const BRIDGE_MCP = [
  ["knowledge://sources", "resources/read", { uri: "knowledge://sources" }],
  ["the self_hosting prompt", "prompts/get", { name: "self_hosting" }],
];

/**
 * Checks the files Bridge serves to agents, where it sends one to sign in and,
 * with a token, the MCP answers that name addresses. target.bridgeAddress is
 * where to reach Bridge when that is not its public address.
 */
export async function checkBridge(target, token) {
  const problems = [];
  const base = target.bridgeAddress ?? target.bridge;
  for (const path of BRIDGE_FILES) {
    const response = await fetch(base + path, { signal: AbortSignal.timeout(30_000) });
    const text = await response.text();
    if (!response.ok) problems.push(`${path}: HTTP ${response.status}`);
    for (const host of foreignHostsIn(text, target.root)) problems.push(`${path}: ${host}`);
  }
  // A token of no account.
  const refused = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: {
      authorization: "Bearer not-a-token",
      "content-type": "application/json",
      accept: "application/json, text/event-stream",
    },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "ping" }),
    signal: AbortSignal.timeout(30_000),
  });
  const challenge = refused.headers.get("www-authenticate") ?? "";
  const metadata = `resource_metadata="${target.bridge}/.well-known/oauth-protected-resource"`;
  if (!challenge.includes(metadata)) {
    problems.push(`/mcp: HTTP ${refused.status}, WWW-Authenticate: ${challenge}`);
  }
  const answers = token ? BRIDGE_MCP : [];
  for (const [name, method, params] of answers) {
    try {
      const text = await callMCP(base, token, method, params);
      if (!text.includes(target.root)) problems.push(`${name}: does not name ${target.root}`);
      for (const host of foreignHostsIn(text, target.root)) problems.push(`${name}: ${host}`);
    } catch (error) {
      problems.push(`${name}: ${error.message}`);
    }
  }
  assert.deepEqual(problems, [], "Bridge names another FrameWorks deployment");
  return `${BRIDGE_FILES.length} files, the MCP challenge and ${answers.length} MCP answers name only ${target.root}`;
}

async function main() {
  const env = (name) => {
    assert(process.env[name], `${name} is required`);
    return process.env[name].replace(/\/$/, "");
  };
  if (process.argv[2] === "bridge") {
    const target = {
      bridge: env("BRIDGE_PUBLIC_URL"),
      bridgeAddress: env("BRIDGE_URL"),
      root: env("STACK_ROOT_DOMAIN"),
    };
    console.log(await checkBridge(target, env("MCP_TOKEN")));
    return;
  }
  const target = {
    bridge: env("BRIDGE_URL"),
    chartroom: env("CHARTROOM_URL"),
    foredeck: env("FOREDECK_URL"),
    logbook: env("LOGBOOK_URL"),
    root: env("STACK_ROOT_DOMAIN"),
  };
  const { chromium } = createRequire(new URL("./package.json", import.meta.url))("playwright");
  const browser = await chromium.launch({
    headless: true,
    args: [`--host-resolver-rules=${resolverRules(target.root).join(",")}`],
  });
  try {
    const context = await browser.newContext();
    const check = process.argv[2];
    const login = { email: process.env.WEB_LOGIN_EMAIL, password: process.env.WEB_LOGIN_PASSWORD };
    if (check === "chartroom") console.log(await checkChartroom(context, target, login));
    else if (check === "foredeck") console.log(await checkForedeck(context, target));
    else if (check === "logbook") console.log(await checkLogbook(context, target, login));
    else throw new Error("usage: web-addresses.mjs chartroom|foredeck|logbook|bridge");
  } finally {
    await browser.close();
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) await main();
