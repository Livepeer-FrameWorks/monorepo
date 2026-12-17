import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, waitFor } from "@testing-library/svelte";
import { writable } from "svelte/store";
import NetworkPage from "../../src/routes/network/+page.svelte";

const sources = vi.hoisted(() => new Map<string, { features: unknown[] }>());
vi.mock("@frameworks/map-core/index", () => ({
  loadMapLibre: async () => ({
    Map: class {
      own = new Map<string, unknown>();
      on(event: string, handler: unknown) {
        if (event === "load") queueMicrotask(handler as () => void);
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
      isStyleLoaded() {
        return true;
      }
      getSource(id: string) {
        return this.own.get(id);
      }
      getLayer() {
        return undefined;
      }
      addSource(id: string, source: { data: { features: unknown[] } }) {
        sources.set(id, source.data);
        this.own.set(id, { setData: (data: { features: unknown[] }) => sources.set(id, data) });
      }
      addLayer() {}
      hasImage() {
        return true;
      }
      setLayoutProperty() {}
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
vi.mock("$lib/config", () => ({
  getDocsSiteUrl: () => "",
  getMarketingSiteUrl: () => "",
}));
vi.mock("$lib/stores/auth", () => ({
  auth: writable({ user: { platform_operator: false } }),
}));
// The page reads through the webapp's Houdini stores; the test answers the same operations from the stubbed fetch.
vi.mock("$lib/network-source", async () => ({
  networkSource: (await import("../fixtures/network-explorer")).testSource,
}));

const vantage = {
  orchAddr: "0x1111111111111111111111111111111111111111",
  resolvedIp: "192.0.2.9",
  gatewayId: "gw-eu",
  gatewayRegion: "eu",
  latitude: 52.3,
  longitude: 4.9,
  city: "Amsterdam",
  countryCode: "NL",
  geoSource: "mmdb",
  latestLatencyMs: 80,
  score: 1,
  dialedRecently: true,
  lastSeen: new Date().toISOString(),
};

function stubFetch() {
  const fetch = vi.fn(async (_url: unknown, init?: RequestInit) => {
    const body = typeof init?.body === "string" ? init.body : "";
    const json = body.includes("orchestratorVantages")
      ? { data: { orchestratorVantages: [vantage] } }
      : body.includes("networkStatus")
        ? {
            data: {
              networkStatus: {
                clusters: [],
                nodes: [],
                peerConnections: [],
                serviceInstances: [],
                totalNodes: 0,
                healthyNodes: 0,
              },
            },
          }
        : {};
    return new Response(JSON.stringify(json), {
      status: body ? 200 : 503,
      headers: { "Content-Type": "application/json" },
    });
  });
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

afterEach(() => {
  cleanup();
  sources.clear();
  vi.unstubAllGlobals();
});

describe("dashboard network page", () => {
  it("keeps the activity charts and next steps reachable inside the fixed-height dashboard", () => {
    stubFetch();
    const { getByRole } = render(NetworkPage);
    const scroll = getByRole("heading", { name: "Network explorer" }).closest(
      ".h-full.overflow-y-auto"
    );
    expect(scroll?.contains(getByRole("navigation", { name: "Next steps" }))).toBe(true);
  });

  it("loads Livepeer orchestrator vantages for the map's Livepeer pins", async () => {
    const fetch = stubFetch();
    render(NetworkPage);
    await waitFor(() =>
      expect(
        fetch.mock.calls.some(([, init]) =>
          String((init as RequestInit | undefined)?.body ?? "").includes("orchestratorVantages")
        )
      ).toBe(true)
    );
    // The observations API answers 503 here, so the gateway-observed vantage is the Livepeer pin.
    await waitFor(() => expect(sources.get("livepeer-vantages")?.features).toHaveLength(1));
  });
});
