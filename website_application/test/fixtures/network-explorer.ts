import { mountNetworkExplorer } from "../../../packages/map-core/network-map";
import type { ExplorerViewport } from "../../../packages/map-core/network-explorer";
import type { LivepeerModule } from "../../../packages/map-core/network-dashboard";

// mountLivepeerExplorer mounts the shared network explorer on its Livepeer view, as /network?view=livepeer does.
export function mountLivepeerExplorer(
  container: HTMLElement,
  options: {
    apiURL: string;
    graphqlURL?: string;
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
    graphqlURL: options.graphqlURL ?? "https://api.example/graphql-unavailable",
    summaryURL: "https://api.example/v1/network/summary",
    livepeer: {
      apiURL: options.apiURL,
      headers: options.headers,
      livepeerExplorerURL: options.livepeerExplorerURL,
      modules: options.modules,
    },
    viewport: options.viewport,
    onQueryChange: options.onQueryChange,
  });
}
