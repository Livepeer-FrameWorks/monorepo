import { describe, expect, it } from "vitest";
import { sumWork, workAmount, workMinutes } from "../../packages/map-core/network-work";

import { workFixture } from "./fixtures/network-work";

describe("network work accounting", () => {
  it("discards a partial sibling credit sum without dropping work or service charges", () => {
    const total = sumWork([
      workFixture(),
      workFixture({ ticketCreditSent: undefined, ticketCreditIncomplete: true }),
    ])!;
    expect(total.ticketCreditIncomplete).toBe(true);
    expect(total.ticketCreditSent).toBeUndefined();
    expect(total.acceptedSourceMs).toBe("120000");
    expect(total.serviceCharge?.numerator).toBe("2");
  });
  it("keeps pixels above JavaScript precision and combines exact fractional charges", () => {
    const total = sumWork([
      workFixture(),
      workFixture({
        ip: "192.0.2.2",
        acceptedSourceMs: "0",
        acceptedSegments: 0,
        serviceCharge: { numerator: "2", denominator: "3", currency: "ETH", unit: "wei" },
      }),
    ])!;
    expect(total.returnedPixels).toBe("18014398509481986");
    expect(total.acceptedSourceMs).toBe("60000");
    expect(total.serviceCharge).toEqual({
      numerator: "1",
      denominator: "1",
      currency: "ETH",
      unit: "wei",
    });
    expect(total.ticketCreditSent).toEqual({
      numerator: "7",
      denominator: "1",
      currency: "ETH",
      unit: "wei",
    });
  });
  it("distinguishes absent money and observations from known zero", () => {
    expect(sumWork([])).toBeUndefined();
    expect(workAmount()).toBe("Not observed");
    expect(workAmount({ numerator: "0", denominator: "1", currency: "ETH", unit: "wei" })).toBe(
      "0 ETH"
    );
    expect(workAmount({ numerator: "1", denominator: "3", currency: "ETH", unit: "wei" })).toBe(
      "<1 wei"
    );
    expect(workMinutes("60000")).toBe("1.00");
    expect(
      workAmount({ numerator: "1000000000000000", denominator: "1", currency: "ETH", unit: "wei" })
    ).toBe("0.001 ETH");
  });
});
