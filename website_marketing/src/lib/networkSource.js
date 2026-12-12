import { createClient } from "@livepeer-frameworks/api";
import { getSdk } from "@livepeer-frameworks/api/operations";
import {
  GetLivepeerNetworkDocument,
  GetNetworkSummaryDocument,
} from "../generated/networkExplorer";

// The summary and Livepeer views use the same selections as the dashboard, including nested worker and work data.
export function networkSource(url) {
  const client = createClient({ url });
  const sdk = getSdk(client);
  return {
    networkStatus: (signal) =>
      sdk.getNetworkStatus({}, { signal }).then((data) => data.networkStatus),
    orchestratorVantages: (signal) =>
      sdk.getOrchestratorVantages({}, { signal }).then((data) => data.orchestratorVantages),
    networkSummary: (window, signal) =>
      client
        .request(GetNetworkSummaryDocument, { window }, { signal })
        .then((data) => data.networkSummary),
    livepeerNetwork: (variables, _diagnostics, signal) =>
      client
        .request(GetLivepeerNetworkDocument, variables, { signal })
        .then((data) => data.livepeerNetwork),
  };
}
