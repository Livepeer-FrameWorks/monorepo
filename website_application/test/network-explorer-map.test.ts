// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { explorerState, mountNetworkExplorer } from "@frameworks/map-core/network-map";
import type { LivepeerModule } from "@frameworks/map-core/network-dashboard";
import { summaryFixture } from "./fixtures/network-summary";
import { testSource } from "./fixtures/network-explorer";

const harness = vi.hoisted(() => ({
  events: new Map<string, (event: unknown) => void>(),
  sources: new Map<string, { features: Array<{ properties: Record<string, unknown> }> }>(),
  visibility: new Map<string, string>(),
}));
vi.mock("@frameworks/map-core/index", () => ({
  loadMapLibre: async () => ({
    Map: class {
      own = new Map<string, unknown>();
      on(event: string, layer: unknown, handler?: (event: unknown) => void) {
        if (event === "load") queueMicrotask(layer as () => void);
        else if (handler) harness.events.set(`${event}:${layer}`, handler);
      }
      off() {}
      getCenter() {
        return { lng: 0, lat: 0 };
      }
      getZoom() {
        return 2;
      }
      getBearing() {
        return 0;
      }
      getPitch() {
        return 0;
      }
      addControl() {}
      // MapLibre reports the style as not loaded while a newly added GeoJSON source is still loading, which is
      // the case right after the explorer adds its own layers.
      isStyleLoaded() {
        return this.own.size === 0;
      }
      getSource(id: string) {
        return this.own.get(id);
      }
      getLayer() {
        return undefined;
      }
      addSource(
        id: string,
        source: { data: { features: Array<{ properties: Record<string, unknown> }> } }
      ) {
        harness.sources.set(id, source.data);
        this.own.set(id, {
          setData: (data: { features: Array<{ properties: Record<string, unknown> }> }) =>
            harness.sources.set(id, data),
        });
      }
      addLayer() {}
      hasImage() {
        return true;
      }
      setLayoutProperty(id: string, _key: string, value: string) {
        harness.visibility.set(id, value);
      }
      easeTo() {}
      fitBounds() {}
      resize() {}
      getCanvas() {
        return document.createElement("canvas");
      }
      remove() {}
    },
    NavigationControl: class {},
  }),
  readRuntimePublicConfig: () => ({}),
  basemapMapOptions: () => ({}),
  addRequiredAttribution: () => {},
  bindModifierScrollZoom: () => () => {},
}));

const now = Date.now();
const iso = (offset: number) => new Date(now - offset * 3600000).toISOString();

const topology = {
  data: {
    networkStatus: {
      clusters: [
        {
          clusterId: "media-eu-1",
          name: "Media EU 1",
          region: "eu",
          latitude: 52.37,
          longitude: 4.9,
          nodeCount: 2,
          healthyNodeCount: 2,
          peerCount: 1,
          status: "healthy",
          clusterType: "media",
          shortDescription: "Amsterdam media",
          services: ["foghorn", "livepeer-gateway"],
          egressCapacityMbps: 1000,
        },
        {
          clusterId: "media-us-1",
          name: "Media US 1",
          region: "us",
          latitude: 40.7,
          longitude: -74,
          nodeCount: 1,
          healthyNodeCount: 0,
          peerCount: 1,
          status: "down",
          clusterType: "media",
          services: [],
        },
      ],
      peerConnections: [
        {
          sourceCluster: "media-eu-1",
          targetCluster: "media-us-1",
          connected: true,
          connectionType: "peering",
        },
      ],
      nodes: [
        {
          nodeId: "edge-1",
          name: "edge-ams-1",
          nodeType: "edge",
          latitude: 52.3,
          longitude: 4.8,
          status: "healthy",
          clusterId: "media-eu-1",
        },
      ],
      serviceInstances: [
        {
          instanceId: "i-1",
          serviceId: "helmsman",
          clusterId: "media-eu-1",
          nodeId: "edge-1",
          status: "running",
          healthStatus: "healthy",
        },
      ],
      totalNodes: 3,
      healthyNodes: 2,
    },
  },
};
const vantages = {
  data: {
    orchestratorVantages: [
      {
        orchAddr: "0x1111111111111111111111111111111111111111",
        resolvedIp: "192.0.2.9",
        gatewayId: "gw-eu",
        gatewayRegion: "eu",
        latitude: 50.1,
        longitude: 8.7,
        latestLatencyMs: 90,
        score: 1,
        dialedRecently: true,
      },
      {
        orchAddr: "0x2222222222222222222222222222222222222222",
        resolvedIp: "192.0.2.10",
        gatewayId: "gw-eu",
        gatewayRegion: "eu",
        latitude: 0,
        longitude: 0,
        latestLatencyMs: 50,
        score: 1,
        dialedRecently: true,
      },
    ],
  },
};
const observations = {
  historyStatus: "AVAILABLE",
  inventory: {
    generatedAt: iso(0),
    resources: [{ id: "0xabc", uri: "https://orch.example", active: true }],
    endpoints: [
      {
        id: "worker-a",
        resource: { id: "0xabc", uri: "https://orch.example", active: true },
        ip: "192.0.2.1",
        status: "up",
        location: { known: true, latitude: 52, longitude: 5, country: "NL", source: "geo" },
        lastCheck: iso(0),
        lastSuccess: iso(0),
        cadenceSeconds: 60,
      },
    ],
  },
  history: {
    start: iso(24),
    end: iso(0),
    generatedAt: iso(0),
    intervalSeconds: 300,
    cohorts: [],
    summaries: [],
    observations: [],
    truncated: false,
    rolledUp: false,
  },
};

type Routes = { summary?: unknown; livepeer?: unknown; summaryStatus?: number };
function stubFetch(routes: Routes = {}) {
  const fetch = vi.fn(async (_input: unknown, init?: RequestInit) => {
    const body = typeof init?.body === "string" ? init.body : "";
    let status = 200;
    let json: unknown = {};
    if (body.includes("orchestratorVantages")) json = vantages;
    else if (body.includes("networkStatus")) json = topology;
    else if (body.includes("networkSummary")) {
      status = routes.summaryStatus ?? 200;
      json = routes.summary
        ? { data: { networkSummary: routes.summary } }
        : { data: null, errors: [{ message: "network summary temporarily unavailable" }] };
    } else if (body.includes("livepeerNetwork")) {
      json = routes.livepeer
        ? { data: { livepeerNetwork: routes.livepeer } }
        : {
            data: null,
            errors: [
              {
                message: "network observations are not configured",
                extensions: { code: "NETWORK_OBSERVATIONS_NOT_CONFIGURED" },
              },
            ],
          };
    }
    return new Response(JSON.stringify(json), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  });
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

let stop: (() => void) | undefined;
afterEach(() => {
  stop?.();
  stop = undefined;
  vi.unstubAllGlobals();
  harness.events.clear();
  harness.sources.clear();
  harness.visibility.clear();
  document.body.replaceChildren();
  window.history.replaceState({}, "", "/");
});

function mount(
  options: Partial<Parameters<typeof mountNetworkExplorer>[1]> = {},
  routes: Routes = { summary: summaryFixture() }
) {
  const fetch = stubFetch(routes);
  const container = document.createElement("div");
  document.body.append(container);
  stop = mountNetworkExplorer(container, {
    source: testSource(),
    livepeer: {},
    ...options,
  });
  return { container, fetch };
}
function counter(container: HTMLElement, id: string) {
  return container.querySelector(`[data-counter="${id}"] dd`)?.textContent;
}

describe("explorer state from the page query", () => {
  it("maps the earlier tab and Livepeer dashboard links onto the one map", () => {
    const state = explorerState(
      new URLSearchParams(
        "view=livepeer&lp_window=168&lp_metric=activity&lp_layer_prober-sites=false&lp_layer_frameworks-nodes=false"
      )
    );
    expect(state.view).toBe("livepeer");
    expect(state.period).toBe("7d");
    expect(state.color).toBe("work");
    expect(state.layers.get("prober-sites")).toBe(false);
    expect(state.layers.get("nodes")).toBe(false);
    expect(state.layers.get("clusters")).toBe(true);
  });
  it("defaults to the FrameWorks view over 24 hours coloured by status", () => {
    const state = explorerState(new URLSearchParams(""));
    expect(state).toMatchObject({ view: "frameworks", period: "24h", hours: 24, color: "status" });
    expect(explorerState(new URLSearchParams("lp_window=0.25")).period).toBe("15m");
    expect(explorerState(new URLSearchParams("window=90d&color=latency")).color).toBe("latency");
    expect(
      [...explorerState(new URLSearchParams("layers=clusters,countries")).layers]
        .filter(([, on]) => on)
        .map(([id]) => id)
    ).toEqual(["clusters", "countries"]);
  });
});

describe("network explorer", () => {
  it("draws clusters, nodes, links and Livepeer workers on one map", async () => {
    const { container } = mount({}, { summary: summaryFixture(), livepeer: observations });
    await vi.waitFor(() => expect(harness.sources.get("fw-clusters")?.features).toHaveLength(2));
    expect(harness.sources.get("fw-nodes")?.features).toHaveLength(1);
    expect(harness.sources.get("fw-links")?.features).toHaveLength(1);
    await vi.waitFor(() =>
      expect(harness.sources.get("livepeer-endpoints")?.features).toHaveLength(1)
    );
    expect(harness.visibility.get("livepeer-vantages")).toBe("visible");
    expect(harness.sources.get("livepeer-vantages")?.features).toHaveLength(1);
    expect(harness.sources.get("gateway-clusters")?.features).toHaveLength(1);
    expect(container.querySelectorAll("[role=tab]")).toHaveLength(2);
  });

  it("replaces only matching gateway pins when workers arrive and restores them on refresh", async () => {
    const gateway = { ...vantages.data.orchestratorVantages[0], orchAddr: "0xABC" };
    const worker = observations.inventory.endpoints[0];
    const source = testSource();
    source.orchestratorVantages = async () => [
      { ...gateway, resolvedIp: worker.ip },
      gateway,
      { ...gateway, orchAddr: "0xdef", resolvedIp: worker.ip, latitude: 52, longitude: 5 },
    ];
    const pending = Promise.withResolvers<typeof observations>();
    source.livepeerNetwork = vi
      .fn()
      .mockReturnValueOnce(pending.promise)
      .mockResolvedValue({
        ...observations,
        inventory: {
          ...observations.inventory,
          endpoints: [{ ...worker, location: { known: false } }],
        },
      });
    const { container } = mount({ source });
    const pins = () => harness.sources.get("livepeer-vantages")?.features;
    await vi.waitFor(() => expect(pins()).toHaveLength(3));
    pending.resolve(observations);
    await vi.waitFor(() =>
      expect(harness.sources.get("livepeer-endpoints")?.features).toHaveLength(1)
    );
    expect(pins()?.map((p) => p.properties.id)).toEqual(["0xABC:192.0.2.9", "0xdef:192.0.2.1"]);
    // The second orchestrator shares the worker's coordinates. Its outer ring must still be clickable.
    const workerPin = harness.sources.get("livepeer-endpoints")!.features[0];
    expect(pins()![1].properties.radius).toBeGreaterThan(Number(workerPin.properties.radius) + 2);
    expect(container.querySelector(".legend-ring")?.textContent).toContain("2");
    const toggle = container.querySelector<HTMLInputElement>('[data-layer="livepeer-endpoints"]')!;
    toggle.click();
    expect(harness.visibility.get("livepeer-vantages")).toBe("none");
    expect(harness.visibility.get("livepeer-endpoints")).toBe("none");
    expect(container.querySelector(".legend-ring")).toBeNull();
    expect(container.querySelector(".map-legend")?.textContent).not.toContain("workers mapped");
    expect(container.querySelector(".map-legend")?.textContent).not.toContain("Reachable");
    expect(container.querySelector(".map-legend")?.textContent).toContain("Gateways");
    toggle.click();
    container.querySelector<HTMLButtonElement>('[aria-label="Refresh network data"]')!.click();
    await vi.waitFor(() => expect(pins()).toHaveLength(3));
    expect(harness.visibility.get("livepeer-vantages")).toBe("visible");
    expect(container.querySelector(".legend-ring")?.textContent).toContain("3");
  });

  it("keeps the worker pin when its matching gateway result arrives last", async () => {
    const source = testSource();
    const delayed = Promise.withResolvers<typeof vantages.data.orchestratorVantages>();
    source.orchestratorVantages = () => delayed.promise;
    const { container } = mount({ source }, { summary: summaryFixture(), livepeer: observations });
    await vi.waitFor(() =>
      expect(harness.sources.get("livepeer-endpoints")?.features).toHaveLength(1)
    );
    const worker = observations.inventory.endpoints[0];
    delayed.resolve([
      {
        ...vantages.data.orchestratorVantages[0],
        orchAddr: worker.resource.id,
        resolvedIp: worker.ip,
      },
    ]);
    await vi.waitFor(() => expect(harness.sources.get("fw-clusters")?.features).toHaveLength(2));
    expect(harness.sources.get("livepeer-vantages")?.features).toHaveLength(0);
    expect(container.querySelector(".legend-ring")).toBeNull();
    expect(harness.visibility.get("livepeer-endpoints")).toBe("visible");
  });

  it("shows located orchestrator vantages when the observations API has no inventory", async () => {
    mount();
    await vi.waitFor(() =>
      expect(harness.sources.get("livepeer-vantages")?.features).toHaveLength(1)
    );
    expect(harness.visibility.get("livepeer-vantages")).toBe("visible");
  });

  it("lets visitors inspect each overlapping gateway observation without asserting worker health", async () => {
    const source = testSource();
    const gateway = { ...vantages.data.orchestratorVantages[0], lastSeen: "2026-08-21T10:39:38Z" };
    source.orchestratorVantages = async () => [gateway, { ...gateway, orchAddr: "0xabc" }];
    const { container } = mount({ source });
    const pins = () => harness.sources.get("livepeer-vantages")?.features;
    await vi.waitFor(() => expect(pins()).toHaveLength(2));
    harness.events.get("click:livepeer-vantages")!({ features: pins() });
    const rail = container.querySelector(".frameworks-rail")!;
    const choices = rail.querySelectorAll<HTMLButtonElement>(".hierarchy-row");
    expect(choices).toHaveLength(2);
    expect(choices[0].textContent).toContain(gateway.orchAddr);
    choices[1].click();
    expect(rail.querySelector(".map-facts")?.textContent).toContain("0xabc");
    expect(rail.textContent).toContain("Last seen");
    expect(rail.textContent).toContain("2026");
    expect(pins()![0].properties.color).not.toBe("#9ece6a");
  });

  it("renders counters from the summary and labels omitted fields unavailable, not zero", async () => {
    const summary = summaryFixture();
    delete summary.totals!.storage!.coldBytes;
    delete summary.live!.ingressMbps;
    delete summary.live!.livepeerOrchestratorsActive;
    const { container } = mount({}, { summary });
    await vi.waitFor(() => expect(counter(container, "viewers")).toBe("12"));
    expect(counter(container, "streams")).toBe("0");
    expect(counter(container, "ingress")).toBe("Unavailable");
    // The tiers are never summed: a missing cold tier stays unavailable next to the known hot tier.
    expect(counter(container, "storage")).toBe("Hot 40 GB");
    const storage = container.querySelector('[data-counter="storage"]')!;
    expect(storage.querySelector(".counter-note")?.textContent).toBe("Cold Unavailable");
    const orchestrators = container.querySelector('[data-counter="orchestrators"]')!;
    expect(orchestrators.querySelector("dd")?.textContent).toBe("Unavailable");
    expect(orchestrators.querySelector(".counter-note")).toBeNull();
    expect(counter(container, "nodes")).toBe("3 / 4");
    expect(container.querySelector('[data-counter="nodes"]')?.getAttribute("title")).toContain(
      "heartbeat in the last five minutes"
    );
    expect(container.querySelector('[data-counter="egressBytes"]')?.getAttribute("title")).toBe(
      "Playback and restream delivery"
    );
    expect(counter(container, "transcode")).toBe("3 h");
    expect(counter(container, "uniqueViewers")).toBe("≈ 40");
    expect(counter(container, "liveBroadcasters")).toBe("2");
    expect(counter(container, "activeBroadcasters")).toBe("5");
    expect(counter(container, "activeAccounts")).toBe("9");
  });

  it("leads the period totals with the audience and account counters, each saying what it counts", async () => {
    const { container } = mount();
    await vi.waitFor(() => expect(counter(container, "activeAccounts")).toBe("9"));
    const [, totals] = Array.from(container.querySelectorAll(".counter-group"));
    const ids = Array.from(totals.querySelectorAll<HTMLElement>("[data-counter]")).map(
      (row) => row.dataset.counter
    );
    expect(ids.slice(0, 3)).toEqual(["uniqueViewers", "activeBroadcasters", "activeAccounts"]);
    const title = (id: string) =>
      container.querySelector(`[data-counter="${id}"]`)?.getAttribute("title") ?? "";
    expect(title("liveBroadcasters")).toContain("live stream on the public clusters now");
    expect(title("activeBroadcasters")).toContain("streamed live or had media processed");
    expect(title("activeAccounts")).toContain("called the API");
    for (const id of ["liveBroadcasters", "activeBroadcasters", "activeAccounts"]) {
      expect(title(id)).toContain("platform itself operates are not counted");
    }
  });

  it("shows an unavailable live broadcaster count as unavailable, not zero", async () => {
    const summary = summaryFixture();
    delete summary.live!.activeBroadcasters;
    const { container } = mount({}, { summary });
    await vi.waitFor(() => expect(counter(container, "viewers")).toBe("12"));
    expect(counter(container, "liveBroadcasters")).toBe("Unavailable");
  });

  it("states healthy nodes once, by the summary's heartbeat rule, in the rail and the counters", async () => {
    const { container } = mount();
    await vi.waitFor(() => expect(counter(container, "nodes")).toBe("3 / 4"));
    const rail = container.querySelector(".frameworks-rail")!;
    const fact = Array.from(rail.querySelectorAll("dl > div")).find(
      (row) => row.querySelector("dt")?.textContent === "Healthy nodes"
    );
    expect(fact?.querySelector("dd")?.textContent).toBe("3 / 4");
  });

  it("keeps every counter unavailable when the summary endpoint fails", async () => {
    const { container } = mount({}, { summaryStatus: 503, summary: { error: "x" } });
    await vi.waitFor(() =>
      expect(container.querySelector(".counter-notice")?.textContent).toContain("unavailable")
    );
    for (const id of ["streams", "viewers", "viewerHours", "egressBytes"])
      expect(counter(container, id)).toBe("Unavailable");
  });

  it("charts the summary series and leaves missing intervals as gaps", async () => {
    const summary = summaryFixture();
    delete summary.totals!.artifacts!.dvr;
    const { container } = mount({}, { summary });
    await vi.waitFor(() => expect(container.querySelector(".series-chart")).not.toBeNull());
    const titles = Array.from(container.querySelectorAll(".series-title")).map(
      (t) => t.textContent
    );
    expect(titles).toEqual([
      "Viewer hours",
      "Peak viewers",
      "Delivered",
      "Transcoding",
      "Stream hours",
      "Active broadcasters",
      "Stored media",
      "Top viewer countries",
    ]);
    const transcoding = Array.from(container.querySelectorAll(".series-figure")).find(
      (f) => f.querySelector(".series-title")?.textContent === "Transcoding"
    )!;
    // Only the interval with data draws bars: two stacked segments, no zero bar for the other interval.
    expect(transcoding.querySelectorAll(".chart-bar")).toHaveLength(2);
    expect(transcoding.querySelector(".chart-key")?.textContent).toContain("Livepeer");
    const stored = Array.from(container.querySelectorAll(".series-figure")).find(
      (f) => f.querySelector(".series-title")?.textContent === "Stored media"
    )!;
    // Hot and cold are two lines with their own legend entries, not one summed series.
    expect(stored.querySelector(".chart-key")?.textContent).toBe("HotCold");
    expect(stored.querySelectorAll(".chart-point")).toHaveLength(2);
    expect(stored.querySelector(".chart-readout span")?.textContent).toBe("Hot: 40 · Cold: 90");
    const kinds = stored.closest(".insight-cell")!.querySelector(".artifact-facts")!;
    expect(kinds.textContent).toContain("Uploads12 · 40 GB");
    expect(kinds.textContent).toContain("RecordingsUnavailable");
    expect(container.querySelector(".country-bars")?.textContent).toContain("Other countries");
    expect(container.querySelector(".country-bars li")?.getAttribute("title")).toBe(
      "1 GB delivered for playback"
    );
  });

  it("charts active broadcasters per interval as a line, with a zero drawn and a missing interval left as a gap", async () => {
    const summary = summaryFixture();
    const [first, second] = summary.series!;
    const shifted = (hours: number) =>
      new Date(Date.parse(first.ts) + hours * 3600000).toISOString();
    // A zero interval, the fixture's 3, an interval without a value, then the fixture's 4.
    summary.series = [
      { ts: shifted(-1), activeBroadcasters: 0 },
      first,
      { ts: shifted(1) },
      second,
    ];
    const { container } = mount({}, { summary });
    await vi.waitFor(() => expect(container.querySelector(".series-chart")).not.toBeNull());
    const chart = Array.from(container.querySelectorAll(".series-figure")).find(
      (f) => f.querySelector(".series-title")?.textContent === "Active broadcasters"
    )!;
    expect(chart).toBeDefined();
    // Distinct accounts per interval are never stacked or summed: one line, a point per known interval.
    expect(chart.querySelectorAll(".chart-bar")).toHaveLength(0);
    expect(chart.querySelectorAll(".chart-point")).toHaveLength(3);
    // The zero joins the next interval; the missing interval breaks the line before the last point.
    expect(chart.querySelectorAll(".chart-series-line")).toHaveLength(1);
    expect(chart.querySelector(".chart-readout span")?.textContent).toBe("4");
    expect(chart.querySelector(".series-note")?.textContent).toContain(
      "An account active in several intervals counts in each"
    );
  });

  it("says the 90-day period has no peak instead of showing zero", async () => {
    window.history.replaceState({}, "", "/network?window=90d");
    const summary = summaryFixture();
    summary.window = { ...summary.window, name: "LAST_90D", interval: "1d" };
    delete summary.totals!.peakViewers;
    for (const point of summary.series!) delete point.peakViewers;
    const { container } = mount({}, { summary });
    await vi.waitFor(() => expect(counter(container, "viewers")).toBe("12"));
    expect(counter(container, "peakViewers")).toBe("Unavailable");
    expect(container.querySelector('[data-counter="peakViewers"] .counter-note')?.textContent).toBe(
      "kept for 30 days"
    );
    const peak = Array.from(container.querySelectorAll(".series-figure")).find(
      (f) => f.querySelector(".series-title")?.textContent === "Peak viewers"
    )!;
    expect(peak.querySelector("svg")).toBeNull();
    expect(peak.textContent).toContain("Five-minute data is kept for 30 days");
  });

  it("switches the map and totals together without relabelling old data or losing focus", async () => {
    const routes = { summary: summaryFixture() };
    const { container } = mount({}, routes);
    await vi.waitFor(() => expect(counter(container, "uniqueViewers")).toBe("≈ 40"));
    const header = () => container.querySelector(".insights-header")!;
    expect(header().textContent).not.toContain("closest to the map's period");
    const period = container.querySelector<HTMLSelectElement>('[aria-label="Period"]')!;
    for (const [key, name] of [
      ["7d", "LAST_7D"],
      ["30d", "LAST_30D"],
    ] as const) {
      routes.summary.window.name = name;
      const shortcut = container.querySelector<HTMLButtonElement>(`[data-period="${key}"]`)!;
      shortcut.focus();
      shortcut.click();
      expect(period.value).toBe(key);
      expect(window.location.search).toContain(`window=${key}`);
      expect(counter(container, "uniqueViewers")).not.toBe("≈ 40");
      expect(container.querySelector(".series-chart")).toBeNull();
      await vi.waitFor(() => expect(counter(container, "uniqueViewers")).toBe("≈ 40"));
      expect(shortcut.getAttribute("aria-pressed")).toBe("true");
      expect(document.activeElement).toBe(shortcut);
      expect(header().textContent).not.toContain("closest to the map's period");
    }
  });

  it("asks for the summary period that covers the map's period and says when they differ", async () => {
    window.history.replaceState({}, "", "/network?window=1h");
    const { container, fetch } = mount();
    await vi.waitFor(() =>
      expect(container.querySelector(".insights-header")?.textContent).toContain(
        "closest to the map's period"
      )
    );
    const summaryWindows = () =>
      fetch.mock.calls
        .map(([, init]) => JSON.parse(String((init as RequestInit).body)))
        .filter((request) => request.operationName === "GetNetworkSummary")
        .map((request) => request.variables.window);
    expect(summaryWindows()[0]).toBe("LAST_24H");
    const period = container.querySelector('[aria-label="Period"]') as HTMLSelectElement;
    period.value = "30d";
    period.dispatchEvent(new Event("change"));
    await vi.waitFor(() => expect(summaryWindows()).toContain("LAST_30D"));
    expect(window.location.search).toContain("window=30d");
  });

  it("opens a cluster from the map with its live and period figures", async () => {
    const { container } = mount();
    await vi.waitFor(() => expect(harness.events.has("click:fw-clusters")).toBe(true));
    await vi.waitFor(() => expect(counter(container, "viewers")).toBe("12"));
    harness.events.get("click:fw-clusters")!({
      features: [{ properties: { id: "media-eu-1" } }],
    });
    const rail = container.querySelector(".frameworks-rail")!;
    expect(rail.textContent).toContain("Media EU 1");
    expect(rail.textContent).toContain("Viewer hours");
    expect(rail.textContent).toContain("10 h");
    expect(rail.textContent).toContain("edge-ams-1");
    container.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(rail.textContent).toContain("FrameWorks clusters");
  });

  it("switches to the Livepeer view when a worker is picked and keeps the view in the query", async () => {
    const { container } = mount({}, { summary: summaryFixture(), livepeer: observations });
    await vi.waitFor(() => expect(harness.events.has("click:livepeer-endpoints")).toBe(true));
    harness.events.get("click:livepeer-endpoints")!({
      features: [{ properties: { id: "worker-a" } }],
    });
    expect(container.querySelector("#network-tab-livepeer")?.getAttribute("aria-selected")).toBe(
      "true"
    );
    expect(container.querySelector(".worker-inspector")?.textContent).toContain("192.0.2.1");
    expect(window.location.search).toContain("view=livepeer");
    expect(window.location.search).toContain("lp_endpoint=worker-a");
    const tab = container.querySelector("#network-tab-livepeer") as HTMLButtonElement;
    tab.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true }));
    expect(container.querySelector("#network-tab-frameworks")?.getAttribute("aria-selected")).toBe(
      "true"
    );
    expect(window.location.search).not.toContain("view=");
  });

  it("colours clusters by live viewers from the summary and greys clusters it does not cover", async () => {
    const { container } = mount();
    await vi.waitFor(() => expect(harness.sources.get("fw-clusters")?.features).toHaveLength(2));
    await vi.waitFor(() => expect(counter(container, "viewers")).toBe("12"));
    const colour = container.querySelector('[aria-label="Colour by"]') as HTMLSelectElement;
    colour.value = "load";
    colour.dispatchEvent(new Event("change"));
    const features = harness.sources.get("fw-clusters")!.features;
    const color = (id: string) => features.find((f) => f.properties.id === id)?.properties.color;
    expect(color("media-eu-1")).toBe("#a9c3ff");
    expect(color("media-us-1")).toBe("#737aa2");
    expect(window.location.search).toContain("color=load");
    expect(container.querySelector(".map-legend")?.textContent).toContain("Not measured");
  });

  it("shows service instances and operator links only in the operator view", async () => {
    const { container } = mount({
      operator: { links: [{ label: "Manage infrastructure", href: "/infrastructure/network" }] },
    });
    await vi.waitFor(() => expect(harness.sources.get("fw-services")?.features).toHaveLength(1));
    expect(container.textContent).toContain("Manage infrastructure");
    harness.events.get("click:fw-nodes")!({ features: [{ properties: { id: "edge-1" } }] });
    expect(container.querySelector(".frameworks-rail")?.textContent).toContain("helmsman");
  });

  it("keeps the homepage teaser to the map and live counters without touching the query", async () => {
    window.history.replaceState({}, "", "/?utm=1");
    const { container } = mount({ teaser: true, livepeer: undefined });
    await vi.waitFor(() => expect(counter(container, "viewers")).toBe("12"));
    expect(container.querySelector(".network-insights")).toBeNull();
    expect(container.querySelectorAll(".counter")).toHaveLength(4);
    expect(container.querySelectorAll("[role=tab]")).toHaveLength(0);
    await vi.waitFor(() =>
      expect(harness.sources.get("livepeer-vantages")?.features).toHaveLength(1)
    );
    expect(window.location.search).toBe("?utm=1");
  });

  it("gives each Livepeer module its own slot, the observations and the inspector", async () => {
    const seen: string[] = [];
    const leaderboard: LivepeerModule = (context) => {
      context.slot.textContent = "Leaderboard";
      const off = context.onData((data) => seen.push(data.inventory.endpoints[0].id));
      return () => {
        off();
        seen.push("stopped");
      };
    };
    let select: ((id: string) => void) | undefined;
    const capture: LivepeerModule = (context) => {
      select = context.selectEndpoint;
      return () => {};
    };
    const { container } = mount(
      {
        livepeer: { modules: [leaderboard, capture] },
      },
      { summary: summaryFixture(), livepeer: observations }
    );
    expect(container.querySelectorAll(".livepeer-module")).toHaveLength(2);
    expect(container.querySelector(".livepeer-module")?.textContent).toBe("Leaderboard");
    await vi.waitFor(() => expect(seen).toEqual(["worker-a"]));
    select!("worker-a");
    expect(container.querySelector(".worker-inspector")?.textContent).toContain("192.0.2.1");
    expect(container.querySelector("#network-tab-livepeer")?.getAttribute("aria-selected")).toBe(
      "true"
    );
    stop?.();
    stop = undefined;
    expect(seen).toContain("stopped");
  });
});
