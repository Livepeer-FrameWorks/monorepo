import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

import {
  FOREDECK_PLACEHOLDERS,
  LOGBOOK_PLACEHOLDERS,
  readRuntimeSite,
} from "../packages/site-config/public-config.ts";
import { renderClientDir, renderRuntimeConfig } from "./render-public-runtime-config.mjs";

const repo = fileURLToPath(new URL("..", import.meta.url));

const basemap = { BASEMAP_PROVIDER: "openfreemap", BASEMAP_STYLE: "dark" };
const staging = {
  ...basemap,
  GATEWAY_PUBLIC_URL: "https://bridge.staging.example.net",
  WEBAPP_PUBLIC_URL: "https://chartroom.staging.example.net",
  MARKETING_PUBLIC_URL: "https://staging.example.net/",
  DOCS_PUBLIC_URL: "https://logbook.staging.example.net",
  FORMS_PUBLIC_URL: "https://steward.staging.example.net",
  STREAMING_INGEST_URL: "https://edge-ingest.staging.example.net",
  STREAMING_PLAY_URL: "https://foghorn.staging.example.net",
  STREAMING_EDGE_URL: "https://edge-egress.staging.example.net",
  FROM_EMAIL: "staging@example.net",
  ABUSE_EMAIL: "abuse@example.net",
  TURNSTILE_AUTH_SITE_KEY: "auth-key",
  TURNSTILE_FORMS_SITE_KEY: "forms-key",
};
const production = {
  ...basemap,
  GATEWAY_PUBLIC_URL: "https://bridge.frameworks.network",
  WEBAPP_PUBLIC_URL: "https://chartroom.frameworks.network",
  MARKETING_PUBLIC_URL: "https://frameworks.network",
  DOCS_PUBLIC_URL: "https://logbook.frameworks.network",
  FORMS_PUBLIC_URL: "https://steward.frameworks.network",
  STREAMING_INGEST_URL: "https://edge-ingest.frameworks.network",
  STREAMING_PLAY_URL: "https://foghorn.frameworks.network",
  STREAMING_EDGE_URL: "https://edge-egress.frameworks.network",
  FROM_EMAIL: "info@frameworks.network",
  ABUSE_EMAIL: "abuse@frameworks.network",
  TURNSTILE_AUTH_SITE_KEY: "0x4AAAAAAB67ZUw9eL7UOhby",
  TURNSTILE_FORMS_SITE_KEY: "0x4AAAAAAB67YslGZZNLRpPy",
};

// evaluate runs a rendered file as a browser's script tag does.
function evaluate(source) {
  const context = vm.createContext({});
  vm.runInContext(source, context);
  return JSON.parse(vm.runInContext("JSON.stringify(__FRAMEWORKS_RUNTIME_CONFIG__)", context));
}

test("renders only the allowlisted CARTO fields", () => {
  const output = renderRuntimeConfig("chartroom", {
    ...staging,
    BASEMAP_PROVIDER: "carto",
    BASEMAP_STYLE: "dark-matter",
    CARTO_BASEMAP_BROWSER_KEY: "synthetic-key",
    DATABASE_PASSWORD: "must-not-leak",
  });

  assert.match(output, /synthetic-key/);
  assert.doesNotMatch(output, /DATABASE_PASSWORD|must-not-leak/);
  assert.match(output, /"version":1/);
});

test("serializes hostile browser-visible values without creating executable markup", () => {
  const hostile = "x\u2028y\u2029z</script><script>alert(1)</script>&";
  const output = renderRuntimeConfig("chartroom", {
    ...staging,
    BASEMAP_PROVIDER: "carto",
    BASEMAP_STYLE: "dark-matter",
    CARTO_BASEMAP_BROWSER_KEY: hostile,
  });

  assert.doesNotMatch(output, /<|>|&|\u2028|\u2029/u);
  assert.match(output, /\\u003c\/script\\u003e/);
  assert.match(output, /x\\u2028y\\u2029z/);
  assert.equal(evaluate(output).basemap.key, hostile);
});

test("renders OpenFreeMap without forwarding a CARTO key", () => {
  const output = renderRuntimeConfig("foredeck", {
    ...staging,
    CARTO_BASEMAP_BROWSER_KEY: "must-not-leak",
  });

  assert.doesNotMatch(output, /must-not-leak|"key"/);
});

test("rejects unsupported or incomplete basemap configurations", () => {
  assert.throws(
    () =>
      renderRuntimeConfig("chartroom", {
        ...staging,
        BASEMAP_PROVIDER: "carto",
        BASEMAP_STYLE: "dark-matter",
      }),
    /CARTO_BASEMAP_BROWSER_KEY/
  );
  assert.throws(
    () =>
      renderRuntimeConfig("chartroom", {
        ...staging,
        BASEMAP_PROVIDER: "carto",
        BASEMAP_STYLE: "voyager",
      }),
    /must be carto\/dark-matter or openfreemap\/dark/
  );
});

test("Chartroom gets this cluster's addresses in the shape its accessor reads", () => {
  const runtime = evaluate(renderRuntimeConfig("chartroom", staging));
  assert.deepEqual(readRuntimeSite(runtime, "chartroom"), {
    appUrl: "https://chartroom.staging.example.net",
    gatewayUrl: "https://bridge.staging.example.net",
    authUrl: "https://bridge.staging.example.net/auth",
    graphqlUrl: "https://bridge.staging.example.net/graphql",
    graphqlWsUrl: "wss://bridge.staging.example.net/graphql/ws",
    ingestUrl: "https://edge-ingest.staging.example.net",
    playUrl: "https://foghorn.staging.example.net",
    edgeUrl: "https://edge-egress.staging.example.net",
    marketingUrl: "https://staging.example.net",
    docsUrl: "https://logbook.staging.example.net",
    turnstileSiteKey: "auth-key",
  });
});

test("Foredeck gets this cluster's addresses in the shape its accessor reads", () => {
  const runtime = evaluate(renderRuntimeConfig("foredeck", staging));
  assert.deepEqual(readRuntimeSite(runtime, "foredeck"), {
    marketingUrl: "https://staging.example.net",
    appUrl: "https://chartroom.staging.example.net",
    docsUrl: "https://logbook.staging.example.net",
    graphqlUrl: "https://bridge.staging.example.net/graphql",
    mcpUrl: "https://bridge.staging.example.net/mcp",
    formsUrl: "https://steward.staging.example.net",
    contactEmail: "staging@example.net",
    abuseEmail: "abuse@example.net",
    turnstileSiteKey: "forms-key",
  });
});

test("Logbook gets this cluster's addresses in the shape its accessor reads", () => {
  const { BASEMAP_PROVIDER: _provider, BASEMAP_STYLE: _style, ...env } = staging;
  const runtime = evaluate(renderRuntimeConfig("logbook", env));
  assert.equal(runtime.version, 1);
  assert.deepEqual(readRuntimeSite(runtime, "logbook"), {
    docsUrl: "https://logbook.staging.example.net",
    docsOrigin: "https://logbook.staging.example.net",
    appUrl: "https://chartroom.staging.example.net",
    marketingUrl: "https://staging.example.net",
    gatewayUrl: "https://bridge.staging.example.net",
    graphqlWsUrl: "wss://bridge.staging.example.net/graphql/ws",
    ingestUrl: "https://edge-ingest.staging.example.net",
    playUrl: "https://foghorn.staging.example.net",
    edgeUrl: "https://edge-egress.staging.example.net",
    turnstileSiteKey: "auth-key",
  });
});

test("a cluster without Turnstile renders an empty site key", () => {
  const { TURNSTILE_AUTH_SITE_KEY: _key, ...env } = staging;
  const runtime = evaluate(renderRuntimeConfig("chartroom", env));
  assert.equal(readRuntimeSite(runtime, "chartroom").turnstileSiteKey, "");
});

test("names every missing address instead of falling back", () => {
  for (const [app, keys] of Object.entries({
    chartroom: [
      "GATEWAY_PUBLIC_URL",
      "WEBAPP_PUBLIC_URL",
      "MARKETING_PUBLIC_URL",
      "DOCS_PUBLIC_URL",
      "STREAMING_INGEST_URL",
      "STREAMING_PLAY_URL",
      "STREAMING_EDGE_URL",
      "ABUSE_EMAIL",
    ],
    foredeck: [
      "GATEWAY_PUBLIC_URL",
      "WEBAPP_PUBLIC_URL",
      "MARKETING_PUBLIC_URL",
      "DOCS_PUBLIC_URL",
      "FORMS_PUBLIC_URL",
      "FROM_EMAIL",
      "ABUSE_EMAIL",
    ],
    logbook: [
      "GATEWAY_PUBLIC_URL",
      "WEBAPP_PUBLIC_URL",
      "MARKETING_PUBLIC_URL",
      "DOCS_PUBLIC_URL",
      "STREAMING_INGEST_URL",
      "STREAMING_PLAY_URL",
      "STREAMING_EDGE_URL",
      "ABUSE_EMAIL",
    ],
  })) {
    assert.throws(
      () => renderRuntimeConfig(app, basemap),
      (error) => keys.every((key) => error.message.includes(key)),
      `${app} with no addresses`
    );
    for (const key of keys) {
      assert.throws(
        () => renderRuntimeConfig(app, { ...staging, [key]: " " }),
        new RegExp(key),
        `${app} without ${key}`
      );
    }
  }
});

test("refuses values that are not a plain http(s) address or mailbox", () => {
  for (const url of [
    "javascript:alert(1)",
    "ftp://bridge.example.net",
    "bridge.example.net",
    "/graphql",
    "https://user:secret@bridge.example.net",
    "https://bridge.example.net/?a=b",
    "https://bridge.example.net/#x",
    "https://bridge.example.net/a&b",
    "https://bridge.example.net/'x",
  ]) {
    assert.throws(
      () => renderRuntimeConfig("chartroom", { ...staging, GATEWAY_PUBLIC_URL: url }),
      /GATEWAY_PUBLIC_URL/,
      url
    );
  }
  for (const email of ["nobody", 'a"b@example.net', "a@b@example.net", "a@example.net?cc=x"]) {
    assert.throws(
      () => renderRuntimeConfig("foredeck", { ...staging, ABUSE_EMAIL: email }),
      /ABUSE_EMAIL/,
      email
    );
  }
});

test("refuses an unknown app", () => {
  assert.throws(() => renderRuntimeConfig("steward", staging), /chartroom, foredeck or logbook/);
});

async function clientDir(t, files) {
  const dir = await mkdtemp(join(tmpdir(), "runtime-config-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  for (const [name, content] of Object.entries(files)) {
    await mkdir(join(dir, name, ".."), { recursive: true });
    await writeFile(join(dir, name), content);
  }
  return dir;
}

const page = (site, host) =>
  `<a href="${site.appUrl}/register?utm_source=marketing">x</a><link href="${site.marketingUrl}/network"/>` +
  `<a href="mailto:${site.abuseEmail}?subject=a">${site.contactEmail}</a>` +
  `<code>${site.graphqlUrl} rtmp://edge-ingest.${host}/live</code><a href="${site.docsUrl}/blog">b</a>${site.mcpUrl} ${site.formsUrl}`;

test("prerendered files carry the same values the browser reads", async (t) => {
  const template = page(
    FOREDECK_PLACEHOLDERS,
    new URL(FOREDECK_PLACEHOLDERS.marketingUrl).hostname
  );
  const dir = await clientDir(t, {
    "index.html": template,
    "pricing/index.html": template,
    "sitemap.xml": `<loc>${FOREDECK_PLACEHOLDERS.marketingUrl}/pricing</loc>`,
    "assets/app-abc123.js": "hashed",
  });
  for (let start = 0; start < 2; start += 1) {
    await renderClientDir("foredeck", dir, staging);
    const site = readRuntimeSite(
      evaluate(await readFile(join(dir, "runtime-config.js"), "utf8")),
      "foredeck"
    );
    assert.equal(
      await readFile(join(dir, "index.html"), "utf8"),
      page(site, "staging.example.net")
    );
    assert.equal(
      await readFile(join(dir, "pricing/index.html"), "utf8"),
      page(site, "staging.example.net")
    );
    assert.equal(
      await readFile(join(dir, "sitemap.xml"), "utf8"),
      "<loc>https://staging.example.net/pricing</loc>"
    );
    assert.equal(await readFile(join(dir, "assets/app-abc123.js"), "utf8"), "hashed");
  }
});

test("a placeholder the renderer does not know stops the start", async (t) => {
  const dir = await clientDir(t, { "index.html": "https://unknown.runtime-config.invalid/x" });
  await assert.rejects(renderClientDir("foredeck", dir, staging), /index\.html/);
});

test("compressed copies of a rewritten file do not outlive it", async (t) => {
  const dir = await clientDir(t, {
    "runtime-config.js": "build-time default",
    "runtime-config.js.br": "stale",
    "runtime-config.js.gz": "stale",
    "llms.txt": "https://bridge.frameworks.network/mcp",
    "llms.txt.br": "stale",
    "mist.svg.br": "kept",
  });
  await renderClientDir("chartroom", dir, staging);
  assert.deepEqual((await readdir(dir)).sort(), ["llms.txt", "mist.svg.br", "runtime-config.js"]);
});

const docsPage = (site) =>
  `<link rel="canonical" href="${site.docsOrigin}/guide/"/><a href="${site.appUrl}/support">x</a>` +
  `<a href="${site.marketingUrl}/terms">t</a><code>${site.gatewayUrl}/mcp ${site.graphqlWsUrl}</code>` +
  `<code>rtmp://${new URL(site.ingestUrl).hostname}:1935/live ${site.ingestUrl}/webrtc</code>` +
  `<code>${site.playUrl}/play ${site.edgeUrl}/hls acme.cdn.${new URL(site.marketingUrl).hostname}</code>`;

test("Logbook's pages and full-text export name this cluster and keep the prose", async (t) => {
  const prose = "Empty uses `https://frameworks.network/security`.";
  const dir = await clientDir(t, {
    "index.html": docsPage(LOGBOOK_PLACEHOLDERS) + prose,
    "sitemap-0.xml": `<loc>${LOGBOOK_PLACEHOLDERS.docsOrigin}/guide/</loc>`,
    "llms-full.txt": `${LOGBOOK_PLACEHOLDERS.docsUrl}/guide/ ${docsPage(LOGBOOK_PLACEHOLDERS)} ${prose}`,
    "robots.txt": "Sitemap: https://logbook.frameworks.network/sitemap-index.xml\n",
    "pagefind/fragment/en_abc.pf_fragment": "compressed",
  });
  await renderClientDir("logbook", dir, staging);
  const read = (name) => readFile(join(dir, name), "utf8");
  const site = readRuntimeSite(evaluate(await read("runtime-config.js")), "logbook");
  assert.equal(await read("index.html"), docsPage(site) + prose);
  assert.equal(
    await read("sitemap-0.xml"),
    "<loc>https://logbook.staging.example.net/guide/</loc>"
  );
  assert.equal(await read("llms-full.txt"), `${site.docsUrl}/guide/ ${docsPage(site)} ${prose}`);
  assert.equal(
    await read("robots.txt"),
    "Sitemap: https://logbook.staging.example.net/sitemap-index.xml\n"
  );
  assert.equal(await read("pagefind/fragment/en_abc.pf_fragment"), "compressed");
});

test("a Logbook built for a base path is rendered below it", async (t) => {
  const dir = await clientDir(t, {
    "docs/index.html": `<link rel="canonical" href="${LOGBOOK_PLACEHOLDERS.docsOrigin}/docs/"/>`,
    "docs/llms-full.txt": `${LOGBOOK_PLACEHOLDERS.docsUrl}/guide`,
  });
  const local = { ...staging, DOCS_PUBLIC_URL: "http://localhost:18090/docs" };
  await renderClientDir("logbook", dir, local);
  assert.equal(
    await readFile(join(dir, "docs/index.html"), "utf8"),
    '<link rel="canonical" href="http://localhost:18090/docs/"/>'
  );
  assert.equal(
    await readFile(join(dir, "docs/llms-full.txt"), "utf8"),
    "http://localhost:18090/docs/guide"
  );
  await readFile(join(dir, "docs/runtime-config.js"), "utf8");
  await assert.rejects(renderClientDir("logbook", dir, staging), /DOCS_PUBLIC_URL/);
});

const agentFiles = {
  "SKILL.md": "docs/skills/SKILL.md",
  "skill.json": "docs/skills/skill.json",
  "heartbeat.md": "docs/skills/heartbeat.md",
  "llms.txt": "docs/skills/llms.txt",
  ".well-known/mcp.json": "docs/skills/mcp.json",
  ".well-known/security.txt": "docs/skills/security.txt",
  ".well-known/did.json": "docs/skills/did.json",
  ".well-known/oauth-protected-resource.json": "docs/skills/oauth-protected-resource.json",
  "serve.json": "website_marketing/public/serve.json",
};

async function agentFixture(t) {
  const files = { "robots.txt": "Sitemap: https://frameworks.network/sitemap.xml\n" };
  for (const [name, source] of Object.entries(agentFiles)) {
    files[name] = await readFile(join(repo, source), "utf8");
  }
  return { files, dir: await clientDir(t, files) };
}

test("agent files name this cluster's hosts", async (t) => {
  const { files, dir } = await agentFixture(t);
  await renderClientDir("foredeck", dir, staging);
  for (const name of Object.keys(files)) {
    const text = await readFile(join(dir, name), "utf8");
    // Vulnerability reports go to the software's maintainers on every cluster.
    const left = text
      .replaceAll("security@frameworks.network", "")
      .match(/[\w.*@-]*frameworks\.network/g);
    assert.equal(left, null, name);
    if (name.endsWith(".json")) JSON.parse(text);
  }
  const mcp = JSON.parse(await readFile(join(dir, ".well-known/mcp.json"), "utf8"));
  assert.equal(mcp.mcp_endpoint, "https://bridge.staging.example.net/mcp");
  const did = JSON.parse(await readFile(join(dir, ".well-known/did.json"), "utf8"));
  assert.equal(did.id, "did:web:staging.example.net");
  const serve = JSON.parse(await readFile(join(dir, "serve.json"), "utf8"));
  assert.equal(serve.redirects[1].destination, "https://logbook.staging.example.net/:path*");
  assert.match(
    await readFile(join(dir, "SKILL.md"), "utf8"),
    /`\*\.staging\.example\.net` domains/
  );
});

test("production's agent files are served as written", async (t) => {
  const { files, dir } = await agentFixture(t);
  await renderClientDir("foredeck", dir, production);
  for (const [name, content] of Object.entries(files)) {
    assert.equal(await readFile(join(dir, name), "utf8"), content, name);
  }
});

test("the command exits non-zero naming the variable and leaves the files alone", async (t) => {
  const dir = await clientDir(t, { "runtime-config.js": "build-time default" });
  const { DOCS_PUBLIC_URL: _docs, ...env } = staging;
  const run = spawnSync(
    process.execPath,
    [join(repo, "scripts/render-public-runtime-config.mjs"), "chartroom", dir],
    { env, encoding: "utf8" }
  );
  assert.equal(run.status, 1);
  assert.match(run.stderr, /DOCS_PUBLIC_URL/);
  assert.equal(await readFile(join(dir, "runtime-config.js"), "utf8"), "build-time default");
});
