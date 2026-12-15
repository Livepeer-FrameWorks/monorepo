import { beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

let streamingConfig: unknown = null;

vi.mock("$lib/stores/streaming-config.svelte", () => ({
  getStreamingConfig: () => streamingConfig,
}));

async function loadConfig() {
  vi.resetModules();
  return import("$lib/config");
}

describe("streaming URL config", () => {
  // player-core resolves to its TypeScript sources; transforming that module
  // graph once here keeps its cost out of every test's timeout, and the
  // transform cache survives the vi.resetModules() in loadConfig.
  beforeAll(async () => {
    await import("@livepeer-frameworks/player-core");
  }, 60_000);

  beforeEach(() => {
    streamingConfig = null;
    vi.unstubAllEnvs();
    vi.stubEnv("VITE_STREAMING_INGEST_URL", "https://ingest.example.com");
    vi.stubEnv("VITE_STREAMING_PLAY_URL", "https://play.example.com/view");
    vi.stubEnv("VITE_STREAMING_EDGE_URL", "https://edge.example.com");
  });

  it("does not synthesize TLS schemes for direct Mist ingest protocols", async () => {
    streamingConfig = {
      tenantIngestDomain: "tenant-ingest.example.com",
      tenantPlayDomain: "tenant-play.example.com",
      tenantEdgeDomain: "tenant-edge.example.com",
      rtmpPort: 1935,
      srtPort: 8889,
    };

    const { getIngestUrls, getRtmpServerUrl } = await loadConfig();

    expect(getIngestUrls("stream-key")).toMatchObject({
      rtmp: "rtmp://tenant-ingest.example.com:1935/live/stream-key",
      srt: "srt://tenant-ingest.example.com:8889?streamid=stream-key&latency=200&mode=caller",
      whip: "https://tenant-ingest.example.com/webrtc/stream-key",
      mkv: "https://tenant-ingest.example.com/stream-key.mkv",
    });
    expect(getRtmpServerUrl()).toBe("rtmp://tenant-ingest.example.com:1935/live");
  });

  // Edge URLs for WebSocket and direct protocols depend on the node Foghorn
  // selects; the dashboard used to invent them (rtsp .../play/<id>, dtsc on
  // :4200/play/<id>, ws on the loopback-only :8080).
  it("builds only Foghorn /play links, never edge URLs", async () => {
    streamingConfig = {
      tenantIngestDomain: "tenant-ingest.example.com",
      tenantPlayDomain: "tenant-play.example.com",
      tenantEdgeDomain: "tenant-edge.example.com",
      rtmpPort: 1935,
      srtPort: 8889,
    };

    const { getContentDeliveryUrls } = await loadConfig();
    const urls = getContentDeliveryUrls("playback-id", "live") as unknown as Record<
      string,
      unknown
    >;
    const built: string[] = [];
    const collect = (value: unknown) => {
      if (typeof value === "string" && /^[a-z][a-z0-9+.-]*:\/\//i.test(value)) built.push(value);
      else if (value && typeof value === "object") Object.values(value).forEach(collect);
    };
    collect({ ...urls, embed: undefined, share: undefined });
    expect(built.length).toBeGreaterThan(0);
    for (const url of built) {
      expect(url).toMatch(/^https:\/\/tenant-play\.example\.com\/play\/playback-id[./]/);
    }
  });

  it("links every HTTP format of the registry through /play", async () => {
    streamingConfig = {
      tenantIngestDomain: "tenant-ingest.example.com",
      tenantPlayDomain: "tenant-play.example.com",
      tenantEdgeDomain: "tenant-edge.example.com",
      rtmpPort: 1935,
      srtPort: 8889,
    };
    const { getContentDeliveryUrls } = await loadConfig();
    const { PLAYBACK_FORMATS } = await import("@livepeer-frameworks/player-core");

    const { byFormat, links } = getContentDeliveryUrls("pid", "clip");
    const base = "https://tenant-play.example.com/play/pid";
    expect(byFormat).toMatchObject({
      hls: `${base}/hls/index.m3u8`,
      llhls: `${base}/cmaf/index.m3u8`,
      dash: `${base}/cmaf/index.mpd`,
      mss: `${base}/cmaf/Manifest`,
      hds: `${base}/dynamic/manifest.f4m`,
      whep: `${base}/whep`,
      mp4: `${base}.mp4`,
      mkv: `${base}.mkv`,
      "3gp": `${base}.3gp`,
      mp3: `${base}.mp3`,
      ogg: `${base}.ogg`,
      srt: `${base}.srt`,
      webvtt: `${base}.webvtt`,
      mist_html: `${base}.html`,
    });
    const http = PLAYBACK_FORMATS.filter((format) => format.handler === "http").map((f) => f.id);
    expect(links.map((link) => link.format)).toEqual(http);
    for (const id of [
      "webrtc",
      "wsmp4",
      "h264_ws",
      "raw_ws",
      "json_ws",
      "rtmp",
      "rtsp",
      "srt_pull",
      "dtsc",
    ]) {
      expect(byFormat).not.toHaveProperty(id);
    }
    expect(links.filter((link) => link.primary).map((link) => link.format)).toEqual([
      "hls",
      "llhls",
      "dash",
      "whep",
      "mp4",
      "webm",
    ]);
  });

  it("labels every registry format", async () => {
    const { PLAYBACK_FORMAT_LABELS } = await loadConfig();
    const { PLAYBACK_FORMATS } = await import("@livepeer-frameworks/player-core");
    expect(Object.keys(PLAYBACK_FORMAT_LABELS).sort()).toEqual(
      PLAYBACK_FORMATS.map((format) => format.id).sort()
    );
  });

  it("takes WebSocket and direct edge URLs from the API answer", async () => {
    const { edgePlaybackEndpoints } = await loadConfig();
    expect(
      edgePlaybackEndpoints([
        { format: "hls", url: "https://edge.example/view/hls/live+x/index.m3u8" },
        { format: "webrtc", url: "wss://edge.example/view/webrtc/live+x" },
        { format: "wsmp4", url: "wss://edge.example/view/live+x.mp4" },
        { format: "rtsp", url: "rtsp://edge.example:5554/live+x" },
        { format: "srt_pull", url: "srt://edge.example:8889?streamid=live+x" },
        { format: "srt", url: "https://edge.example/view/live+x.srt" },
        { format: "future_format", url: "https://edge.example/view/live+x.future" },
        { format: "dtsc", url: "" },
      ]).map(({ format, url, label }) => [format, url, label])
    ).toEqual([
      ["webrtc", "wss://edge.example/view/webrtc/live+x", "WebRTC (WebSocket)"],
      ["wsmp4", "wss://edge.example/view/live+x.mp4", "MP4 (WebSocket)"],
      ["rtsp", "rtsp://edge.example:5554/live+x", "RTSP"],
      ["srt_pull", "srt://edge.example:8889?streamid=live+x", "SRT"],
    ]);
  });
});
