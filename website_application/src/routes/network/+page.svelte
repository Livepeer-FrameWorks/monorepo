<script lang="ts">
  import { page } from "$app/state";
  import { replaceState } from "$app/navigation";
  import { resolve } from "$app/paths";
  import { LIVEPEER_EXPLORER_URL } from "@frameworks/site-config";
  import { auth } from "$lib/stores/auth";
  import { getAccessToken } from "$lib/stores/token";
  import { getDocsSiteUrl, getGraphqlHttpUrl, getMarketingSiteUrl } from "$lib/config";
  import "maplibre-gl/dist/maplibre-gl.css";
  import {
    networkAPIURL,
    networkExplorerActions,
    type ExplorerViewport,
  } from "../../../../packages/map-core/network-explorer";
  import "../../../../packages/map-core/network-explorer.css";

  let container: HTMLDivElement;
  let diagnostics = $state(false);
  const viewport: ExplorerViewport = {};
  const marketing = getMarketingSiteUrl().replace(/\/+$/, "");
  const actions = networkExplorerActions({
    startStreaming: resolve("/go-live"),
    docsURL: getDocsSiteUrl(),
    showcase: marketing ? `${marketing}/showcase` : "",
  });
  let platformOperator = $derived(Boolean($auth.user?.platform_operator));
  const bearer = () => {
    const token = getAccessToken();
    return token ? { Authorization: `Bearer ${token}` } : ({} as Record<string, string>);
  };

  // The dashboard mounts the public explorer with the caller's token, so owned clusters, their service instances
  // and the operator links join the public layers; the diagnostics switch remounts it on the diagnostics route.
  function mount(withDiagnostics: boolean, operator: boolean) {
    let disposed = false;
    let stop: undefined | (() => void);
    const graphqlURL = getGraphqlHttpUrl();
    const origin = window.location.origin;
    Promise.all([
      import("../../../../packages/map-core/network-map"),
      import("../../../../packages/map-core/network-leaderboard"),
    ]).then(([{ mountNetworkExplorer }, { livepeerLeaderboardModule }]) => {
      if (disposed) return;
      stop = mountNetworkExplorer(container, {
        graphqlURL: new URL(graphqlURL || "/graphql", origin).toString(),
        summaryURL: networkAPIURL("/v1/network/summary", graphqlURL, origin),
        headers: bearer,
        livepeer: {
          apiURL: networkAPIURL(
            withDiagnostics ? "/v1/network/livepeer/diagnostics" : "/v1/network/livepeer",
            graphqlURL,
            origin
          ),
          headers: withDiagnostics ? bearer : undefined,
          livepeerExplorerURL: LIVEPEER_EXPLORER_URL,
          modules: [livepeerLeaderboardModule],
        },
        operator: {
          links: [
            { label: "Open federation diagnostics", href: resolve("/infrastructure/federation") },
            { label: "Manage infrastructure", href: resolve("/infrastructure/network") },
          ],
          diagnostics: operator
            ? { enabled: withDiagnostics, onToggle: (enabled) => (diagnostics = enabled) }
            : undefined,
        },
        viewport,
        onQueryChange: (query) =>
          replaceState(resolve(query.size ? `/network?${query}` : "/network"), page.state),
      });
    });
    return () => {
      disposed = true;
      stop?.();
    };
  }
  $effect(() => mount(diagnostics, platformOperator));
</script>

<svelte:head><title>Network explorer | FrameWorks</title></svelte:head>
<div class="p-4 md:p-6">
  <header class="fw-explorer-heading">
    <h1>Network explorer</h1>
    <p>Infrastructure, compute and the paths between them.</p>
  </header>
  <div bind:this={container}></div>
  <nav aria-label="Next steps" class="fw-explorer-actions">
    {#each actions as action (action.id)}
      <!-- eslint-disable-next-line svelte/no-navigation-without-resolve -- external docs and marketing URLs; the in-app link is resolved above -->
      <a href={action.href} class="fw-explorer-action">{action.label}</a>
    {/each}
  </nav>
</div>
