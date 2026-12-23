import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
const mocks = vi.hoisted(() => ({
  mutate: vi.fn(),
  readFails: false,
  settings: {
    enabled: false,
    thresholdEurCents: 500,
    netAmountMinor: 2000,
    monthlyGrossLimitMinor: 10000,
    currency: "USD",
    pausedReason: "",
    monthlyReservedOrSpentMinor: 0,
    available: true,
    unavailableReason: "",
    consentVersion: "",
    revision: "rev-1",
  },
}));
vi.mock("$houdini", () => ({
  GetAutomaticTopupStore: class {
    async fetch() {
      if (mocks.readFails)
        return { data: null, errors: [{ message: "service temporarily unavailable" }] };
      return { data: { automaticTopup: { ...mocks.settings } } };
    }
  },
  GetBillingDetailsStore: class {
    async fetch() {
      return {
        data: {
          billingDetails: {
            customerType: "consumer",
            name: "A Person",
            email: "payer@example.test",
            address: { street: "Main 1", city: "", postalCode: "1000AA", country: "NL" },
            isComplete: false,
            presentmentCurrency: "EUR",
          },
        },
      };
    }
  },
  UpdateBillingDetailsStore: class {
    async mutate() {
      return {
        data: { updateBillingDetails: { isComplete: true, presentmentCurrency: "EUR" } },
      };
    }
  },
  SetAutomaticTopupStore: class {
    mutate = mocks.mutate;
  },
}));
const { default: AutomaticTopup } = await import("$lib/components/AutomaticTopup.svelte");
beforeEach(() => {
  mocks.settings.enabled = false;
  mocks.settings.pausedReason = "";
  mocks.readFails = false;
  mocks.mutate.mockReset();
  mocks.mutate.mockImplementation(async ({ input }) => ({
    data: { setAutomaticTopup: { ...mocks.settings, ...input } },
  }));
});
afterEach(cleanup);
describe("automatic top-up consent", () => {
  it("requires explicit authorisation and permits a zero threshold", async () => {
    render(AutomaticTopup);
    const button = await screen.findByRole("button", { name: "Enable automatic top-ups" });
    expect((button as HTMLButtonElement).disabled).toBe(true);
    expect(mocks.mutate).not.toHaveBeenCalled();
    await fireEvent.input(screen.getByLabelText("When EUR balance falls to"), {
      target: { value: "0.00" },
    });
    await fireEvent.click(screen.getByRole("checkbox"));
    await fireEvent.click(button);
    expect(mocks.mutate).toHaveBeenCalledWith({
      input: {
        enabled: true,
        thresholdEurCents: 0,
        netAmountMinor: 2000,
        monthlyGrossLimitMinor: 10000,
        currency: "USD",
        consentVersion: "prepaid_auto_topup_v1",
        expectedRevision: "rev-1",
      },
    });
  });
  it("asks for missing billing details and then enables top-ups with the same consent", async () => {
    mocks.mutate.mockImplementationOnce(async () => ({
      data: null,
      errors: [
        { message: "add a billing address", extensions: { code: "BILLING_PROFILE_REQUIRED" } },
      ],
    }));
    render(AutomaticTopup);
    const enable = await screen.findByRole("button", { name: "Enable automatic top-ups" });
    await fireEvent.click(screen.getByRole("checkbox"));
    await fireEvent.click(enable);
    await fireEvent.input(await screen.findByLabelText("City"), { target: { value: "Amsterdam" } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Save and enable automatic top-ups" })
    );
    await screen.findByText("Automatic top-ups enabled with your spending limit.");
    expect(mocks.mutate).toHaveBeenCalledTimes(2);
    expect(mocks.mutate.mock.calls[1]).toEqual(mocks.mutate.mock.calls[0]);
    expect(screen.queryByLabelText("City")).toBeNull();
  });
  it("keeps disabling reachable when the settings cannot be read", async () => {
    mocks.readFails = true;
    mocks.mutate.mockImplementation(async () => ({
      data: { setAutomaticTopup: { ...mocks.settings, enabled: false, revision: "rev-2" } },
    }));
    render(AutomaticTopup);
    const disable = await screen.findByRole("button", { name: "Disable automatic top-ups" });
    expect(screen.queryByRole("button", { name: "Enable automatic top-ups" })).toBeNull();
    await fireEvent.click(disable);
    expect(mocks.mutate).toHaveBeenCalledTimes(1);
    expect(mocks.mutate.mock.calls[0][0].input.enabled).toBe(false);
  });
  it("allows disabling without new consent and explains an in-flight settlement", async () => {
    mocks.settings.enabled = true;
    render(AutomaticTopup);
    await fireEvent.click(await screen.findByRole("button", { name: "Disable automatic top-ups" }));
    expect(mocks.mutate.mock.calls[0][0].input.enabled).toBe(false);
    expect(await screen.findByText(/A payment already in progress may still settle/)).toBeTruthy();
  });
  it("shows the reason automation paused", async () => {
    mocks.settings.pausedReason = "Automatic payment required authentication. Add funds manually.";
    render(AutomaticTopup);
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      mocks.settings.pausedReason
    );
  });
});
