import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";

let billingDetails: Record<string, unknown>;
let afterSave: Record<string, unknown>;
let savedDetails: Record<string, unknown>[];
let resolveCard: (value: unknown) => void;
let resolveCrypto: (value: unknown) => void;
let cardInput: { input: { amountCents: number } } | null;
let cryptoInput: { input: { amountCents: number } } | null;
const conversion = {
  originalAmountCents: 12100,
  originalCurrency: "EUR",
  eurAmountCents: 12100,
  unitsPerEur: "1",
  referenceDate: "2026-11-05",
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
            balanceCents: 0,
            reservedBalanceCents: 0,
            availableBalanceCents: 0,
            currency: "EUR",
            isLowBalance: true,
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
  UpdateBillingDetailsStore: class {
    async mutate(variables: { input: Record<string, unknown> }) {
      savedDetails.push(variables.input);
      return { data: { updateBillingDetails: afterSave } };
    }
  },
  GetBillingDetailsStore: class {
    async fetch() {
      return { data: { billingDetails } };
    }
  },
  CreateCardTopupStore: class {
    async mutate(input: { input: { amountCents: number } }) {
      cardInput = input;
      return await new Promise((resolve) => {
        resolveCard = resolve;
      });
    }
  },
  CreateCryptoTopupStore: class {
    async mutate(input: { input: { amountCents: number } }) {
      cryptoInput = input;
      return await new Promise((resolve) => {
        resolveCrypto = resolve;
      });
    }
  },
  GetCryptoTopupStatusStore: class {
    async mutate() {
      return { data: { cryptoTopupStatus: { status: "pending", confirmations: 0 } } };
    }
  },
}));
const { default: BalancePage } = await import("../../src/routes/account/balance/+page.svelte");
beforeEach(() => {
  billingDetails = { presentmentCurrency: "EUR" };
  afterSave = { presentmentCurrency: "EUR", isComplete: true };
  savedDetails = [];
  cardInput = null;
  cryptoInput = null;
});
afterEach(cleanup);

it("shows EUR100 net service credit and EUR121 gross charge from the accepted card request", async () => {
  render(BalancePage);
  await screen.findByRole("button", { name: /^Pay / });
  await fireEvent.input(screen.getByPlaceholderText("Custom amount"), { target: { value: "100" } });
  await fireEvent.click(screen.getByRole("button", { name: /^Pay / }));
  await fireEvent.input(screen.getByPlaceholderText("Custom amount"), { target: { value: "200" } });
  resolveCard({
    data: {
      createCardTopup: {
        checkoutUrl: "https://checkout.example.test/quote",
        amountCents: 12100,
        currency: "EUR",
        conversion,
      },
    },
  });
  await screen.findByText("Checkout Ready");
  expect(cardInput?.input.amountCents).toBe(10000);
  expect(screen.getByText(/Service credit:/).textContent).toMatch(/€100\.00/);
  expect(screen.getByText(/Charge:/).textContent).toMatch(/€121\.00.*VAT/);
  expect(screen.queryByText(/credits.*€121\.00/)).toBeNull();
});

it("keeps the crypto quote's net credit separate from gross FX and later form edits", async () => {
  render(BalancePage);
  await screen.findByRole("button", { name: /^Pay / });
  await fireEvent.click(screen.getByRole("button", { name: "Crypto" }));
  await fireEvent.input(screen.getByPlaceholderText("Custom amount"), { target: { value: "100" } });
  await fireEvent.click(screen.getByRole("button", { name: "Get Deposit Address" }));
  await fireEvent.input(screen.getByPlaceholderText("Custom amount"), { target: { value: "200" } });
  resolveCrypto({
    data: {
      createCryptoTopup: {
        topupId: "quote",
        depositAddress: "0x123",
        assetSymbol: "USDC",
        expiresAt: "2026-11-05T23:59:59Z",
        expectedAmountToken: "121",
        quotedPriceUsd: "1",
        quoteSource: "fixture",
        network: "base",
        conversion,
      },
    },
  });
  await screen.findByText("Deposit USDC");
  expect(cryptoInput?.input.amountCents).toBe(10000);
  expect(screen.getByText(/Service credit:/).textContent).toMatch(/€100\.00/);
  expect(screen.getByText(/Charge:/).textContent).toMatch(/€121\.00.*VAT/);
});

// bits-ui opens its list on pointer events, which jsdom lacks.
async function choose(label: string, option: string) {
  await fireEvent.keyDown(screen.getByLabelText(label), { key: "Enter" });
  const item = await screen.findByRole("option", { name: option });
  await fireEvent.pointerMove(item);
  await fireEvent.pointerUp(item);
}

async function fillBillingDetails() {
  await choose("Billing as", "Personal");
  await choose("Country", "Netherlands");
  for (const [label, value] of [
    ["Legal / Customer Name", "A Person"],
    ["Billing Email", "payer@example.test"],
    ["Street Address", "Main 1"],
    ["City", "Amsterdam"],
    ["Postal Code", "1000AA"],
  ])
    await fireEvent.input(screen.getByLabelText(label), { target: { value } });
}

it("takes a new account from missing billing details to the checkout on one page", async () => {
  billingDetails = { presentmentCurrency: "EUR", isComplete: false };
  render(BalancePage);
  await screen.findByLabelText("Billing Email");
  expect(screen.queryByRole("button", { name: /^Pay / })).toBeNull();
  await fireEvent.input(screen.getByPlaceholderText("Custom amount"), { target: { value: "6" } });
  await fillBillingDetails();
  await fireEvent.click(screen.getByRole("button", { name: /^Save and pay for €6/ }));
  await vi.waitFor(() => expect(cardInput?.input.amountCents).toBe(600));
  expect(savedDetails).toEqual([
    {
      customerType: "consumer",
      email: "payer@example.test",
      name: "A Person",
      company: "",
      vatNumber: "",
      address: {
        street: "Main 1",
        city: "Amsterdam",
        state: null,
        postalCode: "1000AA",
        country: "NL",
      },
    },
  ]);
  resolveCard({
    data: {
      createCardTopup: {
        checkoutUrl: "https://checkout.example.test/quote",
        amountCents: 726,
        currency: "EUR",
        conversion,
      },
    },
  });
  await screen.findByText("Checkout Ready");
  expect(screen.queryByRole("region", { name: "Billing details for this payment" })).toBeNull();
});

it("names what is still missing and saves nothing until it is filled in", async () => {
  billingDetails = {
    presentmentCurrency: "EUR",
    isComplete: false,
    customerType: "consumer",
    name: "A Person",
    email: "payer@example.test",
  };
  render(BalancePage);
  await fireEvent.click(await screen.findByRole("button", { name: /^Save and pay/ }));
  expect((await screen.findByRole("alert")).textContent).toBe(
    "Still needed: country, street address, city, postal code."
  );
  expect(savedDetails).toEqual([]);
  expect(cardInput).toBeNull();
});

it("asks for a second look at the amount when the billing country changes its currency", async () => {
  billingDetails = { presentmentCurrency: "EUR", isComplete: false };
  afterSave = { presentmentCurrency: "USD", isComplete: true };
  render(BalancePage);
  await screen.findByLabelText("Billing Email");
  await fillBillingDetails();
  await fireEvent.click(screen.getByRole("button", { name: /^Save and pay/ }));
  await screen.findByText(/charged in USD, so check the amount/);
  expect(cardInput).toBeNull();
  expect(screen.getByRole("button", { name: /^Pay for .*\$/ })).toBeTruthy();
});

it("goes straight to payment when the billing details are complete", async () => {
  billingDetails = { presentmentCurrency: "EUR", isComplete: true };
  render(BalancePage);
  await screen.findByRole("button", { name: /^Pay / });
  expect(screen.queryByRole("region", { name: "Billing details for this payment" })).toBeNull();
});

it("shows the form when a card top-up is refused for missing details", async () => {
  render(BalancePage);
  await fireEvent.click(await screen.findByRole("button", { name: /^Pay / }));
  resolveCard({
    errors: [
      {
        message: "add a legal name, billing email, and postal address",
        extensions: { code: "BILLING_PROFILE_REQUIRED", required_fields: ["name", "street"] },
      },
    ],
  });
  await screen.findByRole("region", { name: "Billing details for this payment" });
  expect(screen.getByText(/Required: customer name, street address\./)).toBeTruthy();
});
