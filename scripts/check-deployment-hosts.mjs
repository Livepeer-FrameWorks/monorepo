// A released web image runs on every cluster, so its build output must not
// name the hosted platform's own services. Used by the build checks of
// Chartroom and Foredeck.

import { readFileSync, readdirSync } from "node:fs";
import { extname, join, relative, sep } from "node:path";
import { CANONICAL_FILES } from "./render-public-runtime-config.mjs";

const TEXT = new Set([
  ".html",
  ".xml",
  ".data",
  ".js",
  ".mjs",
  ".css",
  ".json",
  ".webmanifest",
  ".txt",
  ".md",
]);

const HOSTS =
  /(?:[\w-]+\.)*frameworks\.network\b(?!-)|(?:info|abuse|privacy|legal)@frameworks\.network/g;

// The community forum and the software maintainers' security mailbox are the
// project's on every cluster.
const PROJECT_WIDE = new Set(["forum.frameworks.network"]);

// The published player SDK's own default endpoint; both apps always pass one.
const SDK_DEFAULT_GATEWAY = "https://bridge.frameworks.network/graphql";

/**
 * Lists `file: host` for every deployment host found under dir. The agent files
 * are rewritten when the container starts, so they count only after that.
 */
export function deploymentHosts(dir, { rendered = false } = {}) {
  const found = new Set();
  for (const entry of readdirSync(dir, { recursive: true, withFileTypes: true })) {
    if (!entry.isFile() || !TEXT.has(extname(entry.name))) continue;
    const path = join(entry.parentPath, entry.name);
    const name = relative(dir, path).split(sep).join("/");
    if (!rendered && CANONICAL_FILES.includes(name)) continue;
    let text = readFileSync(path, "utf8").replaceAll("security@frameworks.network", "");
    if (/\.m?js$/.test(name)) text = text.replaceAll(SDK_DEFAULT_GATEWAY, "");
    for (const [host] of text.matchAll(HOSTS)) {
      if (!PROJECT_WIDE.has(host)) found.add(`${name}: ${host}`);
    }
  }
  return [...found].sort();
}
