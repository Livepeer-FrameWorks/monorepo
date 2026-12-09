import {
  GetLivepeerNetworkDiagnosticsStore,
  GetLivepeerNetworkStore,
  GetNetworkStatusStore,
  GetNetworkSummaryStore,
  GetOrchestratorVantagesStore,
  type NetworkSummaryWindow$options,
} from "$houdini";
import type { LivepeerNetworkVariables, NetworkSource } from "@frameworks/map-core/network-source";

type HoudiniResult = {
  data?: Record<string, unknown> | null;
  errors?: readonly { message: string; extensions?: unknown }[] | null;
};

// NetworkSourceError is a failed explorer query; code is the first error's extensions.code.
export class NetworkSourceError extends Error {
  constructor(
    message: string,
    readonly code: string
  ) {
    super(message);
  }
}

function rootField(result: HoudiniResult, field: string): unknown {
  const value = result.data?.[field];
  if (value !== undefined && value !== null) return value;
  const first = result.errors?.[0];
  const extensions =
    first?.extensions && typeof first.extensions === "object"
      ? (first.extensions as Record<string, unknown>)
      : {};
  throw new NetworkSourceError(
    first?.message || "Empty response",
    typeof extensions.code === "string" ? extensions.code : ""
  );
}

// networkSource reads the explorer's operations through the webapp's Houdini stores, which authenticate as the
// signed-in caller, so owned clusters and their service instances join the public topology. Houdini runs each
// request to completion; the explorer drops the result of one it no longer waits for.
export function networkSource(): NetworkSource {
  return {
    async networkStatus() {
      const result = await new GetNetworkStatusStore().fetch({ policy: "NetworkOnly" });
      return rootField(result as HoudiniResult, "networkStatus");
    },
    async orchestratorVantages() {
      const result = await new GetOrchestratorVantagesStore().fetch({ policy: "NetworkOnly" });
      return rootField(result as HoudiniResult, "orchestratorVantages");
    },
    async networkSummary(window: string) {
      const result = await new GetNetworkSummaryStore().fetch({
        policy: "NetworkOnly",
        variables: { window: window as NetworkSummaryWindow$options },
      });
      return rootField(result as HoudiniResult, "networkSummary");
    },
    async livepeerNetwork(variables: LivepeerNetworkVariables, diagnostics: boolean) {
      if (diagnostics) {
        const result = await new GetLivepeerNetworkDiagnosticsStore().fetch({
          policy: "NetworkOnly",
          variables,
        });
        return rootField(result as HoudiniResult, "livepeerNetworkDiagnostics");
      }
      const result = await new GetLivepeerNetworkStore().fetch({
        policy: "NetworkOnly",
        variables,
      });
      return rootField(result as HoudiniResult, "livepeerNetwork");
    },
  };
}
