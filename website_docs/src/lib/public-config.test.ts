import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { renderRuntimeConfig } from "../../../scripts/render-public-runtime-config.mjs";

const cluster = {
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

const runtime = globalThis as { __FRAMEWORKS_RUNTIME_CONFIG__?: unknown };

beforeEach(() => {
  vi.resetModules();
  // What a machine that builds the image may have set.
  vi.stubEnv("PUBLIC_API_URL", "https://build-machine.example");
  vi.stubEnv("VITE_GATEWAY_URL", "https://build-machine.example");
});

afterEach(() => {
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
  delete runtime.__FRAMEWORKS_RUNTIME_CONFIG__;
});

describe("Logbook's addresses in a built image", () => {
  beforeEach(() => {
    vi.stubEnv("DEV", false);
    vi.stubEnv("SSR", false);
  });

  it("sends sign-in and the assistant's socket to the cluster the container runs on", async () => {
    // As the page's script tag runs it.
    (0, eval)(renderRuntimeConfig("logbook", cluster));
    const fetchMock = vi.fn().mockResolvedValue(new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);

    const { login } = await import("./auth");
    await login("viewer@example.com", "secret");
    expect(fetchMock.mock.calls[0]?.[0]).toBe("https://bridge.staging.example.net/auth/login");

    const { publicConfig } = await import("./public-config");
    expect(publicConfig).toMatchObject({
      graphqlWsUrl: "wss://bridge.staging.example.net/graphql/ws",
      marketingUrl: "https://staging.example.net",
      turnstileSiteKey: "cluster-key",
    });
  });

  it("refuses to run without the container's values", async () => {
    await expect(import("./public-config")).rejects.toThrow(/gatewayUrl.*for logbook/);
  });

  it("prerenders placeholders, whatever the build machine has set", async () => {
    vi.stubEnv("SSR", true);
    const { publicConfig } = await import("./public-config");
    expect(publicConfig.gatewayUrl).toBe("https://gateway.runtime-config.invalid");
  });
});
