import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import StoragePage from "../../src/routes/account/storage/+page.svelte";

const mocks = vi.hoisted(() => ({
  artifacts: vi.fn(),
  deleteVod: vi.fn(),
  success: vi.fn(),
  error: vi.fn(),
}));

vi.mock("$houdini", async () => {
  const { readable } = await import("svelte/store");
  class Store {
    subscribe = readable({ data: null, fetching: false }).subscribe;
    fetch = vi.fn().mockResolvedValue({ data: null });
    mutate = vi.fn().mockResolvedValue({ data: null });
  }
  return {
    fragment: () => readable(null),
    GetStorageUsageStore: Store,
    GetStreamsConnectionStore: Store,
    StreamCoreFieldsStore: Store,
    DeleteClipStore: Store,
    DeleteDVRStore: Store,
    GetStorageArtifactsConnectionStore: class extends Store {
      fetch = mocks.artifacts;
    },
    DeleteVodAssetStore: class extends Store {
      mutate = mocks.deleteVod;
    },
  };
});
vi.mock("$lib/stores/toast", () => ({ toast: { success: mocks.success, error: mocks.error } }));
vi.mock("$lib/components/account/MediaRetentionPanel.svelte", () => ({ default: () => {} }));
vi.mock("$lib/components/library/AssetRetentionDialog.svelte", () => ({ default: () => {} }));
vi.mock("$lib/components/charts/BreakdownChart.svelte", () => ({ default: () => {} }));

const node = (kind: string, title: string) => ({
  key: title,
  id: title,
  kind,
  hash: `hash-${title}`,
  title,
  secondaryLabel: "",
  streamTitle: "Stream",
  sizeBytes: 1024,
  status: "ready",
  isSynced: true,
  hasLocalCopy: false,
  createdAt: "2026-11-11T12:00:00Z",
  updatedAt: null,
  expiresAt: null,
  effectiveRetention: null,
  storageCost: null,
});

async function rowOf(title: string) {
  const cell = (await screen.findAllByText(title))[0];
  return within(cell.closest("tr") as HTMLElement);
}

beforeEach(() => {
  mocks.artifacts.mockResolvedValue({
    data: {
      storageArtifactsConnection: {
        nodes: [node("VOD", "holiday.mp4"), node("CHAPTER", "chapter-one")],
        totalCount: 2,
        hasNextPage: false,
      },
    },
  });
  vi.spyOn(window, "confirm").mockReturnValue(true);
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("storage page actions", () => {
  it("offers no delete or retention change for a chapter", async () => {
    render(StoragePage);
    const chapter = await rowOf("chapter-one");
    expect(chapter.queryByTitle("Delete")).toBeNull();
    expect(chapter.queryByTitle("Change retention")).toBeNull();
    expect(chapter.getByText("Managed by its recording")).toBeTruthy();
    const upload = await rowOf("holiday.mp4");
    expect(upload.getByTitle("Delete")).toBeTruthy();
    expect(upload.getByTitle("Change retention")).toBeTruthy();
  });

  it.each([
    ["is rejected", () => mocks.deleteVod.mockRejectedValue(new Error("refused"))],
    ["returns no result", () => mocks.deleteVod.mockResolvedValue({ data: null })],
  ])("tells the customer when a delete %s", async (_name, arrange) => {
    arrange();
    render(StoragePage);
    await fireEvent.click((await rowOf("holiday.mp4")).getByTitle("Delete"));
    await waitFor(() => expect(mocks.error).toHaveBeenCalledWith("Failed to delete VOD"));
    expect(mocks.success).not.toHaveBeenCalled();
  });
});
