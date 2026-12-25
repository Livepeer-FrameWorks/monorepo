import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/svelte";

const fixture = vi.hoisted(() => ({
  status: "OPEN",
  update: (_: unknown) => {},
  listened: [] as unknown[],
}));

vi.mock("$app/stores", async () => {
  const { readable } = await import("svelte/store");
  return {
    page: readable({ params: { id: "conv-1" }, url: new URL("http://localhost/messages/conv-1") }),
  };
});
vi.mock("$lib/stores/toast.js", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("$lib/stores/auth", async () => {
  const { readable } = await import("svelte/store");
  return { auth: { ...readable({ isAuthenticated: true }), checkAuth: vi.fn() } };
});
vi.mock("$houdini", async () => {
  const { writable } = await import("svelte/store");
  return {
    GetConversationStore: class {
      constructor() {
        const state = writable<unknown>({ fetching: false, data: null });
        const fetch = async () =>
          state.set({
            fetching: false,
            data: { conversation: { id: "conv-1", subject: "Player", status: fixture.status } },
          });
        return { subscribe: state.subscribe, fetch };
      }
    },
    GetMessagesConnectionStore: class {
      constructor() {
        const state = writable({ fetching: false, data: null });
        return { subscribe: state.subscribe, fetch: async () => {} };
      }
    },
    SendMessageStore: class {},
    LiveMessageReceivedStore: class {
      constructor() {
        const state = writable({ data: null });
        return { subscribe: state.subscribe, listen: () => {}, unlisten: () => {} };
      }
    },
    LiveConversationUpdatesStore: class {
      constructor() {
        const state = writable<unknown>({ data: null });
        fixture.update = (update) => state.set({ data: { liveConversationUpdates: update } });
        const listen = (variables: unknown) => fixture.listened.push(variables);
        return { subscribe: state.subscribe, listen, unlisten: () => {} };
      }
    },
  };
});

import ConversationPage from "../../src/routes/messages/[id]/+page.svelte";

afterEach(cleanup);

it("shows a new status on the open conversation without a reload", async () => {
  render(ConversationPage);
  await screen.findByText("OPEN");
  await waitFor(() => expect(fixture.listened).toEqual([{ conversationId: "conv-1" }]));
  fixture.status = "RESOLVED";
  fixture.update({ id: "conv-1", status: "RESOLVED" });
  await screen.findByText("RESOLVED");
});
