import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/svelte";

vi.mock("$lib/stores/toast.js", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("$lib/stores/auth", async () => {
  const { readable } = await import("svelte/store");
  return { auth: { ...readable({ isAuthenticated: true }), checkAuth: vi.fn() } };
});
vi.mock("$houdini", async () => {
  const { readable } = await import("svelte/store");
  const at = "2026-12-01T00:00:00Z";
  const edges = ["USER", "AGENT", "SYSTEM"].map((sender) => ({
    cursor: sender,
    node: {
      id: sender,
      subject: sender,
      status: "OPEN",
      unreadCount: 0,
      createdAt: at,
      updatedAt: at,
      lastMessage: { id: sender, content: `from ${sender}`, sender, createdAt: at },
    },
  }));
  const data = {
    conversationsConnection: {
      edges,
      pageInfo: { hasNextPage: false, endCursor: null },
      totalCount: edges.length,
    },
  };
  return {
    GetConversationsConnectionStore: class {
      subscribe = readable({ fetching: false, data }).subscribe;
      fetch = async () => ({ data });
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

it("names the customer only for the customer's own last message", async () => {
  render(MessagesPage);
  const preview = async (sender: string) =>
    (await screen.findByText(new RegExp(`from ${sender}`))).textContent
      ?.replace(/\s+/g, " ")
      .trim();
  expect(await preview("USER")).toBe("You: from USER");
  expect(await preview("AGENT")).toBe("Support: from AGENT");
  expect(await preview("SYSTEM")).toBe("Support: from SYSTEM");
});
