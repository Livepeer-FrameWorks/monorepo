import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/svelte";

let balance: Record<string, unknown>;
let subscription: Record<string, unknown> | null;
let settled: Promise<unknown>[];
vi.mock("$houdini", () => ({
  GetPrepaidBalanceStore: class {
    fetch() {
      const read = Promise.resolve({ data: { prepaidBalance: balance } });
      settled.push(read);
      return read;
    }
  },
  GetBillingStatusStore: class {
    async fetch() {
      return { data: { billingStatus: { billingStatus: "active", subscription } } };
    }
  },
}));
const { default: Notice } = await import("$lib/components/billing/PrepaidCreditNotice.svelte");

beforeEach(() => {
  settled = [];
  subscription = { billingModel: "prepaid" };
  balance = { availableBalanceCents: 0, isLowBalance: true, paymentGrace: null };
});
afterEach(cleanup);

it("tells a new prepaid account to add credit before it goes live", async () => {
  render(Notice);
  const link = await screen.findByRole("link", { name: "Add credit" });
  expect(link.getAttribute("href")).toBe("/account/balance");
});

it.each([
  ["an account with credit", { availableBalanceCents: 500 }, { billingModel: "prepaid" }],
  ["a postpaid account", {}, { billingModel: "postpaid" }],
  [
    "an account in payment grace",
    { paymentGrace: { active: true, endsAt: "2999-01-01T00:00:00Z", remainingCreditCents: 100 } },
    { billingModel: "prepaid" },
  ],
])("says nothing to %s", async (_name, changes, plan) => {
  Object.assign(balance, changes);
  subscription = plan;
  render(Notice);
  await vi.waitFor(() => expect(settled).toHaveLength(1));
  await new Promise((done) => setTimeout(done, 20));
  expect(screen.queryByRole("link", { name: "Add credit" })).toBeNull();
});
