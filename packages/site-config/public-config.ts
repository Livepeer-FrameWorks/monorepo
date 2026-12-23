// Addresses, mailboxes and public keys that belong to the cluster a web app
// runs on. A released image holds none of them:
// scripts/render-public-runtime-config.mjs writes them to runtime-config.js
// when the container starts, as the `site` member of
// globalThis.__FRAMEWORKS_RUNTIME_CONFIG__. URLs carry no trailing slash.

export interface ChartroomPublicConfig {
  appUrl: string;
  gatewayUrl: string;
  authUrl: string;
  graphqlUrl: string;
  graphqlWsUrl: string;
  ingestUrl: string;
  playUrl: string;
  edgeUrl: string;
  marketingUrl: string;
  docsUrl: string;
  /** Empty when the cluster runs without Turnstile. */
  turnstileSiteKey: string;
}

export interface ForedeckPublicConfig {
  marketingUrl: string;
  appUrl: string;
  docsUrl: string;
  graphqlUrl: string;
  mcpUrl: string;
  formsUrl: string;
  contactEmail: string;
  abuseEmail: string;
  /** Empty when the cluster runs without Turnstile. */
  turnstileSiteKey: string;
}

export interface LogbookPublicConfig {
  docsUrl: string;
  /**
   * docsUrl without its path. Page addresses already start with the base path,
   * which is compiled in at build time.
   */
  docsOrigin: string;
  appUrl: string;
  marketingUrl: string;
  gatewayUrl: string;
  graphqlWsUrl: string;
  ingestUrl: string;
  playUrl: string;
  edgeUrl: string;
  /** Empty when the cluster runs without Turnstile. */
  turnstileSiteKey: string;
}

export interface PublicConfigByApp {
  chartroom: ChartroomPublicConfig;
  foredeck: ForedeckPublicConfig;
  logbook: LogbookPublicConfig;
}

export type PublicConfigApp = keyof PublicConfigByApp;

const FIELDS: { [App in PublicConfigApp]: readonly (keyof PublicConfigByApp[App])[] } = {
  chartroom: [
    "appUrl",
    "gatewayUrl",
    "authUrl",
    "graphqlUrl",
    "graphqlWsUrl",
    "ingestUrl",
    "playUrl",
    "edgeUrl",
    "marketingUrl",
    "docsUrl",
    "turnstileSiteKey",
  ],
  foredeck: [
    "marketingUrl",
    "appUrl",
    "docsUrl",
    "graphqlUrl",
    "mcpUrl",
    "formsUrl",
    "contactEmail",
    "abuseEmail",
    "turnstileSiteKey",
  ],
  logbook: [
    "docsUrl",
    "docsOrigin",
    "appUrl",
    "marketingUrl",
    "gatewayUrl",
    "graphqlWsUrl",
    "ingestUrl",
    "playUrl",
    "edgeUrl",
    "turnstileSiteKey",
  ],
};

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/**
 * The `site` values of a rendered runtime-config.js. Throws when they are
 * missing, because no address is a safe substitute for the cluster's own.
 */
export function readRuntimeSite<App extends PublicConfigApp>(
  runtime: unknown,
  app: App
): PublicConfigByApp[App] {
  const site = isRecord(runtime) && isRecord(runtime.site) ? runtime.site : {};
  const missing = FIELDS[app].filter((field) => {
    const value = site[field as string];
    return typeof value !== "string" || (value === "" && field !== "turnstileSiteKey");
  });
  if (missing.length > 0) {
    throw new Error(
      `runtime-config.js has no ${missing.join(", ")} for ${app}; scripts/render-public-runtime-config.mjs writes it when the container starts`
    );
  }
  return site as unknown as PublicConfigByApp[App];
}

/** Reserved suffix (RFC 2606) no real address ends in. */
export const PLACEHOLDER_DOMAIN = "runtime-config.invalid";

/**
 * What Foredeck's pages are prerendered with. The container replaces these in
 * the HTML with the same values it writes to runtime-config.js, so the served
 * HTML equals what hydration renders. Page code must therefore only append to
 * these values: one derived another way differs after the replacement.
 */
export const FOREDECK_PLACEHOLDERS: ForedeckPublicConfig = {
  marketingUrl: "https://marketing.runtime-config.invalid",
  appUrl: "https://app.runtime-config.invalid",
  docsUrl: "https://docs.runtime-config.invalid",
  graphqlUrl: "https://gateway.runtime-config.invalid/graphql",
  mcpUrl: "https://gateway.runtime-config.invalid/mcp",
  formsUrl: "https://forms.runtime-config.invalid",
  contactEmail: "contact@runtime-config.invalid",
  abuseEmail: "abuse@runtime-config.invalid",
  turnstileSiteKey: "",
};

/**
 * What Logbook is built with: its HTML, sitemap, feed and llms-full.txt. The
 * container replaces these when it starts. A page may print the bare hostname
 * of one, for example in an RTMP or SRT address.
 */
export const LOGBOOK_PLACEHOLDERS: LogbookPublicConfig = {
  docsUrl: "https://docs.runtime-config.invalid",
  docsOrigin: "https://docs-origin.runtime-config.invalid",
  appUrl: "https://app.runtime-config.invalid",
  marketingUrl: "https://marketing.runtime-config.invalid",
  gatewayUrl: "https://gateway.runtime-config.invalid",
  graphqlWsUrl: "wss://gateway.runtime-config.invalid/graphql/ws",
  ingestUrl: "https://ingest.runtime-config.invalid",
  playUrl: "https://play.runtime-config.invalid",
  edgeUrl: "https://edge.runtime-config.invalid",
  turnstileSiteKey: "",
};
