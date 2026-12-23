// Opens a deployed Chartroom or Foredeck in headless Chromium and fails when it
// uses the address of another FrameWorks deployment.
//
// usage: node web-addresses.mjs chartroom|foredeck
//   BRIDGE_URL, CHARTROOM_URL, FOREDECK_URL, STACK_ROOT_DOMAIN: the target
//   (`frameworks cluster stack-target`)
//   WEB_LOGIN_EMAIL, WEB_LOGIN_PASSWORD: the account the chartroom check signs in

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

/** Signs in through the login page and checks where every request went. */
export async function checkChartroom(context, target, { email, password }) {
  const bridge = new URL(target.bridge).host;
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
    assert(answer, "the login page never got an answer to POST /auth/login");
    assert.equal(answer.status(), 200, "POST /auth/login");
    await page.waitForURL((url) => !url.pathname.endsWith("/login"), { timeout: 30_000 });
    await page.waitForResponse(
      (r) => new URL(r.url()).pathname === "/graphql" && r.request().method() === "POST" && r.ok(),
      { timeout: 30_000 }
    );
    await page.waitForLoadState("load");

    assertNoForeignRequest(urls, target.root);
    const elsewhere = urls.filter((url) => isAPI(url) && new URL(url).host !== bridge);
    assert.deepEqual([...new Set(elsewhere)], [], `API requests not sent to ${bridge}`);
    const api = urls.filter(isAPI);
    assert(api.some((url) => new URL(url).pathname === "/auth/login"));
    return `signed in; ${api.length} API requests, all to ${bridge}`;
  } finally {
    await page
      .evaluate(
        (url) => fetch(url, { method: "POST", credentials: "include" }),
        `${target.bridge}/auth/logout`
      )
      .catch(() => {});
    await page.close();
  }
}

const FOREDECK_PAGES = ["/", "/pricing", "/network", "/contact", "/abuse"];
const FOREDECK_FILES = ["/sitemap.xml", "/robots.txt", "/SKILL.md", "/.well-known/mcp.json"];

/** Checks Foredeck's HTML as served, and its links and requests once it runs. */
export async function checkForedeck(context, target) {
  const problems = [];
  const page = await context.newPage();
  const urls = watchRequests(page);
  let links = 0;
  try {
    for (const path of FOREDECK_PAGES) {
      const response = await page.goto(target.foredeck + path, { waitUntil: "load" });
      assert.equal(response.status(), 200, path);
      const source = await response.text();
      for (const host of foreignHostsIn(source, target.root))
        problems.push(`${path} source: ${host}`);
      const canonical = /<link rel="canonical" href="([^"]+)"/.exec(source)?.[1];
      if (canonical !== target.foredeck + path) problems.push(`${path} canonical: ${canonical}`);
      if (path === "/" && !source.includes(`href="${target.chartroom}/`)) {
        problems.push(`/ source has no link to ${target.chartroom}`);
      }
      // The header's sign-in link is rendered by the running page too.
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
    for (const path of FOREDECK_FILES) {
      const text = await page.evaluate(async (url) => {
        const response = await fetch(url);
        return response.ok ? response.text() : `HTTP ${response.status}`;
      }, target.foredeck + path);
      if (/^HTTP \d+$/.test(text)) problems.push(`${path}: ${text}`);
      for (const host of foreignHostsIn(text, target.root)) problems.push(`${path}: ${host}`);
    }
  } finally {
    await page.close();
  }
  assert.deepEqual(problems, [], "Foredeck names another FrameWorks deployment");
  assertNoForeignRequest(urls, target.root);
  return `${FOREDECK_PAGES.length} pages, ${links} links and ${FOREDECK_FILES.length} files name only ${target.root}`;
}

async function main() {
  const env = (name) => {
    assert(process.env[name], `${name} is required`);
    return process.env[name].replace(/\/$/, "");
  };
  const target = {
    bridge: env("BRIDGE_URL"),
    chartroom: env("CHARTROOM_URL"),
    foredeck: env("FOREDECK_URL"),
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
    if (check === "chartroom") {
      const login = { email: env("WEB_LOGIN_EMAIL"), password: process.env.WEB_LOGIN_PASSWORD };
      console.log(await checkChartroom(context, target, login));
    } else if (check === "foredeck") {
      console.log(await checkForedeck(context, target));
    } else {
      throw new Error("usage: web-addresses.mjs chartroom|foredeck");
    }
  } finally {
    await browser.close();
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) await main();
