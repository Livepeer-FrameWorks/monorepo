// Copy and state for account verification. An unverified account ingests and
// its owner previews its streams; public playback, restreaming, video imports
// from a URL and the full free tier start once it is verified by a saved card
// (no charge) or a top-up.

export const VERIFY_PATH = "/account/verify";

export const VERIFICATION_COPY = {
  bannerTitle: "Verify your account to go public",
  bannerBody:
    "Your streams work, but only you can watch them until you verify. Add a card (no charge) or top up any amount. This keeps free streaming available by stopping abuse.",
  bannerAction: "Verify now",
  previewBadge: "Preview — only you can see this",
  sectionHeld: "Public playback starts once you verify",
  sectionAction: "Verify",
  cardOption: "Add a card (no charge)",
  topupOption: "Top up balance",
  terms: "We only charge if you upgrade or choose pay-as-you-go. One free account per card.",
  success:
    "You're verified. Public playback, restreaming, video imports from a URL and the full free tier are on.",
  duplicateCard:
    "This card already verifies another free account. Upgrade this account or contact support.",
  operatorHold: "Verification for this account is on hold. Contact support.",
  cardUnavailable: "We could not read that card. Try another card or top up instead.",
} as const;

export interface AccountVerificationState {
  verified: boolean;
  onHold?: boolean | null;
  lastRefusal?: string | null;
}

// accountHeld reports whether the account is known to be unverified. An
// unknown state (still loading, or the query failed) is never held: the media
// plane enforces the trust level, so the UI only explains it.
export function accountHeld(state: AccountVerificationState | null | undefined): boolean {
  return state != null && !state.verified;
}

// refusalMessage is the customer-facing text for the last refused card. It
// never names the account the card already verifies.
export function refusalMessage(refusal: string | null | undefined): string | null {
  switch (refusal) {
    case "duplicate_card":
      return VERIFICATION_COPY.duplicateCard;
    case "operator_hold":
      return VERIFICATION_COPY.operatorHold;
    case "card_unavailable":
      return VERIFICATION_COPY.cardUnavailable;
    default:
      return null;
  }
}
