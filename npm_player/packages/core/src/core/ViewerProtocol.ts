import type { ContentEndpoints, EndpointInfo } from "../types";
import {
  PLAYBACK_FORMATS,
  parsePlaybackFormat,
  playbackFormatForOutputKey,
  type PlaybackFormat,
} from "./PlaybackFormats";

/** A `MediaViewerProtocol` value the gateway accepts for `resolveViewerEndpoint`. */
export type ViewerProtocol =
  | PlaybackFormat["graphql_values"][number]
  /** @deprecated No edge serves WebM over WebSocket; the gateway refuses it. */
  | "MEWS_WEBM";

/**
 * Canonical format id per `MediaViewerProtocol` value, from the format
 * registry. MEWS_WEBM names no format; its id matches nothing a gateway lists.
 */
export const viewerProtocols: Readonly<Record<ViewerProtocol, string>> = Object.freeze({
  ...(Object.fromEntries(
    PLAYBACK_FORMATS.flatMap((format) => format.graphql_values.map((value) => [value, format.id]))
  ) as Record<PlaybackFormat["graphql_values"][number], string>),
  MEWS_WEBM: "mews_webm",
});

/** Feature slug a gateway lists when resolveViewerEndpoint accepts `protocol`. */
export const VIEWER_PROTOCOL_SELECTION_FEATURE = "viewer-protocol-selection";

/**
 * Canonical format id of a `MediaViewerProtocol` value, an outputs key, or a
 * format id or alias as a gateway reports it in `protocol`. Upper-case names
 * compare exactly, so "SRT" is the srt:// pull while "srt" is SubRip.
 */
export function canonicalViewerProtocol(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  if (Object.prototype.hasOwnProperty.call(viewerProtocols, value)) {
    return viewerProtocols[value as ViewerProtocol];
  }
  const byKey = playbackFormatForOutputKey(value);
  if (byKey) return byKey.id;
  if (value !== value.toLowerCase()) return undefined;
  return parsePlaybackFormat(value)?.id;
}

export function requireViewerProtocol(
  endpoints: ContentEndpoints,
  protocol: ViewerProtocol
): ContentEndpoints {
  const canonical = viewerProtocols[protocol];
  const primary = endpoints.primary;
  if (
    !canonical ||
    canonicalViewerProtocol(primary.protocol) !== canonical ||
    !primary.nodeId ||
    !validViewerURL(primary.url, canonical)
  ) {
    throw new Error("Gateway did not return the requested playback format");
  }
  const outputs: NonNullable<EndpointInfo["outputs"]> = {};
  for (const [key, output] of Object.entries(primary.outputs ?? {})) {
    if (canonicalViewerProtocol(key) === canonical && output?.url === primary.url) {
      outputs[key] = output;
    }
  }
  if (!Object.keys(outputs).length) {
    throw new Error("Gateway did not return the requested playback output");
  }
  return { ...endpoints, primary: { ...primary, outputs }, fallbacks: [] };
}

function validViewerURL(value: string | undefined, protocol: string): boolean {
  if (!value) return false;
  const format = parsePlaybackFormat(protocol);
  if (!format) return false;
  try {
    const url = new URL(value);
    if (!url.hostname || url.username || url.password || url.hash) return false;
    switch (format.handler) {
      case "http":
        return url.protocol === "http:" || url.protocol === "https:";
      case "ws":
        return url.protocol === "ws:" || url.protocol === "wss:";
      case "rtmp":
        return url.protocol === "rtmp:" || url.protocol === "rtmps:";
      default:
        return url.protocol === `${format.handler}:`;
    }
  } catch {
    return false;
  }
}
