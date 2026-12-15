import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { PLAYBACK_FORMATS, playbackFormatForMistType } from "../src/core/PlaybackFormats";
import { PROTOCOL_TO_MIME, getMimeTypeForProtocol } from "../src/core/PlayerController";
import {
  canonicalViewerProtocol,
  requireViewerProtocol,
  viewerProtocols,
} from "../src/core/ViewerProtocol";
import type { ContentEndpoints } from "../src/types";

const registryExport = resolve(
  dirname(fileURLToPath(import.meta.url)),
  "../../../../pkg/mist/formats.json"
);

describe("playback format registry copy", () => {
  it("equals the Go registry export", () => {
    const registry = JSON.parse(readFileSync(registryExport, "utf8"));
    expect(PLAYBACK_FORMATS).toEqual(registry);
  });

  it("lists every registry GraphQL value as a viewer protocol", () => {
    const values = PLAYBACK_FORMATS.flatMap((format) =>
      format.graphql_values.map((value) => [value, format.id])
    );
    expect(Object.entries(viewerProtocols).sort()).toEqual(
      [...values, ["MEWS_WEBM", "mews_webm"]].sort()
    );
  });

  it("maps every outputs key to the player's source type", () => {
    for (const format of PLAYBACK_FORMATS) {
      expect(PROTOCOL_TO_MIME[format.output_key], format.output_key).toBeTruthy();
    }
    expect(getMimeTypeForProtocol("HLS_CMAF")).toBe(
      "html5/application/vnd.apple.mpegurl;version=7"
    );
    expect(getMimeTypeForProtocol("MIST_WEBRTC")).toBe("mist/webrtc");
    expect(getMimeTypeForProtocol("MP3")).toBe("html5/audio/mp3");
    expect(getMimeTypeForProtocol("WEBVTT")).toBe("html5/text/vtt");
  });

  it("reads SRT as the srt:// pull and SRT_SUBTITLE as the SubRip file", () => {
    expect(getMimeTypeForProtocol("SRT")).toBe("srt");
    expect(getMimeTypeForProtocol("SRT_SUBTITLE")).toBe("html5/text/plain");
    expect(canonicalViewerProtocol("SRT")).toBe("srt_pull");
    expect(canonicalViewerProtocol("SRT_SUBTITLE")).toBe("srt");
    expect(canonicalViewerProtocol("srt")).toBe("srt");
    expect(canonicalViewerProtocol("srt_pull")).toBe("srt_pull");
  });

  it("no longer maps the WebM WebSocket output no edge serves", () => {
    expect(PROTOCOL_TO_MIME.MEWS_WEBM).toBeUndefined();
  });

  it("reads gateway protocol names, keys and older aliases as one format", () => {
    expect(canonicalViewerProtocol("HLS_CMAF")).toBe("llhls");
    expect(canonicalViewerProtocol("LLHLS")).toBe("llhls");
    expect(canonicalViewerProtocol("cmaf")).toBe("llhls");
    expect(canonicalViewerProtocol("SMOOTHSTREAMING")).toBe("mss");
    expect(canonicalViewerProtocol("smoothstreaming")).toBe("mss");
    expect(canonicalViewerProtocol("MIST_WEBRTC")).toBe("webrtc");
    expect(canonicalViewerProtocol("THREEGP")).toBe("3gp");
    expect(canonicalViewerProtocol("PLAYER_JS")).toBeUndefined();
    expect(canonicalViewerProtocol("Srt")).toBeUndefined();
  });

  it("finds formats by Mist source type", () => {
    expect(playbackFormatForMistType("html5/audio/flac")?.output_key).toBe("FLAC");
    expect(playbackFormatForMistType("wss/video/h264")?.output_key).toBe("H264_WS");
    expect(playbackFormatForMistType("html5/text/plain")?.output_key).toBe("SRT_SUBTITLE");
  });
});

function pinned(primaryProtocol: string, url: string, outputs: Record<string, string>) {
  return {
    primary: {
      nodeId: "edge",
      protocol: primaryProtocol,
      url,
      baseUrl: "https://edge.example",
      outputs: Object.fromEntries(
        Object.entries(outputs).map(([key, value]) => [key, { protocol: key, url: value }])
      ),
    },
    fallbacks: [],
  } as unknown as ContentEndpoints;
}

describe("requireViewerProtocol", () => {
  it("refuses a WebM output for an MKV pin", () => {
    const webm = "https://edge.example/view/live+x.webm";
    expect(() => requireViewerProtocol(pinned("mkv", webm, { WEBM: webm }), "MKV")).toThrow(
      "Gateway did not return the requested playback output"
    );
  });

  it("keeps the MKV output for an MKV pin", () => {
    const mkv = "https://edge.example/view/live+x.mkv";
    const endpoints = requireViewerProtocol(
      pinned("mkv", mkv, { MKV: mkv, WEBM: "https://edge.example/view/live+x.webm" }),
      "MKV"
    );
    expect(Object.keys(endpoints.primary.outputs ?? {})).toEqual(["MKV"]);
  });

  it("accepts each new format by its outputs key", () => {
    for (const [protocol, key, url] of [
      ["MP3", "MP3", "https://edge.example/view/live+x.mp3"],
      ["LLHLS", "HLS_CMAF", "https://edge.example/view/cmaf/live+x/index.m3u8"],
      ["SRT", "SRT", "srt://edge.example:8889?streamid=live+x"],
      ["SRT_SUBTITLE", "SRT_SUBTITLE", "https://edge.example/view/live+x.srt"],
    ] as const) {
      const canonical = viewerProtocols[protocol];
      const endpoints = requireViewerProtocol(pinned(canonical, url, { [key]: url }), protocol);
      expect(Object.keys(endpoints.primary.outputs ?? {}), protocol).toEqual([key]);
    }
  });

  it("refuses an SRT pull pin answered with a SubRip file", () => {
    const srt = "https://edge.example/view/live+x.srt";
    expect(() => requireViewerProtocol(pinned("srt", srt, { SRT_SUBTITLE: srt }), "SRT")).toThrow(
      "Gateway did not return the requested playback format"
    );
  });
});
