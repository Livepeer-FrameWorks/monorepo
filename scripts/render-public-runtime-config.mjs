#!/usr/bin/env node

// Runs when a Chartroom, Foredeck or Logbook container starts. A released image holds no
// deployment's addresses, so this writes the cluster's own, from the container
// environment, to the browser-visible runtime-config.js and into the files
// that are served without JavaScript: prerendered HTML, the sitemap, the agent
// discovery files and the redirects. A missing or malformed address stops the
// container; nothing falls back to another deployment.
//
// Hashed assets are cached as immutable and are never rewritten.

import { chmod, mkdir, readFile, readdir, rename, rm, stat, writeFile } from "node:fs/promises";
import { dirname, extname, join, relative, resolve } from "node:path";
import {
  ABUSE_EMAIL,
  API_SITE_URL,
  DOCS_SITE_URL,
  MARKETING_SITE_URL,
} from "../packages/site-config/index.ts";
import {
  FOREDECK_PLACEHOLDERS,
  LOGBOOK_PLACEHOLDERS,
  PLACEHOLDER_DOMAIN,
} from "../packages/site-config/public-config.ts";

function readBasemapConfig(env) {
  const provider = (env.BASEMAP_PROVIDER ?? "").trim();
  const style = (env.BASEMAP_STYLE ?? "").trim();
  const key = (env.CARTO_BASEMAP_BROWSER_KEY ?? "").trim();

  if (provider === "carto" && style === "dark-matter") {
    if (!key) throw new Error("CARTO_BASEMAP_BROWSER_KEY is required for carto/dark-matter");
    return { provider, style, key };
  }
  if (provider === "openfreemap" && style === "dark") {
    return { provider, style };
  }
  throw new Error(
    "BASEMAP_PROVIDER and BASEMAP_STYLE must be carto/dark-matter or openfreemap/dark"
  );
}

// The accepted characters need no escaping in HTML text, attributes, JSON or a
// script, because the same value is written into all of them.
const SAFE_URL = /^https?:\/\/[A-Za-z0-9.:[\]-]+(?:\/[A-Za-z0-9._~%/-]*)?$/;
const SAFE_EMAIL = /^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+$/;

function publicURL(value) {
  if (!SAFE_URL.test(value) || !URL.canParse(value)) return undefined;
  return value.replace(/\/+$/, "");
}

function mailbox(value) {
  return SAFE_EMAIL.test(value) ? value : undefined;
}

// Environment variable -> how it is read. Every one is required.
const REQUIRED = {
  chartroom: {
    GATEWAY_PUBLIC_URL: publicURL,
    WEBAPP_PUBLIC_URL: publicURL,
    MARKETING_PUBLIC_URL: publicURL,
    DOCS_PUBLIC_URL: publicURL,
    STREAMING_INGEST_URL: publicURL,
    STREAMING_PLAY_URL: publicURL,
    STREAMING_EDGE_URL: publicURL,
    ABUSE_EMAIL: mailbox,
  },
  foredeck: {
    GATEWAY_PUBLIC_URL: publicURL,
    WEBAPP_PUBLIC_URL: publicURL,
    MARKETING_PUBLIC_URL: publicURL,
    DOCS_PUBLIC_URL: publicURL,
    FORMS_PUBLIC_URL: publicURL,
    FROM_EMAIL: mailbox,
    ABUSE_EMAIL: mailbox,
  },
  logbook: {
    GATEWAY_PUBLIC_URL: publicURL,
    WEBAPP_PUBLIC_URL: publicURL,
    MARKETING_PUBLIC_URL: publicURL,
    DOCS_PUBLIC_URL: publicURL,
    STREAMING_INGEST_URL: publicURL,
    STREAMING_PLAY_URL: publicURL,
    STREAMING_EDGE_URL: publicURL,
    ABUSE_EMAIL: mailbox,
  },
};

function readAddresses(app, env) {
  const required = REQUIRED[app];
  if (!required) throw new Error(`the app must be chartroom, foredeck or logbook, not ${app}`);
  const values = {};
  const problems = [];
  for (const [key, read] of Object.entries(required)) {
    const raw = (env[key] ?? "").trim();
    if (!raw) {
      problems.push(`${key} is required`);
      continue;
    }
    values[key] = read(raw);
    if (values[key] === undefined) {
      problems.push(
        read === mailbox
          ? `${key} must be a plain mailbox address`
          : `${key} must be an absolute http(s) URL without credentials, query or fragment`
      );
    }
  }
  if (problems.length > 0) throw new Error(`${app}: ${problems.join("; ")}`);
  return values;
}

// The members of the app's entry in PublicConfigByApp
// (packages/site-config/public-config.ts).
function siteConfig(app, addresses, env) {
  const gateway = addresses.GATEWAY_PUBLIC_URL;
  if (app === "chartroom") {
    return {
      appUrl: addresses.WEBAPP_PUBLIC_URL,
      gatewayUrl: gateway,
      authUrl: `${gateway}/auth`,
      graphqlUrl: `${gateway}/graphql`,
      graphqlWsUrl: `${gateway.replace(/^http/, "ws")}/graphql/ws`,
      ingestUrl: addresses.STREAMING_INGEST_URL,
      playUrl: addresses.STREAMING_PLAY_URL,
      edgeUrl: addresses.STREAMING_EDGE_URL,
      marketingUrl: addresses.MARKETING_PUBLIC_URL,
      docsUrl: addresses.DOCS_PUBLIC_URL,
      turnstileSiteKey: (env.TURNSTILE_AUTH_SITE_KEY ?? "").trim(),
    };
  }
  if (app === "logbook") {
    return {
      docsUrl: addresses.DOCS_PUBLIC_URL,
      docsOrigin: new URL(addresses.DOCS_PUBLIC_URL).origin,
      appUrl: addresses.WEBAPP_PUBLIC_URL,
      marketingUrl: addresses.MARKETING_PUBLIC_URL,
      gatewayUrl: gateway,
      graphqlWsUrl: `${gateway.replace(/^http/, "ws")}/graphql/ws`,
      ingestUrl: addresses.STREAMING_INGEST_URL,
      playUrl: addresses.STREAMING_PLAY_URL,
      edgeUrl: addresses.STREAMING_EDGE_URL,
      turnstileSiteKey: (env.TURNSTILE_AUTH_SITE_KEY ?? "").trim(),
    };
  }
  return {
    marketingUrl: addresses.MARKETING_PUBLIC_URL,
    appUrl: addresses.WEBAPP_PUBLIC_URL,
    docsUrl: addresses.DOCS_PUBLIC_URL,
    graphqlUrl: `${gateway}/graphql`,
    mcpUrl: `${gateway}/mcp`,
    formsUrl: addresses.FORMS_PUBLIC_URL,
    contactEmail: addresses.FROM_EMAIL,
    abuseEmail: addresses.ABUSE_EMAIL,
    turnstileSiteKey: (env.TURNSTILE_FORMS_SITE_KEY ?? "").trim(),
  };
}

function serialize(value) {
  return JSON.stringify(value)
    .replaceAll("<", "\\u003c")
    .replaceAll(">", "\\u003e")
    .replaceAll("&", "\\u0026")
    .replaceAll("\u2028", "\\u2028")
    .replaceAll("\u2029", "\\u2029");
}

export function renderRuntimeConfig(app, env = process.env) {
  const site = siteConfig(app, readAddresses(app, env), env);
  // Logbook shows no map.
  const basemap =
    app === "logbook" ? "" : `"basemap":Object.freeze(${serialize(readBasemapConfig(env))}),`;
  return `globalThis.__FRAMEWORKS_RUNTIME_CONFIG__ = Object.freeze({"version":1,${basemap}"site":Object.freeze(${serialize(site)})});\n`;
}

// What the app's static files are built with. Chartroom has none.
const PLACEHOLDERS = { foredeck: FOREDECK_PLACEHOLDERS, logbook: LOGBOOK_PLACEHOLDERS };

// Whole URLs and mailboxes are replaced first; a hostname left after that was
// printed alone.
function replacePlaceholders(text, placeholders, site) {
  let out = text;
  const hostnames = [];
  for (const [field, placeholder] of Object.entries(placeholders)) {
    if (!placeholder) continue;
    out = out.replaceAll(placeholder, site[field]);
    if (URL.canParse(placeholder)) {
      hostnames.push([new URL(placeholder).hostname, new URL(site[field]).hostname]);
    }
  }
  for (const [placeholder, hostname] of hostnames) out = out.replaceAll(placeholder, hostname);
  return out;
}

// The agent discovery files (docs/skills) and serve.json are written with the
// hosted platform's addresses.
export const CANONICAL_FILES = [
  "SKILL.md",
  "skill.json",
  "heartbeat.md",
  "llms.txt",
  "robots.txt",
  "serve.json",
  ".well-known/mcp.json",
  ".well-known/security.txt",
  ".well-known/did.json",
  ".well-known/oauth-protected-resource.json",
];

const escapeRegExp = (value) => value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

function replaceCanonicalAddresses(text, addresses) {
  const byHost = new Map([
    [new URL(API_SITE_URL).hostname, addresses.GATEWAY_PUBLIC_URL],
    [new URL(DOCS_SITE_URL).hostname, addresses.DOCS_PUBLIC_URL],
    [new URL(MARKETING_SITE_URL).hostname, addresses.MARKETING_PUBLIC_URL],
  ]);
  // One pass over the original text, so a replacement is never replaced again.
  const pattern = new RegExp(
    `(?<![\\w.@-])(https://)?(\\*\\.)?(${[...byHost.keys()].map(escapeRegExp).join("|")})(?![\\w-]|\\.\\w)`,
    "g"
  );
  return text
    .replaceAll(pattern, (_match, scheme, wildcard, host) => {
      const url = byHost.get(host);
      return scheme && !wildcard ? url : `${scheme ?? ""}${wildcard ?? ""}${new URL(url).hostname}`;
    })
    .replaceAll(ABUSE_EMAIL, addresses.ABUSE_EMAIL);
}

const PRERENDERED_EXTENSIONS = new Set([".html", ".xml", ".data"]);

async function prerenderedFiles(clientDir) {
  const entries = await readdir(clientDir, { recursive: true, withFileTypes: true });
  return entries
    .filter(
      (entry) =>
        entry.isFile() &&
        (PRERENDERED_EXTENSIONS.has(extname(entry.name)) || entry.name === "llms-full.txt")
    )
    .map((entry) => join(entry.parentPath, entry.name));
}

// Chartroom's server prefers the precompressed copy the build made of a file,
// which would still hold the content from before the rewrite.
async function replaceFile(target, content) {
  const temp = `${target}.tmp-${process.pid}`;
  await mkdir(dirname(target), { recursive: true });
  await writeFile(temp, content, { encoding: "utf8", mode: 0o644 });
  await chmod(temp, 0o644);
  await rename(temp, target);
  await Promise.all([".br", ".gz"].map((suffix) => rm(`${target}${suffix}`, { force: true })));
}

const exists = (path) =>
  stat(path).then(
    () => true,
    () => false
  );

// Logbook's base path is compiled in and is also where its files lie below the
// served directory.
async function siteDir(app, clientDir, addresses) {
  if (app !== "logbook") return clientDir;
  const dir = join(clientDir, new URL(addresses.DOCS_PUBLIC_URL).pathname);
  if (!(await exists(join(dir, "index.html")))) {
    throw new Error("logbook: DOCS_PUBLIC_URL has another path than this image was built for");
  }
  return dir;
}

export async function renderClientDir(app, servedDir, env = process.env) {
  const addresses = readAddresses(app, env);
  const clientDir = await siteDir(app, servedDir, addresses);
  const runtimeConfig = renderRuntimeConfig(app, env);
  const site = siteConfig(app, addresses, env);

  const writes = new Map();
  for (const name of CANONICAL_FILES) {
    const path = join(clientDir, name);
    if (!(await exists(path))) continue;
    writes.set(path, replaceCanonicalAddresses(await readFile(path, "utf8"), addresses));
  }
  if (PLACEHOLDERS[app]) {
    for (const path of await prerenderedFiles(clientDir)) {
      const text = replacePlaceholders(await readFile(path, "utf8"), PLACEHOLDERS[app], site);
      if (text.includes(PLACEHOLDER_DOMAIN)) {
        throw new Error(`${relative(clientDir, path)} still holds a placeholder address`);
      }
      writes.set(path, text);
    }
  }
  writes.set(join(clientDir, "runtime-config.js"), runtimeConfig);
  for (const [path, content] of writes) await replaceFile(path, content);
}

async function main() {
  const [app, clientDir] = process.argv.slice(2);
  if (!app || !clientDir) {
    throw new Error(
      "usage: render-public-runtime-config.mjs <chartroom|foredeck|logbook> <client-dir>"
    );
  }
  const target = resolve(clientDir);
  await renderClientDir(app, target);
  process.stdout.write(`Rendered public runtime configuration for ${app} in ${target}\n`);
}

if (process.argv[1] && resolve(process.argv[1]) === resolve(new URL(import.meta.url).pathname)) {
  main().catch((error) => {
    process.stderr.write(`Runtime configuration error: ${error.message}\n`);
    process.exitCode = 1;
  });
}
