import { describe, expect, it } from "vitest";
import {
  clusterFeatures,
  countryFeatures,
  dedupeVantages,
  linkFeatures,
  located,
  sequentialColor,
  STATUS_COLORS,
  type NetworkStatus,
  type Vantage,
} from "../../packages/map-core/network-topology";
import {
  formatBytes,
  formatMbps,
  parseSummary,
  ratio,
  summaryCounters,
  summaryWindow,
} from "../../packages/map-core/network-summary";

const vantage = (extra: Partial<Vantage>): Vantage => ({
  orchAddr: "0xorch",
  resolvedIp: "192.0.2.1",
  gatewayId: "gw",
  gatewayRegion: "eu",
  latitude: 0,
  longitude: 0,
  latestLatencyMs: 0,
  score: 0,
  dialedRecently: true,
  ...extra,
});

describe("topology locations", () => {
  it("never fabricates coordinates for unknown or invalid locations", () => {
    for (const [lat, lng] of [
      [undefined, 4],
      [null, 4],
      ["", 4],
      [0, 0],
      [NaN, 4],
      [Infinity, 4],
      [91, 4],
      [52, -181],
    ])
      expect(located(lat, lng)).toBeUndefined();
    expect(located(0, 4)).toEqual([4, 0]);
    expect(located(52, 0)).toEqual([0, 52]);
  });
  it("keeps an instance located when its fastest vantage has no geography", () => {
    const unknown = vantage({ latestLatencyMs: 20 });
    const known = vantage({ latestLatencyMs: 150, latitude: 52, longitude: 4 });
    for (const list of [
      [unknown, known],
      [known, unknown],
    ]) {
      const points = dedupeVantages(list);
      expect(points).toHaveLength(1);
      expect(located(points[0].latitude, points[0].longitude)).toEqual([4, 52]);
    }
  });
  it("prefers lower latency, then higher score, and drops vantages not dialed recently", () => {
    const slow = vantage({ latitude: 52, longitude: 4, latestLatencyMs: 150, score: 1 });
    const fast = { ...slow, latestLatencyMs: 20 };
    const best = { ...fast, score: 2 };
    expect(dedupeVantages([slow, fast, best])).toEqual([best]);
    expect(dedupeVantages([{ ...best, dialedRecently: false }])).toEqual([]);
  });
});

describe("topology features", () => {
  const status: NetworkStatus = {
    clusters: [
      {
        clusterId: "a",
        name: "A",
        region: "eu",
        latitude: 52,
        longitude: 170,
        nodeCount: 1,
        healthyNodeCount: 1,
        peerCount: 1,
        status: "healthy",
      },
      {
        clusterId: "b",
        name: "B",
        region: "us",
        latitude: 40,
        longitude: -170,
        nodeCount: 1,
        healthyNodeCount: 0,
        peerCount: 1,
        status: "down",
      },
      {
        clusterId: "c",
        name: "Unplaced",
        region: "",
        latitude: 0,
        longitude: 0,
        nodeCount: 0,
        healthyNodeCount: 0,
        peerCount: 0,
        status: "healthy",
      },
    ],
    nodes: [],
    peerConnections: [
      { sourceCluster: "a", targetCluster: "b", connected: true, connectionType: "peering" },
      { sourceCluster: "a", targetCluster: "c", connected: true, connectionType: "assignment" },
    ],
    serviceInstances: [],
    totalNodes: 2,
    healthyNodes: 1,
  };
  it("colours by status, leaves unplaced clusters off the map and links the short way round", () => {
    const features = clusterFeatures(status, undefined, "status");
    expect(features.map((f) => f.properties?.id)).toEqual(["a", "b"]);
    expect(features[1].properties?.color).toBe(STATUS_COLORS.down);
    const links = linkFeatures(status);
    expect(links).toHaveLength(1);
    const path = (links[0].geometry as GeoJSON.LineString).coordinates;
    // A 20° hop across the date line, not 340° the long way round.
    expect(Math.abs(path[path.length - 1][0] - path[0][0])).toBeLessThan(25);
  });
  it("uses the sequential ramp for live load and grey for unmeasured clusters", () => {
    expect(sequentialColor(undefined, 10)).toBe(STATUS_COLORS.unknown);
    expect(sequentialColor(0, 10)).toBe("#34477a");
    expect(sequentialColor(10, 10)).toBe("#a9c3ff");
    const features = clusterFeatures(
      status,
      {
        generatedAt: "",
        window: { name: "LAST_24H", start: "", end: "", interval: "1h" },
        clusters: [{ clusterId: "a", live: { viewers: 5 } }],
      },
      "load"
    );
    expect(features.map((f) => f.properties?.color)).toEqual(["#a9c3ff", STATUS_COLORS.unknown]);
  });
  it("places viewer countries by code and leaves the rest-of-world bucket off the map", () => {
    const places = new Map([
      ["NL", { code: "NL", name: "Netherlands", at: [5, 52] as [number, number] }],
    ]);
    const features = countryFeatures(
      {
        generatedAt: "",
        window: { name: "LAST_24H", start: "", end: "", interval: "1h" },
        countries: [
          { countryCode: "nl", viewerHours: 4 },
          { countryCode: "ZZ", viewerHours: 9 },
          { countryCode: "DE" },
        ],
      },
      places
    );
    expect(features).toHaveLength(1);
    expect(features[0].properties?.name).toBe("Netherlands");
  });
});

describe("platform summary", () => {
  it("accepts a summary only with a known window and fills absent lists", () => {
    expect(parseSummary({})).toBeUndefined();
    expect(
      parseSummary({
        window: { name: "12h", start: "2026-12-08T00:00:00Z", end: "2026-12-08T12:00:00Z" },
      })
    ).toBeUndefined();
    const summary = parseSummary({
      window: {
        name: "LAST_7D",
        start: "2026-12-01T00:00:00Z",
        end: "2026-12-08T00:00:00Z",
        interval: "1h",
      },
    });
    expect(summary?.series).toEqual([]);
    expect(summary?.countries).toEqual([]);
  });
  it("reads a null GraphQL value as unavailable, never as zero", () => {
    const summary = parseSummary({
      generatedAt: "2026-12-08T00:00:00Z",
      window: {
        name: "LAST_90D",
        start: "2026-09-09T00:00:00Z",
        end: "2026-12-08T00:00:00Z",
        interval: "1d",
      },
      totals: { viewerHours: 3, peakViewers: null, storage: { hotBytes: null, coldBytes: 9 } },
    });
    expect(summary?.totals).toEqual({ viewerHours: 3, storage: { coldBytes: 9 } });
    const peak = summaryCounters(summary).totals.find((c) => c.id === "peakViewers")!;
    expect(peak.value).toBe("Unavailable");
  });
  it("chooses the covering summary period", () => {
    expect(summaryWindow(0.25)).toBe("LAST_24H");
    expect(summaryWindow(24)).toBe("LAST_24H");
    expect(summaryWindow(100)).toBe("LAST_7D");
    expect(summaryWindow(2160)).toBe("LAST_90D");
    expect(summaryWindow(17520)).toBe("LAST_90D");
  });
  it("formats known values and says unavailable for missing ones", () => {
    expect(formatBytes(1.5e9)).toBe("1.5 GB");
    expect(formatBytes(undefined)).toBe("Unavailable");
    expect(formatMbps(2500)).toBe("2.5 Gbps");
    expect(formatMbps(null)).toBe("Unavailable");
    expect(ratio(3, undefined)).toBe("3");
    expect(ratio(undefined, 4)).toBe("Unavailable");
  });
  it("never sums a missing transcoding part as zero", () => {
    const counters = summaryCounters({
      generatedAt: "",
      window: { name: "LAST_24H", start: "", end: "", interval: "1h" },
      totals: { transcodeSeconds: { livepeer: 7200 } },
    });
    const transcode = counters.totals.find((c) => c.id === "transcode")!;
    expect(transcode.note).toBe("Livepeer 2 h · local Unavailable");
    expect(summaryCounters(undefined).live.every((c) => c.value === "Unavailable")).toBe(true);
  });
});
