import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";

const { default: Banner } =
  await import("$lib/components/verification/AccountVerificationBanner.svelte");
const { default: Notice } =
  await import("$lib/components/verification/VerifyToPublishNotice.svelte");
const { default: Panel } =
  await import("$lib/components/verification/AccountVerificationPanel.svelte");

afterEach(() => cleanup());

describe("account verification banner", () => {
  it("shows the persistent verify banner with no dismiss control while unverified", () => {
    render(Banner, { verification: { verified: false } });
    const banner = screen.getByTestId("account-verification-banner");
    expect(banner.textContent).toContain("Verify your account to go public");
    expect(banner.textContent).toContain(
      "Your streams work, but only you can watch them until you verify. Add a card (no charge) or top up any amount. This keeps free streaming available by stopping abuse."
    );
    const action = screen.getByRole("link", { name: "Verify now" });
    expect(action.getAttribute("href")).toBe("/account/verify");
    expect(banner.querySelector("button")).toBeNull();
  });

  it("is absent once verified and while the state is unknown", () => {
    render(Banner, { verification: { verified: true } });
    expect(screen.queryByTestId("account-verification-banner")).toBeNull();
    cleanup();
    render(Banner, { verification: null });
    expect(screen.queryByTestId("account-verification-banner")).toBeNull();
  });
});

describe("held stream sections", () => {
  it("replaces share, embed and restream controls with the verify notice", () => {
    for (const section of ["Share, embed and playback URLs", "Restreaming"]) {
      render(Notice, { section });
      const notice = screen.getByTestId("verify-to-publish");
      expect(notice.getAttribute("aria-disabled")).toBe("true");
      expect(notice.textContent).toContain(section);
      expect(notice.textContent).toContain("Public playback starts once you verify");
      expect(screen.getByRole("link", { name: "Verify" }).getAttribute("href")).toBe(
        "/account/verify"
      );
      cleanup();
    }
  });
});

describe("verify page panel", () => {
  it("offers a no-charge card and a top-up side by side", async () => {
    const onAddCard = vi.fn();
    render(Panel, { verification: { verified: false }, onAddCard });
    expect(document.body.textContent).toContain(
      "We only charge if you upgrade or choose pay-as-you-go. One free account per card."
    );
    await fireEvent.click(screen.getByRole("button", { name: "Add a card (no charge)" }));
    expect(onAddCard).toHaveBeenCalledOnce();
    expect(screen.getByRole("link", { name: "Top up balance" }).getAttribute("href")).toBe(
      "/account/balance"
    );
  });

  it("explains a duplicate card without naming the other account", () => {
    render(Panel, {
      verification: { verified: false, lastRefusal: "duplicate_card" },
      onAddCard: vi.fn(),
    });
    expect(screen.getByTestId("verification-refusal").textContent).toContain(
      "This card already verifies another free account. Upgrade this account or contact support."
    );
  });

  it("confirms verification with what it turned on", () => {
    render(Panel, { verification: { verified: true }, onAddCard: vi.fn() });
    expect(screen.getByTestId("verification-success").textContent).toContain(
      "You're verified. Public playback, restreaming, video imports from a URL and the full free tier are on."
    );
    expect(screen.queryByRole("button", { name: "Add a card (no charge)" })).toBeNull();
  });
});
