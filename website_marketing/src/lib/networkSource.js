import { createClient } from "@livepeer-frameworks/api";
import { getSdk } from "@livepeer-frameworks/api/operations";

// networkSource reads the network explorer's public operations through the generated
// @livepeer-frameworks/api operations. Visitors are anonymous, and the public topology, summary and Livepeer
// observations are on Bridge's anonymous allowlist; the operator diagnostics are not, so they are never asked.
export function networkSource(url) {
  const sdk = getSdk(createClient({ url }));
  return {
    networkStatus: (signal) =>
      sdk.getNetworkStatus({}, { signal }).then((data) => data.networkStatus),
    orchestratorVantages: (signal) =>
      sdk.getOrchestratorVantages({}, { signal }).then((data) => data.orchestratorVantages),
    networkSummary: (window, signal) =>
      sdk.getNetworkSummary({ window }, { signal }).then((data) => data.networkSummary),
    livepeerNetwork: (variables, _diagnostics, signal) =>
      sdk.getLivepeerNetwork(variables, { signal }).then((data) => data.livepeerNetwork),
  };
}
