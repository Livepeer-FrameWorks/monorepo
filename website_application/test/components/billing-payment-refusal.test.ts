import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";

const fixture = vi.hoisted(() => ({
  pay: vi.fn(),
  toast: { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() },
}));

vi.mock("$app/paths", () => ({ base: "", resolve: (path: string) => path }));
vi.mock("$lib/config", () => ({
  getMarketingSiteUrl: () => "https://example.test",
  getDocsSiteUrl: () => "https://docs.example.test",
}));
vi.mock("$lib/stores/toast.js", () => ({ toast: fixture.toast }));
vi.mock("$lib/stores/auth", async () => {
  const { readable } = await import("svelte/store");
  return {
    auth: {
      ...readable({
        isAuthenticated: true,
        user: { email: "buyer@example.test", is_verified: true },
      }),
      checkAuth: vi.fn(),
    },
  };
});
vi.mock("$houdini", async () => {
  const { readable, writable } = await import("svelte/store");
  function store(data: Record<string, unknown>) {
    return class {
      constructor() {
        const state = writable({ fetching: false, data });
        return { ...state, fetch: async () => ({ data }) };
      }
    };
  }
  const Empty = store({});
  return {
    fragment: (value: unknown) => readable(value),
    GetBillingStatusStore: store({
      billingStatus: {
        billingStatus: "active",
        currentTier: null,
        collectionReady: true,
        collectionProvider: "stripe",
        setupProviders: ["stripe"],
        paymentMethods: ["CARD"],
        subscription: { status: "active", billingModel: "postpaid", paymentMethod: "stripe" },
      },
    }),
    GetBillingDetailsStore: store({
      billingDetails: { isComplete: true, taxReviewRequired: false },
    }),
    GetBillingLifecycleStore: Empty,
    GetBillingTiersStore: store({ billingTiers: [] }),
    GetInvoicesStore: store({
      invoicesConnection: {
        edges: [
          {
            node: {
              id: "invoice-1",
              status: "PENDING",
              amount: 100,
              currency: "EUR",
              dueDate: "2026-12-01T00:00:00Z",
              createdAt: "2026-11-30T00:00:00Z",
              lineItems: [],
            },
          },
        ],
      },
    }),
    GetPaymentsStore: Empty,
    GetMollieMandatesStore: Empty,
    GetPrepaidBalanceStore: Empty,
    GetBalanceTransactionsStore: Empty,
    CreatePaymentStore: class {
      mutate = fixture.pay;
    },
    CreateStripeCheckoutStore: class {},
    CreateMollieFirstPaymentStore: class {},
    CreateMollieSubscriptionStore: class {},
    ChangeBillingTierStore: class {},
    PreviewFreeCancellationStore: class {},
    ConfirmFreeCancellationStore: class {},
    PromoteToPaidStore: class {},
    EnablePrepaidUsageStore: class {},
    CreateStripeBillingPortalStore: class {},
    BillingTierFieldsStore: class {},
    PaymentMethod: { CARD: "CARD", CRYPTO_USDC: "CRYPTO_USDC", CRYPTO_ETH: "CRYPTO_ETH" },
  };
});

const { default: BillingPage } = await import("../../src/routes/account/billing/+page.svelte");

beforeEach(() => {
  vi.clearAllMocks();
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue({ ok: true, json: async () => ({}) }));
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const processing = "A payment for this invoice is already being processed. Please don't pay again.";
const unconfirmed =
  "We couldn't confirm the payment. Don't pay again until you've checked its status.";

async function pay() {
  render(BillingPage);
  await fireEvent.click(await screen.findByRole("button", { name: "Pay by card" }));
}

describe("starting an invoice payment", () => {
  it.each([
    ["a payment that is being processed", "PAYMENT_PROCESSING", processing, processing],
    [
      "a payment that was received",
      "PAYMENT_RECEIVED",
      "This payment has already been received. Please don't pay again.",
      "This payment has already been received. Please don't pay again.",
    ],
    [
      "a payment that ended",
      "PAYMENT_ENDED",
      "This payment can't continue. If you may already have paid, don't pay again. Contact support to check first.",
      "This payment can't continue. If you may already have paid, don't pay again. Contact support to check first.",
    ],
    [
      "another billing refusal",
      "BILLING_PROFILE_REQUIRED",
      "Complete your billing profile.",
      "Complete your billing profile.",
    ],
    ["an internal error", "INTERNAL_ERROR", "pq: secret detail", unconfirmed],
    ["an unavailable service", "UNAVAILABLE", "dial tcp 10.0.0.1", unconfirmed],
    ["a concurrent change", "CONFLICT", "request aborted", unconfirmed],
    ["a service limit", "RATE_LIMITED", "resource exhausted", unconfirmed],
    ["an error without a code", undefined, "secret detail", unconfirmed],
  ])("shows the right text for %s and does not retry", async (_name, code, message, shown) => {
    fixture.pay.mockResolvedValue({
      data: null,
      errors: [{ message, extensions: code ? { code } : undefined }],
    });
    await pay();
    await waitFor(() => expect(fixture.toast.error).toHaveBeenCalledExactlyOnceWith(shown));
    expect(fixture.toast.success).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Pay by card" }).hasAttribute("disabled")).toBe(
        false
      )
    );
    expect(fixture.pay).toHaveBeenCalledOnce();
  });

  it.each([
    ["a thrown error", () => Promise.reject(new Error("secret detail"))],
    ["an answer without a payment", () => Promise.resolve({ data: null, errors: null })],
  ])("does not say that %s made no payment, and does not retry", async (_name, answer) => {
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    fixture.pay.mockImplementation(answer);
    await pay();
    await waitFor(() => expect(fixture.toast.error).toHaveBeenCalledExactlyOnceWith(unconfirmed));
    expect(fixture.toast.success).not.toHaveBeenCalled();
    expect(fixture.pay).toHaveBeenCalledOnce();
    log.mockRestore();
  });

  it("shows a returned validation message", async () => {
    fixture.pay.mockResolvedValue({
      data: { createPayment: { __typename: "ValidationError", message: "Choose a method." } },
      errors: null,
    });
    await pay();
    await waitFor(() =>
      expect(fixture.toast.error).toHaveBeenCalledExactlyOnceWith("Choose a method.")
    );
  });

  it("shows no error for a created payment", async () => {
    fixture.pay.mockResolvedValue({
      data: { createPayment: { __typename: "Payment", id: "payment-1" } },
      errors: null,
    });
    await pay();
    await waitFor(() =>
      expect(fixture.toast.success).toHaveBeenCalledExactlyOnceWith("Payment created")
    );
    expect(fixture.toast.error).not.toHaveBeenCalled();
    expect(fixture.pay).toHaveBeenCalledOnce();
  });
});
