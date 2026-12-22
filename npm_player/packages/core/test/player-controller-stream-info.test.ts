import { afterEach, describe, expect, it, vi } from "vitest";

import {
  PlayerController,
  buildQualityLevelsFromMistTracks,
  buildStreamInfoFromEndpoints,
  playbackSessionFromUrl,
  withQueryParam,
} from "../src/core/PlayerController";
import { normalizeMistSourceUrls } from "../src/core/MistSourceUrls";
import type { ContentEndpoints } from "../src/types";

describe("buildStreamInfoFromEndpoints", () => {
  it("splits combined capability codec strings into distinct audio and video tracks", () => {
    const endpoints: ContentEndpoints = {
      primary: {
        nodeId: "node-1",
        protocol: "WHEP",
        url: "https://example.com/live/whep",
        outputs: {
          WHEP: {
            protocol: "WHEP",
            url: "https://example.com/live/whep",
            capabilities: {
              supportsSeek: true,
              supportsQualitySwitch: false,
              hasAudio: true,
              hasVideo: true,
              codecs: ["avc1.42E01E,mp4a.40.2", "avc1.42E01E,opus"],
            },
          },
        },
      },
      fallbacks: [],
      metadata: { isLive: true },
    };

    const info = buildStreamInfoFromEndpoints(endpoints, "live-stream");
    expect(info).not.toBeNull();

    const tracks = info?.meta.tracks ?? [];
    expect(tracks).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ type: "video", codec: "H264", codecstring: "avc1.42E01E" }),
        expect.objectContaining({ type: "audio", codec: "AAC", codecstring: "mp4a.40.2" }),
        expect.objectContaining({ type: "audio", codec: "Opus", codecstring: "opus" }),
      ])
    );
  });
});

it("keeps E-AC3 distinct from AC3 in playback capability labels", () => {
  const endpoints: ContentEndpoints = {
    primary: {
      nodeId: "node",
      protocol: "HLS",
      url: "https://example.com/index.m3u8",
      outputs: {
        HLS: {
          protocol: "HLS",
          url: "https://example.com/index.m3u8",
          capabilities: {
            supportsSeek: true,
            supportsQualitySwitch: false,
            hasVideo: true,
            hasAudio: true,
            codecs: ["avc1.42E01E,ec-3"],
          },
        },
      },
    },
    fallbacks: [],
    metadata: { isLive: true },
  };
  expect(buildStreamInfoFromEndpoints(endpoints, "live")?.meta.tracks).toContainEqual(
    expect.objectContaining({ type: "audio", codec: "EAC-3", codecstring: "ec-3" })
  );
});

describe("client session URL stamping", () => {
  it("sets one idempotent query parameter without losing a fragment", () => {
    const once = withQueryParam("https://edge.test/view?tkn=1#frag", "fwsid", "attach-1");
    expect(once).toBe("https://edge.test/view?tkn=1&fwsid=attach-1#frag");
    expect(withQueryParam(once, "fwsid", "attach-2")).toBe(
      "https://edge.test/view?tkn=1&fwsid=attach-2#frag"
    );
  });

  it("stamps every endpoint only when the telemetry-gated attach id exists", () => {
    const controller = new PlayerController({
      contentId: "live-1",
      playerManager: { on: vi.fn(() => () => {}) } as any,
    });
    (controller as any).endpoints = {
      primary: {
        nodeId: "node-1",
        protocol: "WHEP",
        url: "https://edge.test/whep?tkn=1",
        outputs: { HLS: { protocol: "HLS", url: "https://edge.test/hls.m3u8?tkn=1" } },
      },
      fallbacks: [{ nodeId: "node-2", protocol: "MP4", url: "https://edge2.test/v.mp4" }],
    };

    (controller as any).applyPlaybackAuthToEndpoints();
    expect((controller as any).endpoints.primary.url).not.toContain("fwsid");

    (controller as any).clientSessionId = "attach-1";
    (controller as any).applyPlaybackAuthToEndpoints();
    expect((controller as any).endpoints.primary.url).toContain("fwsid=attach-1");
    expect((controller as any).endpoints.primary.outputs.HLS.url).toContain("fwsid=attach-1");
    expect((controller as any).endpoints.fallbacks[0].url).toContain("fwsid=attach-1");
  });

  it("preserves Mist tokens while applying query-mode viewer auth to discovered sources", () => {
    const controller = new PlayerController({
      contentId: "live-1",
      playbackAuth: { token: "viewer-jwt", transport: "query" },
      playerManager: { on: vi.fn(() => () => {}) } as any,
    });
    const info = (controller as any).applyPlaybackAuthToStreamInfo({
      source: [
        {
          type: "html5/application/vnd.apple.mpegurl",
          url: "https://edge.test/view/hls/live/index.m3u8?tkn=mist-token",
        },
      ],
      meta: { tracks: [] },
      type: "live",
    });

    // A FrameWorks edge reads the viewer JWT as fwjwt; Mist would read `jwt` as its session
    // token in place of the playback session.
    expect(info.source[0].url).toBe(
      "https://edge.test/view/hls/live/index.m3u8?tkn=mist-token&fwjwt=viewer-jwt"
    );

    (controller as any).endpointMode = "direct-mist";
    const direct = (controller as any).applyPlaybackAuthToStreamInfo({
      source: [{ type: "html5/video/mp4", url: "https://mist.test/view/live.mp4" }],
      meta: { tracks: [] },
      type: "live",
    });
    expect(direct.source[0].url).toBe("https://mist.test/view/live.mp4?jwt=viewer-jwt");
  });

  it("sends the viewer JWT on its own Mist stream info requests", async () => {
    // A protected stream answers json_<stream>.js only to a request carrying its credential.
    const realFetch = globalThis.fetch;
    const fetchMock = vi.fn(
      async () => new Response(JSON.stringify({ type: "live", source: [], meta: { tracks: {} } }))
    );
    globalThis.fetch = fetchMock as any;
    try {
      const query = new PlayerController({
        contentId: "live-1",
        playbackAuth: { token: "viewer-jwt", transport: "query" },
        playerManager: { on: vi.fn(() => () => {}) } as any,
      });
      await (query as any).fetchMistStreamInfo("https://edge.test/view/", "live+s", "test");
      const queryUrl = new URL(fetchMock.mock.calls[0][0] as string);
      expect(queryUrl.pathname).toBe("/view/json_live%2Bs.js");
      expect(queryUrl.searchParams.get("fwjwt")).toBe("viewer-jwt");
      expect((query as any).playbackAuthQueryParam()).toEqual({
        name: "fwjwt",
        value: "viewer-jwt",
      });

      (query as any).endpointMode = "direct-mist";
      await (query as any).fetchMistStreamInfo("https://mist.test", "live", "test");
      expect(new URL(fetchMock.mock.calls[1][0] as string).searchParams.get("jwt")).toBe(
        "viewer-jwt"
      );

      const header = new PlayerController({
        contentId: "live-1",
        playbackAuth: { token: "viewer-jwt", transport: "header" },
        playerManager: { on: vi.fn(() => () => {}) } as any,
      });
      await (header as any).fetchMistStreamInfo("https://edge.test/view", "live+s", "test");
      const [headerUrl, headerInit] = fetchMock.mock.calls[2] as unknown as [string, RequestInit];
      expect(headerUrl).not.toContain("viewer-jwt");
      expect(headerInit.headers).toEqual({ Authorization: "Bearer viewer-jwt" });
      expect((header as any).playbackAuthQueryParam()).toBeNull();

      const anonymous = new PlayerController({
        contentId: "live-1",
        playerManager: { on: vi.fn(() => () => {}) } as any,
      });
      expect((anonymous as any).playbackAuthQueryParam()).toBeNull();
    } finally {
      globalThis.fetch = realFetch;
    }
  });

  it("reports session telemetry under the playback session the platform issued", () => {
    const session = "0192f3a1-4b2c-7d3e-8f40-123456789abc";
    const controller = new PlayerController({
      contentId: "live-1",
      telemetry: { session: true },
      playerManager: { on: vi.fn(() => () => {}) } as any,
    });
    (controller as any).clientSessionId = "attach-1";
    (controller as any).endpoints = {
      primary: {
        nodeId: "node-1",
        protocol: "HLS",
        url: `https://edge.test/hls/live/index.m3u8?tkn=${session}`,
        outputs: { MP4: { protocol: "MP4", url: `https://edge.test/live.mp4?tkn=${session}` } },
      },
      fallbacks: [],
    };
    (controller as any).applyPlaybackAuthToEndpoints();
    expect((controller as any).clientSessionId).toBe(session);
    expect((controller as any).endpoints.primary.outputs.MP4.url).toContain(`fwsid=${session}`);

    expect(playbackSessionFromUrl("https://edge.test/v.mp4?tkn=3735928559")).toBeNull();
    expect(playbackSessionFromUrl(`https://edge.test/v.mp4?tkn=${session}#t=1`)).toBe(session);
  });
});

describe("normalizeMistSourceUrls", () => {
  it("pins relative and host-only Mist source URLs to the selected edge origin", () => {
    const sources = normalizeMistSourceUrls(
      [
        { type: "html5/video/mp4", url: "/view/live%2Bdemo.mp4?tkn=1" },
        { type: "html5/video/mp4", url: "http://localhost/view/live%2Bdemo.mp4?tkn=1" },
        { type: "ws/video/raw", url: "ws://localhost/view/live%2Bdemo.raw?tkn=1" },
        { type: "ws/video/mp4", url: "/view/live%2Bdemo.mp4?tkn=1" },
      ],
      "http://localhost:18090"
    );

    expect(sources?.map((s) => s.url)).toEqual([
      "http://localhost:18090/view/live%2Bdemo.mp4?tkn=1",
      "http://localhost:18090/view/live%2Bdemo.mp4?tkn=1",
      "ws://localhost:18090/view/live%2Bdemo.raw?tkn=1",
      "ws://localhost:18090/view/live%2Bdemo.mp4?tkn=1",
    ]);
  });
});

describe("normalizeMistSourceUrls with a hostile edge", () => {
  const edge = "https://edge.example";
  afterEach(() => vi.unstubAllGlobals());

  it("takes only the named fields of a source", () => {
    const [source] = normalizeMistSourceUrls(
      [
        {
          type: "whep",
          url: "/webrtc/live",
          hrn: "WebRTC",
          priority: 9,
          simul_tracks: 2,
          headers: { "X-CSRF-Token": "1" },
          mistPlayerUrl: "https://edge.example/evil.js",
          player_url: "https://edge.example/evil.js",
          subtitles: [{ label: "x", lang: "en", src: "https://edge.example/x.vtt" }],
          iceServers: [{ urls: "turn:edge.example" }],
          streamName: "other",
        },
      ],
      edge
    )!;
    expect(source).toEqual({
      type: "whep",
      url: "https://edge.example/webrtc/live",
      hrn: "WebRTC",
      priority: 9,
      simul_tracks: 2,
    });
  });

  it.each(["javascript:alert(1)", "data:text/html,x", "blob:https://edge.example/1", "file:///x"])(
    "drops a source at %s",
    (url) => {
      expect(normalizeMistSourceUrls([{ type: "html5/video/mp4", url }], edge)).toEqual([]);
    }
  );

  it("ignores malformed entries", () => {
    expect(
      normalizeMistSourceUrls([null, "x", {}, { type: 1, url: "/a" }, { type: "whep" }], edge)
    ).toEqual([]);
    expect(normalizeMistSourceUrls("x", edge)).toBeUndefined();
  });

  it("drops sources on the embedding page's origin unless the edge is served from it", () => {
    vi.stubGlobal("location", new URL("https://app.example/view"));
    const sources = [
      { type: "whep", url: "https://app.example/account/delete" },
      { type: "ws/video/mp4", url: "wss://app.example/socket" },
      { type: "whep", url: "/webrtc/live" },
    ];
    expect(normalizeMistSourceUrls(sources, edge)?.map((s) => s.url)).toEqual([
      "https://edge.example/webrtc/live",
    ]);
    expect(normalizeMistSourceUrls(sources, "https://app.example/mist")).toHaveLength(3);
    expect(normalizeMistSourceUrls(sources, "/mist")).toHaveLength(3);
  });
});

describe("PlayerController Mist edge hydration", () => {
  it("uses the selected MistServer as authority for protocols and track metadata", async () => {
    const controller = new PlayerController({
      contentId: "pb_demo_live_001",
      contentType: "live",
      playerManager: {
        on: vi.fn(() => () => {}),
      } as any,
    });
    (controller as any).endpoints = {
      primary: {
        nodeId: "edge-1",
        protocol: "MP4",
        url: "http://localhost:18090/view/live%2Bdemo_live_stream_001.mp4?tkn=1",
        outputs: {
          MP4: {
            protocol: "MP4",
            url: "http://localhost:18090/view/live%2Bdemo_live_stream_001.mp4?tkn=1",
          },
        },
      },
      fallbacks: [],
      metadata: {
        contentId: "live+demo_live_stream_001",
        thumbnailAssets: { assetKey: "asset-1", posterUrl: "https://cdn/poster.jpg" },
      },
    };
    (controller as any).setMetadataSeed((controller as any).endpoints.metadata);

    const requested: string[] = [];
    (controller as any).fetchMistStreamInfo = vi.fn(
      async (_baseUrl: string, streamName: string) => {
        requested.push(streamName);
        if (streamName !== "live+demo_live_stream_001") {
          throw new Error("wrong stream");
        }
        return {
          type: "live",
          capa: { datachannels: true },
          source: [
            {
              type: "html5/video/mp4",
              url: "http://localhost/view/live%2Bdemo_live_stream_001.mp4?tkn=1",
            },
            {
              type: "html5/application/vnd.apple.mpegurl",
              url: "/view/hls/live%2Bdemo_live_stream_001/index.m3u8?tkn=1",
            },
            { type: "whep", url: "/view/webrtc/live%2Bdemo_live_stream_001?tkn=1" },
          ],
          meta: {
            tracks: {
              video: { type: "video", codec: "H264", width: 800, height: 600, idx: 1, bframes: 1 },
              audio: { type: "audio", codec: "AAC", idx: 2 },
            },
          },
        };
      }
    );

    await (controller as any).hydrateFromSelectedMistEdge("pb_demo_live_001");

    expect(requested).toEqual(["live+demo_live_stream_001"]);
    expect((controller as any).streamInfo.source.map((s: { type: string }) => s.type)).toEqual([
      "html5/video/mp4",
      "html5/application/vnd.apple.mpegurl",
      "whep",
    ]);
    expect(
      (controller as any).streamInfo.source.every(
        (source: { mistDatachannels?: boolean }) => source.mistDatachannels === true
      )
    ).toBe(true);
    expect((controller as any).streamInfo.source[0].url).toBe(
      "http://localhost:18090/view/live%2Bdemo_live_stream_001.mp4?tkn=1"
    );
    expect((controller as any).streamInfo.source[1].url).toBe(
      "http://localhost:18090/view/hls/live%2Bdemo_live_stream_001/index.m3u8?tkn=1"
    );
    expect((controller as any).streamInfo.meta.tracks[0]).toEqual(
      expect.objectContaining({ bframes: 1 })
    );
    expect((controller as any)._thumbnailAssets).toEqual(
      expect.objectContaining({ assetKey: "asset-1" })
    );
  });

  it("maps API seeks into the Mist metadata timeline", () => {
    const controller = new PlayerController({
      contentId: "pb_demo_live_001",
      contentType: "live",
      playerManager: {
        on: vi.fn(() => () => {}),
      } as any,
    });
    const playerSeek = vi.fn();
    const metadataSeek = vi.fn();

    (controller as any).currentPlayer = {
      seek: playerSeek,
      getSeekableRange: () => ({ start: 0, end: 50_000 }),
    };
    (controller as any).metaTrackManager = {
      onSeek: metadataSeek,
      getServerSeekableRange: () => ({ start: 3_700_000, end: 3_750_000 }),
    };

    controller.seek(45_000);

    expect(playerSeek).toHaveBeenCalledWith(45_000);
    expect(metadataSeek).toHaveBeenCalledWith(3745);
  });

  it("treats Firefox fMP4 decode errors as hard fallback failures", () => {
    const controller = new PlayerController({
      contentId: "pb_demo_live_001",
      contentType: "live",
      playerManager: {
        on: vi.fn(() => () => {}),
      } as any,
    });

    expect(
      (controller as any).shouldAttemptFallback(
        "Media resource could not be decoded: Invalid Top-Level Box"
      )
    ).toBe(true);
  });
});

describe("buildQualityLevelsFromMistTracks", () => {
  it("preserves normalized bitrates without converting them twice", () => {
    const [quality] = buildQualityLevelsFromMistTracks({
      main: { type: "video", bitrate: 4_000_000, bps: 500_000 },
    });
    expect(quality.bitrate).toBe(4_000_000);
    expect(quality.label).toBe("4.0 Mbps");
  });

  it("keeps Mist byte rates for selection and converts display metadata to bits", () => {
    const controller = new PlayerController({
      contentId: "live-bitrate",
      playerManager: { on: vi.fn(() => () => {}) } as any,
    });
    const state = controller as any;
    const tracks = { main: { type: "video", codec: "H264", idx: 1, bps: 25_000 } };
    expect(state.parseMistTracks(tracks)[0].bps).toBe(25_000);
    expect(state.buildMetadataTracks(tracks)[0].bitrate).toBe(200_000);
    expect(buildQualityLevelsFromMistTracks(tracks)[0].bitrate).toBe(200_000);
  });

  it("hides JPEG preview tracks when real video is available", () => {
    const qualities = buildQualityLevelsFromMistTracks({
      preview: { type: "video", codec: "JPEG", lang: "pre", width: 320, height: 180 },
      thumb: { type: "video", codec: "JPEG", lang: "thumbnails", width: 160, height: 90 },
      main: {
        type: "video",
        codec: "H264",
        width: 1920,
        height: 1080,
        fpks: 30_000,
        bps: 500_000,
      },
      audio: { type: "audio", codec: "AAC" },
    });

    expect(qualities).toEqual([
      {
        id: "main",
        label: "1920x1080@30fps 4.0 Mbps",
        width: 1920,
        height: 1080,
        bitrate: 4_000_000,
      },
    ]);
  });

  it("keeps JPEG tracks when no real video exists", () => {
    const qualities = buildQualityLevelsFromMistTracks({
      preview: { type: "video", codec: "JPEG", lang: "pre", width: 320, height: 180 },
    });

    expect(qualities).toEqual([
      {
        id: "preview",
        label: "320x180",
        width: 320,
        height: 180,
        bitrate: undefined,
      },
    ]);
  });
});
