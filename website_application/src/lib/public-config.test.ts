import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { renderRuntimeConfig } from "../../../scripts/render-public-runtime-config.mjs";

const cluster = {
  BASEMAP_PROVIDER: "openfreemap",
  BASEMAP_STYLE: "dark",
  GATEWAY_PUBLIC_URL: "https://bridge.staging.example.net",
  WEBAPP_PUBLIC_URL: "https://chartroom.staging.example.net",
  MARKETING_PUBLIC_URL: "https://staging.example.net",
  DOCS_PUBLIC_URL: "https://logbook.staging.example.net",
  STREAMING_INGEST_URL: "https://edge-ingest.staging.example.net",
  STREAMING_PLAY_URL: "https://foghorn.staging.example.net",
  STREAMING_EDGE_URL: "https://edge-egress.staging.example.net",
  ABUSE_EMAIL: "abuse@example.net",
  TURNSTILE_AUTH_SITE_KEY: "cluster-key",
};

// loadContainerConfig runs what the container rendered, as the page's script
// tag and the server's --import both do.
function loadContainerConfig() {
  (0, eval)(renderRuntimeConfig("chartroom", cluster));
}

vi.mock("$app/environment", () => ({
  browser: true,
  get building() {
    return globalThis.process.env.TEST_BUILDING === "1";
  },
  dev: false,
}));

describe("publicConfig", () => {
  beforeEach(() => {
    vi.resetModules();
    vi.unstubAllEnvs();
    // Values of the machine that builds; a released bundle must ignore them.
    vi.stubEnv("VITE_AUTH_URL", "https://bridge.build-machine.example/auth");
    vi.stubEnv("VITE_GRAPHQL_HTTP_URL", "https://bridge.build-machine.example/graphql");
    vi.stubEnv("VITE_TURNSTILE_AUTH_SITE_KEY", "build-machine-key");
    vi.stubGlobal("__FRAMEWORKS_RUNTIME_CONFIG__", undefined);
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
  });

  for (const side of ["browser", "server"]) {
    it(`a production bundle takes the cluster's addresses in the ${side}`, async () => {
      vi.stubEnv("DEV", false);
      vi.stubEnv("SSR", side === "server");
      loadContainerConfig();

      const { publicConfig } = await import("./public-config");
      const { authAPI } = await import("./authAPI");

      expect(authAPI.defaults.baseURL).toBe("https://bridge.staging.example.net/auth");
      expect(publicConfig).toEqual({
        appUrl: "https://chartroom.staging.example.net",
        gatewayUrl: "https://bridge.staging.example.net",
        authUrl: "https://bridge.staging.example.net/auth",
        graphqlUrl: "https://bridge.staging.example.net/graphql",
        graphqlWsUrl: "wss://bridge.staging.example.net/graphql/ws",
        ingestUrl: "https://edge-ingest.staging.example.net",
        playUrl: "https://foghorn.staging.example.net",
        edgeUrl: "https://edge-egress.staging.example.net",
        marketingUrl: "https://staging.example.net",
        docsUrl: "https://logbook.staging.example.net",
        turnstileSiteKey: "cluster-key",
      });
    });
  }

  it("a production bundle without a rendered runtime config refuses to load", async () => {
    vi.stubEnv("DEV", false);
    await expect(import("./public-config")).rejects.toThrow(
      /runtime-config\.js has no .*graphqlUrl/
    );
  });

  it("imports while SvelteKit analyses the build", async () => {
    vi.stubEnv("DEV", false);
    vi.stubEnv("TEST_BUILDING", "1");
    const { publicConfig } = await import("./public-config");
    expect(publicConfig.graphqlUrl).toBe("");
  });

  it("the dev server reads VITE_* values, whatever runtime config it proxies", async () => {
    loadContainerConfig();
    const { publicConfig } = await import("./public-config");
    expect(publicConfig.authUrl).toBe("https://bridge.build-machine.example/auth");
    expect(publicConfig.turnstileSiteKey).toBe("build-machine-key");
  });
});
