import type { WorkSummary } from "../../../packages/map-core/network-work";

export function workFixture(overrides: Partial<WorkSummary> = {}): WorkSummary {
  return {
    resourceId: "0xabc",
    ip: "192.0.2.1",
    region: "eu",
    profileKey: "720p",
    accountedAttempts: 1,
    unaccountedSamples: 0,
    dispatchedAttempts: 1,
    dispatchedSourceMs: "60000",
    returnedAttempts: 1,
    returnedPixels: "9007199254740993",
    acceptedSegments: 1,
    acceptedSourceMs: "60000",
    acceptedPixels: "100",
    acceptedRenditionMs: "180000",
    serviceChargeSamples: 1,
    serviceCharge: { numerator: "1", denominator: "3", currency: "ETH", unit: "wei" },
    ticketCreditSamples: 1,
    ticketCreditSent: { numerator: "7", denominator: "2", currency: "ETH", unit: "wei" },
    ticketsSent: "2",
    dispatchedDurationSamples: 1,
    acceptedDurationSamples: 1,
    acceptedOutputSamples: 1,
    ...overrides,
  };
}
