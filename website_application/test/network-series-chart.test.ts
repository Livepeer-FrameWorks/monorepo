// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { renderSeriesChart, type SeriesChartOptions } from "@frameworks/map-core/network-charts";

const range = {
  start: "2026-12-08T08:00:00Z",
  end: "2026-12-08T12:00:00Z",
  intervalSeconds: 3600,
};
const hour = (h: number) => `2026-12-08T${String(h).padStart(2, "0")}:00:00Z`;

function render(options: Partial<SeriesChartOptions>) {
  const target = document.createElement("div");
  renderSeriesChart(target, {
    title: "Transcoding",
    axis: "Hours",
    format: (v) => String(Math.round(v * 10) / 10),
    range,
    kind: "bar",
    series: [],
    ...options,
  });
  return target;
}
const number = (element: Element, name: string) => Number(element.getAttribute(name));

describe("series chart", () => {
  it("stacks bar series per interval and draws nothing for a missing interval", () => {
    const target = render({
      series: [
        {
          label: "Local",
          color: "#6b93ec",
          values: [
            { ts: hour(9), value: 2 },
            { ts: hour(11), value: 4 },
          ],
        },
        {
          label: "Livepeer",
          color: "#c08f3a",
          values: [{ ts: hour(9), value: 1 }, { ts: hour(10) }],
        },
      ],
    });
    const bars = Array.from(target.querySelectorAll(".chart-bar"));
    // 09:00 has two segments, 10:00 has no value at all, 11:00 has one.
    expect(bars.map((b) => b.getAttribute("fill"))).toEqual(["#6b93ec", "#c08f3a", "#6b93ec"]);
    const [local, livepeer] = bars;
    expect(number(local, "x")).toBe(number(livepeer, "x"));
    // The upper segment sits on the lower one, with a 1px surface gap.
    expect(number(livepeer, "y") + number(livepeer, "height") + 1).toBeCloseTo(number(local, "y"));
    expect(number(local, "height") / (number(livepeer, "height") + 1)).toBeCloseTo(2);
    expect(target.querySelector(".chart-key")?.textContent).toBe("LocalLivepeer");
  });

  it("keeps adjacent hourly bars separate over 30 days", () => {
    const target = render({
      range: { ...range, end: "2027-01-07T08:00:00Z" },
      series: [
        {
          label: "Viewer hours",
          color: "#6b93ec",
          values: [
            { ts: hour(8), value: 4 },
            { ts: hour(9), value: 2 },
          ],
        },
      ],
    });
    const [first, second] = target.querySelectorAll(".chart-bar");
    expect(number(first, "x") + number(first, "width")).toBeLessThanOrEqual(number(second, "x"));
  });

  it("starts the axis at zero even when every value is far from it", () => {
    const target = render({
      kind: "line",
      series: [
        {
          label: "Peak viewers",
          color: "#6b93ec",
          values: [
            { ts: hour(9), value: 100 },
            { ts: hour(10), value: 104 },
          ],
        },
      ],
    });
    const ticks = Array.from(target.querySelectorAll(".chart-y-tick")).map((t) => t.textContent);
    expect(ticks[0]).toBe("0");
    expect(Number(ticks[ticks.length - 1])).toBeGreaterThanOrEqual(104);
    // A single series is named by the title, without a legend.
    expect(target.querySelector(".chart-key")).toBeNull();
  });

  it("breaks a line across a missing interval instead of joining or zeroing it", () => {
    const target = render({
      kind: "line",
      series: [
        {
          label: "Stored media",
          color: "#6b93ec",
          values: [
            { ts: hour(8), value: 3 },
            { ts: hour(9), value: 5 },
            { ts: hour(10), value: undefined },
            { ts: hour(11), value: 6 },
          ],
        },
      ],
    });
    expect(target.querySelectorAll(".chart-point")).toHaveLength(3);
    const lines = Array.from(target.querySelectorAll(".chart-series-line"));
    expect(lines).toHaveLength(1);
    expect(number(lines[0], "x2")).toBeLessThan(
      number(target.querySelectorAll(".chart-point")[2], "cx")
    );
  });

  it("reads out the latest interval and moves with the arrow keys", () => {
    const target = render({
      series: [
        {
          label: "Local",
          color: "#6b93ec",
          values: [
            { ts: hour(9), value: 2 },
            { ts: hour(11), value: 4 },
          ],
        },
        { label: "Livepeer", color: "#c08f3a", values: [{ ts: hour(9), value: 1.5 }] },
      ],
    });
    const readout = target.querySelector(".chart-readout")!;
    expect(readout.getAttribute("role")).toBe("status");
    expect(readout.querySelector("span")?.textContent).toBe("Local: 4 · Livepeer: No data");
    const svg = target.querySelector(".series-chart")!;
    svg.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft" }));
    expect(readout.querySelector("span")?.textContent).toBe("Local: 2 · Livepeer: 1.5");
    svg.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft" }));
    expect(readout.querySelector("span")?.textContent).toBe("Local: 4 · Livepeer: No data");
    svg.dispatchEvent(new KeyboardEvent("keydown", { key: "Home" }));
    expect(readout.querySelector("span")?.textContent).toBe("Local: 2 · Livepeer: 1.5");
  });

  it("draws a dense line without a marker per point but keeps markers on isolated points", () => {
    const start = Date.parse("2026-11-08T00:00:00Z");
    const values = Array.from({ length: 720 }, (_, i) => ({
      ts: new Date(start + i * 3600000).toISOString(),
      // One isolated point sits between two missing intervals.
      value: i === 99 || i === 101 ? undefined : 10 + (i % 24),
    }));
    const target = render({
      kind: "line",
      range: { start: values[0].ts, end: values[719].ts, intervalSeconds: 3600 },
      series: [{ label: "Peak viewers", color: "#6b93ec", values }],
    });
    expect(target.querySelectorAll(".chart-series-line").length).toBeGreaterThan(700);
    expect(target.querySelectorAll(".chart-point")).toHaveLength(1);
  });

  it("says there is no data instead of drawing an empty axis", () => {
    const target = render({
      series: [
        {
          label: "Stored",
          color: "#6b93ec",
          values: [{ ts: hour(9) }, { ts: hour(14), value: 3 }],
        },
      ],
    });
    expect(target.querySelector("svg")).toBeNull();
    expect(target.textContent).toContain("No data for this period.");
  });
});
