import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";

let paymentError = {
  message: "Bitte prüfe das Rechnungsland.",
  extensions: { code: "CONSUMER_LOCATION_CONFLICT" },
};

vi.mock("$lib/config", () => ({ getDocsSiteUrl: () => "https://docs.example.test" }));
vi.mock("$houdini", () => ({
  GetAutomaticTopupStore: class {
    async fetch() {
      return {
        data: {
          automaticTopup: {
            enabled: false,
            thresholdEurCents: 500,
            netAmountMinor: 2000,
            monthlyGrossLimitMinor: 10000,
            currency: "EUR",
            pausedReason: "",
            monthlyReservedOrSpentMinor: 0,
            available: false,
            unavailableReason: "Automatic payments are not configured in this fixture.",
            consentVersion: "",
          },
        },
      };
    }
  },
  SetAutomaticTopupStore: class {},

  GetPrepaidBalanceStore: class {
    async fetch() {
      return {
        data: {
          prepaidBalance: {
            balanceCents: 1000,
            reservedBalanceCents: 0,
            availableBalanceCents: 1000,
            currency: "EUR",
            isLowBalance: false,
          },
        },
      };
    }
  },
  GetBalanceTransactionsStore: class {
    async fetch() {
      return { data: { balanceTransactionsConnection: { nodes: [], totalCount: 0 } } };
    }
  },
  GetBillingStatusStore: class {
    async fetch() {
      return {
        data: {
          billingStatus: { subscription: { billingModel: "prepaid" }, setupProviders: ["stripe"] },
        },
      };
    }
  },
  UpdateBillingDetailsStore: class {},
  GetBillingDetailsStore: class {
    async fetch() {
      return { data: { billingDetails: { presentmentCurrency: "EUR" } } };
    }
  },
  CreateCardTopupStore: class {
    async mutate() {
      return { errors: [paymentError] };
    }
  },
  CreateCryptoTopupStore: class {},
  GetCryptoTopupStatusStore: class {},
}));

const { default: BalancePage } = await import("../../src/routes/account/balance/+page.svelte");
afterEach(() => cleanup());

describe("billing payment guidance", () => {
  it.each([
    ["CONSUMER_LOCATION_CONFLICT", "Bitte prüfe das Rechnungsland."],
    ["VAT_NUMBER_REQUIRED", "Please correct the tax identifier."],
    ["VAT_NUMBER_INVALID", "This identifier could not be validated."],
  ])(
    "shows the billing details form for %s independently of message wording",
    async (code, message) => {
      paymentError = { message, extensions: { code } };
      render(BalancePage);
      await fireEvent.click(await screen.findByRole("button", { name: /^Pay / }));
      expect(await screen.findByText(message)).toBeTruthy();
      expect(
        await screen.findByRole("region", { name: "Billing details for this payment" })
      ).toBeTruthy();
      expect(await screen.findByLabelText("Billing Email")).toBeTruthy();
    }
  );

  it("keeps supplier setup failures distinct from a customer profile edit", async () => {
    paymentError = {
      message: "Payments await tax setup. Contact support.",
      extensions: { code: "FOREIGN_TAX_POLICY_REQUIRED" },
    };
    render(BalancePage);
    await fireEvent.click(await screen.findByRole("button", { name: /^Pay / }));
    await screen.findByText(paymentError.message);
    expect(screen.queryByRole("region", { name: "Billing details for this payment" })).toBeNull();
  });
});
