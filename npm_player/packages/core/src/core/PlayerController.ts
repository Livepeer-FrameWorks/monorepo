/**
 * PlayerController.ts
 *
 * Main headless orchestrator for the player. This class encapsulates all business logic
 * (gateway resolution, stream state polling, player selection/initialization) in a
 * framework-agnostic manner.
 *
 * Both React and Vanilla wrappers use this class internally.
 */

import { TypedEventEmitter } from "./EventEmitter";
import { DEFAULT_GATEWAY_URL, GatewayClient, StreamStartingError } from "./GatewayClient";
import { canonicalViewerProtocol, type ViewerProtocol } from "./ViewerProtocol";
import { StreamStateClient } from "./StreamStateClient";
import type { PlayerManager, PlayerManagerEvents } from "./PlayerManager";
import { globalPlayerManager } from "./PlayerRegistry";
import { ABRController } from "./ABRController";
import { InteractionController } from "./InteractionController";
import { MistReporter } from "./MistReporter";
import { BootTracer, type BootTrace } from "./BootTracer";
import { SessionQoeReporter, type SessionQoeDelta } from "./SessionQoeReporter";
import { QualityMonitor, type PlayerProtocol } from "./QualityMonitor";
import { MetaTrackManager } from "./MetaTrackManager";
import { SubtitleOverlayRenderer } from "./SubtitleOverlayRenderer";
import { normalizeMistSourceUrls } from "./MistSourceUrls";
import { ThumbnailSpriteManager } from "./ThumbnailSpriteManager";
import { normalizeThumbnailCueTimeline, type ThumbnailCue } from "./ThumbnailVttParser";
import { attemptAutoplay, type AutoplayResult } from "./AutoplayRecovery";
import {
  calculateSeekableRange,
  calculateLiveThresholds,
  calculateIsNearLive,
  canSeekStream,
  isMediaStreamSource,
  mapPlayerTimeToMistTimeline,
  supportsPlaybackRate,
  getLatencyTier,
  type LatencyTier,
  type LiveThresholds,
} from "./SeekingUtils";
import type { ABRMode, PlaybackQuality, ContentType, MetaTrackEvent } from "../types";
import type {
  ContentEndpoints,
  ContentMetadata,
  EndpointInfo,
  LoadingPosterInfo,
  MistStreamInfo,
  MistStreamSource,
  OutputEndpoint,
  OutputCapabilities,
  PlaybackAuth,
  PlayerState,
  PlayerStateContext,
  StreamState,
  ThumbnailAssetUrls,
} from "../types";
import { maxPlayableKeepAwayMs } from "./delivery/keep-away-rate-controller";
import type {
  StreamInfo,
  StreamSource,
  StreamTrack,
  IPlayer,
  PlayerOptions as CorePlayerOptions,
} from "./PlayerInterface";
import type { FwLocale, TranslationStrings } from "./I18n";
import { isLiveStreamType } from "./PlayerInterface";
import { buildQualityLevelsFromStreamTracks } from "./QualityLevels";
export {
  buildQualityLevelsFromMistTracks,
  buildQualityLevelsFromStreamTracks,
} from "./QualityLevels";
export type { MistQualityLevel, MistQualityTrackInput } from "./QualityLevels";

/**
 * The query parameter a viewer JWT travels in. FrameWorks edges read it as `fwjwt`: Mist reads a
 * `jwt` parameter as its session token in place of the playback session (`tkn`) the platform
 * issued. A standalone MistServer reached directly validates `jwt` itself.
 */
function playbackJWTParam(endpointMode: "gateway" | "provided" | "direct-mist"): string {
  return endpointMode === "direct-mist" ? "jwt" : "fwjwt";
}

const PLAYBACK_SESSION_PATTERN =
  /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

/** The FrameWorks playback session a resolved URL carries as Mist's `tkn`, if any. */
export function playbackSessionFromUrl(rawUrl: string | undefined): string | null {
  if (!rawUrl) return null;
  const queryIndex = rawUrl.indexOf("?");
  if (queryIndex === -1) return null;
  const hashIndex = rawUrl.indexOf("#", queryIndex);
  const query = rawUrl.slice(queryIndex + 1, hashIndex === -1 ? undefined : hashIndex);
  const token = new URLSearchParams(query).get("tkn");
  return token && PLAYBACK_SESSION_PATTERN.test(token) ? token : null;
}

function withPlaybackJWT(rawUrl: string, token: string, param: string): string {
  const hashIndex = rawUrl.indexOf("#");
  const beforeHash = hashIndex === -1 ? rawUrl : rawUrl.slice(0, hashIndex);
  const hash = hashIndex === -1 ? "" : rawUrl.slice(hashIndex);
  const queryIndex = beforeHash.indexOf("?");
  const base = queryIndex === -1 ? beforeHash : beforeHash.slice(0, queryIndex);
  const query = queryIndex === -1 ? "" : beforeHash.slice(queryIndex + 1);
  const params = new URLSearchParams(query);
  params.set(param, token);
  const encoded = params.toString();
  return `${base}${encoded ? `?${encoded}` : ""}${hash}`;
}

export function withQueryParam(rawUrl: string, name: string, value: string): string {
  const hashIndex = rawUrl.indexOf("#");
  const beforeHash = hashIndex === -1 ? rawUrl : rawUrl.slice(0, hashIndex);
  const hash = hashIndex === -1 ? "" : rawUrl.slice(hashIndex);
  const queryIndex = beforeHash.indexOf("?");
  const base = queryIndex === -1 ? beforeHash : beforeHash.slice(0, queryIndex);
  const query = queryIndex === -1 ? "" : beforeHash.slice(queryIndex + 1);
  const params = new URLSearchParams(query);
  params.set(name, value);
  const encoded = params.toString();
  return `${base}${encoded ? `?${encoded}` : ""}${hash}`;
}

function generateClientSessionID(): string {
  const random = new Uint8Array(12);
  crypto.getRandomValues(random);
  return Array.from(random, (byte) => byte.toString(16).padStart(2, "0")).join("");
}

function sourceCanCarryPlaybackHeaders(source: StreamSource): boolean {
  return (
    source.type === "whep" ||
    source.type === "dash/video/mp4" ||
    source.type === "html5/application/vnd.apple.mpegurl" ||
    source.type === "html5/application/vnd.apple.mpegurl;version=7"
  );
}

function sourceUsesManifestTimeline(sourceType?: string): boolean {
  if (!sourceType) return false;
  const type = sourceType.toLowerCase();
  return type.includes("dash") || type.includes("mpegurl") || type.includes("m3u8");
}

function playerOwnsAdaptiveBitrate(shortname?: string): boolean {
  const id = shortname?.toLowerCase();
  return id === "dashjs" || id === "hlsjs" || id === "videojs";
}

// ============================================================================
// Types
// ============================================================================

export interface PlayerControllerConfig {
  /** Content identifier (stream name) */
  contentId: string;
  /** Content type */
  contentType?: ContentType;

  /** Pre-resolved endpoints (skip gateway) */
  endpoints?: ContentEndpoints;

  /** Gateway URL (for FrameWorks Gateway resolution). Defaults to the official FrameWorks Gateway. */
  gatewayUrl?: string;
  /** Require one Gateway playback format; automatic fallback cannot change this requirement. */
  viewerProtocol?: ViewerProtocol;
  /** Direct MistServer base URL (bypasses Gateway, fetches json_{contentId}.js directly) */
  mistUrl?: string;
  /** Auth token for Gateway GraphQL resolution (NOT viewer playback auth) */
  authToken?: string;
  /** Viewer-side playback auth — customer-minted JWT attached to every
   *  playback URL so MistServer's USER_NEW handler can verify against the
   *  stream's playback policy. See PlaybackAuth in types.ts. */
  playbackAuth?: PlaybackAuth;

  /** Playback options */
  autoplay?: boolean;
  muted?: boolean;
  controls?: boolean;
  poster?: string;

  /** Cycle the spritesheet tiles as a one-shot preroll animation before
   *  the stream starts. Defaults to false — the latest poster frame is shown
   *  instead, matching every other player. */
  animatePreroll?: boolean;

  /** Debug logging */
  debug?: boolean;

  /** Custom PlayerManager instance (optional, uses global by default) */
  playerManager?: PlayerManager;

  // Dev mode overrides - passed to PlayerManager during player selection
  /** Force a specific player (e.g., 'hlsjs', 'dashjs', 'native') */
  forcePlayer?: string;
  /** Force a specific MIME type (e.g., 'html5/application/vnd.apple.mpegurl') */
  forceType?: string;
  /** Force a specific source index */
  forceSource?: number;
  /** Playback mode preference */
  playbackMode?: "auto" | "low-latency" | "balanced" | "quality" | "vod";
  /** Built-in locale for wrapper UI strings. */
  locale?: FwLocale;
  /** Custom translation overrides applied on top of the locale pack. */
  translations?: Partial<TranslationStrings>;

  /**
   * Diagnostic telemetry toggles, all default off and lossy.
   * - `boot` enables the one-shot startup-waterfall beacon (boot is always
   *   recorded locally; this only controls the network beacon).
   * - `session` enables the viewer-experienced QoE beacon (rebuffering, frame
   *   drops, watch time). Off => the SessionQoeReporter is never created.
   */
  telemetry?: { boot?: boolean; session?: boolean };
  /** Override for the telemetry beacon endpoint (defaults derived from gatewayUrl). */
  telemetryUrl?: string;
}

export interface PlayerControllerEvents {
  /** Player state changed */
  stateChange: { state: PlayerState; context?: PlayerStateContext };
  /** Stream state changed (for live streams) */
  streamStateChange: { state: StreamState };
  /** Time update during playback */
  timeUpdate: { currentTime: number; duration: number };
  /** Error occurred */
  error: { error: string; code?: string };
  /** Error was cleared (auto-cleared or manually) */
  errorCleared: void;
  /** Player ready with video element */
  ready: { videoElement: HTMLVideoElement };
  /** Controller destroyed */
  destroyed: void;

  // ============================================================================
  // Playback Events (Phase A5)
  // ============================================================================

  /** Player/source was selected */
  playerSelected: { player: string; source: StreamSource; score: number };
  /** Quality level changed (ABR switch) */
  qualityChanged: { fromLevel?: string; toLevel: string };
  /** Volume or mute state changed */
  volumeChange: { volume: number; muted: boolean };
  /** Fullscreen state changed */
  fullscreenChange: { isFullscreen: boolean };
  /** Picture-in-Picture state changed */
  pipChange: { isPiP: boolean };
  /** Loop mode changed */
  loopChange: { isLoopEnabled: boolean };
  /** Playback rate changed */
  speedChange: { rate: number };
  /** User skipped forward */
  skipForward: { seconds: number };
  /** User skipped backward */
  skipBackward: { seconds: number };
  /** Speed hold started (hold-for-2x gesture) */
  holdSpeedStart: { speed: number };
  /** Speed hold ended */
  holdSpeedEnd: void;
  /** Captions/subtitles toggled */
  captionsChange: { enabled: boolean };
  /** Selectable text or audio tracks changed. */
  tracksChange: {
    textTracks: Array<{ id: string; label: string; lang?: string; active: boolean }>;
    audioTracks: Array<{ id: string; label: string; lang?: string; active: boolean }>;
  };
  /** Mute state changed (e.g. autoplay muted fallback) */
  muteChange: { muted: boolean };
  /** Autoplay attempt resolved */
  autoplayResult: {
    status: AutoplayResult;
    reason?: string;
    errorName?: string;
    errorMessage?: string;
  };

  // ============================================================================
  // Seeking & Live State Events (Centralized from wrappers)
  // ============================================================================

  /** Seeking/live state changed - emitted on timeupdate when values change */
  seekingStateChange: {
    seekableStart: number;
    liveEdge: number;
    canSeek: boolean;
    isNearLive: boolean;
    isLive: boolean;
    isWebRTC: boolean;
    latencyTier: LatencyTier;
    buffered: TimeRanges | null;
    hasAudio: boolean;
    supportsPlaybackRate: boolean;
  };

  // ============================================================================
  // Interaction Events (Phase A5)
  // ============================================================================

  /** User started hovering over player */
  hoverStart: void;
  /** User stopped hovering (after timeout) */
  hoverEnd: void;
  /** User became idle (no interaction for N seconds) */
  interactionIdle: void;
  /** User resumed interaction after being idle */
  interactionActive: void;

  // ============================================================================
  // Metadata Events (Phase A5)
  // ============================================================================

  /** Playback metadata updated */
  metadataUpdate: {
    currentTime: number;
    duration: number;
    bufferedAhead: number;
    qualityScore?: number;
    playerInfo?: { name: string; shortname: string };
    sourceInfo?: { url: string; type: string };
    isLive: boolean;
    isBuffering: boolean;
    isPaused: boolean;
    volume: number;
    muted: boolean;
  };

  // ============================================================================
  // Error Handling Events (from PlayerManager)
  // ============================================================================

  /** Protocol/player swap occurred - show toast */
  protocolSwapped: PlayerManagerEvents["protocolSwapped"];
  /** Playback failed after all recovery attempts - show error modal */
  playbackFailed: PlayerManagerEvents["playbackFailed"];

  /** Thumbnail sprite cues changed (auto-detected from MistServer tracks) */
  thumbnailCuesChange: { cues: ThumbnailCue[] };

  /** Loading-state poster info changed (sprite cues + URLs + tile geometry for the loading overlay). */
  loadingPosterChange: { poster: LoadingPosterInfo | null };

  /**
   * Boot startup waterfall resolved (success/error/abandoned). Diagnostic. Fires
   * once per boot attempt: a normal attach is one, and an offline→online recovery
   * re-anchors a fresh attempt that fires again. An offline wait that never
   * recovers emits nothing.
   */
  bootTrace: BootTrace;
}

// ============================================================================
// Content Type Resolution Helpers
// ============================================================================

// ============================================================================
// MistServer Source Type Mapping
// ============================================================================

/**
 * Complete MistServer source type mapping
 * Maps MistServer's `source[].type` field to player selection info
 *
 * type field = MIME type used for player selection
 * hrn = human readable name for UI
 * player = recommended player implementation
 * supported = whether we have a working player for it
 */
export const MIST_SOURCE_TYPES: Record<
  string,
  { hrn: string; player: string; supported: boolean }
> = {
  // ===== VIDEO STREAMING (Primary) =====
  "html5/application/vnd.apple.mpegurl": { hrn: "HLS (TS)", player: "hlsjs", supported: true },
  "html5/application/vnd.apple.mpegurl;version=7": {
    hrn: "HLS (CMAF)",
    player: "hlsjs",
    supported: true,
  },
  "dash/video/mp4": { hrn: "DASH", player: "dashjs", supported: true },
  "html5/video/mp4": { hrn: "MP4 progressive", player: "native", supported: true },
  "html5/video/webm": { hrn: "WebM progressive", player: "native", supported: true },

  // ===== WEBSOCKET STREAMING =====
  "ws/video/mp4": { hrn: "MP4 WebSocket", player: "mews", supported: true },
  "wss/video/mp4": { hrn: "MP4 WebSocket (SSL)", player: "mews", supported: true },
  "ws/video/webm": { hrn: "WebM WebSocket", player: "mews", supported: true },
  "wss/video/webm": { hrn: "WebM WebSocket (SSL)", player: "mews", supported: true },
  "ws/video/raw": { hrn: "Raw WebSocket", player: "webcodecs", supported: true },
  "wss/video/raw": { hrn: "Raw WebSocket (SSL)", player: "webcodecs", supported: true },
  "ws/video/h264": { hrn: "Annex B WebSocket", player: "webcodecs", supported: true },
  "wss/video/h264": { hrn: "Annex B WebSocket (SSL)", player: "webcodecs", supported: true },

  // ===== WEBRTC =====
  whep: { hrn: "WebRTC (WHEP)", player: "native", supported: true },
  webrtc: { hrn: "WebRTC (WebSocket)", player: "mist-webrtc", supported: true },
  "mist/webrtc": { hrn: "MistServer WebRTC", player: "mist-webrtc", supported: true },

  // ===== AUDIO ONLY =====
  "html5/audio/aac": { hrn: "AAC progressive", player: "native", supported: true },
  "html5/audio/mp3": { hrn: "MP3 progressive", player: "native", supported: true },
  "html5/audio/flac": { hrn: "FLAC progressive", player: "native", supported: true },
  "html5/audio/wav": { hrn: "WAV progressive", player: "native", supported: true },

  // ===== SUBTITLES/TEXT =====
  "html5/text/vtt": { hrn: "WebVTT subtitles", player: "track", supported: true },
  "html5/text/plain": { hrn: "SRT subtitles", player: "track", supported: true },

  // ===== IMAGES =====
  "html5/image/jpeg": { hrn: "JPEG thumbnail", player: "image", supported: true },

  // ===== METADATA =====
  "html5/text/javascript": { hrn: "JSON metadata", player: "fetch", supported: true },

  // ===== LEGACY/UNSUPPORTED =====
  "html5/video/mpeg": { hrn: "TS progressive", player: "none", supported: false },
  "html5/video/h264": { hrn: "Annex B progressive", player: "none", supported: false },
  "html5/application/sdp": { hrn: "SDP", player: "none", supported: false },
  "html5/application/vnd.ms-sstr+xml": {
    hrn: "Smooth Streaming",
    player: "none",
    supported: false,
  },
  "flash/7": { hrn: "FLV", player: "none", supported: false },
  "flash/10": { hrn: "RTMP", player: "none", supported: false },
  "flash/11": { hrn: "HDS", player: "none", supported: false },

  // ===== SERVER-SIDE ONLY =====
  rtsp: { hrn: "RTSP", player: "none", supported: false },
  srt: { hrn: "SRT", player: "none", supported: false },
  dtsc: { hrn: "DTSC", player: "none", supported: false },
};

/**
 * Map Gateway protocol names to MistServer MIME types
 * Gateway outputs use simplified protocol names like "HLS", "WHEP"
 * while MistServer uses full MIME types
 */
export const PROTOCOL_TO_MIME: Record<string, string> = {
  // Standard protocols
  HLS: "html5/application/vnd.apple.mpegurl",
  DASH: "dash/video/mp4",
  MP4: "html5/video/mp4",
  WEBM: "html5/video/webm",
  TS: "html5/video/mpeg",
  H264: "html5/video/h264",
  WHEP: "whep",
  WebRTC: "webrtc",
  MIST_WEBRTC: "mist/webrtc", // MistServer native WebRTC signaling

  // WebSocket variants
  MEWS: "ws/video/mp4",
  MEWS_WS: "ws/video/mp4",
  MEWS_WSS: "wss/video/mp4",
  MEWS_WEBM: "ws/video/webm",
  MEWS_WEBM_SSL: "wss/video/webm",
  RAW_WS: "ws/video/raw",
  RAW_WSS: "wss/video/raw",
  H264_WS: "ws/video/h264",
  H264_WSS: "wss/video/h264",

  // Audio
  AAC: "html5/audio/aac",
  MP3: "html5/audio/mp3",
  FLAC: "html5/audio/flac",
  WAV: "html5/audio/wav",

  // Subtitles
  VTT: "html5/text/vtt",
  SRT: "html5/text/plain",

  // CMAF variants
  CMAF: "html5/application/vnd.apple.mpegurl;version=7",
  HLS_CMAF: "html5/application/vnd.apple.mpegurl;version=7",

  // Images
  JPEG: "html5/image/jpeg",
  JPG: "html5/image/jpeg",

  // MistServer specific
  HTTP: "html5/video/mp4", // Default HTTP is MP4
  JSON: "html5/text/javascript",
  JSON_WS: "html5/text/javascript",
  MIST_HTML: "mist/html",
  PLAYER_JS: "mist/html",
};

/**
 * Get the MIME type for a Gateway protocol name
 */
export function getMimeTypeForProtocol(protocol: string): string {
  return PROTOCOL_TO_MIME[protocol] || PROTOCOL_TO_MIME[protocol.toUpperCase()] || protocol;
}

/**
 * Get source type info for a MIME type
 */
export function getSourceTypeInfo(
  mimeType: string
): { hrn: string; player: string; supported: boolean } | undefined {
  return MIST_SOURCE_TYPES[mimeType];
}

// ============================================================================
// Helper Functions
// ============================================================================

function mapCodecLabel(codecstr: string): string {
  const c = codecstr.toLowerCase();
  if (c.startsWith("avc1")) return "H264";
  if (c.startsWith("hev1") || c.startsWith("hvc1")) return "HEVC";
  if (c.startsWith("av01")) return "AV1";
  if (c.startsWith("vp09")) return "VP9";
  if (c.startsWith("vp8")) return "VP8";
  if (c.startsWith("mp4a")) return "AAC";
  if (c.includes("opus")) return "Opus";
  if (["ec-3", "eac-3", "e-ac3", "eac3", "ec3"].includes(c)) return "EAC-3";
  if (c === "ac-3" || c === "ac3") return "AC3";
  return codecstr;
}

function splitCapabilityCodecs(codecs: string[]): string[] {
  return codecs
    .flatMap((codec) => codec.split(","))
    .map((codec) => codec.trim().replace(/^["']|["']$/g, ""))
    .filter(Boolean);
}

// ============================================================================
// Standalone Stream Info Builder
// ============================================================================

/**
 * Build StreamInfo from Gateway ContentEndpoints.
 *
 * This function extracts playback sources and track information from
 * the Gateway's resolved endpoint data. It handles:
 * - Parsing `outputs` JSON string (GraphQL returns JSON scalar as string)
 * - Converting output protocols to StreamSource format
 * - Deriving track info from capabilities
 *
 * Use this for VOD/clip content where Gateway data is sufficient,
 * without waiting for MistServer to load the stream.
 *
 * @param endpoints - ContentEndpoints from Gateway resolution
 * @param contentId - Stream/content identifier
 * @returns StreamInfo with sources and tracks, or null if no valid data
 */
export function buildStreamInfoFromEndpoints(
  endpoints: ContentEndpoints,
  contentId: string
): StreamInfo | null {
  const primary = endpoints.primary as EndpointInfo | undefined;
  if (!primary) return null;

  // Parse outputs if it's a JSON string (GraphQL returns JSON scalar as string)
  let outputs: Record<string, OutputEndpoint> = {};
  if (primary.outputs) {
    if (typeof primary.outputs === "string") {
      try {
        outputs = JSON.parse(primary.outputs);
      } catch {
        console.warn("[buildStreamInfoFromEndpoints] Failed to parse outputs JSON");
        outputs = {};
      }
    } else {
      outputs = primary.outputs as Record<string, OutputEndpoint>;
    }
  }

  const sources: StreamSource[] = [];
  const oKeys = Object.keys(outputs);

  const attachMistSource = (html?: string, playerJs?: string) => {
    if (!html && !playerJs) return;
    const src: StreamSource = {
      url: html || playerJs || "",
      type: "mist/html",
      streamName: contentId,
    } as StreamSource;
    if (playerJs) {
      (src as any).mistPlayerUrl = playerJs;
    }
    sources.push(src);
  };

  if (oKeys.length) {
    const html = outputs["MIST_HTML"]?.url;
    const pjs = outputs["PLAYER_JS"]?.url;
    attachMistSource(html, pjs);

    // Process all outputs using PROTOCOL_TO_MIME mapping
    // Skip MIST_HTML and PLAYER_JS (already handled above)
    const skipProtocols = new Set(["MIST_HTML", "PLAYER_JS"]);

    for (const protocol of oKeys) {
      if (skipProtocols.has(protocol)) continue;

      const output = outputs[protocol];
      if (!output?.url) continue;

      // Convert Gateway protocol name to MistServer MIME type
      const mimeType = getMimeTypeForProtocol(protocol);

      // Check if this source type is supported
      const sourceInfo = getSourceTypeInfo(mimeType);
      if (sourceInfo && !sourceInfo.supported) {
        // Skip unsupported source types
        continue;
      }

      sources.push({ url: output.url, type: mimeType });
    }
  } else if (primary) {
    // Fallback: single primary URL
    sources.push({
      url: primary.url,
      type: getMimeTypeForProtocol(primary.protocol || "MIST_HTML"),
      streamName: contentId,
    } as StreamSource);
  }

  // Derive tracks from capabilities
  const tracks: StreamTrack[] = [];
  const trackKeys = new Set<string>();
  const pushCodecTracks = (cap?: OutputCapabilities) => {
    if (!cap) return;
    const codecs = splitCapabilityCodecs(cap.codecs || []);
    const addTrack = (type: "video" | "audio", codecstr: string) => {
      const codec = mapCodecLabel(codecstr);
      const key = `${type}:${codec}:${codecstr}`;
      if (trackKeys.has(key)) return;
      trackKeys.add(key);
      tracks.push({ type, codec, codecstring: codecstr });
    };
    codecs.forEach((c) => {
      const lc = c.toLowerCase();
      if (
        lc.startsWith("avc1") ||
        lc.startsWith("hev1") ||
        lc.startsWith("hvc1") ||
        lc.startsWith("vp") ||
        lc.startsWith("av01")
      ) {
        addTrack("video", c);
      } else if (
        lc.startsWith("mp4a") ||
        lc.includes("opus") ||
        lc.includes("vorbis") ||
        lc.includes("ac3") ||
        lc.includes("ec-3")
      ) {
        addTrack("audio", c);
      }
    });
    if (!codecs.length) {
      // Fallback codecs with valid codecstrings for cold-start playback
      if (cap.hasVideo) tracks.push({ type: "video", codec: "H264", codecstring: "avc1.42E01E" });
      if (cap.hasAudio) tracks.push({ type: "audio", codec: "AAC", codecstring: "mp4a.40.2" });
    }
  };
  Object.values(outputs).forEach((out) => pushCodecTracks(out.capabilities));
  if (!tracks.length) {
    // Fallback with valid codecstring for cold-start playback
    tracks.push({ type: "video", codec: "H264", codecstring: "avc1.42E01E" });
  }

  // Determine content type from metadata
  const contentType: "live" | "vod" = endpoints.metadata?.isLive === false ? "vod" : "live";

  return sources.length ? { source: sources, meta: { tracks }, type: contentType } : null;
}

/**
 * Outcome of the json_<name>.js lookup on a caller-supplied edge:
 * - "unknown": no lookup applies (gateway and direct-Mist modes, whose edges are Mist)
 *   or the lookup has not finished yet.
 * - "mist": the edge is Mist and knows the stream.
 * - "stream-absent": the edge is Mist but does not know that name.
 * - "unreachable": the lookup failed in transport or with a non-404 HTTP error; it is retried.
 * - "no-mist": the host answered 404 or with something that is not Mist JSON.
 */
type SelectedEdgeMist = "unknown" | "mist" | "stream-absent" | "unreachable" | "no-mist";

/** Which lookup outcome wins when several candidate names disagree. */
const MIST_LOOKUP_RANK: Record<Exclude<SelectedEdgeMist, "unknown">, number> = {
  "no-mist": 0,
  unreachable: 1,
  "stream-absent": 2,
  mist: 3,
};

/** A parsed json_<name>.js reply, as fetchMistStreamInfo returns it. */
type MistJsonReply = MistStreamInfo & Record<string, any>;

class MistHttpError extends Error {
  constructor(readonly status: number) {
    super(`MistServer HTTP ${status}`);
  }
}

// ============================================================================
// PlayerController Class
// ============================================================================

/**
 * Headless player controller that manages the entire player lifecycle.
 *
 * @example
 * ```typescript
 * const controller = new PlayerController({
 *   contentId: 'pk_...', // playbackId (view key)
 *   contentType: 'live',
 * });
 *
 * controller.on('stateChange', ({ state }) => console.log('State:', state));
 * controller.on('ready', ({ videoElement }) => console.log('Ready!'));
 *
 * const container = document.getElementById('player');
 * await controller.attach(container);
 *
 * // Later...
 * controller.destroy();
 * ```
 */
export class PlayerController extends TypedEventEmitter<PlayerControllerEvents> {
  private config: PlayerControllerConfig;
  private state: PlayerState = "booting";
  private lastEmittedState: PlayerState | null = null;
  private suppressPlayPauseEventsUntil = 0;

  private gatewayClient: GatewayClient | null = null;
  private endpointMode: "gateway" | "provided" | "direct-mist" = "gateway";
  private endpointResolutionEpoch = 0;
  private streamStateClient: StreamStateClient | null = null;
  private playerManager: PlayerManager;

  private currentPlayer: IPlayer | null = null;
  private videoElement: HTMLVideoElement | null = null;
  private container: HTMLElement | null = null;
  private _initializePlayerInFlight: Promise<unknown> | null = null;

  private endpoints: ContentEndpoints | null = null;
  /**
   * What the selected edge's json_<name>.js lookup established for caller-supplied
   * endpoints. Gateway and direct-Mist modes stay "unknown": their edges are Mist.
   */
  private selectedEdgeMist: SelectedEdgeMist = "unknown";
  private selectedEdgeMistRetryTimer: ReturnType<typeof setTimeout> | null = null;
  private streamInfo: StreamInfo | null = null;
  private streamState: StreamState | null = null;
  /** Tracks parsed from MistServer JSON response (used for direct MistServer mode) */
  private mistTracks: StreamTrack[] | null = null;
  /** Gateway-seeded metadata (used as base for Mist enrichment) */
  private metadataSeed: ContentMetadata | null = null;
  /** Merged metadata (gateway seed + Mist enrichment) */
  private metadata: ContentMetadata | null = null;

  private cleanupFns: Array<() => void> = [];
  private mediaCleanupFns: Array<() => void> = [];
  private playerEventsBoundFor: IPlayer | null = null;
  private isDestroyed: boolean = false;
  private isAttached: boolean = false;

  // ============================================================================
  // Internal State Tracking (Phase A1)
  // ============================================================================
  private _isBuffering: boolean = false;
  private _hasPlaybackStarted: boolean = false;
  private _errorText: string | null = null;
  private _isPassiveError: boolean = false;
  private _isHoldingSpeed: boolean = false;
  private _holdSpeed: number = 2;
  private _isLoopEnabled: boolean = false;
  private _currentPlayerInfo: { name: string; shortname: string } | null = null;
  private _currentSourceInfo: { url: string; type: string } | null = null;

  // One-shot force options (used once by selectCombo, then cleared)
  private _pendingForceOptions: {
    forcePlayer?: string;
    forceType?: string;
    forceSource?: number;
  } | null = null;

  // ============================================================================
  // Error Handling State (Phase A3)
  // ============================================================================
  private _errorShownAt: number = 0;
  private _errorCleared: boolean = false;
  private _isTransitioning: boolean = false;
  private _qualityFallbackInProgress: boolean = false;
  private _qualityFallbackLastAt: number = 0;
  private _errorCount: number = 0;
  private _lastErrorTime: number = 0;
  private _reloadRequestCount: number = 0;
  private _reloadRequestWindowStartedAt: number = 0;
  private _retrySuppressUntil: number = 0;
  // A gateway-mode attach whose resolve failed has no Mist edge to poll, so
  // it re-resolves quietly on this timer until the stream becomes playable.
  private gatewayRecoveryTimer: ReturnType<typeof setTimeout> | null = null;
  private static readonly GATEWAY_RECOVERY_INTERVAL_MS = 5000;
  private static readonly MIST_LOOKUP_RETRY_MIN_MS = 1000;
  private static readonly MIST_LOOKUP_RETRY_MAX_MS = 30000;
  private static readonly GATEWAY_RECOVERY_WINDOW_MS = 5 * 60_000;
  private _playbackResumedSinceError: boolean = false;

  // ============================================================================
  // Stream State Tracking (Phase A4)
  // ============================================================================
  private _prevStreamIsOnline: boolean | undefined = undefined;

  // ============================================================================
  // Hover/Controls Visibility (Phase A5b)
  // ============================================================================
  private _isHovering: boolean = false;
  private _hoverTimeout: ReturnType<typeof setTimeout> | null = null;
  private static readonly HOVER_HIDE_DELAY_MS = 3000;
  private static readonly HOVER_LEAVE_DELAY_MS = 200;

  // ============================================================================
  // Subtitles/Captions (Phase A5b audit)
  // ============================================================================
  private _subtitlesEnabled: boolean = false;
  private subtitleEnableRequested: boolean = false;
  private selectedTextTrackId: string | null = null;
  private selectedTextTrackExplicit: boolean = false;
  private selectedTextTrackOwner: IPlayer | null = null;
  private selectedTextTrackLang: string | null = null;
  private selectedTextTrackLabel: string | null = null;
  private appliedTextTrackId: string | null = null;

  // ============================================================================
  // Stall Detection (Phase A5b audit)
  // ============================================================================
  private _stallStartTime: number = 0;
  private static readonly HARD_FAILURE_STALL_THRESHOLD_MS = 30000; // 30 seconds sustained stall
  // Last currentTime (ms) markPlaybackProgress treated as real progress. A starving
  // element still creeps currentTime and fires timeupdate, so progress alone is not
  // proof of playback — we also require readyState and a monotonic advance.
  private _lastProgressMarkMs: number = 0;
  // HTMLMediaElement.HAVE_FUTURE_DATA — enough decoded data to play forward.
  private static readonly HAVE_FUTURE_DATA = 3;
  // Minimum forward advance (ms) between marks to count as real progress.
  private static readonly PROGRESS_ADVANCE_EPSILON_MS = 1;

  // ============================================================================
  // Seeking & Live Detection State (Centralized from wrappers)
  // ============================================================================
  private _seekableStart: number = 0;
  private _liveEdge: number = 0;
  private _canSeek: boolean = false;
  private _seekingLoggedOnce: boolean = false;
  private _pendingPlayIntent: boolean = false;
  private _isNearLive: boolean = true;
  private _latencyTier: LatencyTier = "medium";
  private _liveThresholds: LiveThresholds = { exitLive: 15000, enterLive: 5000 };
  private _buffered: TimeRanges | null = null;
  private _hasAudio: boolean = true;
  private _boundMediaStreamForAudio: MediaStream | null = null;
  private _onMediaStreamTrackChange: (() => void) | null = null;
  private _lastVolume: number = 1;
  private _supportsPlaybackRate: boolean = true;
  private _isWebRTC: boolean = false;
  private _autoplayAttemptInFlight: boolean = false;
  private _lastAutoplayAttemptAt: number = 0;
  private _deferredAutoplayTimer: ReturnType<typeof setTimeout> | null = null;
  private _autoplayActivationCleanup: (() => void) | null = null;
  private _autoplayActivationVideo: HTMLVideoElement | null = null;

  /** Player SDK version, stamped onto diagnostic boot traces. Tracks package.json. */
  private static readonly VERSION = "0.5.3";

  // Error handling constants
  private static readonly AUTO_CLEAR_ERROR_DELAY_MS = 2000;
  private static readonly HARD_FAILURE_ERROR_THRESHOLD = 5;
  private static readonly HARD_FAILURE_ERROR_WINDOW_MS = 60000;
  private static readonly RELOAD_REQUEST_FALLBACK_THRESHOLD = 3;
  private static readonly RELOAD_REQUEST_WINDOW_MS = 30000;
  private static readonly QUALITY_FALLBACK_COOLDOWN_MS = 15000;
  private static readonly FATAL_ERROR_KEYWORDS = [
    "fatal",
    "network error",
    "media error",
    "decode",
    "decode error",
    "could not be decoded",
    "invalid top-level box",
    "startup fragment abandoned",
    "source not supported",
    "failed to open media",
    "not suitable",
    "notsupportederror",
  ];

  // ============================================================================
  // Sub-Controllers (Phase A2)
  // ============================================================================
  private abrController: ABRController | null = null;
  private interactionController: InteractionController | null = null;
  private mistReporter: MistReporter | null = null;
  private bootTracer: BootTracer | null = null;
  private sessionReporter: SessionQoeReporter | null = null;
  private clientSessionId: string | null = null;
  private qualityMonitor: QualityMonitor | null = null;
  private metaTrackManager: MetaTrackManager | null = null;
  private metaSubtitleUnsubscribe: (() => void) | null = null;
  private metaSubtitleRenderer: SubtitleOverlayRenderer | null = null;
  private thumbnailSpriteManager: ThumbnailSpriteManager | null = null;
  private _thumbnailVttUrl: string | null = null;
  private _rawThumbnailCues: ThumbnailCue[] = [];
  private _lastThumbnailCueRangeKey: string = "";
  private _previewUrl: string | null = null;
  private _thumbnailAssets: ThumbnailAssetUrls | null = null;
  private _loadingPosterGeneration: number = 0;
  private _lastLoadingPoster: LoadingPosterInfo | null = null;
  private _playbackQuality: PlaybackQuality | null = null;
  private selectedQualityId: string = "auto";
  private bootMs: number = Date.now();
  private playerManagerUnsubs: Array<() => void> = [];
  private playerSelectedCleanup: (() => void) | null = null;

  constructor(config: PlayerControllerConfig) {
    super();
    this.config = config;
    this.playerManager = config.playerManager || globalPlayerManager;

    // Forward error handling events from PlayerManager
    this.playerManagerUnsubs.push(
      this.playerManager.on("protocolSwapped", (data) => this.emit("protocolSwapped", data)),
      this.playerManager.on("playbackFailed", (data) => this.emit("playbackFailed", data))
    );

    // Load loop state from localStorage
    try {
      if (typeof localStorage !== "undefined") {
        this._isLoopEnabled = localStorage.getItem("frameworks-player-loop") === "true";
      }
    } catch {
      // localStorage not available
    }
  }

  // ============================================================================
  // Lifecycle Methods
  // ============================================================================

  private resetAttachScopedTrackSelection(): void {
    this._subtitlesEnabled = false;
    this.subtitleEnableRequested = false;
    this.selectedTextTrackId = null;
    this.selectedTextTrackExplicit = false;
    this.selectedTextTrackOwner = null;
    this.selectedTextTrackLang = null;
    this.selectedTextTrackLabel = null;
    this.appliedTextTrackId = null;
  }

  /**
   * Attach to a container element and start the player lifecycle.
   * This is the main entry point after construction.
   */
  async attach(container: HTMLElement): Promise<void> {
    if (this.isDestroyed) {
      throw new Error("PlayerController is destroyed and cannot be reused");
    }
    if (this.isAttached) {
      this.log("Already attached, detaching first");
      this.detach();
    }

    this.container = container;
    this.isAttached = true;
    this.resetAttachScopedTrackSelection();
    this.clientSessionId = this.config.telemetry?.session ? generateClientSessionID() : null;

    // Start the boot waterfall before the first state transition so boot_start
    // anchors at attach time. Always records locally; reporting is via the event.
    this.bootTracer = this.createBootTracer();

    this.setState("booting");

    let resolutionEpoch = this.endpointResolutionEpoch;
    try {
      // Resolve playback endpoints before creating the stream client.
      const resolution = this.resolveEndpoints();
      resolutionEpoch = this.endpointResolutionEpoch;
      await resolution;

      // Guard against zombie operations (React Strict Mode cleanup)
      if (this.isDestroyed || !this.container || this.endpointResolutionEpoch !== resolutionEpoch) {
        this.log("[attach] Aborted - controller destroyed during endpoint resolution");
        return;
      }

      if (!this.endpoints?.primary) {
        this.setState("no_endpoint", { gatewayStatus: "error" });
        // Terminal boot failure on a page that stays mounted — emit now rather
        // than waiting for teardown, so error-rate telemetry isn't undercounted.
        this.bootTracer?.finalize("error");
        return;
      }

      // Start stream-state polling before attaching live playback.
      this.startStreamStatePolling();

      if (!this.streamInfo) {
        this.streamInfo = this.buildStreamInfo(this.endpoints);
      }

      if (!this.streamInfo || this.streamInfo.source.length === 0) {
        this.setState("error", { error: "No playable sources found" });
        this.emit("error", { error: "No playable sources found" });
        this.bootTracer?.finalize("error");
        return;
      }

      // Guard again before player init (async boundary)
      if (this.isDestroyed || !this.container) {
        this.log("[attach] Aborted - controller destroyed before player init");
        return;
      }

      await this.initializePlayer();
    } catch (error) {
      if (this.isDestroyed || this.endpointResolutionEpoch !== resolutionEpoch) return;
      const message = error instanceof Error ? error.message : "Unknown error";
      // Don't emit error for offline streams — the idle screen handles that UX.
      // Emitting here creates stale _displayedError that resurfaces when stream comes online.
      const isOffline = /offline|not found|stream not found/i.test(message);
      if (!isOffline) {
        this.setState("error", { error: message });
        this.emit("error", { error: message });
        // Boot definitively failed (resolution threw after retries); emit the
        // error trace now rather than waiting for teardown. (Offline streams are
        // handled separately below — they are not boot errors.)
        this.bootTracer?.recordError(message);
        this.bootTracer?.finalize("error");
      }

      // Offline streams keep polling for an online transition. Waiting on an
      // offline stream is not a boot attempt, so drop the trace now — detach()
      // would otherwise emit a spurious abandoned sample. Recovery re-anchors a
      // fresh trace when the stream actually comes online.
      if (isOffline) {
        this.bootTracer?.cancel();
        this.bootTracer = null;
      }

      // Even if initial resolution failed (e.g., stream offline), start polling
      // so we can detect when the stream comes online and re-initialize
      if (this.config.mistUrl && !this.streamStateClient) {
        this.log("[attach] Starting stream polling despite resolution failure");
        this.startStreamStatePolling();
      }
      if (
        this.endpointMode === "gateway" &&
        !this.config.mistUrl &&
        (error instanceof StreamStartingError ||
          isOffline ||
          /unavailable|timed out|unreachable|circuit breaker|Gateway GQL error 5\d\d/i.test(
            message
          ))
      ) {
        this.scheduleGatewayRecovery(Date.now() + PlayerController.GATEWAY_RECOVERY_WINDOW_MS);
      }
    }
  }

  /**
   * Re-resolve through the failed attach's gateway client without changing the
   * visible state, and re-attach once a resolve succeeds. Bounded by deadline.
   */
  private scheduleGatewayRecovery(deadline: number): void {
    if (this.gatewayRecoveryTimer || this.isDestroyed || !this.container) return;
    if (Date.now() + PlayerController.GATEWAY_RECOVERY_INTERVAL_MS > deadline) return;
    const container = this.container;
    const client = this.gatewayClient;
    const epoch = this.endpointResolutionEpoch;
    const isCurrent = () =>
      !this.isDestroyed &&
      this.container === container &&
      this.endpointResolutionEpoch === epoch &&
      this.gatewayClient === client;
    this.gatewayRecoveryTimer = setTimeout(async () => {
      this.gatewayRecoveryTimer = null;
      if (!client || !isCurrent()) return;
      try {
        await client.resolve(true);
      } catch {
        if (isCurrent()) this.scheduleGatewayRecovery(deadline);
        return;
      }
      if (!isCurrent()) return;
      this.log("[attach] Gateway resolve recovered, re-attaching");
      await this.attach(container);
    }, PlayerController.GATEWAY_RECOVERY_INTERVAL_MS);
  }

  private clearGatewayRecovery(): void {
    if (this.gatewayRecoveryTimer) {
      clearTimeout(this.gatewayRecoveryTimer);
      this.gatewayRecoveryTimer = null;
    }
  }

  /**
   * Detach from the current container and clean up resources.
   * The controller can be re-attached to a new container.
   */
  detach(): void {
    this.endpointResolutionEpoch++;
    // Close any open boot trace before state is torn down. No-op if a first
    // frame already finalized it; otherwise reports abandoned/error.
    this.bootTracer?.abandon();
    this.bootTracer = null;

    this.cleanup();
    this.clearHoverTimeout();
    this.isAttached = false;
    this.container = null;
    this.endpoints = null;
    this.streamInfo = null;
    this.streamState = null;
    this.metadataSeed = null;
    this.metadata = null;
    this.videoElement = null;
    this.currentPlayer = null;
    this.lastEmittedState = null;
    this._isHovering = false;
    this._hasPlaybackStarted = false;
    this._isBuffering = false;
    this._stallStartTime = 0;
    this._lastProgressMarkMs = 0;
    this._seekableStart = 0;
    this._liveEdge = 0;
    this._canSeek = false;
    this._isNearLive = true;
    this._autoplayAttemptInFlight = false;
    this._lastAutoplayAttemptAt = 0;
    this._qualityFallbackInProgress = false;
    this._reloadRequestCount = 0;
    this._reloadRequestWindowStartedAt = 0;
    this.clientSessionId = null;
  }

  /**
   * Fully destroy the controller. Cannot be reused after this.
   */
  destroy(): void {
    if (this.isDestroyed) return;

    this.playerManagerUnsubs.forEach((fn) => fn());
    this.playerManagerUnsubs = [];

    this.thumbnailSpriteManager?.destroy();
    this.thumbnailSpriteManager = null;
    this._rawThumbnailCues = [];
    this._lastThumbnailCueRangeKey = "";
    this._thumbnailAssets = null;
    this._previewUrl = null;
    this._loadingPosterGeneration = 0;
    this._lastLoadingPoster = null;
    this.detach();
    this.setState("destroyed");
    this.emit("destroyed", undefined as never);
    this.removeAllListeners();
    this.isDestroyed = true;
  }

  // ============================================================================
  // State Getters
  // ============================================================================

  /** Get current player state */
  getState(): PlayerState {
    return this.state;
  }

  /** Get current stream state (for live streams) */
  getStreamState(): StreamState | null {
    return this.streamState;
  }

  /** Get resolved endpoints */
  getEndpoints(): ContentEndpoints | null {
    return this.endpoints;
  }

  /** Get content metadata (title, description, duration, etc.) */
  getMetadata(): ContentMetadata | null {
    return this.metadata ?? null;
  }

  // ============================================================================
  // Playback auth — viewer-side JWT pass-through
  // ============================================================================

  /**
   * applyPlaybackAuthToEndpoints walks the current resolved endpoints and
   * appends the configured viewer JWT and attach-scoped diagnostic session
   * identifier. Called after every `this.endpoints = ...` assignment so both
   * values ride along on Gateway-resolved URLs, fallbacks, the outputs map,
   * and URLs hydrated from a direct MistServer poll.
   *
   * Query-mode works across HLS, DASH, WHEP/WebRTC, and MP4 progressive; the
   * JWT travels as `fwjwt` to FrameWorks edges and as `jwt` to a directly
   * reached MistServer. `fwsid` is only added when session telemetry is enabled.
   */
  private applyPlaybackAuthToEndpoints(): void {
    if (!this.endpoints) return;
    this.adoptResolvedPlaybackSession();
    const auth = this.config.playbackAuth;
    const rewriteUrl = (u: string | undefined): string | undefined => {
      if (!u) return u;
      let rewritten = u;
      if (auth?.token && auth.transport !== "header") {
        rewritten = withPlaybackJWT(rewritten, auth.token, playbackJWTParam(this.endpointMode));
      }
      if (this.clientSessionId) {
        rewritten = withQueryParam(rewritten, "fwsid", this.clientSessionId);
      }
      return rewritten;
    };
    const rewriteEndpoint = (e: EndpointInfo | undefined): void => {
      if (!e) return;
      const newUrl = rewriteUrl(e.url);
      if (newUrl) e.url = newUrl;
      if (e.outputs) {
        for (const key of Object.keys(e.outputs)) {
          const out = e.outputs[key];
          const newOutUrl = rewriteUrl(out.url);
          if (newOutUrl) out.url = newOutUrl;
        }
      }
    };
    rewriteEndpoint(this.endpoints.primary);
    for (const fallback of this.endpoints.fallbacks ?? []) {
      rewriteEndpoint(fallback);
    }
  }

  /**
   * A FrameWorks-resolved playback carries its playback session as Mist's `tkn` on every URL. With
   * session telemetry on, the player reports under that session, so its telemetry, Mist's
   * session and the platform's viewer records share one identifier.
   */
  private adoptResolvedPlaybackSession(): void {
    if (!this.config.telemetry?.session || this.endpointMode === "direct-mist") return;
    const session = playbackSessionFromUrl(this.endpoints?.primary?.url);
    if (session) this.clientSessionId = session;
  }

  /**
   * The viewer JWT as a query parameter for the player's own Mist stream info requests
   * (json_<stream>.js over HTTP and WebSocket), which a protected stream answers only to a request
   * carrying it. Header transport sends it as `Authorization` on HTTP requests instead.
   */
  private playbackAuthQueryParam(): { name: string; value: string } | null {
    const auth = this.config.playbackAuth;
    if (!auth?.token || auth.transport === "header") return null;
    return { name: playbackJWTParam(this.endpointMode), value: auth.token };
  }

  private playbackAuthHeaders(): Record<string, string> | undefined {
    const auth = this.config.playbackAuth;
    if (!auth?.token || auth.transport !== "header") return undefined;
    return { Authorization: `Bearer ${auth.token}` };
  }

  private applyPlaybackAuthToStreamInfo(info: StreamInfo | null): StreamInfo | null {
    if (!info) return info;
    const auth = this.config.playbackAuth;
    const headers = this.playbackAuthHeaders();
    let source = info.source.map((item) => {
      let url = item.url;
      if (auth?.token && auth.transport !== "header") {
        url = withPlaybackJWT(url, auth.token, playbackJWTParam(this.endpointMode));
      }
      if (this.clientSessionId) {
        url = withQueryParam(url, "fwsid", this.clientSessionId);
      }
      return { ...item, url };
    });
    if (headers) {
      source = source
        .filter(sourceCanCarryPlaybackHeaders)
        .map((item) => ({ ...item, headers: { ...(item.headers ?? {}), ...headers } }));
    }
    return { ...info, source };
  }

  // ============================================================================
  // Metadata Merge (Gateway seed + Mist enrichment)
  // ============================================================================

  private setMetadataSeed(seed: ContentMetadata | null | undefined): void {
    this.metadataSeed = seed ? { ...seed } : null;
    this.refreshMergedMetadata();
  }

  private refreshMergedMetadata(): void {
    const seed = this.metadataSeed ? { ...this.metadataSeed } : null;
    const mist = this.streamState?.streamInfo;
    const streamStatus = this.streamState?.status;

    if (!seed && !mist) {
      this.metadata = null;
      return;
    }

    const merged: ContentMetadata = seed ? { ...seed } : {};

    if (mist) {
      merged.mist = this.sanitizeMistInfo(mist);
      if (mist.type) {
        merged.contentType = isLiveStreamType(mist.type) ? "live" : "vod";
        merged.isLive = isLiveStreamType(mist.type);
      }
      if (streamStatus) {
        merged.status = streamStatus;
      }
      if (mist.meta?.duration && (!merged.durationSeconds || merged.durationSeconds <= 0)) {
        merged.durationSeconds = Math.round(mist.meta.duration);
      }
      if (mist.meta?.tracks) {
        merged.tracks = this.buildMetadataTracks(mist.meta.tracks);
      }
    }

    this.metadata = merged;
  }

  private buildMetadataTracks(tracksObj: Record<string, unknown>): ContentMetadata["tracks"] {
    const tracks: NonNullable<ContentMetadata["tracks"]> = [];
    for (const [, trackData] of Object.entries(tracksObj)) {
      const t = trackData as Record<string, unknown>;
      const trackType = t.type as string;
      if (trackType !== "video" && trackType !== "audio" && trackType !== "meta") {
        continue;
      }

      const bitrate = typeof t.bps === "number" ? Math.round(t.bps * 8) : undefined;
      const fps = typeof t.fpks === "number" ? t.fpks / 1000 : undefined;

      tracks.push({
        type: trackType,
        codec: t.codec as string | undefined,
        width: t.width as number | undefined,
        height: t.height as number | undefined,
        bitrate,
        fps,
        channels: t.channels as number | undefined,
        sampleRate: t.rate as number | undefined,
      });
    }
    return tracks.length ? tracks : undefined;
  }

  private sanitizeMistInfo(info: MistStreamInfo): MistStreamInfo {
    const sanitized: MistStreamInfo = {
      error: info.error,
      on_error: info.on_error,
      perc: info.perc,
      type: info.type,
      hasVideo: info.hasVideo,
      hasAudio: info.hasAudio,
      unixoffset: info.unixoffset,
      lastms: info.lastms,
    };

    if (info.source) {
      sanitized.source = info.source.map((src) => ({
        url: src.url,
        type: src.type,
        priority: src.priority,
        simul_tracks: src.simul_tracks,
        relurl: src.relurl,
      }));
    }

    if (info.meta) {
      sanitized.meta = {
        buffer_window: info.meta.buffer_window,
        duration: info.meta.duration,
        mistUrl: info.meta.mistUrl,
      };

      if (info.meta.tracks) {
        const tracks: Record<string, any> = {};
        for (const [key, track] of Object.entries(info.meta.tracks)) {
          tracks[key] = {
            type: track.type,
            codec: track.codec,
            width: track.width,
            height: track.height,
            bps: track.bps,
            fpks: track.fpks,
            codecstring: track.codecstring,
            init: track.init,
            h264_profile: track.h264_profile,
            h264_level: track.h264_level,
            firstms: track.firstms,
            lastms: track.lastms,
            lang: track.lang,
            idx: track.idx,
            channels: track.channels,
            rate: track.rate,
            size: track.size,
          };
        }
        sanitized.meta.tracks = tracks;
      }
    }

    return sanitized;
  }

  /** Get stream info (sources + tracks for player selection) */
  getStreamInfo(): StreamInfo | null {
    return this.streamInfo;
  }

  /** Get current thumbnail sprite cues (empty if not available) */
  getThumbnailCues(): ThumbnailCue[] {
    return this.normalizeThumbnailCuesForCurrentRange();
  }

  /** Get auto-detected Mist `lang:"pre"` preview image URL (null if no preview track found). */
  getPreviewUrl(): string | null {
    return this._previewUrl;
  }

  /** Get the loading-state poster snapshot (sprite cues + URLs + tile geometry), or null. */
  getLoadingPoster(): LoadingPosterInfo | null {
    return this._lastLoadingPoster ?? this.buildLoadingPosterInfo();
  }

  /** Get video element (null if not ready) */
  getVideoElement(): HTMLVideoElement | null {
    return this.videoElement;
  }

  /** Get current player instance */
  getPlayer(): IPlayer | null {
    return this.currentPlayer;
  }

  /** Check if player is ready */
  isReady(): boolean {
    return this.videoElement !== null;
  }

  // ============================================================================
  // Extended State Getters (Phase A1)
  // ============================================================================

  /** Check if video is currently playing (not paused) */
  isPlaying(): boolean {
    const paused = this.currentPlayer?.isPaused?.() ?? this.videoElement?.paused ?? true;
    return !paused;
  }

  /** Check if currently buffering */
  isBuffering(): boolean {
    return this._isBuffering;
  }

  /** Get current error message (null if no error) */
  getError(): string | null {
    return this._errorText;
  }

  /** Check if error is passive (video still playing despite error) */
  isPassiveError(): boolean {
    return this._isPassiveError;
  }

  /** Check if playback has ever started (for idle screen logic) */
  hasPlaybackStarted(): boolean {
    return this._hasPlaybackStarted;
  }

  /** Check if currently holding for speed boost */
  isHoldingSpeed(): boolean {
    return this._isHoldingSpeed;
  }

  /** Get current hold speed value */
  getHoldSpeed(): number {
    return this._holdSpeed;
  }

  /** Get current player implementation info */
  getCurrentPlayerInfo(): { name: string; shortname: string } | null {
    return this._currentPlayerInfo;
  }

  /** Get current source info (URL and type) */
  getCurrentSourceInfo(): { url: string; type: string } | null {
    return this._currentSourceInfo;
  }

  /** Get current volume (0-1) */
  getVolume(): number {
    return this.videoElement?.volume ?? 1;
  }

  /** Check if loop mode is enabled */
  isLoopEnabled(): boolean {
    return this._isLoopEnabled;
  }

  /** Check if subtitles/captions are enabled */
  isSubtitlesEnabled(): boolean {
    return this._subtitlesEnabled;
  }

  /** Set subtitles/captions enabled state */
  setSubtitlesEnabled(enabled: boolean): void {
    if (!enabled) {
      this.subtitleEnableRequested = false;
      this.currentPlayer?.selectTextTrack?.(null);
      this.syncMetadataSubtitleRenderer(null);
      this.appliedTextTrackId = null;
      this.setSubtitlesEnabledState(false);
      return;
    }
    this.subtitleEnableRequested = true;
    this.setSubtitlesEnabledState(true);
    this.applyRequestedSubtitleSelection();
  }

  /** Toggle subtitles/captions */
  toggleSubtitles(): void {
    this.setSubtitlesEnabled(!this.subtitleEnableRequested);
  }

  // ============================================================================
  // Seeking & Live State Getters (Centralized from wrappers)
  // ============================================================================

  /** Get start of seekable range (ms) */
  getSeekableStart(): number {
    return this._seekableStart;
  }

  /** Get live edge / end of seekable range (ms) */
  getLiveEdge(): number {
    return this._liveEdge;
  }

  /** Check if seeking is currently available */
  canSeekStream(): boolean {
    return this._canSeek;
  }

  /** Check if playback is near the live edge (for live badge display) */
  isNearLive(): boolean {
    return this._isNearLive;
  }

  /** Get buffered ranges, preferring player override when available */
  getBufferedRanges(): TimeRanges | null {
    if (this.currentPlayer && typeof this.currentPlayer.getBufferedRanges === "function") {
      return this.currentPlayer.getBufferedRanges();
    }
    return this.videoElement?.buffered ?? null;
  }

  /** Get current latency tier based on protocol */
  getLatencyTier(): LatencyTier {
    return this._latencyTier;
  }

  /** Get live thresholds for entering/exiting "LIVE" state */
  getLiveThresholds(): LiveThresholds {
    return this._liveThresholds;
  }

  /** Get buffered time ranges */
  getBuffered(): TimeRanges | null {
    return this._buffered;
  }

  /** Check if stream has audio track */
  hasAudioTrack(): boolean {
    return this._hasAudio;
  }

  /** Check if playback rate adjustment is supported */
  canAdjustPlaybackRate(): boolean {
    return this._supportsPlaybackRate;
  }

  /** Resolve content type from config override or Gateway metadata */
  private getResolvedContentType(): ContentType | null {
    if (this.config.contentType) {
      return this.config.contentType;
    }
    const metadata = this.getMetadata();
    const metaType = metadata?.contentType?.toLowerCase();
    if (metaType === "live" || metaType === "clip" || metaType === "dvr" || metaType === "vod") {
      return metaType as ContentType;
    }
    const mistType = this.streamState?.streamInfo?.type;
    if (mistType) {
      return isLiveStreamType(mistType) ? "live" : "vod";
    }
    if (metadata?.isLive === true) {
      return "live";
    }
    if (metadata?.isLive === false) {
      return "vod";
    }
    return null;
  }

  /** Check if source is WebRTC/MediaStream */
  isWebRTCSource(): boolean {
    return this._isWebRTC;
  }

  /** Check if currently in fullscreen mode */
  isFullscreen(): boolean {
    if (typeof document === "undefined") return false;
    return document.fullscreenElement === this.container;
  }

  /** Check if content is effectively live (live or DVR still recording) */
  isEffectivelyLive(): boolean {
    const contentType = this.getResolvedContentType() ?? "live";
    const metadata = this.getMetadata();

    // Explicit VOD content types are never live
    if (contentType === "vod" || contentType === "clip") {
      return false;
    }

    // If Gateway metadata says it's not live, trust it
    if (metadata?.isLive === false) {
      return false;
    }

    // DVR that's finished recording is not live
    if (contentType === "dvr" && metadata?.dvrStatus === "completed") {
      return false;
    }

    // Default: trust contentType or duration-based detection
    return (
      contentType === "live" ||
      (contentType === "dvr" && metadata?.dvrStatus === "recording") ||
      !Number.isFinite(this.getDuration())
    );
  }

  /** Check if content is strictly live (not DVR/clip/vod) */
  isLive(): boolean {
    return (this.getResolvedContentType() ?? "live") === "live";
  }

  /**
   * Check if content needs cold start (VOD-like loading).
   * True for: clips, DVR (recording OR completed) - any stored/VOD content
   * False for: live streams only (real-time MistServer stream)
   * DVR-while-recording needs cold start because MistServer may not be serving the VOD yet
   */
  needsColdStart(): boolean {
    const contentType = this.getResolvedContentType();
    if (!contentType) return true;
    return contentType !== "live";
  }

  /**
   * Check if we should show idle/loading screen.
   * Logic:
   * - For cold start content (VOD/DVR): Show loading only while waiting for Gateway sources
   * - For live streams: Show loading while waiting for MistServer to come online
   * - Never show idle after playback has started; a stale stream-state error must not cover active playback
   */
  shouldShowIdleScreen(): boolean {
    if (this._hasPlaybackStarted) return false;
    // A terminal boot failure must expose the error overlay, not an endless
    // cold-start spinner. Offline streams never enter this terminal state.
    if (this.state === "error") return false;

    if (this.needsColdStart()) {
      // VOD content (clips, DVR recording or completed): DON'T wait for MistServer
      // Use Gateway sources immediately - MistServer will cold start when player requests
      // Show loading only while waiting for Gateway sources (not MistServer)
      const sources = this.streamInfo?.source ?? [];
      return sources.length === 0;
    } else {
      // Live streams: Wait for MistServer online status
      if (!this.streamState?.isOnline || this.streamState?.status !== "ONLINE") {
        return true;
      }
      // Show loading if no stream info or sources
      if (!this.streamInfo || (this.streamInfo.source?.length ?? 0) === 0) {
        return true;
      }
    }

    return false;
  }

  private markPlaybackProgress(reportedTimeMs?: number): void {
    const currentTime = Number.isFinite(reportedTimeMs)
      ? reportedTimeMs!
      : this.getEffectiveCurrentTime();

    if (!Number.isFinite(currentTime) || currentTime <= 0) return;

    this._hasPlaybackStarted = true;

    // A timeupdate is not proof of playback: a starving element creeps currentTime
    // one frame at a time during a stall, which would otherwise mask it as "playing".
    // Require the media to actually be playable forward — readyState >= HAVE_FUTURE_DATA
    // AND a monotonic advance since the last mark. Direct-render players (WebCodecs/WHEP)
    // have no readyState, so for them the monotonic advance is the only available signal.
    // Measure forward progress in the element's own clock (raw currentTime), not the
    // reported value — callers pass reportedTimeMs in different coordinate spaces
    // (raw vs anchor-mapped), which would corrupt a shared monotonic comparison.
    const el = this.videoElement;
    const isDirectRender = this.currentPlayer?.isDirectRendering === true;
    const markMs = el && !isDirectRender ? el.currentTime * 1000 : currentTime;
    const advanced =
      markMs > this._lastProgressMarkMs + PlayerController.PROGRESS_ADVANCE_EPSILON_MS;
    const playable = isDirectRender
      ? advanced
      : !!el && el.readyState >= PlayerController.HAVE_FUTURE_DATA && advanced;

    this._lastProgressMarkMs = markMs;

    if (!playable) {
      // Creeping-but-not-playing: leave buffering/stall state to the media events
      // (onWaiting/onPlaying) and don't reset the reload-escalation window.
      return;
    }

    this._isBuffering = false;
    this._reloadRequestCount = 0;
    this._reloadRequestWindowStartedAt = 0;

    if (this._stallStartTime > 0) {
      this.log(`Stall cleared after ${Date.now() - this._stallStartTime}ms`);
      this._stallStartTime = 0;
    }

    if (!this.isPaused()) {
      this.setState("playing");
    }

    this.attemptClearError();
  }

  private bindCurrentPlayerEvents(playerForListener: IPlayer): void {
    if (this.playerEventsBoundFor === playerForListener) return;

    const onSeekableChange = () => {
      this.updateSeekingState();
    };
    const onBufferLow = () => {
      this.qualityMonitor?.recordBufferLow();
    };
    const onPlayerError = (error: string | Error) => {
      if (this.isDestroyed) return;
      const message = typeof error === "string" ? error : error.message || String(error);
      void this.setPassiveError(message);
    };
    const onReloadRequested = ({ reason }: { reason: string }) => {
      if (this.isDestroyed || this._isTransitioning) return;
      this.log(`[player:reloadrequested] ${reason}`);
      if (this.shouldEscalateReloadRequest() && this.playerManager.canAttemptFallback()) {
        void this.retryWithFallback();
      } else {
        void this.retry();
      }
    };
    const onTracksChange = () => {
      const textTracks = playerForListener.getTextTracks?.() ?? [];
      if (
        this.appliedTextTrackId !== null &&
        !textTracks.some((track) => track.id === this.appliedTextTrackId)
      ) {
        playerForListener.selectTextTrack?.(null);
        this.syncMetadataSubtitleRenderer(null);
        this.appliedTextTrackId = null;
      }
      this.applyRequestedSubtitleSelection();
      this.emit("tracksChange", {
        textTracks: playerForListener.getTextTracks?.() ?? [],
        audioTracks: playerForListener.getAudioTracks?.() ?? [],
      });
    };

    playerForListener.on("seekablechange", onSeekableChange);
    playerForListener.on("bufferlow", onBufferLow);
    playerForListener.on("error", onPlayerError);
    playerForListener.on("reloadrequested", onReloadRequested);
    playerForListener.on("trackschange", onTracksChange);
    this.playerEventsBoundFor = playerForListener;

    let onDirectRenderTimeUpdate: ((timeMs: number) => void) | null = null;
    if (playerForListener.isDirectRendering) {
      onDirectRenderTimeUpdate = (timeMs) => {
        this.markPlaybackProgress(timeMs);
        this.updateSeekingState();
        this.emit("timeUpdate", {
          currentTime: this.getEffectiveCurrentTime(),
          duration: this.getEffectiveDuration(),
        });
      };
      playerForListener.on("timeupdate", onDirectRenderTimeUpdate);
    }

    this.mediaCleanupFns.push(() => {
      playerForListener.off("seekablechange", onSeekableChange);
      playerForListener.off("bufferlow", onBufferLow);
      playerForListener.off("error", onPlayerError);
      playerForListener.off("reloadrequested", onReloadRequested);
      playerForListener.off("trackschange", onTracksChange);
      if (onDirectRenderTimeUpdate) {
        playerForListener.off("timeupdate", onDirectRenderTimeUpdate);
      }
      if (this.playerEventsBoundFor === playerForListener) {
        this.playerEventsBoundFor = null;
      }
    });
  }

  private shouldEscalateReloadRequest(): boolean {
    const now = Date.now();
    if (
      this._reloadRequestWindowStartedAt === 0 ||
      now - this._reloadRequestWindowStartedAt > PlayerController.RELOAD_REQUEST_WINDOW_MS
    ) {
      this._reloadRequestWindowStartedAt = now;
      this._reloadRequestCount = 0;
    }

    this._reloadRequestCount++;
    return this._reloadRequestCount >= PlayerController.RELOAD_REQUEST_FALLBACK_THRESHOLD;
  }

  private ensurePlayerSelectedListener(): void {
    if (this.playerSelectedCleanup) return;

    const onSelected = (e: { player: string; source: StreamSource; score: number }) => {
      // Track current player info
      const playerImpl = this.playerManager
        .getRegisteredPlayers()
        .find((p) => p.capability.shortname === e.player);
      if (playerImpl) {
        this._currentPlayerInfo = {
          name: playerImpl.capability.name,
          shortname: playerImpl.capability.shortname,
        };
      }

      // Track current source info
      if (e.source) {
        this._currentSourceInfo = {
          url: e.source.url,
          type: e.source.type,
        };
      }
      this._playbackQuality = null;

      this.setState("connecting", {
        selectedPlayer: e.player,
        selectedProtocol: (e.source?.type || "").toString(),
        endpointUrl: e.source?.url,
      });

      // Bubble up playerSelected event
      this.emit("playerSelected", { player: e.player, source: e.source, score: e.score });
    };

    try {
      const unsubscribe = (this.playerManager as any).on?.("playerSelected", onSelected);
      this.playerSelectedCleanup =
        typeof unsubscribe === "function"
          ? () => {
              unsubscribe();
              this.playerSelectedCleanup = null;
            }
          : () => {
              try {
                (this.playerManager as any).off?.("playerSelected", onSelected);
              } catch {}
              this.playerSelectedCleanup = null;
            };
      this.cleanupFns.push(() => this.playerSelectedCleanup?.());
    } catch {}
  }

  private cleanupMediaAttach(): void {
    this.mediaCleanupFns.forEach((fn) => {
      try {
        fn();
      } catch {}
    });
    this.mediaCleanupFns = [];
    this.playerEventsBoundFor = null;
    this.appliedTextTrackId = null;
    this.unbindMediaStreamAudioListeners();
  }

  /**
   * Get the effective content type for playback mode selection.
   * This ensures WHEP/WebRTC gets penalized for VOD content (no seek support)
   * while HLS/MP4 are preferred for clips and completed DVR recordings.
   */
  getEffectiveContentType(): "live" | "vod" {
    return this.isEffectivelyLive() ? "live" : "vod";
  }

  // ============================================================================
  // Hover/Controls Visibility (Phase A5b)
  // ============================================================================

  /** Check if user is currently hovering over the player */
  isHovering(): boolean {
    return this._isHovering;
  }

  /**
   * Check if controls should be visible.
   * Controls are visible when:
   * - User is hovering over the player
   * - Video is paused
   * - There's an error
   */
  shouldShowControls(): boolean {
    return this._isHovering || this.isPaused() || this._errorText !== null;
  }

  /**
   * Handle mouse enter event - show controls immediately.
   * Call this from your UI wrapper's onMouseEnter handler.
   */
  handleMouseEnter(): void {
    this.clearHoverTimeout();
    if (!this._isHovering) {
      this._isHovering = true;
      this.emit("hoverStart", undefined as never);
    }
  }

  /**
   * Handle mouse leave event - hide controls after delay.
   * Call this from your UI wrapper's onMouseLeave handler.
   */
  handleMouseLeave(): void {
    this.clearHoverTimeout();
    this._hoverTimeout = setTimeout(() => {
      if (this._isHovering) {
        this._isHovering = false;
        this.emit("hoverEnd", undefined as never);
      }
    }, PlayerController.HOVER_LEAVE_DELAY_MS);
  }

  /**
   * Handle mouse move event - show controls and reset hide timer.
   * Call this from your UI wrapper's onMouseMove handler.
   */
  handleMouseMove(): void {
    if (!this._isHovering) {
      this._isHovering = true;
      this.emit("hoverStart", undefined as never);
    }
    // Reset hide timeout on any movement
    this.clearHoverTimeout();
    this._hoverTimeout = setTimeout(() => {
      if (this._isHovering) {
        this._isHovering = false;
        this.emit("hoverEnd", undefined as never);
      }
    }, PlayerController.HOVER_HIDE_DELAY_MS);
  }

  /**
   * Handle touch start event - show controls.
   * Call this from your UI wrapper's onTouchStart handler.
   */
  handleTouchStart(): void {
    this.handleMouseEnter();
    // Reset hide timer for touch
    this.clearHoverTimeout();
    this._hoverTimeout = setTimeout(() => {
      if (this._isHovering) {
        this._isHovering = false;
        this.emit("hoverEnd", undefined as never);
      }
    }, PlayerController.HOVER_HIDE_DELAY_MS);
  }

  /** Clear hover timeout */
  private clearHoverTimeout(): void {
    if (this._hoverTimeout) {
      clearTimeout(this._hoverTimeout);
      this._hoverTimeout = null;
    }
  }

  /** Get current playback rate */
  getPlaybackRate(): number {
    return this.videoElement?.playbackRate ?? 1;
  }

  /** Get playback quality metrics from QualityMonitor */
  getPlaybackQuality(): PlaybackQuality | null {
    return this._playbackQuality;
  }

  /** Get current ABR mode */
  getABRMode(): ABRMode {
    return this.abrController?.getMode() ?? "auto";
  }

  /** Set ABR mode at runtime */
  setABRMode(mode: ABRMode): void {
    this.abrController?.setMode(mode);
  }

  // ============================================================================
  // Playback Control
  // ============================================================================

  /** Start playback */
  async play(): Promise<void> {
    this.sessionReporter?.markPlayIntent();
    if (this.currentPlayer?.play) {
      await this.currentPlayer.play();
      return;
    }
    if (this.videoElement) {
      await this.videoElement.play();
      return;
    }
    // No player or video element yet — queue for onReady
    this._pendingPlayIntent = true;
  }

  /** Pause playback */
  pause(): void {
    if (this.currentPlayer?.pause) {
      this.currentPlayer.pause();
      return;
    }
    this.videoElement?.pause();
  }

  /** Seek to time in milliseconds */
  seek(timeMs: number): void {
    this.qualityMonitor?.resetForSeek();
    const targetMs = this.clampSeekTarget(timeMs);
    this.notifyMetaTrackSeek(targetMs);

    // Use player-specific seek if available (for WebCodecs, MEWS, etc.)
    if (this.currentPlayer?.seek) {
      this.currentPlayer.seek(targetMs);
      return;
    }
    // Fallback to direct video element seek (convert ms → seconds at browser boundary)
    if (this.videoElement) {
      this.videoElement.currentTime = targetMs / 1000;
    }
  }

  /** Set volume (0-1). Dragging to 0 mutes, dragging above 0 unmutes. */
  setVolume(volume: number): void {
    if (!this.videoElement) return;

    const newVolume = Math.max(0, Math.min(1, volume));

    // Remember non-zero volumes for restore on unmute
    if (newVolume > 0) {
      this._lastVolume = newVolume;
    }

    // Dragging to 0 should mute, dragging above 0 should unmute
    const shouldMute = newVolume === 0;
    if (this.videoElement.muted !== shouldMute) {
      this.videoElement.muted = shouldMute;
      if (this.currentPlayer?.setMuted) {
        this.currentPlayer.setMuted(shouldMute);
      }
    }

    this.videoElement.volume = newVolume;
    this.emit("volumeChange", { volume: newVolume, muted: shouldMute });
  }

  /** Set muted state. Unmuting restores the previous volume. */
  setMuted(muted: boolean): void {
    if (!this.videoElement) return;
    this.config.muted = muted;

    if (muted) {
      // Save current volume before muting (if non-zero)
      if (this.videoElement.volume > 0) {
        this._lastVolume = this.videoElement.volume;
      }
    }

    this.videoElement.muted = muted;
    if (this.currentPlayer?.setMuted) {
      this.currentPlayer.setMuted(muted);
    }

    // Restore volume when unmuting
    if (!muted && this.videoElement.volume === 0) {
      this.videoElement.volume = this._lastVolume;
    }

    this.emit("volumeChange", {
      volume: muted ? 0 : this.videoElement.volume,
      muted,
    });
  }

  /** Set playback rate */
  setPlaybackRate(rate: number): void {
    if (this.currentPlayer?.setPlaybackRate) {
      this.currentPlayer.setPlaybackRate(rate);
    } else if (this.videoElement) {
      this.videoElement.playbackRate = rate;
    }
    this.metaTrackManager?.sendSetSpeed(rate);
    this.emit("speedChange", { rate });
  }

  /** Jump to live edge (for live streams) */
  jumpToLive(): void {
    this.qualityMonitor?.resetForSeek();
    // Try player-specific implementation first (WebCodecs uses server time)
    if (this.currentPlayer?.jumpToLive) {
      this.currentPlayer.jumpToLive();
      this._isNearLive = true;
      this.emitSeekingState();
      return;
    }

    const el = this.videoElement;
    if (!el) return;

    // For WebRTC/MediaStream: we're always at live, nothing to do
    if (isMediaStreamSource(el)) {
      this._isNearLive = true;
      this.emitSeekingState();
      return;
    }

    // Try browser's seekable range first (most reliable for HLS/DASH/MEWS)
    if (el.seekable && el.seekable.length > 0) {
      const liveEdgeSec = el.seekable.end(el.seekable.length - 1);
      if (Number.isFinite(liveEdgeSec) && liveEdgeSec > 0) {
        el.currentTime = liveEdgeSec;
        this._isNearLive = true;
        this.emitSeekingState();
        return;
      }
    }

    // Try our computed live edge in ms (from MistServer metadata)
    if (this._liveEdge > 0 && Number.isFinite(this._liveEdge)) {
      el.currentTime = this._liveEdge / 1000;
      this._isNearLive = true;
      this.emitSeekingState();
      return;
    }

    // Fallback: seek to duration (for VOD or finite-duration live)
    if (Number.isFinite(el.duration) && el.duration > 0) {
      el.currentTime = el.duration;
      this._isNearLive = true;
      this.emitSeekingState();
    }
  }

  /** Emit current seeking state */
  private emitSeekingState(): void {
    this.emit("seekingStateChange", {
      seekableStart: this._seekableStart,
      liveEdge: this._liveEdge,
      canSeek: this._canSeek,
      isNearLive: this._isNearLive,
      isLive: this.isEffectivelyLive(),
      isWebRTC: this._isWebRTC,
      latencyTier: this._latencyTier,
      buffered: this._buffered,
      hasAudio: this._hasAudio,
      supportsPlaybackRate: this._supportsPlaybackRate,
    });
  }

  /** Request fullscreen */
  async requestFullscreen(): Promise<void> {
    if (this.container) {
      await this.container.requestFullscreen();
    }
  }

  /** Request Picture-in-Picture */
  async requestPiP(): Promise<void> {
    if (this.currentPlayer?.requestPiP) {
      await this.currentPlayer.requestPiP();
    } else if (this.videoElement && "requestPictureInPicture" in this.videoElement) {
      await (this.videoElement as any).requestPictureInPicture();
    }
  }

  /** Get available quality levels */
  getQualities(): Array<{
    id: string;
    label: string;
    bitrate?: number;
    width?: number;
    height?: number;
    isAuto?: boolean;
    active?: boolean;
  }> {
    const playerQualities = this.currentPlayer?.getQualities?.() ?? [];
    if (playerQualities.length > 0) return playerQualities;
    return buildQualityLevelsFromStreamTracks(this.streamInfo?.meta?.tracks);
  }

  /** Select a quality level */
  selectQuality(id: string): void {
    this.selectedQualityId = id;
    this.currentPlayer?.selectQuality?.(id);
  }

  /** Get available text tracks */
  getTextTracks(): Array<{ id: string; label: string; lang?: string; active: boolean }> {
    return this.currentPlayer?.getTextTracks?.() ?? [];
  }

  /** Select a text track */
  selectTextTrack(id: string | null): void {
    if (id === null) {
      this.subtitleEnableRequested = false;
      this.selectedTextTrackExplicit = false;
      this.currentPlayer?.selectTextTrack?.(null);
      this.syncMetadataSubtitleRenderer(null);
      this.appliedTextTrackId = null;
      this.setSubtitlesEnabledState(false);
      return;
    }
    this.selectedTextTrackId = id;
    this.selectedTextTrackExplicit = true;
    this.selectedTextTrackOwner = this.currentPlayer;
    const selectedTrack = this.currentPlayer?.getTextTracks?.().find((track) => track.id === id);
    this.selectedTextTrackLang = selectedTrack?.lang ?? null;
    this.selectedTextTrackLabel = selectedTrack?.label ?? null;
    this.subtitleEnableRequested = true;
    this.setSubtitlesEnabledState(true);
    this.applyRequestedSubtitleSelection();
  }

  private setSubtitlesEnabledState(enabled: boolean): void {
    if (this._subtitlesEnabled === enabled) return;
    this._subtitlesEnabled = enabled;
    this.emit("captionsChange", { enabled });
  }

  private applyRequestedSubtitleSelection(): boolean {
    if (!this.subtitleEnableRequested) return false;
    const player = this.currentPlayer;
    if (!player?.selectTextTrack) return false;
    const tracks = player.getTextTracks?.() ?? [];
    if (this.selectedTextTrackOwner && this.selectedTextTrackOwner !== player) {
      // Adapter track IDs are protocol-local. Carry the user's desire for
      // captions across a fallback, but never reuse an explicit ID in a new
      // namespace where it could select another language by accident.
      const semanticMatch =
        (this.selectedTextTrackLang
          ? tracks.find((track) => track.lang === this.selectedTextTrackLang)
          : undefined) ??
        (this.selectedTextTrackLabel
          ? tracks.find((track) => track.label === this.selectedTextTrackLabel)
          : undefined);
      if (!semanticMatch) return false;
      this.selectedTextTrackId = semanticMatch.id;
      this.selectedTextTrackExplicit = true;
      this.appliedTextTrackId = null;
      this.selectedTextTrackOwner = player;
    }
    const requested = this.selectedTextTrackId
      ? tracks.find((track) => track.id === this.selectedTextTrackId)
      : undefined;
    const selected = this.selectedTextTrackExplicit
      ? requested
      : (requested ?? tracks.find((track) => track.active) ?? tracks[0]);
    if (!selected) return false;
    if (this.appliedTextTrackId === selected.id) return true;
    this.selectedTextTrackId = selected.id;
    this.selectedTextTrackOwner = player;
    this.selectedTextTrackLang = selected.lang ?? this.selectedTextTrackLang;
    this.selectedTextTrackLabel = selected.label ?? this.selectedTextTrackLabel;
    player.selectTextTrack(selected.id);
    this.syncMetadataSubtitleRenderer(selected.id);
    this.appliedTextTrackId = selected.id;
    return true;
  }

  /** Get available audio tracks */
  getAudioTracks(): Array<{ id: string; label: string; lang?: string; active: boolean }> {
    return this.currentPlayer?.getAudioTracks?.() ?? [];
  }

  /** Select an audio track by id */
  selectAudioTrack(id: string): void {
    this.currentPlayer?.selectAudioTrack?.(id);
  }

  /** Unified track listing: video qualities, audio tracks, and text tracks */
  getTracks(): Array<{
    id: string;
    kind: "video" | "audio" | "text";
    label: string;
    lang?: string;
    active: boolean;
    bitrate?: number;
    width?: number;
    height?: number;
  }> {
    const tracks: Array<{
      id: string;
      kind: "video" | "audio" | "text";
      label: string;
      lang?: string;
      active: boolean;
      bitrate?: number;
      width?: number;
      height?: number;
    }> = [];

    for (const q of this.getQualities()) {
      if (q.isAuto) continue;
      tracks.push({
        id: `video:${q.id}`,
        kind: "video",
        label: q.label,
        active: q.active ?? false,
        bitrate: q.bitrate,
        width: q.width,
        height: q.height,
      });
    }

    for (const a of this.getAudioTracks()) {
      tracks.push({
        id: `audio:${a.id}`,
        kind: "audio",
        label: a.label,
        lang: a.lang,
        active: a.active,
      });
    }

    for (const t of this.getTextTracks()) {
      tracks.push({
        id: `text:${t.id}`,
        kind: "text",
        label: t.label,
        lang: t.lang,
        active: t.active,
      });
    }

    return tracks;
  }

  /** Get current playback position in ms (prefers player override, falls back to video element) */
  private getEffectiveCurrentTime(): number {
    if (this.currentPlayer && typeof this.currentPlayer.getCurrentTime === "function") {
      const t = this.currentPlayer.getCurrentTime();
      if (Number.isFinite(t)) return t;
    }
    return (this.videoElement?.currentTime ?? 0) * 1000;
  }

  /** Get content duration in ms (prefers player override, falls back to video element) */
  private getEffectiveDuration(): number {
    if (this.currentPlayer && typeof this.currentPlayer.getDuration === "function") {
      const d = this.currentPlayer.getDuration();
      if (Number.isFinite(d) || d === Infinity) return d;
    }
    const raw = this.videoElement?.duration ?? NaN;
    if (!Number.isFinite(raw)) return raw; // preserve NaN/Infinity
    return raw * 1000;
  }

  private getPlayerSeekableRange(): { start: number; end: number } | null {
    if (this.currentPlayer && typeof this.currentPlayer.getSeekableRange === "function") {
      const range = this.currentPlayer.getSeekableRange();
      if (
        range &&
        Number.isFinite(range.start) &&
        Number.isFinite(range.end) &&
        range.end >= range.start
      ) {
        return range;
      }
    }
    return null;
  }

  private getBrowserSeekableRange(): { start: number; end: number } | null {
    const seekable = this.videoElement?.seekable;
    if (!seekable || seekable.length === 0) return null;
    const start = seekable.start(0) * 1000;
    const end = seekable.end(seekable.length - 1) * 1000;
    if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) return null;
    return { start, end };
  }

  private getMistMetadataPlaybackTime(
    playerTimeMs: number = this.getEffectiveCurrentTime()
  ): number {
    return mapPlayerTimeToMistTimeline({
      isLive: this.isEffectivelyLive(),
      playerTimeMs,
      playerSeekableRange: this.getPlayerSeekableRange() ?? this.getBrowserSeekableRange(),
      // Prefer the metadata socket's live on_time edge; fall back to the HTTP poll until it arrives
      mistSeekableRange:
        this.metaTrackManager?.getServerSeekableRange() ?? this.getMistTrackSeekRange(),
    });
  }

  private notifyMetaTrackSeek(playerTimeMs: number): void {
    if (!this.metaTrackManager) return;
    const mappedTimeSec = this.getMistMetadataPlaybackTime(playerTimeMs) / 1000;
    if (!Number.isFinite(mappedTimeSec) || mappedTimeSec < 0) return;
    this.metaTrackManager.onSeek(mappedTimeSec);
  }

  private getFrameStepMsFromTracks(): number | undefined {
    const tracks = this.streamInfo?.meta?.tracks;
    if (!tracks || tracks.length === 0) return undefined;
    const videoTracks = tracks.filter(
      (t) => t.type === "video" && typeof t.fpks === "number" && t.fpks > 0
    );
    if (videoTracks.length === 0) return undefined;
    const fpks = Math.max(...videoTracks.map((t) => t.fpks as number));
    if (!Number.isFinite(fpks) || fpks <= 0) return undefined;
    // fpks = frames per kilosecond => frame duration in ms = 1000000 / fpks
    return 1000000 / fpks;
  }

  /** Get current time */
  getCurrentTime(): number {
    return this.getEffectiveCurrentTime();
  }

  /** Get duration */
  getDuration(): number {
    return this.getEffectiveDuration();
  }

  /** Check if paused */
  isPaused(): boolean {
    return this.currentPlayer?.isPaused?.() ?? this.videoElement?.paused ?? true;
  }

  /** Suppress play/pause-driven UI updates for a short window */
  suppressPlayPauseEvents(ms: number = 200): void {
    this.suppressPlayPauseEventsUntil = Date.now() + ms;
  }

  /** Check if play/pause UI updates should be suppressed */
  shouldSuppressVideoEvents(): boolean {
    return Date.now() < this.suppressPlayPauseEventsUntil;
  }

  /** Check if muted */
  isMuted(): boolean {
    return (
      this.currentPlayer?.isMuted?.() ?? this.videoElement?.muted ?? this.config.muted === true
    );
  }

  /** Skip backward by specified ms (default 10000ms = 10s) */
  skipBack(ms: number = 10000): void {
    this.seekBy(-ms);
    this.emit("skipBackward", { seconds: ms / 1000 });
  }

  /** Skip forward by specified ms (default 10000ms = 10s) */
  skipForward(ms: number = 10000): void {
    this.seekBy(ms);
    this.emit("skipForward", { seconds: ms / 1000 });
  }

  /** Toggle play/pause */
  togglePlay(): void {
    const isPaused = this.currentPlayer?.isPaused?.() ?? this.videoElement?.paused ?? true;
    this.log(`[togglePlay] isPaused=${isPaused}`);
    if (isPaused) {
      if (this.currentPlayer?.play) {
        this.currentPlayer.play().catch(() => {});
      } else {
        this.videoElement?.play().catch(() => {});
      }
      return;
    }
    if (this.currentPlayer?.pause) {
      this.currentPlayer.pause();
    } else {
      this.videoElement?.pause();
    }
  }

  /** Toggle mute */
  toggleMute(): void {
    if (this.videoElement) {
      this.setMuted(!this.isMuted());
    }
  }

  /** Seek relative to current position (delta in ms) */
  seekBy(deltaMs: number): void {
    const currentTime = this.getEffectiveCurrentTime();
    this.seek(currentTime + deltaMs);
  }

  /** Seek to percentage (0-1) of duration */
  seekPercent(percent: number): void {
    const clampedPercent = Math.max(0, Math.min(1, percent));
    if (
      this._canSeek &&
      Number.isFinite(this._seekableStart) &&
      Number.isFinite(this._liveEdge) &&
      this._liveEdge > this._seekableStart
    ) {
      const span = this._liveEdge - this._seekableStart;
      this.seek(this._seekableStart + clampedPercent * span);
      return;
    }

    const duration = this.getEffectiveDuration();
    if (isFinite(duration)) {
      this.seek(duration * clampedPercent);
    }
  }

  /** Toggle loop mode */
  toggleLoop(): void {
    this._isLoopEnabled = !this._isLoopEnabled;
    if (this.videoElement) {
      this.videoElement.loop = this._isLoopEnabled;
    }
    // Persist to localStorage
    try {
      if (typeof localStorage !== "undefined") {
        localStorage.setItem("frameworks-player-loop", String(this._isLoopEnabled));
      }
    } catch {
      // localStorage not available
    }
    this.emit("loopChange", { isLoopEnabled: this._isLoopEnabled });
  }

  /** Set loop mode */
  setLoopEnabled(enabled: boolean): void {
    if (this._isLoopEnabled === enabled) return;
    this._isLoopEnabled = enabled;
    if (this.videoElement) {
      this.videoElement.loop = enabled;
    }
    try {
      if (typeof localStorage !== "undefined") {
        localStorage.setItem("frameworks-player-loop", String(enabled));
      }
    } catch {}
    this.emit("loopChange", { isLoopEnabled: enabled });
  }

  /** Clear current error */
  clearError(): void {
    this._errorText = null;
    this._isPassiveError = false;
    this._errorCleared = true;
  }

  // ============================================================================
  // Seeking & Live State Update (Centralized from wrappers)
  // ============================================================================

  /**
   * Update seeking and live detection state.
   * Called on timeupdate and progress events.
   * Emits seekingStateChange event when values change.
   */
  private updateSeekingState(): void {
    const el = this.videoElement;
    if (!el) return;

    const currentTime = this.getEffectiveCurrentTime();
    const duration = this.getEffectiveDuration();
    const isLive = this.isEffectivelyLive();
    const sourceType = this._currentSourceInfo?.type;
    const mistStreamInfo = this.streamState?.streamInfo;

    // Update WebRTC detection
    const wasWebRTC = this._isWebRTC;
    this._isWebRTC = isMediaStreamSource(el);

    // Update playback rate support
    this._supportsPlaybackRate = supportsPlaybackRate(el);

    // Update latency tier based on source type
    this._latencyTier = sourceType
      ? getLatencyTier(sourceType)
      : this._isWebRTC
        ? "ultra-low"
        : "medium";

    // Authoritative seek range from MistServer track data (computed once, reused below)
    const mistRange = this.getMistTrackSeekRange();
    const rawBufferWindow = mistStreamInfo?.meta?.buffer_window;
    const bufferWindowMs: number | undefined =
      typeof rawBufferWindow === "number" && rawBufferWindow > 0
        ? rawBufferWindow
        : mistRange
          ? mistRange.end - mistRange.start
          : undefined;
    this._liveThresholds = calculateLiveThresholds(sourceType, this._isWebRTC, bufferWindowMs);

    // Calculate seekable range using centralized logic (allow player overrides)
    const playerRange = this.getPlayerSeekableRange();
    const browserRange = this.getBrowserSeekableRange();
    const manifestTimelinePending =
      isLive && sourceUsesManifestTimeline(sourceType) && !playerRange && !browserRange;
    const allowControllerLiveWindow = !manifestTimelinePending;

    // Log seeking inputs on first calculation and when values change
    if (isLive && !this._seekingLoggedOnce) {
      this._seekingLoggedOnce = true;
      this.log(
        `[Seeking] initial state: isLive=${isLive} sourceType=${sourceType} ` +
          `bufferWindowMs=${bufferWindowMs} ` +
          `playerRange=${JSON.stringify(playerRange)} ` +
          `video.seekable.length=${el.seekable?.length ?? 0} ` +
          `manifestTimelinePending=${manifestTimelinePending} ` +
          `hasMistStreamInfo=${!!mistStreamInfo} ` +
          `trackCount=${mistStreamInfo?.meta?.tracks ? Object.keys(mistStreamInfo.meta.tracks).length : 0}`
      );
    }
    const allowMediaStreamDvr =
      isMediaStreamSource(el) && bufferWindowMs !== undefined && bufferWindowMs > 0;
    // Pass shifted buffered start so the fallback formula uses the same coordinate
    // space as liveEdge (both include lastms shift from NativePlayer)
    const bufferedRanges = this.currentPlayer?.getBufferedRanges?.() ?? null;
    const bufferedStartMs =
      bufferedRanges && bufferedRanges.length > 0 ? bufferedRanges.start(0) * 1000 : undefined;

    const initialSeekRange = playerRange
      ? { seekableStart: playerRange.start, liveEdge: playerRange.end }
      : browserRange
        ? { seekableStart: browserRange.start, liveEdge: browserRange.end }
        : calculateSeekableRange({
            isLive,
            video: el,
            mistStreamInfo: allowControllerLiveWindow ? mistStreamInfo : undefined,
            currentTime,
            duration,
            allowMediaStreamDvr,
            bufferedStartMs: allowControllerLiveWindow ? bufferedStartMs : undefined,
          });
    let seekableStart = initialSeekRange.seekableStart;
    const liveEdge = initialSeekRange.liveEdge;

    // Mist buffer_window is authoritative for DVR size. If player APIs report an
    // ever-growing range (common with some live playlists), clamp to a sliding window.
    if (
      allowControllerLiveWindow &&
      isLive &&
      bufferWindowMs !== undefined &&
      bufferWindowMs > 0 &&
      Number.isFinite(seekableStart) &&
      Number.isFinite(liveEdge) &&
      liveEdge > seekableStart
    ) {
      const reportedWindow = liveEdge - seekableStart;
      const allowedWindow = bufferWindowMs * 1.25;
      if (reportedWindow > allowedWindow) {
        seekableStart = Math.max(0, liveEdge - bufferWindowMs);
      }
    }

    // Push controller-owned seek windows only to players whose timeline model
    // explicitly accepts them. MSE wrappers own their DASH/HLS/VHS seek windows.
    if (
      this.currentPlayer?.acceptsSeekableRangeHint?.() === true &&
      this.currentPlayer.setSeekableRangeHint
    ) {
      if (isLive && mistRange && mistRange.end > mistRange.start) {
        this.currentPlayer.setSeekableRangeHint(mistRange);
      } else if (
        isLive &&
        Number.isFinite(seekableStart) &&
        Number.isFinite(liveEdge) &&
        liveEdge > seekableStart
      ) {
        this.currentPlayer.setSeekableRangeHint({ start: seekableStart, end: liveEdge });
      } else {
        this.currentPlayer.setSeekableRangeHint(null);
      }
    }

    // Push MistServer's reported keepaway so the player's live-latency target tracks the
    // stream's actual jitter (per-track minKeepAway) rather than a fixed guess.
    if (isLive && this.currentPlayer?.setLiveKeepAwayMs) {
      this.currentPlayer.setLiveKeepAwayMs(
        maxPlayableKeepAwayMs(mistStreamInfo?.meta?.tracks, mistStreamInfo?.meta?.jitter)
      );
    }

    // Update can seek - pass player's canSeek if available (e.g., WebCodecs uses server commands)
    const playerCanSeek =
      this.currentPlayer && typeof (this.currentPlayer as any).canSeek === "function"
        ? () => (this.currentPlayer as any).canSeek()
        : undefined;
    const prevCanSeek = this._canSeek;
    this._canSeek = canSeekStream({
      video: el,
      isLive,
      duration,
      bufferWindowMs: allowControllerLiveWindow ? bufferWindowMs : undefined,
      playerCanSeek,
      playerSeekableRange: playerRange,
    });

    if (this._canSeek !== prevCanSeek) {
      this.log(
        `[Seeking] canSeek changed: ${prevCanSeek} -> ${this._canSeek} ` +
          `bufferWindowMs=${bufferWindowMs} seekableRange=[${seekableStart.toFixed(1)}, ${liveEdge.toFixed(1)}] ` +
          `playerCanSeek=${playerCanSeek ? playerCanSeek() : "n/a"}`
      );
    }

    // Update buffered ranges
    const correctedBuffered = this.getBufferedRanges();
    this._buffered = correctedBuffered && correctedBuffered.length > 0 ? correctedBuffered : null;

    // Check if values changed
    const seekableChanged = this._seekableStart !== seekableStart || this._liveEdge !== liveEdge;

    this._seekableStart = seekableStart;
    this._liveEdge = liveEdge;

    // Re-emit normalized thumbnail cues if the live seek coordinate space moved.
    if (seekableChanged && this._rawThumbnailCues.length > 0) {
      const normalized = this.normalizeThumbnailCuesForCurrentRange();
      const rangeKey = this.getThumbnailCueRangeKey(normalized);
      if (rangeKey !== this._lastThumbnailCueRangeKey) {
        this._lastThumbnailCueRangeKey = rangeKey;
        this.emit("thumbnailCuesChange", { cues: normalized });
      }
    }

    // Update interaction controller live-only state (allow DVR shortcuts when seekable window exists)
    const hasDvrWindow =
      isLive &&
      Number.isFinite(liveEdge) &&
      Number.isFinite(seekableStart) &&
      liveEdge > seekableStart;
    const isLiveOnly = isLive && !hasDvrWindow;
    const frameStepMs = this.getFrameStepMsFromTracks();
    this.interactionController?.updateConfig({
      isLive: isLiveOnly,
      frameStepSeconds: frameStepMs !== undefined ? frameStepMs / 1000 : undefined,
    });

    // Update isNearLive using hysteresis
    if (isLive) {
      const newIsNearLive = calculateIsNearLive(
        currentTime,
        liveEdge,
        this._liveThresholds,
        this._isNearLive
      );
      if (newIsNearLive !== this._isNearLive) {
        this._isNearLive = newIsNearLive;
      }
    } else {
      this._isNearLive = true; // Always "at live" for VOD
    }

    // Emit event for wrappers to consume
    // Only emit if something meaningful changed to avoid spam
    if (seekableChanged || wasWebRTC !== this._isWebRTC || prevCanSeek !== this._canSeek) {
      this.emit("seekingStateChange", {
        seekableStart: this._seekableStart,
        liveEdge: this._liveEdge,
        canSeek: this._canSeek,
        isNearLive: this._isNearLive,
        isLive,
        isWebRTC: this._isWebRTC,
        latencyTier: this._latencyTier,
        buffered: this._buffered,
        hasAudio: this._hasAudio,
        supportsPlaybackRate: this._supportsPlaybackRate,
      });
    }
  }

  /**
   * Detect audio tracks on the video element.
   * Called after video metadata is loaded.
   */
  private unbindMediaStreamAudioListeners(): void {
    if (this._boundMediaStreamForAudio && this._onMediaStreamTrackChange) {
      this._boundMediaStreamForAudio.removeEventListener(
        "addtrack",
        this._onMediaStreamTrackChange
      );
      this._boundMediaStreamForAudio.removeEventListener(
        "removetrack",
        this._onMediaStreamTrackChange
      );
    }
    this._boundMediaStreamForAudio = null;
    this._onMediaStreamTrackChange = null;
  }

  private detectAudioTracks(): void {
    const el = this.videoElement;
    if (!el) {
      this.unbindMediaStreamAudioListeners();
      return;
    }

    // MediaStream: bind track change listeners (WebRTC tracks arrive async)
    if (el.srcObject instanceof MediaStream) {
      const stream = el.srcObject;
      if (stream !== this._boundMediaStreamForAudio) {
        this.unbindMediaStreamAudioListeners();
        this._boundMediaStreamForAudio = stream;
        this._onMediaStreamTrackChange = () => {
          this._hasAudio = stream.getAudioTracks().length > 0;
          this.emitSeekingState();
        };
        stream.addEventListener("addtrack", this._onMediaStreamTrackChange);
        stream.addEventListener("removetrack", this._onMediaStreamTrackChange);
      }
      this._hasAudio = stream.getAudioTracks().length > 0;
      this.emitSeekingState();
      return;
    }

    this.unbindMediaStreamAudioListeners();

    // Fallback: trust MistServer stream metadata for non-MediaStream sources.
    const mistHasAudio = this.streamState?.streamInfo?.hasAudio;
    if (mistHasAudio !== undefined) {
      this._hasAudio = mistHasAudio;
      this.emitSeekingState();
      return;
    }

    // Check HTML5 audio tracks (if available)
    // audioTracks is only available in some browsers (Safari, Edge)
    const elWithAudio = el as HTMLVideoElement & { audioTracks?: { length: number } };
    if (elWithAudio.audioTracks && elWithAudio.audioTracks.length !== undefined) {
      this._hasAudio = elWithAudio.audioTracks.length > 0;
      this.emitSeekingState();
      return;
    }

    // Default to true if we can't detect
    this._hasAudio = true;
    this.emitSeekingState();
  }

  // ============================================================================
  // Error Handling (Phase A3)
  // ============================================================================

  /**
   * Attempt to clear error automatically if playback is progressing.
   * Called on timeupdate, playing, and canplay events.
   * Mirrors ddvtech: auto-dismiss on playback resume with 2s cooldown.
   */
  private attemptClearError(): void {
    if (!this._errorText || this._errorCleared) return;

    // Mark that playback has resumed since the error was shown
    this._playbackResumedSinceError = true;

    const now = Date.now();
    const elapsed = now - this._errorShownAt;

    // Clear if enough time has passed AND playback resumed
    if (elapsed >= PlayerController.AUTO_CLEAR_ERROR_DELAY_MS && this._playbackResumedSinceError) {
      this._errorCleared = true;
      this._errorText = null;
      this._isPassiveError = false;
      this._playbackResumedSinceError = false;
      this.log("Error auto-cleared after playback resumed");
      this.emit("errorCleared", undefined as never);
    }
  }

  /**
   * Check if we should attempt playback fallback due to hard failure.
   * Returns true if:
   * - Error count exceeds threshold (5+) within time window (60s)
   * - Error contains fatal keywords
   * - Sustained stall for 30+ seconds
   */
  private shouldAttemptFallback(error: string): boolean {
    const now = Date.now();

    // Track error count within window
    if (now - this._lastErrorTime > PlayerController.HARD_FAILURE_ERROR_WINDOW_MS) {
      this._errorCount = 0; // Reset counter if outside window
    }
    this._errorCount++;
    this._lastErrorTime = now;

    // Check for repeated errors (5+ errors within 60s)
    if (this._errorCount >= PlayerController.HARD_FAILURE_ERROR_THRESHOLD) {
      this.log(`Hard failure: repeated errors (${this._errorCount})`);
      return true;
    }

    // Check for fatal error keywords
    const lowerError = error.toLowerCase();
    for (const keyword of PlayerController.FATAL_ERROR_KEYWORDS) {
      if (lowerError.includes(keyword)) {
        this.log(`Hard failure: fatal keyword "${keyword}" detected`);
        return true;
      }
    }

    // Check for sustained stall (30+ seconds of continuous buffering)
    if (this._stallStartTime > 0) {
      const stallDuration = now - this._stallStartTime;
      if (stallDuration >= PlayerController.HARD_FAILURE_STALL_THRESHOLD_MS) {
        this.log(`Hard failure: sustained stall for ${stallDuration}ms`);
        return true;
      }
    }

    return false;
  }

  /**
   * Set error with passive mode support.
   * - Ignores errors during player transitions
   * - Marks error as passive if video is still playing
   * - Attempts automatic fallback on hard failures
   */
  async setPassiveError(error: string): Promise<void> {
    // Ignore errors during player switching transitions (old player cleanup can fire errors)
    if (this._isTransitioning) {
      this.log(`Ignoring error during player transition: ${error}`);
      return;
    }

    // Suppress errors during retry window to prevent popup flash-back
    if (Date.now() < this._retrySuppressUntil) {
      this.log(`Ignoring error during retry suppression window: ${error}`);
      return;
    }

    // When live stream is offline, prefer idle/offline UI over blocking error overlays.
    // Browser media elements can turn a valid source into NETWORK_NO_SOURCE after
    // a cold-start 4xx; the online transition owns reloading that source.
    if (
      this.isEffectivelyLive() &&
      this.streamState?.isOnline === false &&
      /offline|not found|stream not found|failed to open media|not suitable|notsupportederror/i.test(
        error
      )
    ) {
      this.log(`Suppressing offline error while stream is offline: ${error}`);
      return;
    }

    // Check if video is still playing (passive error scenario)
    const video = this.videoElement;
    const isVideoPlaying = video && !video.paused && video.currentTime > 0;
    const isPlaybackActive =
      isVideoPlaying ||
      (this._hasPlaybackStarted && this.state === "playing") ||
      (this.isPlaying() && this.getEffectiveCurrentTime() > 0);

    // Attempt fallback on hard failures before showing error UI
    if (this.shouldAttemptFallback(error) && this.playerManager.canAttemptFallback()) {
      this.log("Attempting playback fallback...");
      this._isTransitioning = true;
      this.cleanupMediaAttach();

      const fallbackSucceeded = await this.playerManager.tryPlaybackFallback();

      this._isTransitioning = false;

      if (fallbackSucceeded) {
        // Fallback succeeded - clear error state and reset counters
        this._errorCount = 0;
        this._errorText = null;
        this._isPassiveError = false;
        this.qualityMonitor?.resetFallbackState();
        this.log("Fallback succeeded");
        return;
      }
      // Fallback failed or exhausted - fall through to show error
      this.log("Fallback exhausted, showing error UI");
    }

    // Set error state
    this._errorShownAt = Date.now();
    this._errorCleared = false;
    this._playbackResumedSinceError = false;
    this._errorText = error;
    this._isPassiveError = Boolean(isPlaybackActive);

    // Terminal failure — fallback was exhausted/unavailable, so this is a genuine
    // playback failure (not a recovered blip). recordFatalError no-ops before first
    // frame (boot's domain) and after teardown.
    this.sessionReporter?.recordFatalError(error);

    this.setState("error", { error });
    this.emit("error", { error });
  }

  /** Check if a fallback player/source combo is available */
  canAttemptFallback(): boolean {
    return this.playerManager.canAttemptFallback();
  }

  /**
   * Retry playback with fallback to next player/source.
   * Returns true if a fallback option was available and attempted.
   */
  async retryWithFallback(): Promise<boolean> {
    if (!this.playerManager.canAttemptFallback()) {
      return false;
    }

    this._retrySuppressUntil = Date.now() + PlayerController.RETRY_SUPPRESS_MS;
    this._isTransitioning = true;
    this.cleanupMediaAttach();
    const success = await this.playerManager.tryPlaybackFallback();
    this._isTransitioning = false;

    if (success) {
      this._errorCount = 0;
      this.clearError();
      this.qualityMonitor?.resetFallbackState();
    }

    return success;
  }

  /** Toggle fullscreen (with screen orientation lock on mobile) */
  async toggleFullscreen(): Promise<void> {
    if (typeof document === "undefined") return;

    if (document.fullscreenElement) {
      try {
        (screen.orientation as any).unlock?.();
      } catch {}
      await document.exitFullscreen().catch(() => {});
    } else if (this.container) {
      await this.container.requestFullscreen().catch(() => {});
      try {
        await (screen.orientation as any).lock?.("landscape");
      } catch {}
    }
  }

  /** Toggle Picture-in-Picture */
  async togglePictureInPicture(): Promise<void> {
    if (typeof document === "undefined") return;

    if (document.pictureInPictureElement) {
      await document.exitPictureInPicture().catch(() => {});
    } else if (this.videoElement && "requestPictureInPicture" in this.videoElement) {
      await (this.videoElement as any).requestPictureInPicture().catch(() => {});
    }
  }

  /** Check if Picture-in-Picture is supported */
  isPiPSupported(): boolean {
    if (typeof document === "undefined") return false;
    return document.pictureInPictureEnabled ?? false;
  }

  /** Check if currently in Picture-in-Picture mode */
  isPiPActive(): boolean {
    if (typeof document === "undefined") return false;
    return document.pictureInPictureElement === this.videoElement;
  }

  // ============================================================================
  // Advanced Control
  // ============================================================================

  private static readonly RETRY_SUPPRESS_MS = 2000;

  /** Force a retry of the current playback */
  async retry(): Promise<void> {
    if (!this.container || !this.streamInfo) return;
    this._retrySuppressUntil = Date.now() + PlayerController.RETRY_SUPPRESS_MS;

    try {
      this.cleanupMediaAttach();
      await this.playerManager.destroy();
    } catch {
      // Ignore cleanup errors
    }

    this.container.innerHTML = "";
    this.videoElement = null;
    this.currentPlayer = null;

    try {
      await this.initializePlayer();
    } catch (error) {
      const message = error instanceof Error ? error.message : "Retry failed";
      this.setState("error", { error: message });
      this.emit("error", { error: message });
    }
  }

  /** Get playback statistics */
  async getStats(): Promise<unknown> {
    return this.currentPlayer?.getStats?.();
  }

  /** Get current latency (for live streams) */
  async getLatency(): Promise<unknown> {
    return this.currentPlayer?.getLatency?.();
  }

  /** Capture a screenshot as a data URL */
  snapshot(type?: "png" | "jpeg" | "webp", quality?: number): string | null {
    return this.currentPlayer?.snapshot?.(type, quality) ?? null;
  }

  /** Set video rotation (0, 90, 180, 270 degrees) */
  setRotation(degrees: number): void {
    this.currentPlayer?.setRotation?.(degrees);
  }

  /** Set mirror/flip */
  setMirror(horizontal: boolean): void {
    this.currentPlayer?.setMirror?.(horizontal);
  }

  /** Whether the current player uses direct rendering (WebGL/Canvas) */
  isDirectRendering(): boolean {
    return this.currentPlayer?.isDirectRendering ?? false;
  }

  // ============================================================================
  // Runtime Configuration (Phase A5)
  // ============================================================================

  /**
   * Update configuration at runtime without full re-initialization.
   * Only certain options can be updated without re-init.
   */
  updateConfig(
    partialConfig: Partial<Pick<PlayerControllerConfig, "debug" | "autoplay" | "muted">>
  ): void {
    if (partialConfig.debug !== undefined) {
      this.config.debug = partialConfig.debug;
    }
    if (partialConfig.autoplay !== undefined) {
      this.config.autoplay = partialConfig.autoplay;
    }
    if (partialConfig.muted !== undefined) {
      this.config.muted = partialConfig.muted;
      this.setMuted(partialConfig.muted);
      this.emit("muteChange", { muted: partialConfig.muted });
    }
  }

  /**
   * Force a complete re-initialization with current config.
   * Stops and re-initializes the entire player.
   */
  async reload(): Promise<void> {
    if (!this.container || this.isDestroyed) return;
    this._retrySuppressUntil = Date.now() + PlayerController.RETRY_SUPPRESS_MS;

    const container = this.container;
    this.detach();
    await this.attach(container);
  }

  /**
   * Select a specific player/source combination (one-shot).
   * Used by DevModePanel to manually pick a combo.
   *
   * Note: This is a ONE-SHOT selection. The force settings are used for
   * the next initialization only. If that player fails, normal fallback
   * logic proceeds without the force settings.
   */
  async selectCombo(options: {
    forcePlayer?: string;
    forceType?: string;
    forceSource?: number;
  }): Promise<void> {
    const container = this.container;
    if (!container) return;

    this.log(
      `[selectCombo] One-shot selection: player=${options.forcePlayer}, type=${options.forceType}, source=${options.forceSource}`
    );

    // Store as one-shot options (will be cleared after use)
    this._pendingForceOptions = {
      forcePlayer: options.forcePlayer,
      forceType: options.forceType,
      forceSource: options.forceSource,
    };

    // Detach and re-attach - initializePlayer will use pending options once
    this.detach();
    await this.attach(container);
  }

  /**
   * Set playback mode preference.
   * Unlike selectCombo, this is a persistent preference that affects scoring.
   */
  setPlaybackMode(mode: "auto" | "low-latency" | "balanced" | "quality" | "vod"): void {
    this.config.playbackMode = mode;
    this.log(`[setPlaybackMode] Mode set to: ${mode}`);
  }

  /**
   * @deprecated Use selectCombo() for one-shot selection or setPlaybackMode() for mode changes.
   * This method exists for backwards compatibility but may override fallback behavior.
   */
  async setDevModeOptions(options: {
    forcePlayer?: string;
    forceType?: string;
    forceSource?: number;
    playbackMode?: "auto" | "low-latency" | "balanced" | "quality" | "vod";
  }): Promise<void> {
    // Update playback mode if provided (this is a persistent preference)
    if (options.playbackMode) {
      this.setPlaybackMode(options.playbackMode);
    }

    // Use selectCombo for the force settings (one-shot)
    if (
      options.forcePlayer !== undefined ||
      options.forceType !== undefined ||
      options.forceSource !== undefined
    ) {
      await this.selectCombo({
        forcePlayer: options.forcePlayer,
        forceType: options.forceType,
        forceSource: options.forceSource,
      });
    } else if (options.playbackMode) {
      // Mode-only change, trigger reload
      const container = this.container;
      if (container) {
        this.detach();
        await this.attach(container);
      }
    }
  }

  /**
   * Get metadata update payload for external consumers.
   * Combines current state into a single metadata object.
   */
  getMetadataPayload(): PlayerControllerEvents["metadataUpdate"] {
    const video = this.videoElement;
    const bufferedAheadMs =
      video && video.buffered.length > 0
        ? (video.buffered.end(video.buffered.length - 1) - video.currentTime) * 1000
        : 0;

    return {
      currentTime: this.getEffectiveCurrentTime(),
      duration: this.getEffectiveDuration(),
      bufferedAhead: Math.max(0, bufferedAheadMs),
      qualityScore: this._playbackQuality?.score,
      playerInfo: this._currentPlayerInfo ?? undefined,
      sourceInfo: this._currentSourceInfo ?? undefined,
      isLive: this.isEffectivelyLive(),
      isBuffering: this._isBuffering,
      isPaused: video?.paused ?? true,
      volume: video?.volume ?? 1,
      muted: video?.muted ?? false,
    };
  }

  /**
   * Emit a metadata update event with current state.
   * Useful for periodic telemetry/reporting.
   */
  emitMetadataUpdate(): void {
    this.emit("metadataUpdate", this.getMetadataPayload());
  }

  // ============================================================================
  // Private Methods
  // ============================================================================

  private async resolveEndpoints(): Promise<void> {
    const { endpoints, gatewayUrl, mistUrl, contentId, authToken } = this.config;
    this.endpointResolutionEpoch++;
    const epoch = this.endpointResolutionEpoch;

    // Priority 1: Use pre-resolved endpoints if provided
    if (endpoints?.primary) {
      this.endpointMode = "provided";
      this.endpoints = endpoints;
      this.applyPlaybackAuthToEndpoints();
      this.setMetadataSeed(endpoints.metadata ?? null);
      this.detectThumbnailVttUrl();
      this.detectPreviewUrl();
      await this.hydrateFromSelectedMistEdge(contentId);
      if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
      this.setState("gateway_ready", { gatewayStatus: "ready" });
      return;
    }

    // Priority 2: Direct MistServer resolution (playground/standalone mode)
    if (mistUrl) {
      this.endpointMode = "direct-mist";
      await this.resolveFromMistServer(mistUrl, contentId);
      return;
    }

    // Priority 3: Gateway resolution
    await this.resolveFromGateway(
      gatewayUrl?.trim() || DEFAULT_GATEWAY_URL,
      contentId,
      authToken,
      this.config.viewerProtocol
    );
  }

  /**
   * Resolve endpoints directly from MistServer (bypasses Gateway)
   * Fetches json_{contentId}.js and builds ContentEndpoints from source array
   */
  private async resolveFromMistServer(mistUrl: string, contentId: string): Promise<void> {
    this.endpointMode = "direct-mist";
    const epoch = this.endpointResolutionEpoch;
    this.setState("gateway_loading", { gatewayStatus: "loading" });

    try {
      const data = await this.fetchMistStreamInfo(mistUrl, contentId, "resolveFromMistServer");
      if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;

      if (data.error) {
        throw new Error(data.error);
      }

      const { sources, tracks } = this.applyMistStreamInfo(data, "resolveFromMistServer", mistUrl);

      const effectiveSources = this.streamInfo?.source ?? sources;
      if (effectiveSources.length === 0) {
        this.setState("error", {
          error: "No playback sources support Authorization header transport",
        });
        return;
      }
      const httpSources = effectiveSources.filter((s) => !s.url.startsWith("ws://"));
      const primarySource =
        httpSources.length > 0 ? this.selectBestSource(httpSources) : effectiveSources[0];

      this.endpoints = {
        primary: {
          nodeId: `mist-${contentId}`,
          protocol: this.mapMistTypeToProtocol(primarySource.type),
          url: primarySource.url,
          baseUrl: mistUrl,
          outputs: {},
        },
        fallbacks: [],
      };
      this.applyPlaybackAuthToEndpoints();
      this.setMetadataSeed(null);
      this.detectThumbnailVttUrl();
      this.detectPreviewUrl();

      this.setState("gateway_ready", { gatewayStatus: "ready" });
      this.log(`[resolveFromMistServer] ${sources.length} sources, ${tracks.length} tracks`);
    } catch (error) {
      if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
      const message = error instanceof Error ? error.message : "MistServer resolution failed";
      this.setState("gateway_error", { gatewayStatus: "error", error: message });
      throw error;
    }
  }

  private async fetchMistStreamInfo(
    mistUrl: string,
    contentId: string,
    logScope: string
  ): Promise<MistStreamInfo & Record<string, any>> {
    let baseUrl = mistUrl;
    while (baseUrl.endsWith("/")) baseUrl = baseUrl.slice(0, -1);
    const rawJsonUrl = `${baseUrl}/json_${encodeURIComponent(contentId)}.js?metaeverywhere=1&inclzero=1`;
    const sessionJsonUrl = this.clientSessionId
      ? withQueryParam(rawJsonUrl, "fwsid", this.clientSessionId)
      : rawJsonUrl;
    const authParam = this.playbackAuthQueryParam();
    const jsonUrl = authParam
      ? withPlaybackJWT(sessionJsonUrl, authParam.value, authParam.name)
      : sessionJsonUrl;
    this.log(`[${logScope}] Fetching ${rawJsonUrl}`);

    const response = await fetch(jsonUrl, {
      cache: "no-store",
      headers: this.playbackAuthHeaders(),
    });
    // Player-owned request: cache headers are readable here (unlike HLS.js/native fetches).
    this.bootTracer?.recordOwnedResponse(jsonUrl, response.headers);
    if (!response.ok) {
      throw new MistHttpError(response.status);
    }

    let text = await response.text();
    const jsonpMatch = text.match(/^[^(]+\(([\s\S]*)\);?$/);
    if (jsonpMatch) {
      text = jsonpMatch[1];
    }
    return JSON.parse(text);
  }

  private applyMistStreamInfo(
    data: MistStreamInfo & Record<string, any>,
    logScope: string,
    mistBaseUrl: string
  ): { sources: StreamSource[]; tracks: StreamTrack[] } {
    const mistDatachannelsRaw = data?.capa?.datachannels;
    const mistDatachannels =
      mistDatachannelsRaw === undefined ? undefined : Boolean(mistDatachannelsRaw);
    this.log(
      `[${logScope}] capa.datachannels=${String(mistDatachannelsRaw)} normalized=${String(mistDatachannels)}`
    );
    const observedSources: StreamSource[] = Array.isArray(data.source)
      ? (normalizeMistSourceUrls(
          (data.source as MistStreamSource[]).map((s) => ({
            ...s,
            mistDatachannels,
          })),
          mistBaseUrl
        ) ?? [])
      : [];
    const sources = this.selectPlaybackSources(observedSources);
    if (sources.length === 0) {
      throw new Error("No sources available from MistServer");
    }

    let tracks: StreamTrack[] = [];
    if (data.meta?.tracks && typeof data.meta.tracks === "object") {
      tracks = this.parseMistTracks(data.meta.tracks);
      this.mistTracks = tracks.length > 0 ? tracks : null;
      this.log(`[${logScope}] Parsed ${tracks.length} tracks from MistServer`);
    }
    if (tracks.length === 0) {
      tracks = [{ type: "video", codec: "H264", codecstring: "avc1.42E01E" }];
    }

    this.streamInfo = this.applyPlaybackAuthToStreamInfo({
      source: sources,
      meta: { tracks },
      type: data.type === "vod" ? "vod" : "live",
    });

    return { sources, tracks };
  }

  // Foghorn selects the serving Mist node. Mist remains authoritative for the
  // protocols that node actually exposes; a protocol pin is a player-side filter.
  private selectPlaybackSources(observed: StreamSource[]): StreamSource[] {
    const required = this.config.viewerProtocol;
    const selected = required
      ? observed.filter((source) => {
          const canonicalRequired = canonicalViewerProtocol(required);
          const available = canonicalViewerProtocol(this.mapMistTypeToProtocol(source.type));
          return (
            available === canonicalRequired || (canonicalRequired === "mkv" && available === "webm")
          );
        })
      : observed;
    const enriched = selected.map((source) => {
      const previous = this.streamInfo?.source.find((item) => item.type === source.type);
      return source.mistDatachannels === undefined && previous?.mistDatachannels !== undefined
        ? { ...source, mistDatachannels: previous.mistDatachannels }
        : source;
    });
    if (enriched.length > 0 || this.endpointMode === "direct-mist") return enriched;
    return this.endpoints ? (this.buildStreamInfo(this.endpoints)?.source ?? []) : [];
  }

  /**
   * Map MistServer type to protocol identifier
   */
  private mapMistTypeToProtocol(mistType: string): string {
    // WebCodecs raw streams - check BEFORE generic ws/ catch-all
    if (mistType === "ws/video/raw") return "RAW_WS";
    if (mistType === "wss/video/raw") return "RAW_WS";
    // Annex B H264 over WebSocket (video-only, uses same 12-byte header as raw)
    if (mistType === "ws/video/h264") return "H264_WS";
    if (mistType === "wss/video/h264") return "H264_WS";
    // WebM over WebSocket - check BEFORE generic ws/ catch-all
    if (mistType === "ws/video/webm") return "MEWS_WEBM";
    if (mistType === "wss/video/webm") return "MEWS_WEBM";
    // MEWS MP4 over WebSocket - catch remaining ws/* types (defaults to mp4)
    if (mistType.startsWith("ws/")) return "MEWS";
    if (mistType.startsWith("wss/")) return "MEWS";
    if (mistType.includes("webrtc")) return "MIST_WEBRTC";
    if (mistType.includes("mpegurl") || mistType.includes("m3u8")) return "HLS";
    if (mistType.includes("dash") || mistType.includes("mpd")) return "DASH";
    if (mistType.includes("whep")) return "WHEP";
    if (mistType.includes("mp4")) return "MP4";
    if (mistType.includes("webm")) return "WEBM";
    return mistType;
  }

  /**
   * Select best source based on protocol priority
   */
  private selectBestSource(sources: Array<{ url: string; type: string }>): {
    url: string;
    type: string;
  } {
    const priority: Record<string, number> = {
      HLS: 1,
      DASH: 2,
      MP4: 3,
      WEBM: 4,
      WHEP: 5,
      MIST_WEBRTC: 6,
      MEWS: 99,
    };
    return sources.sort((a, b) => {
      const pa = priority[this.mapMistTypeToProtocol(a.type)] ?? 50;
      const pb = priority[this.mapMistTypeToProtocol(b.type)] ?? 50;
      return pa - pb;
    })[0];
  }

  /**
   * Resolve endpoints from Gateway GraphQL API
   */
  private async resolveFromGateway(
    gatewayUrl: string,
    contentId: string,
    authToken?: string,
    protocol?: ViewerProtocol
  ): Promise<void> {
    this.endpointMode = "gateway";
    const epoch = this.endpointResolutionEpoch;
    this.setState("gateway_loading", { gatewayStatus: "loading" });

    const gatewayClient = new GatewayClient({
      gatewayUrl,
      contentId,
      authToken,
      playbackAuth: this.config.playbackAuth,
      protocol,
    });
    this.gatewayClient = gatewayClient;
    const isCurrent = () =>
      !this.isDestroyed &&
      this.endpointResolutionEpoch === epoch &&
      this.gatewayClient === gatewayClient;

    // Subscribe to status changes
    const unsub = gatewayClient.on("statusChange", ({ status, error }) => {
      if (!isCurrent()) return;
      if (status === "error") {
        this.setState("gateway_error", { gatewayStatus: status, error });
      }
    });
    this.cleanupFns.push(unsub);
    // The resolve stays pending, and the state stays gateway_loading, while
    // the gateway reports the stream as starting.
    this.cleanupFns.push(
      gatewayClient.on("streamStarting", ({ retryAfterMs }) => {
        if (isCurrent())
          this.log(`[resolveFromGateway] Stream is starting, re-resolving in ${retryAfterMs}ms`);
      })
    );
    this.cleanupFns.push(() => {
      gatewayClient.destroy();
      if (this.gatewayClient === gatewayClient) this.gatewayClient = null;
    });

    try {
      const endpoints = await gatewayClient.resolve();
      if (!isCurrent()) return;
      this.endpoints = endpoints;
      this.streamStateClient?.destroy();
      this.streamStateClient = null;
      this.streamInfo = null;
      this.mistTracks = null;
      // Split the GraphQL resolve from Mist hydration in the boot waterfall.
      this.bootTracer?.mark("gateway_resolved");
      this.applyPlaybackAuthToEndpoints();
      this.setMetadataSeed(this.endpoints?.metadata ?? null);
      // Spin up Chandler-tier sprite + poster URLs as soon as metadata is known, so cold streams
      // (Mist not yet ingesting) still get a loading poster even if Mist hydration fails below.
      this.detectThumbnailVttUrl();
      this.detectPreviewUrl();
      await this.hydrateFromSelectedMistEdge(contentId);
      if (!isCurrent()) return;
      this.setState("gateway_ready", { gatewayStatus: "ready" });
    } catch (error) {
      if (!isCurrent()) return;
      const message = error instanceof Error ? error.message : "Gateway resolution failed";
      this.setState("gateway_error", { gatewayStatus: "error", error: message });
      throw error;
    }
  }

  private getSelectedMistBaseUrl(): string | undefined {
    const explicitBaseUrl = this.endpoints?.primary?.baseUrl || this.config.mistUrl;
    if (explicitBaseUrl) return explicitBaseUrl;

    const endpointUrl = this.endpoints?.primary?.url;
    if (!endpointUrl) return undefined;

    try {
      return new URL(endpointUrl).origin;
    } catch {
      return undefined;
    }
  }

  private getMistStreamName(fallbackContentId: string = this.config.contentId): string {
    return this.getMetadata()?.contentId || fallbackContentId;
  }

  private async hydrateFromSelectedMistEdge(contentId: string): Promise<void> {
    const selectedEndpoints = this.endpoints;
    const epoch = this.endpointResolutionEpoch;
    const mistBaseUrl = this.getSelectedMistBaseUrl();
    this.clearSelectedEdgeMistRetry();
    this.selectedEdgeMist = "unknown";
    if (!mistBaseUrl) return;

    const streamName = this.getMistStreamName(contentId);
    const candidates = streamName === contentId ? [streamName] : [streamName, contentId];
    const isCurrent = () =>
      !this.isDestroyed &&
      this.endpointResolutionEpoch === epoch &&
      this.endpoints === selectedEndpoints;

    let outcome: Exclude<SelectedEdgeMist, "unknown"> = "no-mist";
    for (const candidate of candidates) {
      const lookup = await this.lookUpMistStream(mistBaseUrl, candidate, "resolveFromGateway");
      if (!isCurrent()) return;
      if (lookup.kind === "info") {
        this.adoptSelectedEdgeMistInfo(lookup.data, "resolveFromGateway", mistBaseUrl, candidate);
        this.selectedEdgeMist = this.endpointMode === "provided" ? "mist" : "unknown";
        return;
      }
      if (MIST_LOOKUP_RANK[lookup.kind] > MIST_LOOKUP_RANK[outcome]) outcome = lookup.kind;
      if (outcome === "mist") break;
    }

    this.log(`[resolveFromGateway] Mist edge source discovery: ${outcome}`);
    if (this.endpointMode !== "provided") return;
    // A baseUrl names a Mist edge, so a transport failure there is left to the
    // stream-state client's own reconnects.
    if (outcome === "unreachable" && selectedEndpoints?.primary?.baseUrl) return;
    this.selectedEdgeMist = outcome;
    if (outcome === "unreachable") {
      this.scheduleSelectedEdgeMistRetry(mistBaseUrl, candidates, isCurrent);
    }
  }

  /** Take the selected edge's Mist sources, tracks, sprite and preview for this content. */
  private adoptSelectedEdgeMistInfo(
    data: MistJsonReply,
    logScope: string,
    mistBaseUrl: string,
    streamName: string
  ): void {
    const { sources, tracks } = this.applyMistStreamInfo(data, logScope, mistBaseUrl);
    this.detectThumbnailVttUrl();
    this.detectPreviewUrl();
    this.log(
      `[${logScope}] Mist edge supplied ${sources.length} sources, ${tracks.length} tracks for ${streamName}`
    );
  }

  /**
   * Classify one json_<name>.js lookup. Only a 404 or a 200 that is not Mist JSON
   * rules Mist out; transport errors and other HTTP failures are retried.
   */
  private async lookUpMistStream(
    mistBaseUrl: string,
    streamName: string,
    logScope: string
  ): Promise<
    { kind: "info"; data: MistJsonReply } | { kind: Exclude<SelectedEdgeMist, "unknown"> }
  > {
    let data: MistJsonReply | null;
    try {
      data = await this.fetchMistStreamInfo(mistBaseUrl, streamName, logScope);
    } catch (error) {
      if (error instanceof MistHttpError) {
        return { kind: error.status === 404 ? "no-mist" : "unreachable" };
      }
      return { kind: error instanceof SyntaxError ? "no-mist" : "unreachable" };
    }
    if (!data || typeof data !== "object") return { kind: "no-mist" };
    const reply = data;
    if (typeof reply.error === "string") {
      // Mist answers an unknown or unconfigured name with this generic failure;
      // a known stream reports its status ("Stream is offline", "...booting").
      return { kind: /could not retrieve stream/i.test(reply.error) ? "stream-absent" : "mist" };
    }
    return Array.isArray(reply.source) ? { kind: "info", data: reply } : { kind: "no-mist" };
  }

  private scheduleSelectedEdgeMistRetry(
    mistBaseUrl: string,
    candidates: string[],
    isCurrent: () => boolean,
    attempt = 0
  ): void {
    const delay = Math.min(
      PlayerController.MIST_LOOKUP_RETRY_MIN_MS * 2 ** attempt,
      PlayerController.MIST_LOOKUP_RETRY_MAX_MS
    );
    this.selectedEdgeMistRetryTimer = setTimeout(async () => {
      this.selectedEdgeMistRetryTimer = null;
      if (!isCurrent()) return;
      let outcome: Exclude<SelectedEdgeMist, "unknown"> = "no-mist";
      for (const candidate of candidates) {
        const lookup = await this.lookUpMistStream(mistBaseUrl, candidate, "mistLookupRetry");
        if (!isCurrent()) return;
        if (lookup.kind === "info") {
          try {
            this.adoptSelectedEdgeMistInfo(lookup.data, "mistLookupRetry", mistBaseUrl, candidate);
          } catch (error) {
            // The caller's endpoints keep playing; stream-state polling still follows Mist.
            this.log(
              `[mistLookupRetry] Mist edge sources not applied: ${error instanceof Error ? error.message : String(error)}`
            );
          }
          outcome = "mist";
          break;
        }
        if (MIST_LOOKUP_RANK[lookup.kind] > MIST_LOOKUP_RANK[outcome]) outcome = lookup.kind;
        if (outcome === "mist") break;
      }
      this.selectedEdgeMist = outcome;
      if (outcome === "unreachable") {
        this.scheduleSelectedEdgeMistRetry(mistBaseUrl, candidates, isCurrent, attempt + 1);
        return;
      }
      if (outcome !== "mist") return;
      this.log("[mistLookupRetry] Mist edge answered, starting stream-state polling");
      if (!this.streamStateClient) this.startStreamStatePolling();
      if (this.videoElement && !this.metaTrackManager) this.initializeMetaTrackManager();
    }, delay);
  }

  private clearSelectedEdgeMistRetry(): void {
    if (this.selectedEdgeMistRetryTimer) {
      clearTimeout(this.selectedEdgeMistRetryTimer);
      this.selectedEdgeMistRetryTimer = null;
    }
  }

  /** Whether the selected edge ruled out Mist state and metadata for this content. */
  private selectedEdgeLacksMistStream(): boolean {
    return (
      this.selectedEdgeMist === "no-mist" ||
      this.selectedEdgeMist === "stream-absent" ||
      this.selectedEdgeMist === "unreachable"
    );
  }

  private startStreamStatePolling(): void {
    if (this.selectedEdgeLacksMistStream()) return;

    const { contentId, mistUrl } = this.config;
    const contentType = this.getResolvedContentType();

    // Only poll for live-like content. DVR should only poll while recording.
    // If contentType is unknown but mistUrl is provided, still poll so we can
    // detect when a stream comes online and initialize playback.
    if (contentType == null) {
      if (!mistUrl && this.selectedEdgeMist !== "mist") return;
    } else if (contentType !== "live" && contentType !== "dvr") {
      return;
    }
    if (contentType === "dvr") {
      const dvrStatus = this.getMetadata()?.dvrStatus;
      if (dvrStatus && dvrStatus !== "recording") return;
    }

    // Use endpoint baseUrl if available, otherwise fall back to config.mistUrl
    // This allows polling to start even when initial endpoint resolution failed
    const mistBaseUrl = this.getSelectedMistBaseUrl() || mistUrl;
    if (!mistBaseUrl) return;

    const streamName = this.getMistStreamName(contentId);

    // Browser WebSocket cannot attach Authorization headers; header-mode
    // playback auth uses HTTP polling for Mist JSON state.
    const playbackHeaders = this.playbackAuthHeaders();
    const useWebSocket = this.isEffectivelyLive() && !playbackHeaders;
    const pollInterval = this.isEffectivelyLive() ? 3000 : 5000;

    this.streamStateClient = new StreamStateClient({
      mistBaseUrl,
      streamName,
      useWebSocket,
      pollInterval,
      headers: playbackHeaders,
      sessionParam: () =>
        this.clientSessionId ? { name: "fwsid", value: this.clientSessionId } : null,
      authParam: () => this.playbackAuthQueryParam(),
    });
    const pollingClient = this.streamStateClient;
    const epoch = this.endpointResolutionEpoch;

    // Subscribe to state changes
    const unsubState = this.streamStateClient.on("stateChange", ({ state }) => {
      if (
        this.isDestroyed ||
        this.endpointResolutionEpoch !== epoch ||
        this.streamStateClient !== pollingClient
      )
        return;
      const wasOnline = this._prevStreamIsOnline;
      const isNowOnline = state.isOnline;

      this.streamState = state;
      this._prevStreamIsOnline = isNowOnline;

      if (state.streamInfo?.source && Array.isArray(state.streamInfo.source) && this.streamInfo) {
        const normalizedSources = normalizeMistSourceUrls(
          state.streamInfo.source as StreamSource[],
          mistBaseUrl
        ) as StreamSource[];
        this.streamInfo.source = this.applyPlaybackAuthToStreamInfo({
          ...this.streamInfo,
          source: this.selectPlaybackSources(normalizedSources),
        })!.source;
      }

      // Update track metadata if MistServer provides better data
      // This handles cold-start: Gateway gives fallback codecs, MistServer gives real ones
      if (state.streamInfo?.meta?.tracks && this.streamInfo) {
        const mistTracks = this.parseMistTracks(state.streamInfo.meta.tracks);
        if (mistTracks.length > 0) {
          this.mistTracks = mistTracks;
          this.streamInfo.meta.tracks = mistTracks;
          this.log(`[stateChange] Updated ${mistTracks.length} tracks from MistServer`);

          // Live in-band subtitle tracks can appear after attach. A pending
          // caption request remains desired state until one becomes selectable.
          this.applyRequestedSubtitleSelection();

          this.emit("tracksChange", {
            textTracks: this.getTextTracks(),
            audioTracks: this.getAudioTracks(),
          });

          // Recalculate seeking state with new track data — video events may not
          // fire if the video is stalled, so we must trigger this explicitly
          this.updateSeekingState();
          this.detectThumbnailVttUrl();
          this.detectPreviewUrl();
        }
      }

      // Merge Mist metadata into the unified metadata surface
      this.refreshMergedMetadata();

      this.emit("streamStateChange", { state });

      // Auto-play when stream transitions from offline to online. Cold live
      // starts can already have a selected edge while the media source is still
      // booting, so a plain video.play() is not enough; the original attach may
      // have failed before a usable manifest/source existed.
      if (wasOnline === false && isNowOnline === true && this.isEffectivelyLive()) {
        // Clear any stale UI error from the offline phase, including errors that
        // were emitted directly (outside setPassiveError) and only exist in wrapper state.
        this.clearError();
        this.emit("errorCleared", undefined as never);
        void this.recoverPlaybackAfterOnlineTransition(state.streamInfo);
      } else if (
        isNowOnline === true &&
        this.isEffectivelyLive() &&
        this.videoElement?.paused &&
        !this._hasPlaybackStarted
      ) {
        void this.attemptConfiguredAutoplay(this.videoElement, "online poll", 3000);
      }
    });
    this.cleanupFns.push(unsubState);
    this.cleanupFns.push(() => {
      pollingClient.destroy();
      if (this.streamStateClient === pollingClient) this.streamStateClient = null;
    });

    this.streamStateClient.start();
  }

  private async recoverPlaybackAfterOnlineTransition(
    streamInfo: MistStreamInfo | undefined
  ): Promise<void> {
    if (!this.container) return;
    const epoch = this.endpointResolutionEpoch;

    // Stream came online. If the viewer never reached first frame, this is the
    // real boot — re-anchor a fresh trace at wake so the offline wait doesn't
    // inflate TTFF, regardless of whether we fresh-attach or resume below. A
    // mid-playback blip (playback already started) keeps its finished trace.
    // cancel() disables the old tracer's video-frame callback so it can't
    // finalize with the polluted offline-anchored timing.
    if (!this._hasPlaybackStarted) {
      this.bootTracer?.cancel();
      this.bootTracer = this.createBootTracer();
    }

    if (this._initializePlayerInFlight) {
      this.log("Stream came online while player initialization is in flight; waiting");
      try {
        await this._initializePlayerInFlight;
      } catch {}
      if (!this.container || this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
      if (this.currentPlayer && this.videoElement && this.state !== "error") {
        this.bootTracer?.attachVideo(this.videoElement);
        await this.attemptConfiguredAutoplay(this.videoElement, "online transition", 0);
        return;
      }
    }

    const mediaElementFailed = this.videoElement
      ? this.isMediaElementInTerminalError(this.videoElement)
      : false;
    const needsFreshAttach =
      !this.videoElement ||
      !this.currentPlayer ||
      this.state === "error" ||
      this.state === "gateway_error" ||
      this.state === "no_endpoint" ||
      mediaElementFailed;

    if (needsFreshAttach) {
      this.log(
        mediaElementFailed
          ? "Stream came online after media element error, refreshing player attach"
          : "Stream came online, refreshing player attach from Mist state"
      );
      if (
        streamInfo &&
        ((this.endpointMode !== "direct-mist" && this.endpoints?.primary) ||
          (Array.isArray(streamInfo.source) && streamInfo.source.length > 0))
      ) {
        await this.initializeLateFromStreamState(streamInfo);
        return;
      }
      await this.retry();
      return;
    }

    this.log("Stream came online, resuming playback");
    const video = this.videoElement;
    if (!video) return;

    // Resuming an already-attached player: the fresh recovery tracer must watch
    // this video for first frame, else it would later emit a spurious abandoned.
    this.bootTracer?.attachVideo(video);

    if (await this.attemptConfiguredAutoplay(video, "online transition", 0)) {
      return;
    }

    try {
      await this.currentPlayer?.play?.();
    } catch (e) {
      this.log(`Play on online transition failed: ${e}`);
    }
  }

  private isMediaElementInTerminalError(video: HTMLVideoElement): boolean {
    const networkNoSource =
      typeof HTMLMediaElement !== "undefined" ? HTMLMediaElement.NETWORK_NO_SOURCE : 3;
    return Boolean(video.error) || video.networkState === networkNoSource;
  }

  private async attemptConfiguredAutoplay(
    video: HTMLVideoElement,
    reason: string,
    throttleMs: number = 1000
  ): Promise<boolean> {
    const skipReasons: string[] = [];
    if (this.config.autoplay === false) skipReasons.push("autoplay=false");
    if (this._hasPlaybackStarted) skipReasons.push("hasPlaybackStarted=true");
    if (!video.paused) skipReasons.push("video.paused=false");
    if (skipReasons.length > 0) {
      this.log(
        `[autoplay:${reason}] skipped ${skipReasons.join(",")} ${this.describeAutoplayContext(video)}`
      );
      return false;
    }
    if (this._autoplayAttemptInFlight) {
      this.log(`[autoplay:${reason}] skipped inFlight=true ${this.describeAutoplayContext(video)}`);
      return true;
    }

    const now = Date.now();
    if (throttleMs > 0 && now - this._lastAutoplayAttemptAt < throttleMs) {
      const retryInMs = throttleMs - (now - this._lastAutoplayAttemptAt);
      this.log(
        `[autoplay:${reason}] skipped throttled=${now - this._lastAutoplayAttemptAt}ms ${this.describeAutoplayContext(video)}`
      );
      this.scheduleDeferredAutoplayRetry(video, reason, retryInMs);
      return true;
    }

    this._autoplayAttemptInFlight = true;
    this._lastAutoplayAttemptAt = now;
    try {
      let lastFailureName: string | undefined;
      let lastFailureMessage: string | undefined;
      this.log(`[autoplay:${reason}] attempt start ${this.describeAutoplayContext(video)}`);
      const result = await attemptAutoplay(video, {
        play: () => {
          if (this.currentPlayer?.play) return this.currentPlayer.play();
          return video.play();
        },
        onAttemptFailed: ({ stage, error }) => {
          const details = this.getErrorDetails(error);
          lastFailureName = details.name;
          lastFailureMessage = details.message;
          this.log(
            `[autoplay:${reason}] ${stage} play rejected ${this.describeError(error)} ${this.describeAutoplayContext(video)}`
          );
        },
        onMutedFallback: () => {
          this.log(
            `[autoplay:${reason}] succeeded with muted fallback ${this.describeAutoplayContext(video)}`
          );
          this.emit("muteChange", { muted: true });
          this.emit("volumeChange", { volume: video.volume, muted: true });
        },
        onFailed: ({ error }) => {
          const details = this.getErrorDetails(error);
          lastFailureName = details.name;
          lastFailureMessage = details.message;
          this.log(
            `[autoplay:${reason}] failed; awaiting user interaction ${this.describeError(error)} ${this.describeAutoplayContext(video)}`
          );
        },
      });
      this.mistReporter?.setAutoplayStatus(result);
      if (result === "failed") {
        this.armAutoplayActivationRecovery(video, reason);
      } else {
        this.clearAutoplayActivationRecovery();
        this.clearDeferredAutoplayRetry();
      }
      this.emit("autoplayResult", {
        status: result,
        reason,
        errorName: lastFailureName,
        errorMessage: lastFailureMessage,
      });
      return result !== "failed";
    } finally {
      this._autoplayAttemptInFlight = false;
    }
  }

  private getErrorDetails(error: unknown): { name: string; message: string } {
    if (error instanceof Error) {
      return {
        name: error.name || error.constructor.name || "Error",
        message: error.message || String(error),
      };
    }
    if (error && typeof error === "object") {
      const record = error as Record<string, unknown>;
      return {
        name: String(record.name ?? record.code ?? "UnknownError"),
        message: String(record.message ?? error),
      };
    }
    return { name: typeof error, message: String(error) };
  }

  private describeError(error: unknown): string {
    const details = this.getErrorDetails(error);
    return `error=${details.name}:${details.message}`;
  }

  private describeAutoplayContext(video: HTMLVideoElement): string {
    const player = this._currentPlayerInfo?.shortname ?? this.currentPlayer?.capability?.shortname;
    const source = this._currentSourceInfo?.type;
    const streamStatus = this.streamState?.status;
    const online = this.streamState?.isOnline;
    const readyState = video.readyState;
    const networkState = video.networkState;
    const currentSrc = video.currentSrc || video.src || "";
    return [
      `player=${player ?? "unknown"}`,
      `source=${source ?? "unknown"}`,
      `state=${this.state}`,
      `stream=${streamStatus ?? "unknown"}`,
      `online=${String(online)}`,
      `paused=${String(video.paused)}`,
      `muted=${String(video.muted)}`,
      `volume=${video.volume}`,
      `readyState=${readyState}`,
      `networkState=${networkState}`,
      `currentSrc=${currentSrc ? currentSrc.slice(0, 120) : "none"}`,
    ].join(" ");
  }

  private scheduleDeferredAutoplayRetry(
    video: HTMLVideoElement,
    reason: string,
    retryInMs: number
  ): void {
    this.clearDeferredAutoplayRetry();
    this._deferredAutoplayTimer = setTimeout(
      () => {
        this._deferredAutoplayTimer = null;
        if (this.isDestroyed || this.videoElement !== video || !video.paused) return;
        void this.attemptConfiguredAutoplay(video, `${reason} deferred`, 0);
      },
      Math.max(0, retryInMs)
    );
  }

  private clearDeferredAutoplayRetry(): void {
    if (this._deferredAutoplayTimer) {
      clearTimeout(this._deferredAutoplayTimer);
      this._deferredAutoplayTimer = null;
    }
  }

  private armAutoplayActivationRecovery(video: HTMLVideoElement, reason: string): void {
    if (this.config.autoplay === false) return;
    if (this._autoplayActivationCleanup && this._autoplayActivationVideo === video) return;
    this.clearAutoplayActivationRecovery();

    const doc = video.ownerDocument ?? globalThis.document;
    if (!doc?.addEventListener) return;

    const retry = () => {
      this.clearAutoplayActivationRecovery();
      if (this.isDestroyed || this.videoElement !== video || !video.paused) return;
      this.log(
        `[autoplay:${reason}] retrying after user activation ${this.describeAutoplayContext(video)}`
      );
      this.play().catch((error) => {
        this.log(
          `[autoplay:${reason}] user activation retry failed ${this.describeError(error)} ${this.describeAutoplayContext(video)}`
        );
        this.armAutoplayActivationRecovery(video, reason);
      });
    };
    const options: AddEventListenerOptions = { capture: true };
    doc.addEventListener("pointerdown", retry, options);
    doc.addEventListener("keydown", retry, options);
    doc.addEventListener("touchstart", retry, options);
    this._autoplayActivationVideo = video;
    this._autoplayActivationCleanup = () => {
      doc.removeEventListener("pointerdown", retry, options);
      doc.removeEventListener("keydown", retry, options);
      doc.removeEventListener("touchstart", retry, options);
      this._autoplayActivationVideo = null;
      this._autoplayActivationCleanup = null;
    };
    this.log(
      `[autoplay:${reason}] armed user activation retry ${this.describeAutoplayContext(video)}`
    );
  }

  private clearAutoplayActivationRecovery(): void {
    this._autoplayActivationCleanup?.();
  }

  /**
   * Initialize player late when stream comes online after initial attach failed.
   * Uses MistStreamInfo from stream state polling instead of re-fetching.
   */
  private async initializeLateFromStreamState(
    streamInfo: MistStreamInfo | undefined
  ): Promise<void> {
    const epoch = this.endpointResolutionEpoch;
    const endpoints = this.endpoints;
    const isCurrent = () =>
      !this.isDestroyed && this.endpointResolutionEpoch === epoch && this.endpoints === endpoints;
    const observed = Array.isArray(streamInfo?.source) ? streamInfo.source : [];
    if (!streamInfo || (observed.length === 0 && this.endpointMode === "direct-mist")) {
      this.log("[initializeLateFromStreamState] No sources in stream info");
      return;
    }

    const mistUrl = this.getSelectedMistBaseUrl();
    if (!this.container || !mistUrl) {
      this.log("[initializeLateFromStreamState] Missing container or Mist base URL");
      return;
    }

    try {
      try {
        this.cleanupMediaAttach();
        await this.playerManager.destroy();
      } catch {
        // Ignore stale player cleanup failures during cold-start recovery.
      }
      if (!isCurrent() || !this.container) return;
      this.container.innerHTML = "";
      this.videoElement = null;
      this.currentPlayer = null;

      const observedSources =
        normalizeMistSourceUrls(observed as StreamSource[], mistUrl) ??
        (observed as StreamSource[]);
      const sources = this.selectPlaybackSources(observedSources);
      const contentId = this.config.contentId;

      let tracks: StreamTrack[] = [];
      if (streamInfo.meta?.tracks && typeof streamInfo.meta.tracks === "object") {
        tracks = this.parseMistTracks(streamInfo.meta.tracks);
        this.mistTracks = tracks.length > 0 ? tracks : null;
        this.log(`[initializeLateFromStreamState] Parsed ${tracks.length} tracks`);
      }
      if (tracks.length === 0) {
        tracks = [{ type: "video", codec: "H264", codecstring: "avc1.42E01E" }];
      }

      this.streamInfo = this.applyPlaybackAuthToStreamInfo({
        source: sources,
        meta: { tracks },
        type: streamInfo.type === "vod" ? "vod" : "live",
      });

      if (this.endpointMode === "direct-mist" && sources.length > 0) {
        const httpSources = sources.filter((s) => !s.url.startsWith("ws://"));
        const primarySource =
          httpSources.length > 0 ? this.selectBestSource(httpSources) : sources[0];
        this.endpoints = {
          primary: {
            nodeId: `mist-${contentId}`,
            protocol: this.mapMistTypeToProtocol(primarySource.type),
            url: primarySource.url,
            baseUrl: mistUrl,
            outputs: {},
          },
          fallbacks: [],
        };
      }
      this.applyPlaybackAuthToEndpoints();
      this.setMetadataSeed(this.endpoints?.metadata ?? null);
      this.detectThumbnailVttUrl();
      this.detectPreviewUrl();

      this.setState("gateway_ready", { gatewayStatus: "ready" });
      this.log(
        `[initializeLateFromStreamState] ${sources.length} sources, ${tracks.length} tracks`
      );

      if (!this.streamInfo || this.streamInfo.source.length === 0) {
        this.setState("error", { error: "No playable sources found" });
        this.bootTracer?.finalize("error");
        return;
      }

      await this.initializePlayer();
      this.log("[initializeLateFromStreamState] Player initialized successfully");
    } catch (error) {
      if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
      const message = error instanceof Error ? error.message : "Late initialization failed";
      this.log(`[initializeLateFromStreamState] Failed: ${message}`);
      this.setState("error", { error: message });
      this.bootTracer?.recordError(message);
      this.bootTracer?.finalize("error");
    }
  }

  private buildStreamInfo(endpoints: ContentEndpoints): StreamInfo | null {
    // Delegate to standalone exported function
    const info = buildStreamInfoFromEndpoints(endpoints, this.config.contentId);

    // If we have tracks from direct MistServer resolution, use those instead
    // (they have accurate codecstring and init data for proper codec detection)
    if (info && this.mistTracks && this.mistTracks.length > 0) {
      info.meta.tracks = this.mistTracks;
      this.log(`[buildStreamInfo] Using ${this.mistTracks.length} tracks from MistServer`);
    }

    return this.applyPlaybackAuthToStreamInfo(info);
  }

  /**
   * Parse MistServer track metadata from the tracks object.
   * MistServer returns tracks as a Record keyed by track name (e.g., "video_H264_800x600_25fps_1").
   * This converts to our StreamTrack[] format with codecstring and init data.
   */
  private parseMistTracks(tracksObj: Record<string, unknown>): StreamTrack[] {
    const tracks: StreamTrack[] = [];
    for (const [trackKey, trackData] of Object.entries(tracksObj)) {
      const t = trackData as Record<string, unknown>;
      const trackType = t.type as string;
      if (trackType === "video" || trackType === "audio" || trackType === "meta") {
        tracks.push({
          type: trackType,
          codec: t.codec as string,
          id: t.idx !== undefined ? String(t.idx) : /^\d+$/.test(trackKey) ? trackKey : undefined,
          codecstring: t.codecstring as string | undefined,
          init: t.init as string | undefined,
          h264_profile: t.h264_profile as string | undefined,
          h264_level: t.h264_level as string | undefined,
          idx: t.idx as number | undefined,
          width: t.width as number | undefined,
          height: t.height as number | undefined,
          fpks: t.fpks as number | undefined,
          bps: t.bps as number | undefined,
          bframes: t.bframes as boolean | number | undefined,
          hasBFrames: t.hasBFrames as boolean | undefined,
          hasBframes: t.hasBframes as boolean | undefined,
          channels: t.channels as number | undefined,
          rate: t.rate as number | undefined,
          size: t.size as number | undefined,
          lang: t.lang as string | undefined,
          firstms: t.firstms as number | undefined,
          lastms: t.lastms as number | undefined,
        });
      }
    }
    return tracks;
  }

  /**
   * Detect thumbnail VTT URL with tiered Mist→Chandler fallback.
   *
   * Source priority:
   *   1. Mist `thumbvtt` track (live push mode) — freshest, only when streamInfo has the track
   *   2. Chandler `sprite.vtt` from `endpoints.metadata.thumbnailAssets` — works for cold streams
   *      and persists post-defrost
   *
   * Also captures the Chandler asset URLs (poster, sprite, vtt) so the loading-state
   * overlay can fall through tiers without a sprite-cue dependency.
   */
  private detectThumbnailVttUrl(): void {
    // Capture Chandler asset URLs once metadata is known (used by the loading-poster overlay).
    const metaAssets = this.endpoints?.metadata?.thumbnailAssets ?? this.metadata?.thumbnailAssets;
    if (metaAssets && this._thumbnailAssets?.assetKey !== metaAssets.assetKey) {
      this._thumbnailAssets = metaAssets;
    }

    const tracks = this.streamInfo?.meta?.tracks;
    const thumbVttTrack = tracks?.find((t) => t.codec === "thumbvtt");

    let vttUrl: string | undefined;
    let baseUrl: string | undefined;
    let supportsPush = false;

    if (thumbVttTrack && thumbVttTrack.idx !== undefined) {
      const mistBaseUrl = this.getSelectedMistBaseUrl();
      if (mistBaseUrl) {
        const streamName = this.getMistStreamName();
        vttUrl = `${mistBaseUrl.replace(/\/$/, "")}/${streamName}.thumbvtt?track=${thumbVttTrack.idx}`;
        baseUrl = mistBaseUrl.replace(/\/$/, "");
        supportsPush = true;
      }
    } else if (metaAssets?.spriteVttUrl) {
      vttUrl = metaAssets.spriteVttUrl;
      baseUrl = metaAssets.spriteVttUrl.substring(0, metaAssets.spriteVttUrl.lastIndexOf("/"));
    }

    if (!vttUrl || !baseUrl) {
      // No sprite source — still emit a loading-poster snapshot so the overlay can use
      // the Chandler poster or Mist preview alone.
      this.emitLoadingPosterChange();
      return;
    }
    if (vttUrl === this._thumbnailVttUrl && this.thumbnailSpriteManager) {
      this.emitLoadingPosterChange();
      return;
    }
    this._thumbnailVttUrl = vttUrl;
    this.log(`[detectThumbnailVttUrl] Found thumbnail VTT: ${vttUrl}`);

    this.thumbnailSpriteManager?.destroy();
    this.thumbnailSpriteManager = new ThumbnailSpriteManager({
      vttUrl,
      baseUrl,
      isLive: this.isEffectivelyLive(),
      supportsPush,
      onCuesChange: (cues) => {
        this._rawThumbnailCues = cues;
        const normalized = this.normalizeThumbnailCuesForCurrentRange();
        this._lastThumbnailCueRangeKey = this.getThumbnailCueRangeKey(normalized);
        this.emit("thumbnailCuesChange", { cues: normalized });
        this.emitLoadingPosterChange(true);
      },
      log: (msg) => this.log(msg),
    });
    this.emitLoadingPosterChange();
  }

  /**
   * Detect Mist `lang:"pre"` preview image URL when the JPEG track is present.
   * Stored as a fallback tier in the loading-poster source priority — `config.poster`
   * is the lowest tier and decided in the overlay component, not here.
   */
  private detectPreviewUrl(): void {
    const tracks = this.streamInfo?.meta?.tracks;
    if (!tracks || tracks.length === 0) return;

    const previewTrack = tracks.find((t) => t.codec === "JPEG" && t.lang === "pre");
    if (!previewTrack || previewTrack.idx === undefined) return;

    const mistBaseUrl = this.getSelectedMistBaseUrl();
    if (!mistBaseUrl) return;

    const streamName = this.getMistStreamName();
    const previewUrl = `${mistBaseUrl.replace(/\/$/, "")}/${streamName}.jpg?video=pre`;

    if (previewUrl === this._previewUrl) return;
    this._previewUrl = previewUrl;
    this.log(`[detectPreviewUrl] Found preview image: ${previewUrl}`);
    this.emitLoadingPosterChange();
  }

  private buildLoadingPosterInfo(): LoadingPosterInfo | null {
    const cues = this._rawThumbnailCues;
    const assets = this._thumbnailAssets;

    // Resolve static URL priority chain (single place).
    let staticUrl: string | undefined;
    let staticSource: LoadingPosterInfo["staticSource"];
    if (assets?.posterUrl) {
      staticUrl = assets.posterUrl;
      staticSource = "chandler-poster";
    } else if (this._previewUrl) {
      staticUrl = this._previewUrl;
      staticSource = "mist-preview";
    } else if (this.config.poster) {
      staticUrl = this.config.poster;
      staticSource = "thumbnail-prop";
    }

    // Prefer the live sprite source from cue urls — for Mist push this is a fresh
    // blob URL replaced on every regen; for Chandler poll it's the resolved sprite.jpg.
    // Falls back to the static Chandler URL when no cues have arrived yet.
    const liveSpriteUrl = cues[0]?.url;
    const spriteJpgUrl = liveSpriteUrl ?? assets?.spriteJpgUrl ?? undefined;
    const prerollKey = [
      this.config.contentId,
      this.getMistStreamName(),
      this._thumbnailVttUrl ?? assets?.spriteVttUrl ?? "",
      assets?.assetKey ?? staticUrl ?? "",
    ].join("|");

    const usableCues = cues.filter(
      (c) =>
        c.x !== undefined && c.y !== undefined && c.width !== undefined && c.height !== undefined
    );

    // Default to the static poster when one is available; sprite-tile preroll
    // animation is opt-in via config.animatePreroll.
    if (staticUrl && !this.config.animatePreroll) {
      return {
        mode: "static",
        cues: [],
        columns: 0,
        rows: 0,
        tileWidth: 0,
        tileHeight: 0,
        spriteWidth: 0,
        spriteHeight: 0,
        staticUrl,
        staticSource,
        generation: this._loadingPosterGeneration,
      };
    }

    // Animate path: sprite URL is known.
    if (spriteJpgUrl) {
      if (usableCues.length > 0) {
        const tileWidth = usableCues[0].width ?? 0;
        const tileHeight = usableCues[0].height ?? 0;
        const maxX = usableCues.reduce((m, c) => Math.max(m, c.x ?? 0), 0);
        const maxY = usableCues.reduce((m, c) => Math.max(m, c.y ?? 0), 0);
        const spriteWidth = usableCues.reduce(
          (m, c) => Math.max(m, (c.x ?? 0) + (c.width ?? 0)),
          0
        );
        const spriteHeight = usableCues.reduce(
          (m, c) => Math.max(m, (c.y ?? 0) + (c.height ?? 0)),
          0
        );
        const columns = tileWidth > 0 ? Math.floor(maxX / tileWidth) + 1 : 0;
        const rows = tileHeight > 0 ? Math.floor(maxY / tileHeight) + 1 : 0;
        return {
          mode: "animate",
          geometry: "measured",
          spriteJpgUrl,
          prerollKey,
          cues: usableCues.map((c) => ({
            x: c.x ?? 0,
            y: c.y ?? 0,
            width: c.width ?? 0,
            height: c.height ?? 0,
            startTime: c.startTime,
            endTime: c.endTime,
          })),
          tileWidth,
          tileHeight,
          columns,
          rows,
          spriteWidth,
          spriteHeight,
          staticUrl,
          staticSource,
          generation: this._loadingPosterGeneration,
        };
      }
      // No VTT yet. Keep the unified loading-poster overlay alive, but do not
      // invent crop geometry; the VTT xywh values are the only source of truth.
      return {
        mode: "animate",
        geometry: "synthetic",
        spriteJpgUrl,
        prerollKey,
        cues: [],
        tileWidth: 0,
        tileHeight: 0,
        columns: 0,
        rows: 0,
        spriteWidth: 0,
        spriteHeight: 0,
        staticUrl,
        staticSource,
        generation: this._loadingPosterGeneration,
      };
    }

    // Static path: no sprite, but a poster frame is known.
    if (staticUrl) {
      return {
        mode: "static",
        cues: [],
        columns: 0,
        rows: 0,
        tileWidth: 0,
        tileHeight: 0,
        spriteWidth: 0,
        spriteHeight: 0,
        staticUrl,
        staticSource,
        generation: this._loadingPosterGeneration,
      };
    }

    // Nothing to show.
    return null;
  }

  /**
   * Returns true when a meaningful change occurred between two consecutive
   * snapshots. Compared on output content (not the generation counter, which
   * IS the change marker we're computing). Cue contents compared deeply.
   */
  private loadingPosterChanged(
    prev: LoadingPosterInfo | null,
    next: LoadingPosterInfo | null
  ): boolean {
    if (prev === next) return false;
    if (!prev || !next) return prev !== next;
    if (prev.mode !== next.mode) return true;
    if (prev.geometry !== next.geometry) return true;
    if (prev.spriteJpgUrl !== next.spriteJpgUrl) return true;
    if (prev.prerollKey !== next.prerollKey) return true;
    if (prev.staticUrl !== next.staticUrl) return true;
    if (prev.staticSource !== next.staticSource) return true;
    if (
      prev.tileWidth !== next.tileWidth ||
      prev.tileHeight !== next.tileHeight ||
      prev.columns !== next.columns ||
      prev.rows !== next.rows ||
      prev.spriteWidth !== next.spriteWidth ||
      prev.spriteHeight !== next.spriteHeight
    )
      return true;
    if (prev.cues.length !== next.cues.length) return true;
    for (let i = 0; i < prev.cues.length; i++) {
      const a = prev.cues[i];
      const b = next.cues[i];
      if (
        a.x !== b.x ||
        a.y !== b.y ||
        a.width !== b.width ||
        a.height !== b.height ||
        a.startTime !== b.startTime ||
        a.endTime !== b.endTime
      ) {
        return true;
      }
    }
    return false;
  }

  /**
   * Recompute the loading-poster snapshot. Bumps `generation` and emits only
   * when output changed vs. the last emit. Callers that suspect a same-URL
   * asset refresh (e.g. Mist push regen with stable blob URL) should pass
   * `forceBump: true` so the renderer cache-busts even when fields look identical.
   */
  private emitLoadingPosterChange(forceBump: boolean = false): void {
    const candidate = this.buildLoadingPosterInfo();
    const changed = this.loadingPosterChanged(this._lastLoadingPoster, candidate);
    if (!changed && !forceBump) return;
    if (changed || forceBump) {
      this._loadingPosterGeneration++;
      // Re-stamp the candidate's generation now that we've bumped (the cheap path
      // built it with the pre-bump value).
      const stamped = candidate
        ? { ...candidate, generation: this._loadingPosterGeneration }
        : null;
      this._lastLoadingPoster = stamped;
      this.emit("loadingPosterChange", { poster: stamped });
      return;
    }
  }

  /**
   * True when the controller is still resolving the gateway endpoint and
   * should show a "waiting" indicator. Pulled out of wrapper duplication.
   */
  shouldShowWaitingForEndpoint(): boolean {
    return !this.endpoints?.primary && this.state !== "booting";
  }

  /**
   * True when the loading-poster overlay should be visible. Single source of
   * truth for the overlay-vs-video gating; wrappers must NOT re-derive this
   * other than masking with their own displayed-error fade lifecycle.
   *
   * Recompute on: loadingPosterChange, stateChange, streamStateChange,
   * timeUpdate, error, errorCleared, ready — any event that flips an input below.
   */
  getShouldShowLoadingPoster(): boolean {
    if (!this.getLoadingPoster()) return false;
    if (this._hasPlaybackStarted) return false;
    if (this._errorText) return false;
    const status = String(this.streamState?.status ?? "").toUpperCase();
    if (status === "ERROR" || status === "INVALID") return false;
    // StreamStateClient starts in OFFLINE/Connecting before the first Mist response.
    // Keep the poster during that handoff; hide it only for a definitive offline result.
    if (status === "OFFLINE" && this.streamState?.error) return false;
    return true;
  }

  private async initializePlayer(): Promise<void> {
    const epoch = this.endpointResolutionEpoch;
    const container = this.container;
    const streamInfo = this.streamInfo;

    this.log(
      `[initializePlayer] Starting - container: ${!!container}, streamInfo: ${!!streamInfo}, sources: ${streamInfo?.source?.length ?? 0}`
    );

    if (!container || !streamInfo) {
      throw new Error("Container or streamInfo not available");
    }

    // Log source details for debugging
    this.log(
      `[initializePlayer] Sources: ${JSON.stringify(streamInfo.source.map((s) => ({ type: s.type, url: s.url.slice(0, 60) + "..." })))}`
    );
    this.log(
      `[initializePlayer] Tracks: ${streamInfo.meta.tracks.map((t) => `${t.type}:${t.codec}`).join(", ")}`
    );

    const { autoplay, muted, controls } = this.config;
    // Use the unified loading-poster pipeline so the native <video poster>
    // attribute and the overlay agree on what to show.
    const poster = this.getLoadingPoster()?.staticUrl;
    this.selectedQualityId = "auto";

    this.cleanupMediaAttach();

    // Clear container
    container.innerHTML = "";

    this.ensurePlayerSelectedListener();

    this.setState("selecting_player");

    const playerOptions: CorePlayerOptions = {
      autoplay: autoplay !== false,
      muted: muted === true,
      controls: controls !== false,
      poster: poster,
      debug: this.config.debug,
      playbackHeaders: this.playbackAuthHeaders(),
      onReady: (el) => {
        // Guard against zombie callbacks after destroy
        if (this.isDestroyed || !this.container || this.endpointResolutionEpoch !== epoch) {
          this.log("[initializePlayer] onReady callback aborted - controller destroyed");
          return;
        }
        // Defensive: some flows (e.g. failed fallback attempt) can temporarily detach
        // the current video element from the container while playback continues.
        // Ensure the element is actually attached for rendering.
        try {
          if (this.container && !this.container.contains(el)) {
            this.log("[initializePlayer] Video element was detached; re-attaching to container");
            this.container.appendChild(el);
          }
        } catch {}
        this.cleanupMediaAttach();
        this.videoElement = el;
        this.currentPlayer = this.playerManager.getCurrentPlayer();
        this._seekingLoggedOnce = false;
        // Capture the true first painted frame (rVFC) to close the boot waterfall.
        this.bootTracer?.attachVideo(el);
        this.startSessionReporter(el);
        this.setupVideoEventListeners(el);
        // Listen for player-reported seekable range updates (WebRTC/WHEP data channel)
        if (this.currentPlayer) {
          this.bindCurrentPlayerEvents(this.currentPlayer);
        }
        // Initialize sub-controllers after video is ready
        this.initializeSubControllers();
        this.emit("volumeChange", { volume: el.volume, muted: this.isMuted() });
        this.emit("ready", { videoElement: el });
        this.log(`[video:ready] ${this.describeAutoplayContext(el)}`);

        // Drain queued play intent from pre-boot play() calls
        if (this._pendingPlayIntent) {
          this._pendingPlayIntent = false;
          this.play().catch(() => {});
        }

        // Centralized autoplay recovery (upstream parity: unmuted → muted → give up).
        // If the media backend is still warming up, readiness events below retry.
        if (autoplay !== false && el.paused) {
          void this.attemptConfiguredAutoplay(el, "ready", 0);
        } else if (autoplay !== false) {
          // Already playing (browser autoplay attribute worked)
          this.log(
            `[autoplay:ready] native autoplay already playing ${this.describeAutoplayContext(el)}`
          );
          this.mistReporter?.setAutoplayStatus("success");
          this.emit("autoplayResult", { status: "success" as AutoplayResult, reason: "ready" });
        }
      },
      onTimeUpdate: (_t) => {
        if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
        // Defensive: keep video element attached even if some other lifecycle cleared the container.
        // (Playback can continue even when detached, which looks like "audio only".)
        try {
          if (this.container && this.videoElement && !this.container.contains(this.videoElement)) {
            this.log(
              "[initializePlayer] Video element was detached during playback; re-attaching to container"
            );
            this.container.appendChild(this.videoElement);
          }
        } catch {}
        this.markPlaybackProgress(_t);
        this.emit("timeUpdate", {
          currentTime: this.getEffectiveCurrentTime(),
          duration: this.getEffectiveDuration(),
        });
      },
      onError: (err) => {
        if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
        const message = typeof err === "string" ? err : String(err);
        // Use setPassiveError for smart error handling with fallback support. QoE
        // fatal is recorded only there, on the terminal (fallback-exhausted) path —
        // recording here would count errors that successfully recovered via fallback.
        this.setPassiveError(message);
      },
    };

    // Manager options for player selection
    // Use pending force options (one-shot from selectCombo) if available, otherwise use config
    const pendingForce = this._pendingForceOptions;
    this._pendingForceOptions = null; // Clear immediately - one-shot only

    const managerOptions = {
      // One-shot force options take precedence, then fall back to config
      forcePlayer: pendingForce?.forcePlayer ?? this.config.forcePlayer,
      forceType: pendingForce?.forceType ?? this.config.forceType,
      forceSource: pendingForce?.forceSource ?? this.config.forceSource,
      // Playback mode is a persistent preference
      playbackMode: this.config.playbackMode,
    };

    this.log(`[initializePlayer] Calling playerManager.initializePlayer...`);
    this.log(
      `[initializePlayer] Manager options: ${JSON.stringify(managerOptions)} (pending force: ${pendingForce ? "yes" : "no"})`
    );
    let initializePromise: Promise<HTMLVideoElement> | null = null;
    try {
      initializePromise = this.playerManager.initializePlayer(
        container,
        streamInfo,
        playerOptions,
        managerOptions
      );
      this._initializePlayerInFlight = initializePromise;
      const initializedElement = await initializePromise;
      if (this.isDestroyed || this.endpointResolutionEpoch !== epoch) return;
      if (!this.videoElement && initializedElement) {
        this.videoElement = initializedElement;
      }
      if (!this.currentPlayer) {
        this.currentPlayer = this.playerManager.getCurrentPlayer();
      }
      if (this.currentPlayer) {
        this.bindCurrentPlayerEvents(this.currentPlayer);
      }
      this.log(`[initializePlayer] Player initialized successfully`);
    } catch (e) {
      this.log(`[initializePlayer] Player initialization FAILED: ${e}`);
      throw e;
    } finally {
      if (this._initializePlayerInFlight === initializePromise) {
        this._initializePlayerInFlight = null;
      }
    }
  }

  private setupVideoEventListeners(el: HTMLVideoElement): void {
    // Apply loop setting
    el.loop = this._isLoopEnabled;

    const onWaiting = () => {
      if (this.shouldSuppressVideoEvents()) return;
      this._isBuffering = true;
      // Start stall timer if not already started
      if (this._stallStartTime === 0) {
        this._stallStartTime = Date.now();
        this.log("Stall started");
      }
      this.setState("buffering");
    };
    const onPlaying = () => {
      if (this.shouldSuppressVideoEvents()) return;
      this.log(`[video:playing] ${this.describeAutoplayContext(el)}`);
      this.clearDeferredAutoplayRetry();
      this.clearAutoplayActivationRecovery();
      this._hasPlaybackStarted = true;
      // Same playability gate as markPlaybackProgress: only clear buffering / assert
      // playing when the element is actually playable forward. A starving element can
      // fire `playing` between micro-stalls with readyState < HAVE_FUTURE_DATA.
      if (el.readyState >= PlayerController.HAVE_FUTURE_DATA) {
        this._isBuffering = false;
        if (this._stallStartTime > 0) {
          this.log(`Stall cleared after ${Date.now() - this._stallStartTime}ms`);
          this._stallStartTime = 0;
        }
        this.setState("playing");
      }
      // Attempt to clear error on playback resume
      this.attemptClearError();
    };
    const onCanPlay = () => {
      this.log(`[video:canplay] ${this.describeAutoplayContext(el)}`);
      // canplay nominally implies readyState >= HAVE_FUTURE_DATA, but guard in case it
      // dropped before this handler ran — don't clear buffering when not playable.
      const playable = el.readyState >= PlayerController.HAVE_FUTURE_DATA;
      if (playable) {
        this._isBuffering = false;
        this._stallStartTime = 0;
      }
      if (el.paused) {
        void this.attemptConfiguredAutoplay(el, "canplay");
      } else if (playable) {
        this.setState("playing");
      }
      this.metaTrackManager?.setPaused(false);
      // Attempt to clear error on canplay
      this.attemptClearError();
    };
    const onPause = () => {
      if (this.shouldSuppressVideoEvents()) return;
      this.log(`[video:pause] ${this.describeAutoplayContext(el)}`);
      this.setState("paused");
      this.metaTrackManager?.setPaused(true);
    };
    const onEnded = () => this.setState("ended");
    const onTimeUpdate = () => {
      this.updateSeekingState();
      this.markPlaybackProgress(el.currentTime * 1000);
      this.emit("timeUpdate", {
        currentTime: this.getEffectiveCurrentTime(),
        duration: this.getEffectiveDuration(),
      });
    };
    const onDurationChange = () => {
      this.updateSeekingState();
      this.emit("timeUpdate", {
        currentTime: this.getEffectiveCurrentTime(),
        duration: this.getEffectiveDuration(),
      });
    };
    const onProgress = () => {
      // Use player-specific override when available (upstream parity)
      this._buffered = this.getBufferedRanges();
      // Recalculate seeking state when buffer updates
      this.updateSeekingState();
    };
    const elWithAudio = el as HTMLVideoElement & {
      audioTracks?: {
        addEventListener?: (type: string, fn: () => void) => void;
        removeEventListener?: (type: string, fn: () => void) => void;
      };
    };
    const onAudioTracksChange = () => {
      this.detectAudioTracks();
    };
    const onLoadedMetadata = () => {
      this.log(`[video:loadedmetadata] ${this.describeAutoplayContext(el)}`);
      // Detect audio tracks and WebRTC source
      this.detectAudioTracks();
      this._isWebRTC = isMediaStreamSource(el);
      this._supportsPlaybackRate = !this._isWebRTC;
      // Initial seeking state calculation
      this.updateSeekingState();
      if (el.paused) {
        void this.attemptConfiguredAutoplay(el, "loadedmetadata");
      }
      // Safari: audioTracks may be populated after loadedmetadata for HLS streams
      if (elWithAudio.audioTracks?.addEventListener) {
        elWithAudio.audioTracks.addEventListener("addtrack", onAudioTracksChange);
        elWithAudio.audioTracks.addEventListener("removetrack", onAudioTracksChange);
      }
    };

    // Fullscreen change handler
    const onFullscreenChange = () => {
      const isFullscreen = document.fullscreenElement === this.container;
      this.emit("fullscreenChange", { isFullscreen });
    };

    // PiP change handlers
    const onEnterPiP = () => this.emit("pipChange", { isPiP: true });
    const onLeavePiP = () => this.emit("pipChange", { isPiP: false });

    // Volume change handler (for external changes, e.g., via native controls)
    const onVolumeChange = () => {
      this.emit("volumeChange", { volume: el.volume, muted: el.muted });
    };

    el.addEventListener("waiting", onWaiting);
    el.addEventListener("playing", onPlaying);
    el.addEventListener("canplay", onCanPlay);
    el.addEventListener("pause", onPause);
    el.addEventListener("ended", onEnded);
    el.addEventListener("timeupdate", onTimeUpdate);
    el.addEventListener("durationchange", onDurationChange);
    el.addEventListener("progress", onProgress);
    el.addEventListener("loadedmetadata", onLoadedMetadata);
    el.addEventListener("volumechange", onVolumeChange);
    el.addEventListener("enterpictureinpicture", onEnterPiP);
    el.addEventListener("leavepictureinpicture", onLeavePiP);
    document.addEventListener("fullscreenchange", onFullscreenChange);

    this.mediaCleanupFns.push(() => {
      el.removeEventListener("waiting", onWaiting);
      el.removeEventListener("playing", onPlaying);
      el.removeEventListener("canplay", onCanPlay);
      el.removeEventListener("pause", onPause);
      el.removeEventListener("ended", onEnded);
      el.removeEventListener("timeupdate", onTimeUpdate);
      el.removeEventListener("durationchange", onDurationChange);
      el.removeEventListener("progress", onProgress);
      el.removeEventListener("loadedmetadata", onLoadedMetadata);
      el.removeEventListener("volumechange", onVolumeChange);
      el.removeEventListener("enterpictureinpicture", onEnterPiP);
      el.removeEventListener("leavepictureinpicture", onLeavePiP);
      document.removeEventListener("fullscreenchange", onFullscreenChange);
      if (elWithAudio.audioTracks?.removeEventListener) {
        elWithAudio.audioTracks.removeEventListener("addtrack", onAudioTracksChange);
        elWithAudio.audioTracks.removeEventListener("removetrack", onAudioTracksChange);
      }
      this.unbindMediaStreamAudioListeners();
    });
  }

  // ============================================================================
  // Sub-Controller Initialization (Phase A2)
  // ============================================================================

  private initializeSubControllers(): void {
    if (!this.videoElement || !this.container) return;

    // Initialize ABRController
    this.initializeABRController();

    // Initialize QualityMonitor
    this.initializeQualityMonitor();

    // Initialize InteractionController
    this.initializeInteractionController();

    // Initialize MistReporter (needs WebSocket from StreamStateClient)
    this.initializeMistReporter();

    // Initialize MetaTrackManager
    this.initializeMetaTrackManager();

    // A caption request may arrive before the selected player has exposed its
    // tracks. Apply it only now that the adapter and metadata transport exist.
    this.applyRequestedSubtitleSelection();
  }

  private initializeABRController(): void {
    const player = this.currentPlayer;
    if (!player || !this.videoElement) return;

    const shortname = player.capability?.shortname ?? this._currentPlayerInfo?.shortname;
    if (playerOwnsAdaptiveBitrate(shortname)) {
      this.log(
        `[ABRController] Skipping outer ABR for ${shortname}; manifest player owns adaptive bitrate`
      );
      return;
    }

    this.abrController = new ABRController({
      options: { mode: "auto" },
      getQualities: () => this.getQualities(),
      selectQuality: (id) => this.selectQuality(id),
      getCurrentQuality: () => {
        const qualities = this.getQualities();
        const currentId = player.getCurrentQuality?.();
        return (
          qualities.find((q) => q.id === currentId) ??
          qualities.find((q) => q.id === this.selectedQualityId) ??
          null
        );
      },
      // Wire up bandwidth estimate from player stats
      getBandwidthEstimate: async () => {
        if (!this.currentPlayer?.getStats) return 0;
        try {
          const stats = await this.currentPlayer.getStats();
          // HLS.js provides bandwidthEstimate directly
          if (stats?.bandwidthEstimate) {
            return stats.bandwidthEstimate;
          }
          // DASH.js provides throughput info
          if (stats?.averageThroughput) {
            return stats.averageThroughput;
          }
          return 0;
        } catch {
          return 0;
        }
      },
      debug: this.config.debug,
    });

    this.abrController.start(this.videoElement);
    this.mediaCleanupFns.push(() => {
      this.abrController?.stop();
      this.abrController = null;
    });
  }

  private initializeQualityMonitor(): void {
    if (!this.videoElement) return;

    // Map player shortname to QualityMonitor protocol for threshold selection
    const shortname =
      this._currentPlayerInfo?.shortname ?? this.currentPlayer?.capability?.shortname ?? "unknown";
    const protocolMap: Record<string, PlayerProtocol> = {
      hlsjs: "hls",
      videojs: "hls",
      dashjs: "dash",
      "mist-webrtc": "webrtc",
      mews: "webrtc",
      native: "html5",
      webcodecs: "html5",
      "mist-legacy": "html5",
    };
    const protocol = protocolMap[shortname] ?? "unknown";

    this.qualityMonitor = new QualityMonitor({
      sampleInterval: 1000,
      protocol,
      onQualityDegraded: (quality) => {
        this.abrController?.handleQualityDegraded(quality);
      },
      onFallbackRequest: ({ score }) => {
        if (this.isDestroyed || this._isTransitioning || this._qualityFallbackInProgress) return;
        const activeShortname =
          this.currentPlayer?.capability?.shortname ??
          this._currentPlayerInfo?.shortname ??
          "unknown";
        // WebCodecs live path has its own catchup/seek logic; aggressive combo fallback here
        // causes teardown/re-init loops and makes near-live behavior worse.
        if (activeShortname === "webcodecs" && this.isEffectivelyLive()) {
          this.log(
            "[QualityMonitor] Poor playback while live WebCodecs active — skipping auto-fallback"
          );
          return;
        }

        const normalizedScore = Math.max(0, Math.min(2, score));
        const pct = Math.round(normalizedScore * 100);
        const now = Date.now();
        if (now - this._qualityFallbackLastAt < PlayerController.QUALITY_FALLBACK_COOLDOWN_MS) {
          this.log(`[QualityMonitor] Poor playback (${pct}%) — cooldown active, skipping fallback`);
          return;
        }

        this.log(`[QualityMonitor] Poor playback (${pct}%) — attempting fallback`);
        if (this.playerManager.canAttemptFallback()) {
          this._qualityFallbackLastAt = now;
          this._qualityFallbackInProgress = true;
          this._isTransitioning = true;
          // Hide stale overlay while transition is in progress.
          this.clearError();
          this.emit("errorCleared", undefined as never);
          this.cleanupMediaAttach();
          this.playerManager
            .tryPlaybackFallback()
            .catch(() => {
              // Fallback failed - show passive warning instead of blocking modal.
              this._errorText = `Poor playback quality (${pct}%)`;
              this._isPassiveError = true;
              this._errorShownAt = Date.now();
              this._errorCleared = false;
              this._playbackResumedSinceError = false;
              this.emit("error", { error: this._errorText });
            })
            .finally(() => {
              this._isTransitioning = false;
              this._qualityFallbackInProgress = false;
            });
        } else {
          // Quality dip without fallback — force passive (toast), never blocking modal.
          this._errorText = `Poor playback quality (${pct}%)`;
          this._isPassiveError = true;
          this._errorShownAt = Date.now();
          this._errorCleared = false;
          this._playbackResumedSinceError = false;
          this.emit("error", { error: this._errorText });
        }
      },
    });
    this.qualityMonitor.start(this.videoElement);

    // Subscribe to quality updates
    const handleQualityUpdate = () => {
      if (this.qualityMonitor) {
        this._playbackQuality = this.qualityMonitor.getCurrentQuality();

        // Feed quality score to MistReporter
        if (this.mistReporter && this._playbackQuality) {
          // Convert 0-100 score to MistPlayer-style 0-2.0 scale
          const mistScore = this._playbackQuality.score / 100;
          this.mistReporter.setPlaybackScore(mistScore);
        }
      }
    };

    // Sample quality periodically
    const qualityInterval = setInterval(handleQualityUpdate, 1000);
    this.mediaCleanupFns.push(() => {
      clearInterval(qualityInterval);
      this.qualityMonitor?.stop();
      this.qualityMonitor = null;
    });
  }

  private initializeInteractionController(): void {
    if (!this.container || !this.videoElement) return;

    const isLive = this.isEffectivelyLive();
    const hasDvrWindow =
      isLive &&
      Number.isFinite(this._liveEdge) &&
      Number.isFinite(this._seekableStart) &&
      this._liveEdge > this._seekableStart;
    const isLiveOnly = isLive && !hasDvrWindow;
    const interactionContainer =
      (this.container.closest('[data-player-container="true"]') as HTMLElement | null) ??
      this.container;

    this.interactionController = new InteractionController({
      container: interactionContainer,
      videoElement: this.videoElement,
      isLive: isLiveOnly,
      isPaused: () => this.currentPlayer?.isPaused?.() ?? this.videoElement?.paused ?? true,
      frameStepSeconds: (() => {
        const ms = this.getFrameStepMsFromTracks();
        return ms !== undefined ? ms / 1000 : undefined;
      })(),
      onFrameStep: (direction, seconds) => {
        const player = this.currentPlayer ?? this.playerManager.getCurrentPlayer();
        const playerName =
          player?.capability?.shortname ?? this._currentPlayerInfo?.shortname ?? "unknown";
        const hasFrameStep = typeof player?.frameStep === "function";
        this.log(
          `[interaction] frameStep dir=${direction} player=${playerName} hasFrameStep=${hasFrameStep}`
        );
        if (playerName === "webcodecs") {
          this.suppressPlayPauseEvents(250);
        }
        if (hasFrameStep && player && player.frameStep) {
          player.frameStep(direction, seconds);
          return true;
        }
        return false;
      },
      onPlayPause: () => this.togglePlay(),
      onSeek: (deltaSec) => {
        // End any speed hold before seeking
        if (this._isHoldingSpeed) {
          this._isHoldingSpeed = false;
          this.emit("holdSpeedEnd", undefined as never);
        }
        // InteractionController passes seconds; seekBy expects ms
        this.seekBy(deltaSec * 1000);
        // Emit skip events (seconds for external consumers)
        if (deltaSec > 0) {
          this.emit("skipForward", { seconds: deltaSec });
        } else {
          this.emit("skipBackward", { seconds: Math.abs(deltaSec) });
        }
      },
      onVolumeChange: (delta) => {
        if (this.videoElement) {
          // Snap to nonlinear volume levels (upstream parity)
          const levels = [0, 0.1, 0.2, 0.4, 0.6, 0.8, 1.0];
          const current = this.videoElement.volume;
          let idx = levels.findIndex((l) => l >= current - 0.01);
          if (idx === -1) idx = levels.length - 1;
          idx = Math.max(0, Math.min(levels.length - 1, idx + (delta > 0 ? 1 : -1)));
          const newVolume = levels[idx];
          this.videoElement.volume = newVolume;
          this.emit("volumeChange", { volume: newVolume, muted: this.videoElement.muted });
        }
      },
      onMuteToggle: () => this.toggleMute(),
      onFullscreenToggle: () => this.toggleFullscreen(),
      onCaptionsToggle: () => {
        this.toggleSubtitles();
      },
      onSpeedChange: (speed, isHolding) => {
        const wasHolding = this._isHoldingSpeed;
        this._isHoldingSpeed = isHolding;
        this._holdSpeed = speed;
        this.setPlaybackRate(speed);

        // Emit holdSpeed events on state transitions
        if (isHolding && !wasHolding) {
          this.emit("holdSpeedStart", { speed });
        } else if (!isHolding && wasHolding) {
          this.emit("holdSpeedEnd", undefined as never);
        }
      },
      onSeekPercent: (percent) => this.seekPercent(percent),
      speedHoldValue: this._holdSpeed,
    });

    this.interactionController.attach();
    this.mediaCleanupFns.push(() => {
      this.interactionController?.detach();
      this.interactionController = null;
    });
  }

  private initializeMistReporter(): void {
    if (!this.streamStateClient) return;

    const socket = this.streamStateClient.getSocket();
    if (!socket) return;

    this.mistReporter = new MistReporter({
      socket,
      bootMs: this.bootMs,
      reportInterval: 5000,
    });

    // Initialize with video element
    if (this.videoElement) {
      this.mistReporter.init(this.videoElement, this.container ?? undefined);
    }

    // Send initial report
    if (this._currentSourceInfo) {
      this.mistReporter.sendInitialReport({
        player: this._currentPlayerInfo?.shortname || "unknown",
        sourceType: this._currentSourceInfo.type,
        sourceUrl: this._currentSourceInfo.url,
        pageUrl: typeof window !== "undefined" ? window.location.href : "",
      });
    }

    this.mediaCleanupFns.push(() => {
      this.mistReporter?.sendFinalReport("player-switch");
      this.mistReporter?.destroy();
      this.mistReporter = null;
    });
  }

  private initializeMetaTrackManager(): void {
    const playerShortname =
      this.currentPlayer?.capability?.shortname ?? this._currentPlayerInfo?.shortname;
    if (playerShortname === "webcodecs") {
      this.log(`[MetaTrackManager] ${playerShortname} owns its metadata transport`);
      return;
    }

    const mistUrl = this.getSelectedMistBaseUrl();
    if (!mistUrl || this.selectedEdgeLacksMistStream()) return;

    this.metaTrackManager = new MetaTrackManager({
      mistBaseUrl: mistUrl,
      streamName: this.getMistStreamName(),
      debug: this.config.debug,
      sessionParam: this.clientSessionId ? { name: "fwsid", value: this.clientSessionId } : null,
      authParam: this.playbackAuthQueryParam(),
      deferInitialSeekUntilPlaybackTime:
        this.isEffectivelyLive() && sourceUsesManifestTimeline(this._currentSourceInfo?.type),
    });

    // Set initial playback time before connecting so the first seek goes to the
    // correct position (includes lastms offset for NativePlayer live streams)
    const initialTimeSec = this.getMistMetadataPlaybackTime() / 1000;
    if (initialTimeSec > 0) {
      this.metaTrackManager.setPlaybackTime(initialTimeSec);
    }

    this.metaTrackManager.connect();
    if (this._subtitlesEnabled && this.selectedTextTrackId) {
      this.syncMetadataSubtitleRenderer(this.selectedTextTrackId);
    }

    // Wire video timeupdate to MetaTrackManager
    // Use player's effective time (includes lastms offset for NativePlayer) so the
    // metadata WebSocket seeks to the correct absolute stream position, not browser-relative 0.
    // Packaged MSE players emit native `seeking` for their own live-edge/gap handling;
    // only controller/API seeks call MetaTrackManager.onSeek().
    if (this.videoElement) {
      const video = this.videoElement;
      const handleTimeUpdate = () => {
        if (this.metaTrackManager) {
          this.metaTrackManager.setPlaybackTime(this.getMistMetadataPlaybackTime() / 1000);
        }
      };

      video.addEventListener("timeupdate", handleTimeUpdate);

      this.mediaCleanupFns.push(() => {
        video.removeEventListener("timeupdate", handleTimeUpdate);
      });
    }

    this.mediaCleanupFns.push(() => {
      this.syncMetadataSubtitleRenderer(null);
      this.metaTrackManager?.disconnect();
      this.metaTrackManager = null;
    });
  }

  private playerNeedsMetadataSubtitleRenderer(): boolean {
    const shortname =
      this.currentPlayer?.capability?.shortname ?? this._currentPlayerInfo?.shortname;
    return (
      shortname === "mews" ||
      shortname === "mist-webrtc" ||
      (shortname === "native" && this._currentSourceInfo?.type === "whep")
    );
  }

  private syncMetadataSubtitleRenderer(trackId: string | null): void {
    this.metaSubtitleUnsubscribe?.();
    this.metaSubtitleUnsubscribe = null;
    this.metaSubtitleRenderer?.destroy();
    this.metaSubtitleRenderer = null;
    if (!trackId || !this.metaTrackManager || !this.playerNeedsMetadataSubtitleRenderer()) {
      return;
    }
    if (!this.container) return;
    this.metaSubtitleRenderer = new SubtitleOverlayRenderer(this.container, {
      getPlaybackTimeMs: () => this.getMistMetadataPlaybackTime(),
    });
    this.metaSubtitleUnsubscribe = this.metaTrackManager.subscribe(trackId, (event) => {
      this.renderMetadataSubtitle(event, trackId);
    });
  }

  private renderMetadataSubtitle(event: MetaTrackEvent, trackId: string): void {
    if (event.trackId !== trackId || this.selectedTextTrackId !== trackId) return;
    this.metaSubtitleRenderer?.render(event);
  }

  private cleanup(): void {
    this.clearGatewayRecovery();
    this.clearSelectedEdgeMistRetry();
    this.clearDeferredAutoplayRetry();
    this.clearAutoplayActivationRecovery();
    this.cleanupMediaAttach();
    // Run all cleanup functions
    this.cleanupFns.forEach((fn) => {
      try {
        fn();
      } catch {}
    });
    this.cleanupFns = [];

    // Destroy player manager's current player
    try {
      this.playerManager.destroy();
    } catch {}
  }

  private setState(state: PlayerState, context?: PlayerStateContext): void {
    this.state = state;

    // Feed the boot waterfall (records marks regardless of emit dedup).
    this.bootTracer?.onState(state, context);
    // Stamp live-ness once metadata has resolved (the tracer is created before
    // gateway metadata exists, so is_live would otherwise default to false).
    if (state === "gateway_ready") {
      this.bootTracer?.setContext({ isLive: this.isLive() });
      this.sessionReporter?.setContext({ isLive: this.isLive() });
    }
    if (state === "connecting" && (context?.selectedPlayer || context?.selectedProtocol)) {
      this.sessionReporter?.setContext({
        playerType: context.selectedPlayer,
        protocol: context.selectedProtocol,
      });
    }

    // Only emit if state actually changed
    if (this.lastEmittedState !== state) {
      this.lastEmittedState = state;
      this.emit("stateChange", { state, context });
    }
  }

  private log(message: string): void {
    if (this.config.debug) {
      console.log(`[PlayerController] ${message}`);
    }
  }

  /** Build a boot tracer wired to this controller's emit/beacon/endpoint state. */
  private createBootTracer(): BootTracer {
    return new BootTracer({
      contentId: this.config.contentId,
      sessionId: this.clientSessionId ?? undefined,
      getSessionId: () => this.clientSessionId,
      contentType: this.getResolvedContentType() ?? undefined,
      playerVersion: PlayerController.VERSION,
      getEndpoints: () => this.endpoints,
      log: (message) => this.log(message),
      onComplete: (trace) => {
        this.emit("bootTrace", trace);
        this.beaconBootTrace(trace);
      },
    });
  }

  /**
   * Opt-in lossy beacon of the finished boot trace to Bridge. Off unless
   * `telemetry.boot` is set. Uses sendBeacon with a text/plain body so the
   * cross-origin request stays CORS-safelisted (no preflight); Bridge derives
   * trusted attribution from contentId server-side and ignores client ids.
   */
  private beaconBootTrace(trace: BootTrace): void {
    if (!this.config.telemetry?.boot) return;
    this.beaconTelemetry("/playback/telemetry/boot", trace, "boot");
  }

  /**
   * Build the session QoE reporter when `telemetry.session` is on (otherwise it
   * is never created, so playback carries zero instrumentation cost). Uses the
   * attach-scoped session ID shared by boot telemetry and Mist request URLs.
   * Idempotent per attach.
   */
  private startSessionReporter(video: HTMLVideoElement): void {
    if (!this.config.telemetry?.session) return;
    if (this.sessionReporter) {
      // onReady can fire again on player fallback / element replacement; re-point
      // the existing reporter at the new element (idempotent for the same one) so
      // metrics don't keep reading a stale, detached video.
      this.sessionReporter.attach(video);
      return;
    }

    const reporter = new SessionQoeReporter({
      contentId: this.config.contentId,
      sessionId: this.clientSessionId ?? this.bootTracer?.sessionId ?? `${Date.now().toString(36)}`,
      contentType: this.getResolvedContentType() ?? undefined,
      isLive: this.isLive(),
      playerVersion: PlayerController.VERSION,
      log: (message) => this.log(message),
      onFlush: (delta) => this.beaconSessionQoe(delta),
      statsProvider: () => this.sampleQoeStats(),
    });
    reporter.attach(video);
    this.sessionReporter = reporter;
    // Autoplay is itself a play intent; an EBVS is play-intended-but-no-first-frame.
    if (this.config.autoplay !== false) reporter.markPlayIntent();
    // Final beacon on controller teardown (the pagehide path is handled inside
    // the reporter for tab-close). finalize() is idempotent across both.
    this.cleanupFns.push(() => {
      this.sessionReporter?.finalize("unmount");
      this.sessionReporter = null;
    });
  }

  /** Opt-in lossy beacon of a session QoE delta. Off unless `telemetry.session`. */
  private beaconSessionQoe(delta: SessionQoeDelta): void {
    if (!this.config.telemetry?.session) return;
    this.beaconTelemetry("/playback/telemetry/session", delta, "qoe");
  }

  /**
   * Best-effort QoE stats sample for the session reporter: the selected rendition
   * bitrate (for time-weighted bitrate + ABR switch counts) and live-edge latency
   * (player latency, not glass-to-glass). Both come from the active player adapter.
   */
  private async sampleQoeStats(): Promise<{ bitrateBps?: number; liveEdgeMs?: number } | null> {
    const getStats = this.currentPlayer?.getStats;
    if (!getStats) return null;
    let stats: { currentBitrate?: number; latency?: number } | undefined;
    try {
      stats = await getStats.call(this.currentPlayer);
    } catch {
      return null;
    }
    if (!stats) return null;

    const bitrateBps = typeof stats.currentBitrate === "number" ? stats.currentBitrate : undefined;
    let liveEdgeMs: number | undefined;
    if (typeof stats.latency === "number") {
      liveEdgeMs = stats.latency; // adapter-reported (e.g. HLS.js liveSyncPosition)
    } else if (this.isLive()) {
      const edge = this.getLiveEdge();
      const cur = this.getEffectiveCurrentTime();
      if (edge > 0 && cur >= 0) liveEdgeMs = Math.max(0, edge - cur);
    }
    return { bitrateBps, liveEdgeMs };
  }

  /**
   * Shared telemetry beacon. Echoes the resolve-time telemetry token so Bridge
   * can trust cluster attribution; absent => still accepted for tenant analytics.
   * text/plain keeps the cross-origin request CORS-safelisted (no preflight).
   */
  private beaconTelemetry(path: string, payload: object, tag: string): void {
    if (typeof navigator === "undefined" || typeof navigator.sendBeacon !== "function") return;
    const url = this.resolveTelemetryUrl(path);
    if (!url) return;
    try {
      const telemetryToken =
        this.metadata?.telemetryToken ?? this.endpoints?.metadata?.telemetryToken;
      const withToken = telemetryToken ? { ...payload, telemetryToken } : payload;
      const body = new Blob([JSON.stringify(withToken)], { type: "text/plain" });
      navigator.sendBeacon(url, body);
    } catch (error) {
      this.log(`[${tag}] beacon failed: ${error instanceof Error ? error.message : String(error)}`);
    }
  }

  /** Derive a telemetry endpoint from telemetryUrl or the gateway URL. */
  private resolveTelemetryUrl(path: string): string | null {
    // telemetryUrl historically points at the boot endpoint; treat its telemetry
    // directory as the beacon base so the session path shares the override.
    if (this.config.telemetryUrl) {
      return this.config.telemetryUrl.replace(/\/playback\/telemetry\/[a-z_]+\/?$/, path);
    }
    const gateway = this.config.gatewayUrl || DEFAULT_GATEWAY_URL;
    try {
      const base = gateway.replace(/\/graphql\/?$/, "");
      return `${base.replace(/\/$/, "")}${path}`;
    } catch {
      return null;
    }
  }

  private clampSeekTarget(timeMs: number): number {
    if (!Number.isFinite(timeMs)) {
      return this.getEffectiveCurrentTime();
    }

    // Use _seekableStart/_liveEdge — they match the active player's coordinate space
    // (absolute ms for anchor-based players, browser-local ms for HLS.js/VideoJS).
    const rangeStart = this._seekableStart;
    const rangeEnd = this._liveEdge;
    if (
      this._canSeek &&
      Number.isFinite(rangeStart) &&
      Number.isFinite(rangeEnd) &&
      rangeEnd > rangeStart
    ) {
      return Math.max(rangeStart, Math.min(rangeEnd, timeMs));
    }

    const duration = this.getEffectiveDuration();
    if (Number.isFinite(duration)) {
      return Math.max(0, Math.min(duration, timeMs));
    }

    return Math.max(0, timeMs);
  }

  private getMistTrackSeekRange(): { start: number; end: number } | null {
    const meta = this.streamState?.streamInfo?.meta;
    const tracks = meta?.tracks as
      | Record<string, { type?: string; firstms?: number; lastms?: number }>
      | undefined;
    if (!tracks) return null;

    const nonMeta = Object.values(tracks).filter(
      (t) => t.type !== "meta" && Number.isFinite(t.lastms) && (t.lastms ?? 0) > 0
    );
    if (nonMeta.length === 0) return null;

    const starts = nonMeta.map((t) => t.firstms).filter((v): v is number => Number.isFinite(v));
    const ends = nonMeta.map((t) => t.lastms).filter((v): v is number => Number.isFinite(v));
    if (starts.length === 0 || ends.length === 0) return null;

    const end = Math.max(...ends);
    // buffer_window gives a stable DVR width; raw firstms fluctuates between prune cycles
    const bw = meta?.buffer_window;
    const start = typeof bw === "number" && bw > 0 ? end - bw : Math.min(...starts);
    if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) return null;
    return { start, end };
  }

  private normalizeThumbnailCuesForCurrentRange(): ThumbnailCue[] {
    return normalizeThumbnailCueTimeline(this._rawThumbnailCues, {
      isLive: this.isEffectivelyLive(),
      seekableStartMs: this._seekableStart,
      liveEdgeMs: this._liveEdge,
      mistRangeMs: this.getMistTrackSeekRange(),
    });
  }

  private getThumbnailCueRangeKey(cues: ThumbnailCue[]): string {
    if (cues.length === 0) return "empty";
    const first = cues[0];
    const last = cues[cues.length - 1];
    const round = (value: number) => Math.round(value * 2) / 2;
    return [
      cues.length,
      round(first.startTime),
      round(first.endTime),
      round(last.startTime),
      round(last.endTime),
    ].join(":");
  }
}

export default PlayerController;
