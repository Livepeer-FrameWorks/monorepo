import { APP_SITE_URL, DOCS_SITE_URL, MARKETING_SITE_URL } from "@frameworks/site-config";
import type { LogbookPublicConfig } from "@frameworks/site-config/public-config";

// The dev server's addresses: VITE_* values, or the hosted platform's public
// sites and the local stack for the ones the developer left unset.
export function developmentConfig(env: Record<string, string | undefined>): LogbookPublicConfig {
  const url = (name: string, fallback: string) =>
    (env[name]?.trim() || fallback).replace(/\/+$/, "");
  const docsUrl = url("VITE_DOCS_SITE_URL", DOCS_SITE_URL);
  const gatewayUrl = url("VITE_GATEWAY_URL", "http://localhost:18000");
  return {
    docsUrl,
    docsOrigin: new URL(docsUrl).origin,
    appUrl: url("VITE_APP_URL", APP_SITE_URL),
    marketingUrl: url("VITE_MARKETING_SITE_URL", MARKETING_SITE_URL),
    gatewayUrl,
    graphqlWsUrl: url("VITE_GRAPHQL_WS_URL", `${gatewayUrl.replace(/^http/, "ws")}/graphql/ws`),
    ingestUrl: url("VITE_STREAMING_INGEST_URL", "http://localhost:8080"),
    playUrl: url("VITE_STREAMING_PLAY_URL", "http://localhost:18008"),
    edgeUrl: url("VITE_STREAMING_EDGE_URL", "http://localhost:8080"),
    turnstileSiteKey: env.PUBLIC_TURNSTILE_AUTH_SITE_KEY || env.VITE_TURNSTILE_AUTH_SITE_KEY || "",
  };
}
