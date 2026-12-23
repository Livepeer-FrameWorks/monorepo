import {
  LOGBOOK_PLACEHOLDERS,
  readRuntimeSite,
  type LogbookPublicConfig,
} from "@frameworks/site-config/public-config";
import { developmentConfig } from "./developmentConfig";

// Where the cluster's addresses come from. The document head loads
// runtime-config.js from a blocking script, before any module, and the
// container writes the same values over the placeholders in the HTML. Vite
// resolves both conditions at build time, so the browser bundle holds neither
// the placeholders nor a value of the machine that builds.
function loadPublicConfig(): LogbookPublicConfig {
  if (import.meta.env.DEV) {
    const env = import.meta.env as Record<string, string | undefined>;
    const site = developmentConfig(env);
    if (import.meta.env.SSR) return site;
    // Astro hands only PUBLIC_* to the browser. Without PUBLIC_API_URL the API
    // is reached through the dev server's own proxy.
    const gatewayUrl = (env.PUBLIC_API_URL ?? "").replace(/\/+$/, "");
    const graphqlWsUrl = `${(gatewayUrl || location.origin).replace(/^http/, "ws")}/graphql/ws`;
    return { ...site, gatewayUrl, graphqlWsUrl };
  }
  if (import.meta.env.SSR) return LOGBOOK_PLACEHOLDERS;
  return readRuntimeSite(
    (globalThis as { __FRAMEWORKS_RUNTIME_CONFIG__?: unknown }).__FRAMEWORKS_RUNTIME_CONFIG__,
    "logbook"
  );
}

export const publicConfig = loadPublicConfig();
