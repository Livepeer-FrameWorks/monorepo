import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, waitFor } from "@testing-library/svelte";

const mocks = vi.hoisted(() => ({
  loadStreamingConfig: vi.fn(),
  loadCapabilities: vi.fn(),
  clearCapabilities: vi.fn(),
  checkAuth: vi.fn(),
  goto: vi.fn(),
  setAuth: undefined as undefined | ((state: Record<string, unknown>) => void),
}));

vi.mock("$app/navigation", () => ({ goto: mocks.goto }));
vi.mock("$lib/stores/auth", async () => {
  const { writable } = await import("svelte/store");
  const state = writable<Record<string, unknown>>({
    isAuthenticated: false,
    user: null,
    loading: true,
    initialized: false,
  });
  mocks.setAuth = (next) => state.set(next);
  return { auth: { subscribe: state.subscribe, checkAuth: mocks.checkAuth, logout: vi.fn() } };
});
vi.mock("$lib/stores/streaming-config.svelte", () => ({
  loadStreamingConfig: mocks.loadStreamingConfig,
}));
vi.mock("$lib/stores/capabilities.svelte", () => ({
  loadCapabilities: mocks.loadCapabilities,
  clearCapabilities: mocks.clearCapabilities,
}));
vi.mock("$lib/components/Sidebar.svelte", async () => ({
  default: (await import("./fixtures/EmptyStub.svelte")).default,
}));
vi.mock("$lib/components/NotificationBell.svelte", async () => ({
  default: (await import("./fixtures/EmptyStub.svelte")).default,
}));
vi.mock("$lib/components/ComingSoonModal.svelte", async () => ({
  default: (await import("./fixtures/EmptyStub.svelte")).default,
}));
vi.mock("$lib/components/Toast.svelte", async () => ({
  default: (await import("./fixtures/EmptyStub.svelte")).default,
}));
vi.mock("$lib/components/ThemeModeToggle.svelte", async () => ({
  default: (await import("./fixtures/EmptyStub.svelte")).default,
}));
vi.mock("$lib/stores/theme.svelte", () => ({ themeStore: { logoPath: "/logo.svg" } }));
vi.mock("$lib/config", async (original) => ({
  ...(await original<typeof import("$lib/config")>()),
  getMarketingSiteUrl: () => "https://frameworks.example.test",
}));

import Layout from "../../src/routes/+layout.svelte";

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("root layout session loads", () => {
  it("does not load streaming config or capabilities for a signed-out visitor, and loads both after sign-in", async () => {
    mocks.checkAuth.mockImplementation(async () => {
      mocks.setAuth?.({ isAuthenticated: false, user: null, loading: false, initialized: true });
    });

    render(Layout);

    await waitFor(() => expect(mocks.checkAuth).toHaveBeenCalled());
    await Promise.resolve();
    expect(mocks.loadStreamingConfig).not.toHaveBeenCalled();
    expect(mocks.loadCapabilities).not.toHaveBeenCalled();

    mocks.setAuth?.({
      isAuthenticated: true,
      user: { id: "user-1", email: "owner@example.test" },
      loading: false,
      initialized: true,
    });

    await waitFor(() => {
      expect(mocks.loadStreamingConfig).toHaveBeenCalledWith(true);
      expect(mocks.loadCapabilities).toHaveBeenCalledWith(true);
    });
  });
});
