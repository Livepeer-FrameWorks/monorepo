import { building } from "$app/environment";
import { readRuntimeSite, type ChartroomPublicConfig } from "@frameworks/site-config/public-config";

function developmentConfig(env: ImportMetaEnv): ChartroomPublicConfig {
  return {
    appUrl: env.VITE_APP_URL ?? "",
    gatewayUrl: env.VITE_GATEWAY_URL ?? "",
    authUrl: env.VITE_AUTH_URL || "/auth",
    graphqlUrl: env.VITE_GRAPHQL_HTTP_URL ?? "",
    graphqlWsUrl: env.VITE_GRAPHQL_WS_URL ?? "",
    ingestUrl: env.VITE_STREAMING_INGEST_URL ?? "",
    playUrl: env.VITE_STREAMING_PLAY_URL ?? "",
    edgeUrl: env.VITE_STREAMING_EDGE_URL ?? "",
    marketingUrl: env.VITE_MARKETING_SITE_URL ?? "",
    docsUrl: env.VITE_DOCS_SITE_URL ?? "",
    turnstileSiteKey: env.VITE_TURNSTILE_AUTH_SITE_KEY ?? "",
  };
}

function loadPublicConfig(): ChartroomPublicConfig {
  // Vite removes this branch from a production build, and with it every VITE_*
  // value of the machine that builds.
  if (import.meta.env.DEV) return developmentConfig(import.meta.env);
  // SvelteKit imports the server modules once to analyse the finished build,
  // where no deployment exists; nothing is rendered or requested then.
  if (building) return developmentConfig({} as ImportMetaEnv);
  return readRuntimeSite(globalThis.__FRAMEWORKS_RUNTIME_CONFIG__, "chartroom");
}

/**
 * The public addresses of the cluster this Chartroom runs on. runtime-config.js
 * sets them before any module runs: app.html loads it with a blocking script,
 * and the server process imports the same file (Dockerfile).
 */
export const publicConfig = loadPublicConfig();
