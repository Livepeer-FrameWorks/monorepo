import {
  BRAND_NAME,
  GITHUB_URL,
  LIVEPEER_URL,
  LIVEPEER_EXPLORER_URL,
  FORUM_URL,
  DISCORD_URL,
  TWITTER_URL,
  DEMO_STREAM_NAME,
  DEMO_FIXTURES,
} from "@frameworks/site-config";
import { FOREDECK_PLACEHOLDERS, readRuntimeSite } from "@frameworks/site-config/public-config";
import { developmentConfig } from "./lib/developmentConfig";

// Where the cluster's addresses come from. runtime-config.js runs from a
// blocking script in the document head (app/root.jsx), before any module, and
// the container writes the same values over the placeholders in the HTML.
// Vite resolves both conditions at build time, so the browser bundle holds
// neither the placeholders nor a VITE_* value of the machine that builds.
function loadPublicConfig() {
  if (import.meta.env.DEV) return developmentConfig(import.meta.env);
  if (import.meta.env.SSR) return FOREDECK_PLACEHOLDERS;
  return readRuntimeSite(globalThis.__FRAMEWORKS_RUNTIME_CONFIG__, "foredeck");
}

const site = loadPublicConfig();

const config = {
  marketingUrl: site.marketingUrl,
  appUrl: site.appUrl,
  docsUrl: site.docsUrl,
  contactApiUrl: site.formsUrl,
  contactEmail: site.contactEmail,
  abuseEmail: site.abuseEmail,
  turnstileSiteKey: site.turnstileSiteKey,
  gatewayUrl: site.graphqlUrl,
  mcpUrl: site.mcpUrl,

  githubUrl: GITHUB_URL,
  livepeerUrl: LIVEPEER_URL,
  livepeerExplorerUrl: LIVEPEER_EXPLORER_URL,
  forumUrl: FORUM_URL,
  discordUrl: DISCORD_URL,
  twitterUrl: TWITTER_URL,
  demoStreamName: DEMO_STREAM_NAME,
  demoFixtures: DEMO_FIXTURES,
  companyName: BRAND_NAME,
  domain: new URL(site.marketingUrl).hostname,
};

export default config;
