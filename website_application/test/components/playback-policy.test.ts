import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";

const mocks = vi.hoisted(() => ({
  mutate: vi.fn(),
  artifacts: vi.fn(),
  chapters: vi.fn(),
  parentPolicy: vi.fn(),
}));

vi.mock("$houdini", async () => {
  const { readable, writable } = await import("svelte/store");
  function store(fetch: (args: unknown) => Promise<{ data: unknown }>) {
    return class {
      constructor() {
        const state = writable<{ fetching: boolean; data: unknown }>({
          fetching: false,
          data: null,
        });
        return {
          subscribe: state.subscribe,
          fetch: async (args: unknown) => {
            const result = await fetch(args);
            state.set({ fetching: false, data: result.data });
            return result;
          },
        };
      }
    };
  }
  return {
    fragment: (value: unknown) => readable(value),
    GetSigningKeysConnectionStore: store(async () => ({
      data: { signingKeysConnection: { edges: [] } },
    })),
    SetPlaybackPolicyStore: class {
      mutate = mocks.mutate;
    },
    TestPlaybackAccessStore: class {
      mutate = vi.fn();
    },
    UpdateMediaRetentionStore: class {
      mutate = vi.fn();
    },
    ResetMediaRetentionOverrideStore: class {
      mutate = vi.fn();
    },
    CreateMediaDownloadStore: class {
      mutate = vi.fn();
    },
    GetStorageArtifactsConnectionStore: store((args) => mocks.artifacts(args)),
    GetRecordingChaptersStore: store((args) => mocks.chapters(args)),
    GetRecordingPlaybackPolicyStore: store((args) => mocks.parentPolicy(args)),
    GetStreamingConfigStore: store(async () => ({ data: null })),
    GetCapabilitiesStore: store(async () => ({ data: null })),
  };
});

const { default: PlaybackAuthTabPanel } =
  await import("$lib/components/stream-details/PlaybackAuthTabPanel.svelte");
const { default: LibraryAssetPage } = await import("../../src/routes/library/[hash]/+page.svelte");
const { page } = await import("$app/state");

const APPLY_LABEL = "Also apply to existing recordings and clips";

beforeEach(() => {
  vi.clearAllMocks();
  mocks.mutate.mockResolvedValue({
    data: { setPlaybackPolicy: { __typename: "Stream", id: "stream-1", playbackPolicy: null } },
  });
});

afterEach(async () => {
  cleanup();
  await new Promise((resolve) => setTimeout(resolve, 50));
});

function submittedInput() {
  expect(mocks.mutate).toHaveBeenCalledTimes(1);
  return mocks.mutate.mock.calls[0][0].input;
}

describe("stream playback policy: apply to existing media", () => {
  it("is off by default and a save sends applyToExistingMedia false", async () => {
    render(PlaybackAuthTabPanel, { streamId: "stream-1" });

    const checkbox = screen.getByLabelText(APPLY_LABEL);
    expect(checkbox.getAttribute("data-state")).toBe("unchecked");
    expect(screen.getByText(/Ended recordings, their chapters\s+and clips keep/)).toBeTruthy();

    await fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await waitFor(() => expect(mocks.mutate).toHaveBeenCalled());
    expect(submittedInput()).toMatchObject({ streamId: "stream-1", applyToExistingMedia: false });
  });

  it("sends applyToExistingMedia true once chosen, says what it replaces, and clears after the save", async () => {
    render(PlaybackAuthTabPanel, { streamId: "stream-1" });

    await fireEvent.click(screen.getByLabelText(APPLY_LABEL));
    expect(
      screen.getByText(/replacing any\s+custom policies set on them. Uploaded VODs are not changed/)
    ).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await waitFor(() => expect(mocks.mutate).toHaveBeenCalled());
    expect(submittedInput()).toMatchObject({ streamId: "stream-1", applyToExistingMedia: true });
    await waitFor(() =>
      expect(screen.getByLabelText(APPLY_LABEL).getAttribute("data-state")).toBe("unchecked")
    );
  });
});

function artifactNode(overrides: Record<string, unknown>) {
  return {
    key: "k",
    originType: null,
    parentRecordingId: null,
    kind: "DVR",
    id: "rec-uuid",
    hash: "dvrhash1",
    playbackId: null,
    streamId: "stream-1",
    streamTitle: "Studio",
    title: "Studio recording",
    secondaryLabel: null,
    description: null,
    errorMessage: null,
    processingWaitReason: null,
    originalFile: null,
    sizeBytes: 0,
    status: "completed",
    storageLocation: null,
    storageClusterId: null,
    syncStatus: null,
    isSynced: false,
    isFinalized: false,
    hasLocalCopy: null,
    createdAt: "2026-12-01T10:00:00Z",
    updatedAt: "2026-12-01T10:00:00Z",
    expiresAt: null,
    effectiveRetention: null,
    storageCost: null,
    deleteId: "dvrhash1",
    retentionId: "dvrhash1",
    thumbnailUrl: null,
    durationSeconds: null,
    tracks: [],
    thumbnailAssets: null,
    ...overrides,
  };
}

function artifactsResult(node: Record<string, unknown>) {
  return {
    data: {
      storageArtifactsConnection: {
        nodes: [node],
        totalCount: 1,
        hasNextPage: false,
        limit: 1,
        offset: 0,
        lifecycleAvailable: true,
        kindCounts: null,
      },
    },
  };
}

describe("library asset playback policy", () => {
  it("edits a recording's policy through its dvr hash", async () => {
    page.params = { hash: "dvrhash1" };
    mocks.artifacts.mockResolvedValue(artifactsResult(artifactNode({})));
    mocks.chapters.mockResolvedValue({
      data: {
        dvrRecording: {
          id: "rec-uuid",
          dvrHash: "dvrhash1",
          status: "completed",
          startedAt: null,
          endedAt: null,
          playbackId: null,
          playbackPolicy: { type: "PUBLIC", jwt: null, webhook: null, allowedOrigins: null },
          chapters: { nodes: [], pageInfo: { hasNextPage: false, endCursor: null }, totalCount: 0 },
        },
      },
    });
    mocks.mutate.mockResolvedValue({
      data: {
        setPlaybackPolicy: {
          __typename: "DVRRequest",
          recordingId: "rec-uuid",
          dvrHash: "dvrhash1",
          playbackPolicy: null,
        },
      },
    });

    render(LibraryAssetPage);

    const save = await screen.findByRole("button", { name: "Save policy" });
    expect(screen.queryByLabelText(APPLY_LABEL)).toBeNull();
    expect(screen.getByText(/This recording and all of its chapters use this policy/)).toBeTruthy();
    await fireEvent.click(save);
    await waitFor(() => expect(mocks.mutate).toHaveBeenCalled());
    const input = submittedInput();
    expect(input).toMatchObject({ dvrRecordingId: "dvrhash1", policy: { type: "PUBLIC" } });
    expect(input).not.toHaveProperty("streamId");
    expect(input).not.toHaveProperty("applyToExistingMedia");
  });

  it("shows a chapter's recording policy read-only with a link to the recording", async () => {
    page.params = { hash: "chapterhash1" };
    mocks.artifacts.mockResolvedValue(
      artifactsResult(
        artifactNode({
          kind: "CHAPTER",
          id: "chapter-uuid",
          hash: "chapterhash1",
          parentRecordingId: "rec-uuid",
        })
      )
    );
    mocks.parentPolicy.mockResolvedValue({
      data: {
        dvrRecording: {
          id: "rec-uuid",
          dvrHash: "dvrhash1",
          title: "Studio recording",
          playbackPolicy: { type: "WEBHOOK", jwt: null, webhook: null, allowedOrigins: null },
        },
      },
    });

    render(LibraryAssetPage);

    expect(await screen.findByText("Webhook")).toBeTruthy();
    expect(mocks.parentPolicy).toHaveBeenCalledWith(
      expect.objectContaining({ variables: { id: "rec-uuid" } })
    );
    expect(screen.getByText(/A chapter follows its recording's playback policy/)).toBeTruthy();
    const link = screen.getByRole("link", { name: "Open parent recording" });
    expect(link.getAttribute("href")).toBe("/library/rec-uuid");
    expect(screen.queryByRole("button", { name: "Save policy" })).toBeNull();
    expect(mocks.chapters).not.toHaveBeenCalled();
  });
});
