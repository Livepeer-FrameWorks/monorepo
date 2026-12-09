import { mountNetworkExplorer } from "@frameworks/map-core/network-map";
import type { ExplorerViewport } from "@frameworks/map-core/network-explorer";
import type { LivepeerModule } from "@frameworks/map-core/network-dashboard";
import type { NetworkSource } from "@frameworks/map-core/network-source";

// testSource stands in for an app's generated client: it posts each explorer operation by its name, with the root
// field it reads, to the stubbed fetch, and rejects with the first GraphQL error and its extensions.code.
export function testSource(url = "https://api.example/graphql"): NetworkSource {
  async function call(
    operationName: string,
    field: string,
    variables: unknown,
    signal?: AbortSignal
  ) {
    const response = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ operationName, field, variables }),
      signal,
    });
    const body = (await response.json().catch(() => undefined)) as
      | {
          data?: Record<string, unknown> | null;
          errors?: { message?: string; extensions?: { code?: unknown } }[];
        }
      | undefined;
    const value = body?.data?.[field];
    if (value !== undefined && value !== null) return value;
    const first = body?.errors?.[0];
    throw Object.assign(new Error(first?.message || `HTTP ${response.status}`), {
      code: typeof first?.extensions?.code === "string" ? first.extensions.code : "",
    });
  }
  return {
    networkStatus: (signal) => call("GetNetworkStatus", "networkStatus", undefined, signal),
    orchestratorVantages: (signal) =>
      call("GetOrchestratorVantages", "orchestratorVantages", undefined, signal),
    networkSummary: (window, signal) =>
      call("GetNetworkSummary", "networkSummary", { window }, signal),
    livepeerNetwork: (variables, diagnostics, signal) =>
      diagnostics
        ? call("GetLivepeerNetworkDiagnostics", "livepeerNetworkDiagnostics", variables, signal)
        : call("GetLivepeerNetwork", "livepeerNetwork", variables, signal),
  };
}

// livepeerReply is the GraphQL body of a livepeerNetwork answer. The explorer's topology and summary queries share
// the endpoint, so a fixture that answers every request with it leaves those two without data.
export function livepeerReply(data: unknown) {
  return { data: { livepeerNetwork: structuredClone(data) } };
}

// livepeerRequests are the explorer's livepeerNetwork requests with their variables.
export function livepeerRequests(fetch: { mock: { calls: unknown[][] } }) {
  return fetch.mock.calls
    .map(([, init]) => JSON.parse(String((init as RequestInit | undefined)?.body ?? "{}")))
    .filter((request) => request.operationName === "GetLivepeerNetwork");
}

// mountLivepeerExplorer mounts the shared network explorer on its Livepeer view, as /network?view=livepeer does.
export function mountLivepeerExplorer(
  container: HTMLElement,
  options: {
    diagnostics?: boolean;
    livepeerExplorerURL?: string;
    viewport?: ExplorerViewport;
    onQueryChange?: (query: URLSearchParams) => void;
    modules?: LivepeerModule[];
  }
) {
  const query = new URLSearchParams(window.location.search);
  if (!query.has("view")) {
    query.set("view", "livepeer");
    window.history.replaceState(window.history.state, "", `${window.location.pathname}?${query}`);
  }
  return mountNetworkExplorer(container, {
    source: testSource(),
    livepeer: {
      diagnostics: options.diagnostics,
      livepeerExplorerURL: options.livepeerExplorerURL,
      modules: options.modules,
    },
    viewport: options.viewport,
    onQueryChange: options.onQueryChange,
  });
}
