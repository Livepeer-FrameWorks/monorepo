import {
  DISCORD_URL,
  GITHUB_URL,
  STREAMING_HLS_PATH,
  STREAMING_RTMP_PATH,
  STREAMING_RTMP_PORT,
  STREAMING_SRT_PORT,
  STREAMING_WEBRTC_PATH,
} from "@frameworks/site-config";
import type { LogbookPublicConfig } from "@frameworks/site-config/public-config";

const hostname = (url: string) => new URL(url).hostname;

/**
 * The values of the %TOKEN%s the documentation is written with. Each one only
 * appends to an address or takes its bare hostname, which is what the container
 * can still replace in a built page.
 */
export function docsTokens(site: LogbookPublicConfig): Record<string, string> {
  const ingestHostname = hostname(site.ingestUrl);
  return {
    APP_URL: site.appUrl,
    APP_HOSTNAME: hostname(site.appUrl),
    MARKETING_URL: site.marketingUrl,
    DOCS_URL: site.docsUrl,
    GATEWAY_URL: site.gatewayUrl,
    GATEWAY_WS_URL: site.graphqlWsUrl,
    API_URL: site.gatewayUrl,
    // The platform's names are subdomains of the marketing site's.
    PLATFORM_DOMAIN: hostname(site.marketingUrl),
    // Always rtmp://: the Mist RTMP listener has no TLS, whatever scheme the HTTP ingest URL uses.
    RTMP_URL: `rtmp://${ingestHostname}:${STREAMING_RTMP_PORT}${STREAMING_RTMP_PATH}`,
    SRT_HOST: `${ingestHostname}:${STREAMING_SRT_PORT}`,
    WHIP_URL: `${site.ingestUrl}${STREAMING_WEBRTC_PATH}`,
    INGEST_URL: site.ingestUrl,
    INGEST_HOSTNAME: ingestHostname,
    SRT_PORT: String(STREAMING_SRT_PORT),
    PLAY_URL: site.playUrl,
    PLAY_HOSTNAME: hostname(site.playUrl),
    EDGE_URL: site.edgeUrl,
    HLS_PATH: STREAMING_HLS_PATH,
    WEBRTC_PATH: STREAMING_WEBRTC_PATH,
    DISCORD_URL,
    GITHUB_URL,
  };
}

export function replaceTokens(text: string, tokens: Record<string, string>): string {
  return text.replace(/%([A-Z_]+)%/g, (token, name) => tokens[name] ?? token);
}
