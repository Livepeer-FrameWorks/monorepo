import { cpSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { DOCS_SITE_URL } from "@frameworks/site-config";
import { renderClientDir } from "../../scripts/render-public-runtime-config.mjs";

/** The path the build is served under, compiled in by astro.config.mjs. */
export const basePath = new URL(process.env.VITE_DOCS_SITE_URL || DOCS_SITE_URL).pathname.replace(
  /\/$/,
  ""
);

/** The directory `serve` publishes. */
export const outputDir = join(process.cwd(), "dist");

/**
 * Renders a temporary copy of the build the way a container renders it when it
 * starts, for a cluster under the given domain. Returns the directory of the
 * site itself, below its base path.
 */
export async function renderedCopy(domain) {
  const dir = mkdtempSync(join(tmpdir(), "logbook-rendered-"));
  process.on("exit", () => rmSync(dir, { recursive: true, force: true }));
  cpSync(outputDir, dir, { recursive: true });
  await renderClientDir("logbook", dir, {
    GATEWAY_PUBLIC_URL: `https://bridge.${domain}`,
    WEBAPP_PUBLIC_URL: `https://chartroom.${domain}`,
    MARKETING_PUBLIC_URL: `https://${domain}`,
    DOCS_PUBLIC_URL: `https://logbook.${domain}${basePath}`,
    STREAMING_INGEST_URL: `https://edge-ingest.${domain}`,
    STREAMING_PLAY_URL: `https://foghorn.${domain}`,
    STREAMING_EDGE_URL: `https://edge-egress.${domain}`,
    ABUSE_EMAIL: `abuse@${domain}`,
  });
  return join(dir, basePath);
}
