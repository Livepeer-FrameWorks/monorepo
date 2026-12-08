import { describe, expect, it } from "vitest";
import {
  livepeerOrchestratorURL,
  networkExplorerActions,
  observationsFailure,
} from "../../../../packages/map-core/network-explorer";
import { devProxy } from "../../../vite.config.js";

describe("dashboard dev proxy", () => {
  it("forwards Bridge REST routes next to GraphQL", () => {
    const proxy = devProxy("http://localhost:18000");
    expect(proxy["/v1"]).toEqual({ target: "http://localhost:18000", changeOrigin: true });
    expect(proxy["/graphql"].target).toBe("http://localhost:18000");
  });
});

describe("observations failure", () => {
  it("reports a deployment without a network observer as not configured", () => {
    expect(
      observationsFailure(
        "NETWORK_OBSERVATIONS_NOT_CONFIGURED",
        "network observations are not configured"
      )
    ).toEqual({
      message: "Network observations are not set up on this deployment.",
      notConfigured: true,
    });
  });

  it("decides on the code, not the error text", () => {
    expect(observationsFailure("", "network scope is not configured").notConfigured).toBe(false);
  });

  it("keeps a temporary outage retryable", () => {
    expect(
      observationsFailure(
        "NETWORK_OBSERVATIONS_UNAVAILABLE",
        "network inventory temporarily unavailable"
      )
    ).toEqual({
      message: "Network observations are temporarily unavailable. Try again shortly.",
      notConfigured: false,
    });
    expect(observationsFailure("", "HTTP 502")).toEqual({
      message: "Observations unavailable (HTTP 502)",
      notConfigured: false,
    });
  });
});

describe("explorer links", () => {
  it("links an orchestrator address to its Livepeer Explorer page", () => {
    expect(
      livepeerOrchestratorURL(
        "https://explorer.livepeer.org",
        "0x847791CBF03BE716A7FE9DC8C9AFFE17BD49AE5E"
      )
    ).toBe(
      "https://explorer.livepeer.org/accounts/0x847791cbf03be716a7fe9dc8c9affe17bd49ae5e/orchestrating"
    );
    expect(livepeerOrchestratorURL("https://explorer.livepeer.org", "orchestrator.example")).toBe(
      undefined
    );
  });

  it("offers the same next steps in order and drops links without a base URL", () => {
    const actions = networkExplorerActions({
      startStreaming: "/go-live",
      docsURL: "https://logbook.frameworks.network/",
      showcase: "https://frameworks.network/showcase",
    });
    expect(actions.map((a) => a.id)).toEqual(["start", "api", "methodology", "showcase"]);
    expect(actions[1].href).toBe(
      "https://logbook.frameworks.network/builders/analytics-api/#public-livepeer-observations"
    );
    expect(
      networkExplorerActions({ startStreaming: "/go-live", docsURL: "", showcase: "" }).map(
        (a) => a.id
      )
    ).toEqual(["start"]);
  });
});
