import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { summaryFixture } from "./fixtures/network-summary";

// The Go handler test TestNetworkSummaryShapeMatchesExplorerCopy writes this file from the real
// /v1/network/summary response type; these fixtures must keep the same field paths and JSON types.
const contract: Array<[string, string]> = JSON.parse(
  readFileSync(
    new URL("../../packages/map-core/testdata/network-summary-shape.json", import.meta.url),
    "utf8"
  )
);

function shape(value: unknown, path = "", out = new Map<string, string>()) {
  if (Array.isArray(value)) for (const child of value) shape(child, `${path}[]`, out);
  else if (value && typeof value === "object")
    for (const [key, child] of Object.entries(value))
      shape(child, path ? `${path}.${key}` : key, out);
  else out.set(path, value === null ? "null" : typeof value);
  return [...out].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
}

describe("network summary fixtures follow the Go response shape", () => {
  it("the explorer test fixture", () => {
    expect(shape(JSON.parse(JSON.stringify(summaryFixture())))).toEqual(contract);
  });
  it("the browser fixture API", async () => {
    // Loaded by URL so the type checker leaves the plain JavaScript fixture alone.
    const fixtureModule = new URL(
      "../../website_marketing/test/browser/network-fixture-api.mjs",
      import.meta.url
    ).href;
    const { startNetworkFixtureAPI } = await import(/* @vite-ignore */ fixtureModule);
    const api = await startNetworkFixtureAPI();
    try {
      const body = await (await fetch(`${api.origin}/v1/network/summary?window=24h`)).json();
      expect(shape(body)).toEqual(contract);
    } finally {
      await api.close();
    }
  });
});
