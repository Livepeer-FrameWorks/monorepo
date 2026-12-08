import { mountNetworkExplorer } from "../../../packages/map-core/network-map";
import type { ExplorerViewport } from "../../../packages/map-core/network-explorer";
import type { LivepeerModule } from "../../../packages/map-core/network-dashboard";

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
    graphqlURL?: string;
    diagnostics?: boolean;
    headers?: () => Record<string, string>;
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
    graphqlURL: options.graphqlURL ?? "https://api.example/graphql",
    livepeer: {
      diagnostics: options.diagnostics,
      headers: options.headers,
      livepeerExplorerURL: options.livepeerExplorerURL,
      modules: options.modules,
    },
    viewport: options.viewport,
    onQueryChange: options.onQueryChange,
  });
}
