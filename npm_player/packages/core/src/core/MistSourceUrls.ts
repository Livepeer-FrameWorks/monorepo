import type { MistStreamSource } from "../types";
import { reachesPageOrigin } from "./UrlUtils";

export type MistEdgeSource = MistStreamSource & { mistDatachannels?: boolean };

const MEDIA_URL_PROTOCOLS = new Set(["http:", "https:", "ws:", "wss:"]);

/**
 * Read the `source` list of an edge's json_<stream>.js reply. Edges can be run
 * by customers, so the list is untrusted input to the page that embeds the
 * player: only the fields named here are taken, URLs must use a media protocol,
 * and an edge on another origin cannot aim the player at the embedding page's
 * own origin, where its requests would carry that site's cookies.
 */
export function normalizeMistSourceUrls(
  sources: unknown,
  mistBaseUrl: string
): MistEdgeSource[] | undefined {
  if (!Array.isArray(sources)) return undefined;
  const accepted: MistEdgeSource[] = [];
  for (const raw of sources as Array<Record<string, unknown> | null>) {
    if (!raw || typeof raw.type !== "string" || typeof raw.url !== "string") continue;
    const url = normalizeMistSourceUrl(raw.url, raw.type, mistBaseUrl);
    if (!isMediaUrl(url, mistBaseUrl) || reachesPageOrigin(url, mistBaseUrl)) continue;

    const source: MistEdgeSource = { type: raw.type, url };
    if (typeof raw.relurl === "string") source.relurl = raw.relurl;
    if (typeof raw.hrn === "string") source.hrn = raw.hrn;
    if (typeof raw.priority === "number") source.priority = raw.priority;
    if (typeof raw.simul_tracks === "number") source.simul_tracks = raw.simul_tracks;
    if (typeof raw.total_matches === "number") source.total_matches = raw.total_matches;
    if (Array.isArray(raw.RTCIceServers)) source.RTCIceServers = raw.RTCIceServers;
    if (typeof raw.mistDatachannels === "boolean") source.mistDatachannels = raw.mistDatachannels;
    accepted.push(source);
  }
  return accepted;
}

function isMediaUrl(url: string, mistBaseUrl: string): boolean {
  try {
    const page = typeof location === "undefined" ? undefined : location.href;
    return MEDIA_URL_PROTOCOLS.has(new URL(url, new URL(mistBaseUrl, page)).protocol);
  } catch {
    return false;
  }
}

export function normalizeMistSourceUrl(
  url: string,
  sourceType: string,
  mistBaseUrl: string
): string {
  if (!url) return url;

  let base: URL;
  try {
    base = new URL(mistBaseUrl);
  } catch {
    return url;
  }

  const type = String(sourceType ?? "");
  const wantsWebSocket = type.startsWith("ws/") || type.startsWith("wss/");
  const baseHttpProtocol = base.protocol === "https:" ? "https:" : "http:";
  const baseWsProtocol = base.protocol === "https:" || base.protocol === "wss:" ? "wss:" : "ws:";
  const targetProtocol = wantsWebSocket ? baseWsProtocol : baseHttpProtocol;

  try {
    const parsed = new URL(url);
    if (parsed.hostname === base.hostname && !parsed.port && base.port) {
      parsed.port = base.port;
    }
    if (wantsWebSocket && (parsed.protocol === "http:" || parsed.protocol === "https:")) {
      parsed.protocol = targetProtocol;
    }
    return parsed.toString();
  } catch {
    try {
      const absolute = new URL(url, `${targetProtocol}//${base.host}`);
      return absolute.toString();
    } catch {
      return url;
    }
  }
}
