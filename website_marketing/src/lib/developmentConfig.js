import {
  ABUSE_EMAIL,
  API_SITE_URL,
  APP_SITE_URL,
  CONTACT_EMAIL,
  DOCS_SITE_URL,
  FORMS_SITE_URL,
  MARKETING_SITE_URL,
} from "@frameworks/site-config";

// The dev server's ForedeckPublicConfig: VITE_* values, or the hosted
// platform's public sites for the ones the developer left unset.
export function developmentConfig(env) {
  const value = (name, fallback) => env[name]?.trim() || fallback;
  const url = (name, fallback) => value(name, fallback).replace(/\/+$/, "");
  return {
    marketingUrl: url("VITE_MARKETING_SITE_URL", MARKETING_SITE_URL),
    appUrl: url("VITE_APP_URL", APP_SITE_URL),
    docsUrl: url("VITE_DOCS_SITE_URL", DOCS_SITE_URL),
    graphqlUrl: url("VITE_GRAPHQL_HTTP_URL", `${API_SITE_URL}/graphql`),
    mcpUrl: url("VITE_MCP_URL", `${API_SITE_URL}/mcp`),
    formsUrl: url("VITE_CONTACT_API_URL", FORMS_SITE_URL),
    contactEmail: value("VITE_CONTACT_EMAIL", CONTACT_EMAIL),
    abuseEmail: value("VITE_ABUSE_EMAIL", ABUSE_EMAIL),
    turnstileSiteKey: value("VITE_TURNSTILE_FORMS_SITE_KEY", ""),
  };
}
