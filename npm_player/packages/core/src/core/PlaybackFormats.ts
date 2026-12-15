import { PLAYBACK_FORMATS, type PlaybackFormatSpec } from "./playbackFormats.generated";

export { PLAYBACK_FORMATS, type PlaybackFormatSpec };

/** One entry of the platform's playback format registry. */
export type PlaybackFormat = (typeof PLAYBACK_FORMATS)[number];

/** Canonical playback format id ("mkv", "llhls", "srt_pull"). */
export type PlaybackFormatId = PlaybackFormat["id"];

const byOutputKey = new Map<string, PlaybackFormat>();
const byName = new Map<string, PlaybackFormat>();
const byMistType = new Map<string, PlaybackFormat>();
for (const format of PLAYBACK_FORMATS) {
  byOutputKey.set(format.output_key, format);
  byName.set(format.id, format);
}
for (const format of PLAYBACK_FORMATS) {
  for (const alias of (format as PlaybackFormatSpec).aliases ?? []) {
    if (!byName.has(alias)) byName.set(alias, format);
  }
  // The first format of a Mist type is the one Mist lists in json_<stream>.js;
  // later ones (mjpg, json_ws) share the type of an http sibling.
  const mistType = (format as PlaybackFormatSpec).mist_type;
  if (mistType && !byMistType.has(mistType)) byMistType.set(mistType, format);
}

/**
 * The format a viewer endpoint's outputs map lists under `key`. Keys compare
 * exactly: "SRT" is the srt:// pull, "SRT_SUBTITLE" the SubRip file.
 */
export function playbackFormatForOutputKey(key: string): PlaybackFormat | undefined {
  return byOutputKey.get(key);
}

/** The format a canonical id or alias names, in any case ("m3u8", "MKV"). */
export function parsePlaybackFormat(name: string): PlaybackFormat | undefined {
  return byName.get(name.trim().toLowerCase());
}

/** The format whose Mist source type is `mistType`; wss/ reads as ws/. */
export function playbackFormatForMistType(mistType: string): PlaybackFormat | undefined {
  return byMistType.get(mistType.replace(/^wss\//, "ws/"));
}

// The player selects WebSocket-signalled WebRTC and Mist's HTML page by its
// own source types; every other format uses Mist's method type.
const PLAYER_SOURCE_TYPES: Partial<Record<PlaybackFormatId, string>> = {
  webrtc: "mist/webrtc",
  mist_html: "mist/html",
};

/**
 * The source type the player selects a format by: Mist's method type, or
 * `html5/<mime>` for formats Mist only routes by path (mkv, fmp4, 3gp).
 */
export function playerSourceType(format: PlaybackFormat): string {
  const spec = format as PlaybackFormatSpec;
  return PLAYER_SOURCE_TYPES[format.id] ?? spec.mist_type ?? `html5/${spec.mime}`;
}
