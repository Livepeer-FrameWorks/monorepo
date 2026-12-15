import {
  PLAYBACK_FORMATS,
  type PlaybackFormat,
  type PlaybackFormatId,
} from "@livepeer-frameworks/player-core";
import { getStreamingConfig } from "$lib/stores/streaming-config.svelte";
import {
  GITHUB_URL,
  STREAMING_RTMP_PORT,
  STREAMING_SRT_PORT,
  STREAMING_RTMP_PATH,
  STREAMING_HLS_PATH,
  STREAMING_WEBRTC_PATH,
  STREAMING_EMBED_PATH,
} from "@frameworks/site-config";

// Parse a URL and extract components for building protocol-specific URLs
interface ParsedStreamingUrl {
  hostname: string;
  port: string;
  useTls: boolean;
}

function parseStreamingUrl(url?: string): ParsedStreamingUrl {
  if (!url) {
    return { hostname: "", port: "", useTls: false };
  }
  try {
    const parsed = new URL(url);
    return {
      hostname: parsed.hostname,
      port: parsed.port,
      useTls: parsed.protocol === "https:",
    };
  } catch {
    // Fallback for malformed URLs
    return { hostname: "", port: "", useTls: false };
  }
}

function isLocalHostname(hostname: string): boolean {
  return (
    hostname === "localhost" ||
    hostname === "127.0.0.1" ||
    hostname === "::1" ||
    hostname.endsWith(".localhost")
  );
}

function isLocalRuntimeOrigin(): boolean {
  if (typeof window === "undefined") return false;
  return isLocalHostname(window.location.hostname);
}

function preferLocalStreamingEnv(): boolean {
  // Either a Vite dev build pointed at localhost env URLs, or any bundle
  // actually being served from a local origin (e.g. adapter-node behind the
  // dev nginx on :18090). Both should bypass cluster-derived domains so
  // assets resolve same-origin via the local proxy.
  return (import.meta.env.DEV && isLocalHostname(ingest.hostname)) || isLocalRuntimeOrigin();
}

// Resolved cluster-aware endpoints. When streamingConfig is available (user
// authenticated + Quartermaster routing), cluster domains override env vars.
// Local dev keeps the env endpoints so OBS talks to the Docker-exposed Mist port.
interface ResolvedEndpoints {
  ingestHostname: string;
  ingestUseTls: boolean;
  playHostname: string;
  playUseTls: boolean;
  edgeHostname: string;
  edgeUseTls: boolean;
  srtPort: string;
  rtmpPort: string;
}

function resolveEndpoints(): ResolvedEndpoints {
  const sc = getStreamingConfig();
  if (sc && !preferLocalStreamingEnv()) {
    // Prefer tenant aliases after Navigator publishes DNS, then global
    // root entrypoints, then cluster-concrete domains for explicit pinning.
    const ingest = sc.tenantIngestDomain ?? sc.globalIngestDomain ?? sc.ingestDomain;
    if (ingest) {
      return {
        ingestHostname: ingest,
        ingestUseTls: true,
        playHostname:
          sc.tenantPlayDomain ?? sc.globalPlayDomain ?? sc.playDomain ?? config.playHostname,
        playUseTls: true,
        edgeHostname:
          sc.tenantEdgeDomain ?? sc.globalEdgeDomain ?? sc.edgeDomain ?? config.edgeHostname,
        edgeUseTls: true,
        srtPort: sc.srtPort != null ? String(sc.srtPort) : config.srtPort,
        rtmpPort: sc.rtmpPort != null ? String(sc.rtmpPort) : config.rtmpPort,
      };
    }
  }
  return {
    ingestHostname: config.ingestHostname,
    ingestUseTls: config.ingestUseTls,
    playHostname: config.playHostname,
    playUseTls: config.playUseTls,
    edgeHostname: config.edgeHostname,
    edgeUseTls: config.edgeUseTls,
    srtPort: config.srtPort,
    rtmpPort: config.rtmpPort,
  };
}

// Raw config from environment - these are base URLs that we parse to construct protocol-specific URLs
const rawConfig = {
  gatewayBaseUrl: import.meta.env.VITE_GATEWAY_URL,
  ingestUrl: import.meta.env.VITE_STREAMING_INGEST_URL,
  playUrl: import.meta.env.VITE_STREAMING_PLAY_URL, // Foghorn for HTTP 307 redirects
  edgeUrl: import.meta.env.VITE_STREAMING_EDGE_URL, // Direct edge for non-HTTP protocols
  graphqlUrl: import.meta.env.VITE_GRAPHQL_HTTP_URL,
  rtmpPort: STREAMING_RTMP_PORT,
  srtPort: STREAMING_SRT_PORT,
  rtmpPath: STREAMING_RTMP_PATH,
  hlsPath: STREAMING_HLS_PATH,
  webrtcPath: STREAMING_WEBRTC_PATH,
  embedPath: STREAMING_EMBED_PATH,
  marketingSiteUrl: import.meta.env.VITE_MARKETING_SITE_URL,
  docsSiteUrl: import.meta.env.VITE_DOCS_SITE_URL,
  githubUrl: GITHUB_URL,
};

// Parsed URLs for deriving hostnames and TLS mode
const ingest = parseStreamingUrl(rawConfig.ingestUrl);
const play = parseStreamingUrl(rawConfig.playUrl); // Foghorn for HTTP protocols
const edge = parseStreamingUrl(rawConfig.edgeUrl); // Direct edge for non-HTTP protocols

// Derived config that components can use
interface Config {
  // Ingest endpoints
  ingestHostname: string;
  ingestUseTls: boolean;
  rtmpPort: string;
  srtPort: string;
  rtmpPath: string;
  // Foghorn (HTTP protocol 307 redirects)
  playHostname: string;
  playPort: string;
  playUseTls: boolean;
  // Edge/delivery endpoints (direct for non-HTTP protocols)
  edgeHostname: string;
  edgePort: string;
  edgeUseTls: boolean;
  hlsPath: string;
  webrtcPath: string;
  embedPath: string;
  // Other
  marketingSiteUrl: string;
  docsSiteUrl: string;
  githubUrl: string;
}

const config: Config = {
  // Ingest
  ingestHostname: ingest.hostname,
  ingestUseTls: ingest.useTls,
  rtmpPort: rawConfig.rtmpPort,
  srtPort: rawConfig.srtPort,
  rtmpPath: rawConfig.rtmpPath,
  // Foghorn (play)
  playHostname: play.hostname,
  playPort: play.port,
  playUseTls: play.useTls,
  // Edge (direct)
  edgeHostname: edge.hostname,
  edgePort: edge.port,
  edgeUseTls: edge.useTls,
  hlsPath: rawConfig.hlsPath,
  webrtcPath: rawConfig.webrtcPath,
  embedPath: rawConfig.embedPath,
  // Other
  marketingSiteUrl: rawConfig.marketingSiteUrl ?? "",
  docsSiteUrl: rawConfig.docsSiteUrl ?? "",
  githubUrl: rawConfig.githubUrl ?? "",
};

// Determine if we're in development
const isDev = import.meta.env.DEV;

function joinGatewayPath(path: string): string {
  const base = (rawConfig.gatewayBaseUrl || "").replace(/\/$/, "");
  const suffix = path.startsWith("/") ? path : `/${path}`;
  return `${base}${suffix}`;
}

interface IngestUrls {
  rtmp: string;
  srt: string;
  whip: string;
  mkv: string;
}

export function getIngestUrls(streamKey: string): Partial<IngestUrls> {
  if (!streamKey) return {};

  const ep = resolveEndpoints();
  if (!ep.ingestHostname) return {};

  const httpProto = ep.ingestUseTls ? "https" : "http";
  const ingestPortPart = parseStreamingUrl(rawConfig.ingestUrl).port;
  const whipPort = ingestPortPart ? `:${ingestPortPart}` : "";

  return {
    rtmp: `rtmp://${ep.ingestHostname}:${ep.rtmpPort}${config.rtmpPath}/${streamKey}`,
    srt: `srt://${ep.ingestHostname}:${ep.srtPort}?streamid=${streamKey}&latency=200&mode=caller`,
    whip: `${httpProto}://${ep.ingestHostname}${whipPort}${config.webrtcPath}/${streamKey}`,
    mkv: `${httpProto}://${ep.ingestHostname}${whipPort}/${streamKey}.mkv`,
  };
}

// =============================================================================
// UNIFIED CONTENT DELIVERY URLs (via Foghorn /play/ path)
// Works for all content types: live/clip/dvr/vod (playbackId)
// =============================================================================

export type ContentType = "live" | "clip" | "dvr" | "vod";

/** UI label and short description of one playback format. */
export interface PlaybackFormatLabel {
  label: string;
  description: string;
}

/**
 * Labels for every format of the platform's format registry. The record type
 * makes a registry format without a label a type error.
 */
export const PLAYBACK_FORMAT_LABELS: Record<PlaybackFormatId, PlaybackFormatLabel> = {
  hls: { label: "HLS", description: "HTTP Live Streaming, best compatibility" },
  llhls: { label: "LL-HLS", description: "Low-latency HLS with CMAF segments" },
  dash: { label: "DASH", description: "MPEG-DASH adaptive streaming" },
  mss: { label: "Smooth Streaming", description: "Microsoft Smooth Streaming" },
  hds: { label: "HDS", description: "Adobe HTTP Dynamic Streaming" },
  webrtc: { label: "WebRTC (WebSocket)", description: "MistServer WebRTC signalling" },
  whep: { label: "WHEP", description: "Standard WebRTC playback, sub-second latency" },
  mp4: { label: "MP4", description: "Progressive download" },
  fmp4: { label: "Fragmented MP4", description: "Progressive fragmented MP4" },
  "3gp": { label: "3GP", description: "Progressive 3GPP" },
  wsmp4: { label: "MP4 (WebSocket)", description: "MP4 over WebSocket" },
  webm: { label: "WebM", description: "Open format (VP8/VP9/AV1)" },
  mkv: { label: "MKV", description: "Matroska container" },
  ts: { label: "MPEG-TS", description: "Transport stream" },
  flv: { label: "FLV", description: "Flash Video" },
  aac: { label: "AAC", description: "Audio only" },
  mp3: { label: "MP3", description: "Audio only" },
  flac: { label: "FLAC", description: "Lossless audio only" },
  wav: { label: "WAV", description: "Uncompressed audio only" },
  ogg: { label: "Ogg", description: "Ogg container, stored content only" },
  h264: { label: "Raw H264", description: "Annex B elementary video" },
  h264_ws: { label: "H264 (WebSocket)", description: "Annex B over WebSocket" },
  raw_ws: { label: "Raw (WebSocket)", description: "Raw frames over WebSocket" },
  sdp: { label: "SDP", description: "Session description for RTP" },
  jpg: { label: "JPEG", description: "Still image" },
  mjpg: { label: "MJPEG", description: "Motion JPEG" },
  json: { label: "JSON", description: "Track metadata" },
  json_ws: { label: "JSON (WebSocket)", description: "Track metadata over WebSocket" },
  srt: { label: "SubRip", description: "SRT subtitles" },
  webvtt: { label: "WebVTT", description: "WebVTT subtitles" },
  rtmp: { label: "RTMP", description: "RTMP pull" },
  rtsp: { label: "RTSP", description: "IP cameras, VLC, ffmpeg" },
  srt_pull: { label: "SRT", description: "Secure Reliable Transport pull" },
  dtsc: { label: "DTSC", description: "MistServer native protocol" },
  mist_html: { label: "Player page", description: "MistServer's HTML player" },
};

/** Formats shown before the "advanced" toggle. */
export const PRIMARY_PLAYBACK_FORMATS: readonly PlaybackFormatId[] = [
  "hls",
  "llhls",
  "dash",
  "whep",
  "mp4",
  "webm",
];

/** One Foghorn /play link. */
export interface PlayLink extends PlaybackFormatLabel {
  format: PlaybackFormatId;
  url: string;
  primary: boolean;
}

export interface ContentDeliveryUrls {
  /** Foghorn /play URL per format served over HTTP, keyed by format id. */
  byFormat: Partial<Record<PlaybackFormatId, string>>;
  /** The same links in registry order, with labels. */
  links: PlayLink[];
  embed: string;
  share: string;
}

/**
 * The Foghorn /play path of a format whose Mist path is `/$.<ext>` or
 * `/<dir>/$<rest>`: `/<id>.<ext>` or `/<id>/<dir><rest>`, the shapes Foghorn's
 * /play parser reads the format from.
 */
export function playPathForFormat(format: PlaybackFormat, contentId: string): string {
  const [before, after] = format.path.split("$");
  const dir = before.replace(/^\/|\/$/g, "");
  return dir ? `/${contentId}/${dir}${after}` : `/${contentId}${after}`;
}

/**
 * Formats Foghorn's /play redirect can hand out: those fetched over HTTP.
 * WebSocket and direct formats come from resolveViewerEndpoint instead.
 */
export function isPlayRedirectFormat(format: PlaybackFormat): boolean {
  return format.handler === "http";
}

/** One edge URL the API returned for a format /play cannot redirect to. */
export interface EdgePlaybackEndpoint extends PlaybackFormatLabel {
  format: PlaybackFormatId;
  url: string;
}

/**
 * The WebSocket and direct formats of a `ViewerEndpoint.formats` answer, in
 * its order, with their edge URLs as returned. Formats the registry does not
 * know and formats /play redirects to are left out.
 */
export function edgePlaybackEndpoints(
  formats: ReadonlyArray<{ format: string; url: string }>
): EdgePlaybackEndpoint[] {
  const endpoints: EdgePlaybackEndpoint[] = [];
  for (const entry of formats) {
    const format = PLAYBACK_FORMATS.find((candidate) => candidate.id === entry.format);
    if (!format || isPlayRedirectFormat(format) || !entry.url) continue;
    endpoints.push({ format: format.id, url: entry.url, ...PLAYBACK_FORMAT_LABELS[format.id] });
  }
  return endpoints;
}

/**
 * Generate a shareable view URL for any content type.
 * Uses the /view route with only the content id (type is resolved server-side).
 */
export function getShareUrl(contentId: string): string {
  if (!contentId) return "";
  const base = typeof window !== "undefined" ? window.location.origin : "";
  return `${base}/view?id=${contentId}`;
}

/**
 * Generate playback URLs for live streams, clips, and VOD assets that use a playbackId.
 * Active DVR uses the rolling DVR viewer path; finalized chapters use their VOD playbackId.
 */
export function getContentDeliveryUrls(
  contentId: string,
  contentType: ContentType
): ContentDeliveryUrls {
  if (!contentId || contentType === "dvr") {
    return { byFormat: {}, links: [], embed: "", share: "" };
  }

  const ep = resolveEndpoints();
  const playProto = ep.playUseTls ? "https" : "http";
  const playPortPart = config.playPort ? `:${config.playPort}` : "";
  const playBase = `${playProto}://${ep.playHostname}${playPortPart}/play`;

  const byFormat: ContentDeliveryUrls["byFormat"] = {};
  const links: PlayLink[] = [];
  for (const format of PLAYBACK_FORMATS) {
    if (!isPlayRedirectFormat(format)) continue;
    const url = `${playBase}${playPathForFormat(format, contentId)}`;
    byFormat[format.id] = url;
    links.push({
      format: format.id,
      url,
      primary: PRIMARY_PLAYBACK_FORMATS.includes(format.id),
      ...PLAYBACK_FORMAT_LABELS[format.id],
    });
  }

  const embed = getEmbedCodeForContent(contentId, contentType);
  const share = getShareUrl(contentId);

  return { byFormat, links, embed, share };
}

/**
 * Generate embed code snippet for a given content type
 */
function getEmbedCodeForContent(contentId: string, contentType: ContentType): string {
  return `import { Player } from '@livepeer-frameworks/player-react';
import '@livepeer-frameworks/player-react/player.css';

<Player
  contentType="${contentType}"
  contentId="${contentId}"
  options={{
    gatewayUrl: '${rawConfig.graphqlUrl}',
    autoplay: true,
    muted: true,
  }}
/>`;
}

// Convenience function to get just the RTMP server URL (without stream key)
export function getRtmpServerUrl(): string {
  const ep = resolveEndpoints();
  if (!ep.ingestHostname) return "";
  return `rtmp://${ep.ingestHostname}:${ep.rtmpPort}${config.rtmpPath}`;
}

export function getIngestUrl(streamKey: string): string {
  const urls = getIngestUrls(streamKey);
  return urls.rtmp || "";
}

export function getEmbedCode(playbackId: string): string {
  if (!playbackId) return "";
  const graphqlUrl = rawConfig.graphqlUrl ?? "";
  // Return NPM package usage snippet instead of iframe
  return `import { Player } from '@livepeer-frameworks/player-react';
import '@livepeer-frameworks/player-react/player.css';

<Player
  contentType="live"
  contentId="${playbackId}"
  options={{
    gatewayUrl: '${graphqlUrl}',
    autoplay: true,
    muted: true,
  }}
/>`;
}

export function getMarketingSiteUrl(): string {
  return config.marketingSiteUrl;
}

export function getDocsSiteUrl(): string {
  return config.docsSiteUrl;
}

export function getGithubUrl(): string {
  return config.githubUrl;
}

export function getGraphqlHttpUrl(): string {
  return rawConfig.graphqlUrl ?? "";
}

export function getMcpEndpoint(): string {
  if (!rawConfig.gatewayBaseUrl) return "";
  return joinGatewayPath("/mcp");
}

export { config, isDev };
