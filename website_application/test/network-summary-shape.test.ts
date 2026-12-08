import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { summaryFixture } from "./fixtures/network-summary";

// The Go test TestNetworkSummaryShapeMatchesExplorerCopy writes this file from the GetNetworkSummary result the
// gateway returns; these fixtures must keep the same field paths and JSON types under data.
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

describe("network summary fixtures follow the GraphQL result shape", () => {
  it("the explorer test fixture", () => {
    expect(shape({ networkSummary: JSON.parse(JSON.stringify(summaryFixture())) })).toEqual(
      contract
    );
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
      const body = await (
        await fetch(`${api.origin}/graphql`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            operationName: "GetNetworkSummary",
            query: "query GetNetworkSummary { networkSummary { generatedAt } }",
            variables: { window: "LAST_24H" },
          }),
        })
      ).json();
      expect(shape(body.data)).toEqual(contract);
    } finally {
      await api.close();
    }
  });
});
