import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/svelte";

vi.mock("$lib/stores/toast.js", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("$lib/stores/auth", async () => {
  const { readable } = await import("svelte/store");
  return { auth: { ...readable({ isAuthenticated: true }), checkAuth: vi.fn() } };
});
vi.mock("$houdini", async () => {
  const { readable, writable } = await import("svelte/store");
  const total = 230;
  const edge = (id: number) => ({
    cursor: String(id),
    node: {
      id: String(id),
      subject: `subject ${id}`,
      status: id % 2 ? "OPEN" : "RESOLVED",
      unreadCount: 0,
      createdAt: "2026-12-01T00:00:00Z",
      updatedAt: "2026-12-01T00:00:00Z",
      lastMessage: null,
    },
  });
  return {
    GetConversationsConnectionStore: class {
      state = writable<unknown>({ fetching: false, data: null });
      subscribe = this.state.subscribe;
      // Pages overlap by one, as when a conversation moves up in between.
      fetch = async ({ variables }: { variables: { first: number; after?: string | null } }) => {
        const start = variables.after ? Number(variables.after) : 1;
        const end = Math.min(start + variables.first - 1, total);
        const data = {
          conversationsConnection: {
            edges: Array.from({ length: end - start + 1 }, (_, i) => edge(start + i)),
            pageInfo: { hasNextPage: end < total, endCursor: String(end) },
            totalCount: total,
          },
        };
        this.state.set({ fetching: false, data });
        return { data };
      };
    },
    CreateConversationStore: class {},
    LiveConversationUpdatesStore: class {
      subscribe = readable({ data: null }).subscribe;
      listen = () => {};
      unlisten = () => {};
    },
  };
});

import MessagesPage from "../../src/routes/messages/+page.svelte";

afterEach(cleanup);

it("lists and counts every conversation, not only the first page", async () => {
  render(MessagesPage);
  expect(await screen.findByText("Conversations (230)")).toBeTruthy();
  expect(screen.getAllByText(/^subject \d+$/)).toHaveLength(230);
  expect(screen.getAllByText("115")).toHaveLength(2);
});
