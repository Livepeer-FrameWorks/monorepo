import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";

const mocks = vi.hoisted(() => ({ fetch: vi.fn() }));
vi.mock("$houdini", () => ({
  ResolvePlaybackFormatsStore: class {
    fetch = mocks.fetch;
  },
}));
vi.mock("$lib/stores/streaming-config.svelte", () => ({ getStreamingConfig: () => null }));
// jsdom serves from localhost, so the dashboard uses its env endpoints.
vi.stubEnv("VITE_STREAMING_PLAY_URL", "https://play.example.com");
vi.stubEnv("VITE_STREAMING_EDGE_URL", "https://edge.example.com");
const { default: PlaybackProtocols } = await import("$lib/components/PlaybackProtocols.svelte");

function urls(): string[] {
  return screen.getAllByRole("textbox").map((input) => (input as HTMLInputElement).value);
}

beforeEach(() => {
  mocks.fetch.mockReset();
});
afterEach(cleanup);

describe("playback protocols panel", () => {
  it("lists /play links first and asks the API for edge URLs only when expanded", async () => {
    mocks.fetch.mockResolvedValue({
      data: {
        resolveViewerEndpoint: {
          primary: {
            nodeId: "edge-1",
            formats: [
              {
                format: "hls",
                url: "https://edge-1.example/view/hls/live+x/index.m3u8",
                outputKey: "HLS",
                protocol: "HLS",
                transport: "HTTP",
                kind: "MEDIA",
              },
              {
                format: "rtsp",
                url: "rtsp://edge-1.example:5554/live+x",
                outputKey: "RTSP",
                protocol: "RTSP",
                transport: "DIRECT",
                kind: "MEDIA",
              },
              {
                format: "wsmp4",
                url: "wss://edge-1.example/view/live+x.mp4",
                outputKey: "MEWS",
                protocol: "MEWS",
                transport: "WEBSOCKET",
                kind: "MEDIA",
              },
            ],
          },
        },
      },
    });
    render(PlaybackProtocols, { contentId: "pid", contentType: "live" });

    expect(urls()).toEqual([
      "https://play.example.com/play/pid/hls/index.m3u8",
      "https://play.example.com/play/pid/cmaf/index.m3u8",
      "https://play.example.com/play/pid/cmaf/index.mpd",
      "https://play.example.com/play/pid/whep",
      "https://play.example.com/play/pid.mp4",
      "https://play.example.com/play/pid.webm",
    ]);
    expect(mocks.fetch).not.toHaveBeenCalled();

    await fireEvent.click(screen.getByRole("button", { name: /Show Advanced Protocols/ }));
    expect(await screen.findByDisplayValue("rtsp://edge-1.example:5554/live+x")).toBeTruthy();
    expect(screen.getByDisplayValue("wss://edge-1.example/view/live+x.mp4")).toBeTruthy();
    expect(screen.getByDisplayValue("https://play.example.com/play/pid.mkv")).toBeTruthy();
    expect(screen.getByDisplayValue("https://play.example.com/play/pid.mp3")).toBeTruthy();
    expect(urls()).not.toContain("https://edge-1.example/view/hls/live+x/index.m3u8");
    expect(urls().filter((url) => !url.startsWith("https://play.example.com/play/pid"))).toEqual([
      "rtsp://edge-1.example:5554/live+x",
      "wss://edge-1.example/view/live+x.mp4",
    ]);
    expect(mocks.fetch).toHaveBeenCalledWith({
      policy: "NetworkOnly",
      variables: { contentId: "pid" },
    });
  });

  it("says edge URLs appear once the content can be played", async () => {
    mocks.fetch.mockImplementation(() => Promise.reject(new Error("offline")));
    render(PlaybackProtocols, { contentId: "pid", contentType: "live" });
    await fireEvent.click(screen.getByRole("button", { name: /Show Advanced Protocols/ }));
    expect(await screen.findByText(/Edge URLs appear once it can be played/)).toBeTruthy();
  });
});
