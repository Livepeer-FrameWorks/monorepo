import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";

const mocks = vi.hoisted(() => ({
  mutate: vi.fn(),
  assign: vi.fn(),
  toast: { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() },
}));
vi.mock("$houdini", () => ({
  CreateMediaDownloadStore: class {
    mutate = mocks.mutate;
  },
  ResolvePlaybackFormatsStore: class {
    fetch = vi.fn();
  },
}));
vi.mock("$lib/stores/toast.js", () => ({ toast: mocks.toast }));
vi.mock("$lib/stores/streaming-config.svelte", () => ({ getStreamingConfig: () => null }));
vi.stubEnv("VITE_STREAMING_PLAY_URL", "https://play.example.com");
vi.stubEnv("VITE_STREAMING_EDGE_URL", "https://edge.example.com");
const { default: ArtefactsTabPanel } =
  await import("$lib/components/stream-details/ArtefactsTabPanel.svelte");

const originalLocation = window.location;

beforeEach(() => {
  mocks.mutate.mockReset();
  mocks.assign.mockReset();
  mocks.toast.error.mockReset();
  Object.defineProperty(window, "location", {
    configurable: true,
    value: { ...originalLocation, assign: mocks.assign },
  });
});
afterEach(() => {
  cleanup();
  Object.defineProperty(window, "location", { configurable: true, value: originalLocation });
});

function renderPanel() {
  return render(ArtefactsTabPanel, {
    props: {
      recordings: [],
      clips: [
        {
          id: "clip-uuid",
          clipHash: "cliphash",
          playbackId: "clipplay",
          title: "Goal",
          status: "ready",
          createdAt: "2026-12-18T21:30:00Z",
        },
      ],
      vodArtifacts: [
        {
          id: "chapter-uuid",
          artifactHash: "chapterhash",
          playbackId: "chapterplay",
          originType: "dvr_chapter",
          status: "ready",
          createdAt: "2026-12-18T23:30:00Z",
        },
      ],
    },
  });
}

describe("media download actions", () => {
  it("downloads a clip and a chapter through a grant instead of a playback link", async () => {
    mocks.mutate.mockResolvedValue({
      data: {
        createMediaDownload: {
          __typename: "MediaDownload",
          url: "https://store.example/media?signature=abc",
          filename: "Goal 2026-12-18 2130-2131 UTC.mkv",
        },
      },
    });
    const { container } = renderPanel();
    expect(container.querySelector('a[href*="/play/"]')).toBeNull();

    await fireEvent.click(screen.getByTitle("Download clip"));
    await waitFor(() =>
      expect(mocks.assign).toHaveBeenCalledWith("https://store.example/media?signature=abc")
    );
    expect(mocks.mutate).toHaveBeenLastCalledWith({ id: "cliphash" });

    await fireEvent.click(screen.getByTitle("Download chapter"));
    await waitFor(() => expect(mocks.mutate).toHaveBeenLastCalledWith({ id: "chapterhash" }));
    expect(mocks.assign).toHaveBeenCalledTimes(2);
  });

  it("shows the refusal and does not navigate", async () => {
    mocks.mutate.mockResolvedValue({
      data: {
        createMediaDownload: {
          __typename: "ValidationError",
          message: "This media is still being saved to storage; try again shortly",
        },
      },
    });
    renderPanel();
    await fireEvent.click(screen.getByTitle("Download chapter"));
    await waitFor(() =>
      expect(mocks.toast.error).toHaveBeenCalledWith(
        "This media is still being saved to storage; try again shortly"
      )
    );
    expect(mocks.assign).not.toHaveBeenCalled();
  });
});
