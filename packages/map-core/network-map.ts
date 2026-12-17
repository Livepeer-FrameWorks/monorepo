import type {
  CircleLayerSpecification,
  GeoJSONSource,
  LayerSpecification,
  Map as MapLibreMap,
  MapLayerMouseEvent,
} from "maplibre-gl";
import {
  addRequiredAttribution,
  basemapMapOptions,
  bindModifierScrollZoom,
  loadMapLibre,
  readRuntimePublicConfig,
} from "./index";
import { renderSeriesChart } from "./network-charts";
import {
  mountLivepeerPanel,
  type LivepeerHost,
  type LivepeerLayer,
  type LivepeerPanel,
  type LivepeerPanelOptions,
} from "./network-dashboard";
import type { GatewayCluster } from "./network-data";
import type { NetworkSource } from "./network-source";
import { button, disclosure, facts, iconButton, node, select } from "./network-dom";
import {
  bindExplorerViewport,
  networkTabKey,
  networkView,
  type ExplorerViewport,
  type NetworkView,
} from "./network-explorer";
import {
  formatBytes,
  formatHours,
  formatMbps,
  formatNumber,
  intervalSeconds,
  parseSummary,
  ratio,
  secondsToHours,
  SUMMARY_WINDOWS,
  summaryCounters,
  summaryWindow,
  summaryWindowLabel,
  UNAVAILABLE,
  value,
  type ArtifactKind,
  type Counter,
  type NetworkSummary,
} from "./network-summary";
import {
  COLOR_BY,
  GATEWAY_INSTANCE_COLOR,
  SEQUENTIAL,
  STATUS_COLORS,
  clusterFeatures,
  countryFeatures,
  dedupeVantages,
  fetchTopology,
  linkFeatures,
  loadCountryPlaces,
  located,
  nodeFeatures,
  overallStatus,
  summaryCluster,
  vantageFeatures,
  type ColorBy,
  type CountryPlace,
  type NetworkStatus,
  type TopologyCluster,
  type Vantage,
} from "./network-topology";
import "./network-dashboard.css";
import "./network-map.css";

export type ExplorerLayer =
  | "clusters"
  | "nodes"
  | "links"
  | "countries"
  | "services"
  | LivepeerLayer;

export type NetworkExplorerOptions = {
  // source reads the topology, the summary and the Livepeer observations through the app's generated client. A
  // source that authenticates its requests also returns the caller's subscribed and owned clusters.
  source: NetworkSource;
  // livepeer mounts the Livepeer observations panel; the teaser leaves it out.
  livepeer?: Omit<LivepeerPanelOptions, "source">;
  // operator adds the dashboard's operator layers: service instances on owned nodes, links into infrastructure
  // management and the Livepeer diagnostics switch.
  operator?: {
    links?: Array<{ label: string; href: string }>;
    diagnostics?: { enabled: boolean; onToggle: (enabled: boolean) => void };
  };
  viewport?: ExplorerViewport;
  onQueryChange?: (query: URLSearchParams) => void;
  // frame returns the [[west, south], [east, north]] bounds the map opens on when no camera was kept.
  frame?: (clusters: TopologyCluster[]) => [[number, number], [number, number]] | null | undefined;
  // teaser is the homepage preview: map and live counters only, and it never writes the page query.
  teaser?: boolean;
};

const PERIODS: ReadonlyArray<[string, number, string]> = [
  ["15m", 0.25, "15 minutes"],
  ["1h", 1, "1 hour"],
  ["24h", 24, "24 hours"],
  ["7d", 168, "7 days"],
  ["30d", 720, "30 days"],
  ["90d", 2160, "90 days"],
  ["1y", 8760, "1 year"],
  ["2y", 17520, "2 years"],
];

const LAYERS: ReadonlyArray<[ExplorerLayer, string, boolean]> = [
  ["clusters", "Clusters", true],
  ["nodes", "Nodes", true],
  ["links", "Peering & assignment", true],
  ["livepeer-endpoints", "Livepeer workers", true],
  ["gateway-clusters", "Gateways", true],
  ["prober-sites", "Probers", true],
  ["countries", "Viewer countries", false],
  ["services", "Service instances", true],
];

const LEGACY_LAYER: Record<string, ExplorerLayer> = {
  "livepeer-endpoints": "livepeer-endpoints",
  "gateway-clusters": "gateway-clusters",
  "prober-sites": "prober-sites",
  "frameworks-nodes": "nodes",
};
const LEGACY_METRIC: Record<string, ColorBy> = {
  availability: "status",
  errors: "errors",
  activity: "work",
};

// explorerState reads the page query, including the keys of the earlier separate FrameWorks and Livepeer tabs, so
// links written for them open the same view of the one map.
export function explorerState(query: URLSearchParams) {
  const view: NetworkView = networkView(query);
  const legacyHours = Number(query.get("lp_window"));
  const period =
    PERIODS.find(([name]) => name === query.get("window")) ??
    (Number.isFinite(legacyHours) && legacyHours > 0
      ? PERIODS.find(([, hours]) => hours >= legacyHours)
      : undefined) ??
    PERIODS[2];
  const colors = COLOR_BY.map(([id]) => id);
  const color: ColorBy = colors.includes(query.get("color") as ColorBy)
    ? (query.get("color") as ColorBy)
    : (LEGACY_METRIC[query.get("lp_metric") ?? ""] ?? "status");
  const layers = new Map(LAYERS.map(([id, , enabled]) => [id, enabled]));
  if (query.has("layers")) {
    const chosen = new Set((query.get("layers") ?? "").split(",").filter(Boolean));
    for (const id of layers.keys()) layers.set(id, chosen.has(id));
  } else
    for (const [legacy, id] of Object.entries(LEGACY_LAYER)) {
      const flag = query.get(`lp_layer_${legacy}`);
      if (flag !== null) layers.set(id, flag === "true");
    }
  return { view, period: period[0], hours: period[1], color, layers };
}

type Selection =
  | { kind: "cluster"; id: string }
  | { kind: "node"; id: string }
  | { kind: "vantage"; id: string; nearby: Set<string> };

function lastSeen(vantage: Vantage) {
  const timestamp = Date.parse(vantage.lastSeen ?? "");
  return Number.isFinite(timestamp) ? new Date(timestamp).toLocaleString() : UNAVAILABLE;
}

// mountNetworkExplorer is the one network map shared by the marketing site and the dashboard: FrameWorks clusters,
// nodes and their links, Livepeer workers, gateways and probers, and viewer countries on a single MapLibre map,
// with one period for the map and the charts, one colour choice, a contextual inspector beside the map and the
// platform counters and charts under it. The FrameWorks and Livepeer views choose the inspector, not the map.
export function mountNetworkExplorer(
  container: HTMLElement,
  options: NetworkExplorerOptions
): () => void {
  const initial = new URLSearchParams(window.location.search);
  const state = explorerState(initial);
  let view: NetworkView = options.livepeer ? state.view : "frameworks";
  let hours = state.hours;
  let period = state.period;
  let colorBy: ColorBy = state.color;
  const layers = state.layers;
  const teaser = !!options.teaser;
  const operator = !!options.operator;
  if (!operator) layers.delete("services");

  const root = node("section", undefined, "fw-network fw-explorer");
  root.classList.toggle("is-teaser", teaser);
  root.setAttribute("aria-label", "Network explorer");
  const header = node("header", undefined, "network-map-header");
  const title = node("div");
  const statusDot = node("span", undefined, "explorer-status-dot");
  title.append(
    statusDot,
    node("span", operator ? "YOUR NETWORK" : "PUBLIC NETWORK", "map-eyebrow"),
    node("h2", "Live network")
  );
  const message = node("span", "Loading network…", "map-status");
  message.setAttribute("role", "status");
  message.setAttribute("aria-live", "polite");
  header.append(title, message);
  if (options.operator?.diagnostics && options.livepeer) {
    const { enabled, onToggle } = options.operator.diagnostics;
    const toggle = node("label", undefined, "map-check map-diagnostics-toggle");
    const input = node("input");
    input.type = "checkbox";
    input.checked = enabled;
    input.onchange = () => onToggle(input.checked);
    toggle.append(input, node("span", "Operator diagnostics"));
    header.append(toggle);
  }
  const refreshButton = iconButton("Refresh network data", "refresh", () => refreshAll());
  if (!teaser) header.append(refreshButton);

  const tabs = node("div", undefined, "explorer-modes");
  tabs.setAttribute("role", "tablist");
  tabs.setAttribute("aria-label", "Network view");
  const tabButtons = new Map<NetworkView, HTMLButtonElement>();
  for (const [key, label] of [
    ["frameworks", "FrameWorks"],
    ["livepeer", "Livepeer"],
  ] as const) {
    if (key === "livepeer" && !options.livepeer) continue;
    const tab = button(label, () => setView(key), "explorer-mode");
    tab.setAttribute("role", "tab");
    tab.id = `network-tab-${key}`;
    tab.setAttribute("aria-controls", "network-panel");
    tab.onkeydown = (event) => {
      const next = networkTabKey(view, event.key);
      if (!next || !tabButtons.has(next)) return;
      event.preventDefault();
      setView(next);
      tabButtons.get(next)?.focus();
    };
    tabButtons.set(key, tab);
    tabs.append(tab);
  }

  const toolbar = node("div", undefined, "map-toolbar");
  const periodChoice = select(
    "Period",
    PERIODS.map(([name, , label]) => [name, label])
  );
  periodChoice.input.value = period;
  const colorChoice = select("Colour by", [...COLOR_BY]);
  colorChoice.input.value = colorBy;
  const settings = disclosure("Layers", "map-settings");
  const settingsBody = node("div", undefined, "map-settings-body");
  const layerInputs = new Map<ExplorerLayer, HTMLInputElement>();
  for (const [id, label] of LAYERS) {
    if (!layers.has(id)) continue;
    if (!options.livepeer && ["gateway-clusters", "prober-sites"].includes(id)) continue;
    const field = node("label", undefined, "map-check");
    const input = node("input");
    input.type = "checkbox";
    input.checked = layers.get(id)!;
    input.dataset.layer = id;
    input.onchange = () => {
      layers.set(id, input.checked);
      persist({});
      redraw();
    };
    field.append(input, node("span", label));
    settingsBody.append(field);
    layerInputs.set(id, input);
  }
  settings.append(settingsBody);
  const livepeerFilters = node("div", undefined, "map-toolbar-group livepeer-filters");
  toolbar.append(periodChoice.wrapper, colorChoice.wrapper, settings, livepeerFilters);

  const workspace = node("div", undefined, "map-workspace");
  const viewport = node("div", undefined, "map-viewport");
  const mapContainer = node("div", undefined, "map");
  mapContainer.dataset.mode = "map";
  mapContainer.setAttribute(
    "aria-label",
    "Map of FrameWorks clusters, Livepeer workers and measurement locations"
  );
  const mapControls = node("div", undefined, "map-controls");
  const reset = iconButton("Reset map view", "reset", () => resetCamera(400));
  const maximize = iconButton("Open fullscreen map", "expand", () =>
    fullscreen(!root.classList.contains("is-fullscreen"))
  );
  mapControls.append(reset, maximize);
  const legend = node("div", undefined, "map-legend");
  legend.setAttribute("aria-label", "Map legend");
  const frameworksLegend = node("div", undefined, "legend-group");
  const livepeerLegend = node("div", undefined, "legend-group");
  legend.append(frameworksLegend, livepeerLegend);
  const zoomHint = node("span", "Hold Alt or Ctrl + scroll to zoom", "map-zoom-hint");
  const tooltip = node("div", undefined, "map-tooltip");
  tooltip.hidden = true;
  tooltip.setAttribute("role", "tooltip");
  const mapNotice = node("div", undefined, "map-notice");
  mapNotice.hidden = true;
  mapNotice.setAttribute("role", "status");
  viewport.append(mapContainer, mapControls, legend, zoomHint, tooltip, mapNotice);
  const rail = node("div", undefined, "map-rail");
  rail.id = "network-panel";
  rail.setAttribute("role", "tabpanel");
  const frameworksRail = node("div", undefined, "frameworks-rail");
  const livepeerRail = node("div", undefined, "livepeer-rail-host");
  rail.append(frameworksRail, livepeerRail);
  workspace.append(viewport, rail);

  const counters = node("section", undefined, "network-counters");
  counters.setAttribute("aria-label", "Platform counters");
  const liveGroup = counterGroup("Live now", "live");
  const totalsGroup = counterGroup("", "totals");
  counters.append(liveGroup.group);
  const counterNotice = node(
    "p",
    "Platform totals are temporarily unavailable.",
    "evidence-note counter-notice"
  );
  if (!teaser) {
    const shortcuts = node("div", undefined, "summary-periods");
    shortcuts.setAttribute("role", "group");
    shortcuts.setAttribute("aria-label", "Map and platform activity period");
    for (const [key, duration, label] of PERIODS) {
      if (!SUMMARY_WINDOWS.some((entry) => entry.hours === duration)) continue;
      const shortcut = button(key, () => changePeriod(key));
      shortcut.dataset.period = key;
      shortcut.setAttribute("aria-label", `Last ${label}`);
      shortcuts.append(shortcut);
    }
    totalsGroup.header.append(shortcuts);
    counters.append(totalsGroup.group);
  }
  counters.append(counterNotice);
  const below = node("div", undefined, "explorer-below");
  const livepeerBelow = node("div", undefined, "livepeer-below");
  const insights = node("section", undefined, "network-insights");
  insights.setAttribute("aria-label", "Platform activity");
  below.append(livepeerBelow, insights);
  const about = disclosure("About this map", "map-methodology");
  about.append(
    node(
      "p",
      "Clusters, nodes and totals cover the clusters FrameWorks publishes to the public network. No single stream or customer is shown. Unavailable means a value was not measured. Livepeer workers are network addresses seen by FrameWorks gateways and probers. Worker counts do not measure GPUs. A ring marks a gateway observation without a matching worker pin. Check Last seen for the observation time. Only worker pins report probe results."
    )
  );
  // A single view needs no view tabs.
  const viewTabs = tabButtons.size > 1 ? [tabs] : [];
  if (teaser) root.append(header, ...viewTabs, workspace, counters);
  else root.append(header, ...viewTabs, toolbar, workspace, counters, below, about);
  container.replaceChildren(root);

  let disposed = false;
  let map: MapLibreMap | undefined;
  let mapReady = false;
  let unbindViewport = () => {};
  let unbindScroll = () => {};
  let oldOverflow: string | undefined;
  let topology: NetworkStatus | undefined;
  let vantages: Vantage[] = [];
  let topologyFailed = false;
  let summary: NetworkSummary | undefined;
  let summaryFailed = false;
  let countryPlaces: Map<string, CountryPlace> | undefined;
  let countriesLoading = false;
  let selection: Selection | undefined;
  let framed = !!options.viewport?.camera;
  let frameBounds: [[number, number], [number, number]] | undefined;
  const fwStatus: [string, boolean] = ["Loading network…", false];
  let livepeerStatus: [string, boolean] = ["Loading observations…", false];
  const topologyController = new AbortController();
  let summaryController: AbortController | undefined;

  function persist(entries: Record<string, string>) {
    if (teaser) return;
    const query = new URLSearchParams(window.location.search);
    for (const key of [...query.keys()])
      if (
        key.startsWith("lp_layer_") ||
        ["lp_window", "lp_metric", "lp_mode", "lp_sort"].includes(key)
      )
        query.delete(key);
    const own: Record<string, string> = {
      view: view === "livepeer" ? "livepeer" : "",
      window: period === "24h" ? "" : period,
      color: colorBy === "status" ? "" : colorBy,
      layers: LAYERS.every(([id, , enabled]) => !layers.has(id) || layers.get(id) === enabled)
        ? ""
        : [...layers]
            .filter(([, on]) => on)
            .map(([id]) => id)
            .join(","),
    };
    for (const [key, entry] of Object.entries({ ...own, ...entries })) {
      if (entry) query.set(key, entry);
      else query.delete(key);
    }
    if (query.toString() === window.location.search.slice(1)) return;
    if (options.onQueryChange) options.onQueryChange(query);
    else
      window.history.replaceState(
        window.history.state,
        "",
        `${window.location.pathname}${query.size ? `?${query}` : ""}`
      );
  }

  function setStatus() {
    const [text, warning] = view === "livepeer" ? livepeerStatus : fwStatus;
    message.textContent = text;
    message.classList.toggle("is-warning", warning);
  }

  let panel: LivepeerPanel | undefined;
  function setView(next: NetworkView) {
    if (next === "livepeer" && !options.livepeer) return;
    const changed = next !== view;
    view = next;
    for (const [key, tab] of tabButtons) {
      tab.setAttribute("aria-selected", String(key === view));
      tab.tabIndex = key === view ? 0 : -1;
    }
    if (tabButtons.size > 1) rail.setAttribute("aria-labelledby", `network-tab-${view}`);
    else rail.removeAttribute("role");
    frameworksRail.hidden = view !== "frameworks";
    livepeerRail.hidden = livepeerFilters.hidden = livepeerBelow.hidden = view !== "livepeer";
    root.dataset.view = view;
    panel?.setActive(view === "livepeer");
    setStatus();
    if (changed) persist({});
  }

  const host: LivepeerHost = {
    initial,
    map: () => (mapReady ? map : undefined),
    rail: livepeerRail,
    toolbar: livepeerFilters,
    below: livepeerBelow,
    legend: livepeerLegend,
    windowHours: () => hours,
    layerVisible: (id) => layers.get(id) ?? false,
    colorBy: () => colorBy,
    showTooltip,
    hideTooltip: () => {
      tooltip.hidden = true;
    },
    setStatus(text, warning) {
      livepeerStatus = [text, warning];
      setStatus();
    },
    activate: () => setView("livepeer"),
    gatewayClusters: (): GatewayCluster[] =>
      (topology?.clusters ?? [])
        .filter((c) =>
          c.services?.some((s) => s === "livepeer-gateway" || s.startsWith("livepeer-gateway-"))
        )
        .map((c) => ({
          clusterId: c.clusterId,
          name: c.name,
          region: c.region,
          latitude: c.latitude,
          longitude: c.longitude,
          services: c.services ?? [],
        })),
    persist,
    onData: () => drawVantages(),
  };

  function showTooltip(event: MapLayerMouseEvent, heading: string, lines: string[]) {
    tooltip.replaceChildren(node("strong", heading));
    for (const line of lines) tooltip.append(node("span", line));
    const x = event.point?.x ?? 12,
      y = event.point?.y ?? 12;
    tooltip.style.left = `${Math.max(8, Math.min(x + 14, (viewport.clientWidth || 800) - 254))}px`;
    tooltip.style.top = `${Math.max(8, Math.min(y + 14, (viewport.clientHeight || 600) - 132))}px`;
    tooltip.hidden = false;
  }

  function fullscreen(enabled: boolean) {
    root.classList.toggle("is-fullscreen", enabled);
    counters.hidden = below.hidden = about.hidden = enabled;
    maximize.setAttribute("aria-label", enabled ? "Exit fullscreen map" : "Open fullscreen map");
    maximize.title = enabled ? "Exit fullscreen map" : "Open fullscreen map";
    if (enabled) {
      oldOverflow = document.body.style.overflow;
      document.body.style.overflow = "hidden";
      root.tabIndex = -1;
      root.focus();
    } else if (oldOverflow !== undefined) {
      document.body.style.overflow = oldOverflow;
      oldOverflow = undefined;
    }
    map?.resize();
  }

  function resetCamera(duration: number) {
    if (!map) return;
    if (frameBounds) map.fitBounds(frameBounds, { padding: 56, maxZoom: 4, duration });
    else map.easeTo({ center: [10, 25], zoom: 2, duration });
  }

  function escape(event: KeyboardEvent) {
    if (event.key !== "Escape") return;
    if (settings.open) settings.open = false;
    else if (view === "livepeer" && panel?.escape()) return;
    else if (view === "frameworks" && selection) closeSelection();
    else if (root.classList.contains("is-fullscreen")) fullscreen(false);
  }
  container.addEventListener("keydown", escape);

  // FrameWorks rail: the network overview, or the selected cluster, node or orchestrator vantage.
  function clusterName(id: string) {
    return topology?.clusters.find((c) => c.clusterId === id)?.name ?? id;
  }
  function closeSelection() {
    selection = undefined;
    tooltip.hidden = true;
    renderFrameworksRail();
    redraw();
  }
  function inspectFeature(next: Selection) {
    selection = next;
    setView("frameworks");
    tooltip.hidden = true;
    rail.scrollTop = 0;
    renderFrameworksRail();
    frameworksRail.querySelector<HTMLElement>("h3")?.focus({ preventScroll: true });
    redraw();
  }
  function inspectorHeader(eyebrow: string, heading: string, sub?: string) {
    const top = node("div", undefined, "inspector-header");
    top.append(
      node("span", eyebrow, "map-eyebrow"),
      iconButton("Close details", "close", closeSelection)
    );
    const head = node("div", undefined, "worker-heading");
    const h3 = node("h3", heading);
    h3.tabIndex = -1;
    head.append(h3);
    if (sub) head.append(node("p", sub, "muted"));
    return [top, head];
  }
  function renderFrameworksRail() {
    frameworksRail.replaceChildren();
    if (selection?.kind === "cluster") {
      const cluster = topology?.clusters.find((c) => c.clusterId === selection!.id);
      if (cluster) return renderCluster(cluster);
    }
    if (selection?.kind === "node") {
      const item = topology?.nodes.find((n) => n.nodeId === selection!.id);
      if (item) {
        const instances = (topology?.serviceInstances ?? []).filter(
          (s) => s.nodeId === item.nodeId
        );
        const content = node("div", undefined, "inspector-content");
        content.append(
          facts([
            ["Type", item.nodeType || "Unknown"],
            ["Status", item.status || "Unknown"],
            ["Cluster", clusterName(item.clusterId)],
          ])
        );
        if (operator) appendInstances(content, instances);
        content.append(
          button(
            "Open cluster →",
            () => inspectFeature({ kind: "cluster", id: item.clusterId }),
            "text-action"
          )
        );
        frameworksRail.append(...inspectorHeader("NODE", item.name), content);
        return;
      }
    }
    if (selection?.kind === "vantage") {
      const { id, nearby } = selection;
      const vantage = vantages.find((v) => `${v.orchAddr}:${v.resolvedIp}` === id);
      if (vantage) {
        const content = node("div", undefined, "inspector-content");
        content.append(
          facts([
            ["Orchestrator", vantage.orchAddr || "Unknown"],
            ["Instance IP", vantage.resolvedIp || "Unknown"],
            [
              "Observed by",
              `${vantage.gatewayId || "Unknown gateway"} (${vantage.gatewayRegion || "region unknown"})`,
            ],
            ["Last seen", lastSeen(vantage)],
            ["Latest latency", `${Math.round(Number(vantage.latestLatencyMs || 0))} ms`],
            [
              "Location",
              [vantage.city, vantage.countryCode].filter(Boolean).join(", ") || "Location known",
            ],
          ])
        );
        if (options.livepeer)
          content.append(
            button("Open Livepeer observations →", () => setView("livepeer"), "text-action")
          );
        frameworksRail.append(
          ...inspectorHeader("LIVEPEER ORCHESTRATOR", vantage.resolvedIp),
          content
        );
        if (nearby.size > 1) {
          frameworksRail.append(node("h4", "Gateway instances here", "rail-section"));
          for (const v of vantages) {
            const key = `${v.orchAddr}:${v.resolvedIp}`;
            if (!nearby.has(key)) continue;
            const row = button(
              "",
              () => inspectFeature({ kind: "vantage", id: key, nearby }),
              "hierarchy-row"
            );
            if (key === id) row.setAttribute("aria-current", "true");
            row.append(node("strong", v.orchAddr), node("span", v.resolvedIp, "muted"));
            frameworksRail.append(row);
          }
        }
        return;
      }
    }
    selection = undefined;
    renderOverview();
  }
  function appendInstances(target: HTMLElement, instances: NetworkStatus["serviceInstances"]) {
    target.append(node("h4", "Service instances"));
    if (!instances.length) {
      target.append(node("p", "No running service instances reported.", "muted"));
      return;
    }
    target.append(
      facts(
        [...instances]
          .sort((a, b) => a.serviceId.localeCompare(b.serviceId))
          .map((s) => [s.serviceId, `${s.status} · ${s.healthStatus}`])
      )
    );
  }
  function renderCluster(cluster: TopologyCluster) {
    const live = summaryCluster(summary, cluster.clusterId);
    const content = node("div", undefined, "inspector-content");
    content.append(
      facts([
        ["Region", cluster.region || "Unknown"],
        ["Type", cluster.clusterType || "Unknown"],
        ["Status", cluster.status || "Unknown"],
        ["Healthy nodes", `${cluster.healthyNodeCount} / ${cluster.nodeCount}`],
        ["Peers", String(cluster.peerCount)],
      ])
    );
    content.append(node("h4", "Live now"));
    content.append(
      facts([
        ["Streams", formatNumber(live?.live?.streams)],
        ["Viewers", formatNumber(live?.live?.viewers)],
        ["Ingress", formatMbps(live?.live?.ingressMbps)],
        [
          "Egress",
          value(cluster.egressCapacityMbps)
            ? `${formatMbps(live?.live?.egressMbps)} of ${formatMbps(cluster.egressCapacityMbps)}`
            : formatMbps(live?.live?.egressMbps),
        ],
      ])
    );
    content.append(node("h4", `Last ${summaryWindowLabel(summaryWindow(hours))}`));
    content.append(
      facts([
        ["Viewer hours", formatHours(live?.totals?.viewerHours)],
        ["Delivered", formatBytes(live?.totals?.egressBytes)],
        ["Stream hours", formatHours(live?.totals?.streamHours)],
        ["Transcoding", formatHours(secondsToHours(live?.totals?.transcodeSeconds))],
      ])
    );
    if (cluster.services?.length) {
      const tags = node("div", undefined, "region-chips");
      for (const service of cluster.services) tags.append(node("span", service, "service-tag"));
      content.append(node("h4", "Services"), tags);
    }
    if (cluster.shortDescription) content.append(node("p", cluster.shortDescription, "muted"));
    const members = (topology?.nodes ?? []).filter((n) => n.clusterId === cluster.clusterId);
    if (members.length) {
      content.append(node("h4", `${members.length} ${members.length === 1 ? "node" : "nodes"}`));
      for (const member of members) {
        const row = button(
          "",
          () => inspectFeature({ kind: "node", id: member.nodeId }),
          "site-row"
        );
        row.append(
          node(
            "span",
            "",
            `role-mark node-status-${member.status === "healthy" || member.status === "active" ? "up" : "other"}`
          ),
          node("strong", member.name),
          node("span", member.nodeType, "muted")
        );
        content.append(row);
      }
    }
    if (operator)
      appendInstances(
        content,
        (topology?.serviceInstances ?? []).filter((s) => s.clusterId === cluster.clusterId)
      );
    frameworksRail.append(...inspectorHeader("CLUSTER", cluster.name, cluster.region), content);
  }
  function renderOverview() {
    const clusters = topology?.clusters ?? [];
    const heading = node("div", undefined, "rail-heading");
    heading.append(
      node("span", "NETWORK OVERVIEW", "map-eyebrow"),
      node("h3", operator ? "Your clusters" : "FrameWorks clusters")
    );
    frameworksRail.append(heading);
    if (!topology) {
      frameworksRail.append(
        node(
          "p",
          topologyFailed ? "Topology is temporarily unavailable." : "Loading topology…",
          "rail-section evidence-note"
        )
      );
      return;
    }
    frameworksRail.append(
      facts(
        [
          ["Clusters", String(clusters.length)],
          // The counters count a node healthy by the summary's heartbeat rule; the overview uses the same figure
          // so the page never shows two different healthy-node counts, and falls back to the topology without it.
          [
            "Healthy nodes",
            value(summary?.live?.nodesHealthy) !== undefined &&
            value(summary?.live?.nodesTotal) !== undefined
              ? ratio(summary!.live!.nodesHealthy, summary!.live!.nodesTotal)
              : `${topology.healthyNodes} / ${topology.totalNodes}`,
          ],
          ["Connected links", String(topology.peerConnections.filter((p) => p.connected).length)],
          ["Livepeer instances", String(vantages.length)],
        ],
        "network-counts"
      )
    );
    const regions = summary?.regions ?? [];
    if (regions.length) {
      const section = node("section", undefined, "rail-section");
      section.append(node("h4", "Regions"));
      for (const region of regions)
        section.append(
          facts([
            [
              region.region || "Region unknown",
              `${formatNumber(region.live?.viewers)} viewers · ${formatMbps(region.live?.egressMbps)}`,
            ],
          ])
        );
      frameworksRail.append(section);
    }
    const list = node("nav", undefined, "network-hierarchy");
    list.setAttribute("aria-label", "Clusters");
    for (const cluster of [...clusters].sort((a, b) => a.name.localeCompare(b.name))) {
      const row = button(
        "",
        () => inspectFeature({ kind: "cluster", id: cluster.clusterId }),
        "hierarchy-row"
      );
      row.dataset.cluster = cluster.clusterId;
      const top = node("div");
      top.append(
        node("strong", cluster.name),
        node("span", cluster.status, `cluster-status status-${cluster.status}`)
      );
      row.append(
        top,
        node("span", [cluster.region, cluster.clusterType].filter(Boolean).join(" · "), "muted"),
        node(
          "span",
          `${cluster.healthyNodeCount}/${cluster.nodeCount} nodes · ${formatNumber(summaryCluster(summary, cluster.clusterId)?.live?.viewers)} viewers`,
          "hierarchy-value"
        )
      );
      list.append(row);
    }
    frameworksRail.append(list);
    const unlocated = vantages.filter((v) => !located(v.latitude, v.longitude));
    if (unlocated.length) {
      const entries = disclosure(
        `${unlocated.length} Livepeer instances with unknown location`,
        "catalog-unknown rail-section"
      );
      for (const v of unlocated)
        entries.append(node("code", `${v.orchAddr} · ${v.resolvedIp || "IP unknown"}`));
      frameworksRail.append(entries);
    }
    if (options.operator?.links?.length) {
      const links = node("nav", undefined, "rail-section");
      links.setAttribute("aria-label", "Operator links");
      for (const link of options.operator.links) {
        const anchor = node("a", link.label, "text-action");
        anchor.href = link.href;
        links.append(anchor);
      }
      frameworksRail.append(links);
    }
  }

  // Map layers owned by the explorer. The Livepeer panel adds its own worker, gateway and prober layers.
  function put(
    id: string,
    features: GeoJSON.Feature[],
    layer: Omit<LayerSpecification, "id" | "source">,
    visible: boolean,
    setup?: () => void
  ) {
    if (!map) return;
    const collection: GeoJSON.FeatureCollection = { type: "FeatureCollection", features };
    const source = map.getSource(id) as GeoJSONSource | undefined;
    if (source) source.setData(collection);
    else {
      map.addSource(id, { type: "geojson", data: collection });
      map.addLayer({ id, source: id, ...layer } as LayerSpecification);
      setup?.();
    }
    map.setLayoutProperty(id, "visibility", visible ? "visible" : "none");
  }
  function hover(
    id: string,
    lines: (properties: Record<string, unknown>, count: number) => [string, string[]] | undefined,
    click: (properties: Record<string, unknown>[]) => void
  ) {
    map!.on("mousemove", id, (event) => {
      const props = event.features?.[0]?.properties;
      const result = props && lines(props, event.features?.length ?? 0);
      if (result) showTooltip(event, result[0], result[1]);
    });
    map!.on("mouseenter", id, () => {
      map!.getCanvas().style.cursor = "pointer";
    });
    map!.on("mouseleave", id, () => {
      tooltip.hidden = true;
      map!.getCanvas().style.cursor = "";
    });
    map!.on("click", id, (event) => {
      tooltip.hidden = true;
      click((event.features ?? []).map((f) => f.properties ?? {}));
    });
  }
  function redraw() {
    if (!map || !mapReady) return;
    const selectedId = selection?.id;
    put(
      "fw-links",
      linkFeatures(topology),
      {
        type: "line",
        layout: { "line-cap": "round", "line-join": "round" },
        paint: {
          "line-color": ["case", ["==", ["get", "type"], "assignment"], "#bb9af7", "#7dcfff"],
          "line-width": 1.5,
          "line-opacity": ["case", ["get", "connected"], 0.8, 0.35],
          "line-dasharray": [4, 2],
        },
      },
      layers.get("links") ?? false
    );
    put(
      "fw-countries",
      countryFeatures(summary, countryPlaces),
      {
        type: "circle",
        paint: {
          "circle-radius": ["get", "radius"],
          "circle-color": SEQUENTIAL[2],
          "circle-opacity": 0.28,
          "circle-stroke-color": SEQUENTIAL[3],
          "circle-stroke-width": 1,
        },
      },
      layers.get("countries") ?? false,
      () =>
        hover(
          "fw-countries",
          (p) => [
            String(p.name),
            [
              `${formatHours(p.viewerHours)} watched in the last ${summaryWindowLabel(summaryWindow(hours))}`,
            ],
          ],
          () => {}
        )
    );
    const nodePaint: CircleLayerSpecification["paint"] = {
      "circle-radius": ["case", ["get", "core"], 5, 4],
      "circle-color": ["get", "color"],
      "circle-opacity": 0.9,
      "circle-stroke-width": ["case", ["==", ["get", "id"], selectedId ?? ""], 2.5, 1],
      "circle-stroke-color": [
        "case",
        ["==", ["get", "id"], selectedId ?? ""],
        "#c0caf5",
        "#16161e",
      ],
    };
    const nodes = nodeFeatures(topology, operator);
    put(
      "fw-services",
      nodes.filter((f) => Number(f.properties?.services) > 0),
      {
        type: "circle",
        paint: {
          "circle-radius": 8,
          "circle-color": "transparent",
          "circle-stroke-color": "#bb9af7",
          "circle-stroke-width": 1.5,
        },
      },
      operator && (layers.get("services") ?? false)
    );
    put("fw-nodes", nodes, { type: "circle", paint: nodePaint }, layers.get("nodes") ?? false, () =>
      hover(
        "fw-nodes",
        (p, count) => {
          const item = topology?.nodes.find((n) => n.nodeId === p.id);
          if (!item) return undefined;
          return [
            item.name,
            [
              `${item.nodeType || "Node"} · ${item.status}`,
              clusterName(item.clusterId),
              count > 1 ? `${count} nodes here · click to inspect` : "Click to inspect",
            ],
          ];
        },
        (features) => {
          const id = String(features[0]?.id ?? "");
          if (id) inspectFeature({ kind: "node", id });
        }
      )
    );
    if (map.getLayer("fw-nodes"))
      map.setPaintProperty("fw-nodes", "circle-stroke-width", nodePaint["circle-stroke-width"]);
    put(
      "fw-clusters",
      clusterFeatures(topology, summary, colorBy),
      {
        type: "circle",
        paint: {
          "circle-radius": ["get", "radius"],
          "circle-color": ["get", "color"],
          "circle-opacity": 0.28,
          "circle-stroke-color": ["get", "color"],
          "circle-stroke-width": 2,
        },
      },
      layers.get("clusters") ?? false,
      () =>
        hover(
          "fw-clusters",
          (p) => {
            const cluster = topology?.clusters.find((c) => c.clusterId === p.id);
            if (!cluster) return undefined;
            const live = summaryCluster(summary, cluster.clusterId)?.live;
            return [
              cluster.name,
              [
                `${cluster.region || "Region unknown"} · ${cluster.status}`,
                `${cluster.healthyNodeCount}/${cluster.nodeCount} nodes healthy`,
                `${formatNumber(live?.viewers)} viewers · ${formatMbps(live?.egressMbps)} egress`,
              ],
            ];
          },
          (features) => {
            const id = String(features[0]?.id ?? "");
            if (id) inspectFeature({ kind: "cluster", id });
          }
        )
    );
    if (map.getLayer("fw-clusters"))
      map.setPaintProperty("fw-clusters", "circle-stroke-width", [
        "case",
        ["==", ["get", "id"], selectedId ?? ""],
        4,
        2,
      ]);
    drawVantages();
    panel?.redraw();
  }
  // The two feeds arrive independently. Only a mapped worker can replace the gateway pin for the same instance.
  function drawVantages() {
    if (!map || !mapReady) return;
    const show = layers.get("livepeer-endpoints") ?? false;
    const features = vantageFeatures(vantages, colorBy, panel?.mappedWorkers());
    put(
      "livepeer-vantages",
      features,
      {
        type: "circle",
        paint: {
          "circle-radius": ["get", "radius"],
          "circle-color": ["get", "color"],
          "circle-opacity": 0.9,
          "circle-stroke-width": 1.5,
          "circle-stroke-color": "#c0caf5",
        },
      },
      show && features.length > 0,
      () =>
        hover(
          "livepeer-vantages",
          (p, count) => {
            const v = vantages.find((x) => `${x.orchAddr}:${x.resolvedIp}` === p.id);
            if (!v) return undefined;
            return [
              v.resolvedIp || "Livepeer orchestrator",
              [
                v.orchAddr,
                `Last seen ${lastSeen(v)}`,
                `${Math.round(Number(v.latestLatencyMs || 0))} ms from ${v.gatewayRegion || "a gateway"}`,
                count > 1 ? `${count} instances here · click to choose` : "Click to inspect",
              ],
            ];
          },
          (features) => {
            const nearby = new Set(features.map((f) => String(f.id ?? "")).filter(Boolean));
            const id = nearby.values().next().value;
            if (id) inspectFeature({ kind: "vantage", id, nearby });
          }
        )
    );
    renderFrameworksLegend(show ? features.length : 0);
  }
  function renderFrameworksLegend(gatewayCount: number) {
    frameworksLegend.replaceChildren();
    const sequential = colorBy === "load" || colorBy === "egress";
    if (sequential) {
      frameworksLegend.append(
        node("span", colorBy === "load" ? "Cluster viewers:" : "Cluster egress:", "legend-count")
      );
      SEQUENTIAL.forEach((color, i) => {
        const key = node(
          "span",
          i === 0 ? "low" : i === SEQUENTIAL.length - 1 ? "high" : "",
          "legend-key legend-scale"
        );
        key.style.setProperty("--legend-color", color);
        frameworksLegend.append(key);
      });
      const unknown = node("span", "Not measured", "legend-key legend-scale");
      unknown.style.setProperty("--legend-color", STATUS_COLORS.unknown);
      frameworksLegend.append(unknown);
    } else if (layers.get("clusters") || layers.get("nodes")) {
      for (const [key, label] of [
        ["healthy", "Healthy"],
        ["degraded", "Degraded"],
        ["down", "Down"],
      ]) {
        const entry = node("span", label, "legend-key legend-scale");
        entry.style.setProperty("--legend-color", STATUS_COLORS[key]);
        frameworksLegend.append(entry);
      }
    }
    if (layers.get("links")) {
      frameworksLegend.append(node("span", "Peering", "legend-key legend-line legend-peering"));
      frameworksLegend.append(
        node("span", "Assignment", "legend-key legend-line legend-assignment")
      );
    }
    if (layers.get("countries"))
      frameworksLegend.append(node("span", "Viewer countries", "legend-key legend-countries"));
    if (gatewayCount) {
      const entry = node(
        "span",
        `${gatewayCount} gateway-only ${gatewayCount === 1 ? "instance" : "instances"}`,
        "legend-key legend-scale legend-ring"
      );
      entry.style.setProperty("--legend-color", GATEWAY_INSTANCE_COLOR);
      frameworksLegend.append(entry);
    }
  }

  function counterGroup(label: string, kind: "live" | "totals") {
    const group = node("div", undefined, `counter-group counter-${kind}`);
    const header = node("header", undefined, "counter-header");
    const heading = node("h3", label, "counter-heading");
    const list = node("dl", undefined, "counter-strip");
    header.append(heading);
    group.append(header, list);
    return { group, header, heading, list };
  }

  function renderStrip(list: HTMLElement, items: Counter[]) {
    list.replaceChildren();
    for (const item of items) {
      const row = node("div", undefined, "counter");
      row.dataset.counter = item.id;
      if (item.title) row.title = item.title;
      const dd = node("dd", item.value);
      if (item.value === UNAVAILABLE) dd.classList.add("is-unavailable");
      row.append(node("dt", item.label), dd);
      if (item.note) row.append(node("dd", item.note, "counter-note"));
      list.append(row);
    }
  }

  function renderCounters() {
    const groups = summaryCounters(summary);
    if (summary || summaryFailed || !liveGroup.list.childElementCount)
      renderStrip(liveGroup.list, teaser ? groups.live.slice(0, 4) : groups.live);
    counterNotice.hidden = !summaryFailed;
    if (teaser) return;
    totalsGroup.heading.textContent = `Last ${summaryWindowLabel(summaryWindow(hours))}`;
    for (const shortcut of totalsGroup.header.querySelectorAll("button"))
      shortcut.setAttribute("aria-pressed", String(shortcut.dataset.period === period));
    renderStrip(totalsGroup.list, groups.totals);
  }

  function renderInsights() {
    if (teaser) return;
    insights.replaceChildren();
    const chosen = summaryWindow(hours);
    const head = node("header", undefined, "insights-header");
    head.append(
      node("span", "PLATFORM ACTIVITY", "map-eyebrow"),
      node("h3", `Last ${summaryWindowLabel(chosen)}`)
    );
    if (summary) {
      const interval = summary.window.interval === "1d" ? "Daily" : "Hourly";
      head.append(node("span", interval, "activity-interval"));
    }
    if (!SUMMARY_WINDOWS.some((entry) => entry.hours === hours))
      head.append(
        node(
          "p",
          `Platform totals cover ${summaryWindowLabel(chosen)}, the summary period closest to the map's period.`,
          "evidence-note"
        )
      );
    insights.append(head);
    if (!summary) {
      insights.append(
        node(
          "p",
          summaryFailed
            ? "Platform activity is temporarily unavailable."
            : "Loading platform activity…",
          "evidence-note insights-empty"
        )
      );
      return;
    }
    const range = {
      start: summary.window.start,
      end: summary.window.end,
      intervalSeconds: intervalSeconds(summary.window.interval),
    };
    const series = summary.series ?? [];
    const pick = (key: keyof (typeof series)[number], scale = 1) =>
      series.map((p) => {
        const v = value(p[key]);
        return { ts: p.ts, value: v === undefined ? undefined : v / scale };
      });
    const grid = node("div", undefined, "insights-grid");
    const charts: Array<Parameters<typeof renderSeriesChart>[1]> = [
      {
        title: "Viewer hours",
        axis: "Viewer hours",
        format: (v) => formatNumber(v, 1),
        range,
        kind: "bar",
        note: "Total watch time across all viewers.",
        series: [{ label: "Viewer hours", color: "#6b93ec", values: pick("viewerHours") }],
      },
      {
        title: "Peak viewers",
        axis: "Concurrent viewers",
        format: (v) => formatNumber(v),
        range,
        kind: "line",
        series: [{ label: "Peak viewers", color: "#6b93ec", values: pick("peakViewers") }],
        note: "Most distinct playback sessions in any five-minute window.",
        empty:
          summary.window.name === "LAST_90D"
            ? "Five-minute data is kept for 30 days, so the 90-day period has no peak."
            : undefined,
      },
      {
        title: "Delivered",
        axis: "Delivered (GB)",
        format: (v) => formatNumber(v, 1),
        range,
        kind: "bar",
        series: [{ label: "Delivered", color: "#6b93ec", values: pick("egressBytes", 1e9) }],
        note: "Data sent to viewers and restream destinations.",
      },
      {
        title: "Transcoding",
        axis: "Transcoded hours",
        note: "Local and Livepeer processing hours stack to show the total.",
        format: (v) => formatNumber(v, 1),
        range,
        kind: "bar",
        series: [
          { label: "Local", color: "#6b93ec", values: pick("transcodeSecondsLocal", 3600) },
          { label: "Livepeer", color: "#c08f3a", values: pick("transcodeSecondsLivepeer", 3600) },
        ],
      },
      {
        title: "Stream hours",
        axis: "Stream hours",
        format: (v) => formatNumber(v, 1),
        range,
        kind: "bar",
        note: "Combined duration of all streams, including simultaneous broadcasts.",
        series: [{ label: "Stream hours", color: "#6b93ec", values: pick("streamHours") }],
      },
      {
        title: "Active broadcasters",
        axis: "Accounts",
        format: (v) => formatNumber(v),
        range,
        // A line, never bars: distinct accounts per interval do not add up to the period's count.
        kind: "line",
        series: [
          { label: "Active broadcasters", color: "#6b93ec", values: pick("activeBroadcasters") },
        ],
        note: "Accounts that streamed or processed media. An account active in several intervals counts in each.",
      },
      {
        title: "Stored media",
        axis: "Stored (GB)",
        note: "Synced media occupies both local disks and object storage.",
        format: (v) => formatNumber(v, 1),
        range,
        kind: "line",
        // Two lines, never stacked: the tiers are separate media.
        series: [
          { label: "Hot", color: "#6b93ec", values: pick("storageHotBytes", 1e9) },
          { label: "Cold", color: "#c08f3a", values: pick("storageColdBytes", 1e9) },
        ],
      },
    ];
    for (const chart of charts) {
      const cell = node("div", undefined, "insight-cell");
      renderSeriesChart(cell, chart);
      if (chart.title === "Stored media") {
        cell.classList.add("storage-cell");
        const breakdown = node("div", undefined, "storage-breakdown");
        breakdown.append(node("h4", "Media by type", "series-header"), artifactFacts());
        cell.append(breakdown);
      }
      grid.append(cell);
    }
    const countries = node("div", undefined, "insight-cell");
    const figure = node("figure", undefined, "series-figure");
    figure.append(node("figcaption", "Top viewer countries", "series-header series-title"));
    const rows = (summary.countries ?? []).filter((c) => value(c.viewerHours) !== undefined);
    const top = Math.max(0, ...rows.map((c) => c.viewerHours!));
    if (!rows.length) figure.append(node("p", "No data for this period.", "evidence-note"));
    const listing = node("ol", undefined, "country-bars");
    for (const row of rows.slice(0, 10)) {
      const item = node("li");
      const name =
        row.countryCode === "ZZ"
          ? "Other countries"
          : (countryPlaces?.get(row.countryCode.toUpperCase())?.name ?? row.countryCode);
      if (value(row.egressBytes) !== undefined)
        item.title = `${formatBytes(row.egressBytes)} delivered for playback`;
      const bar = node("span", undefined, "country-bar");
      bar.style.setProperty("--share", String(top > 0 ? row.viewerHours! / top : 0));
      item.append(
        node("span", name, "country-name"),
        bar,
        node("span", formatHours(row.viewerHours), "country-value")
      );
      listing.append(item);
    }
    figure.append(listing);
    countries.append(figure);
    grid.append(countries);
    insights.append(grid);
    if (!countryPlaces && rows.length) void ensureCountries();
  }

  // artifactFacts lists the stored media by kind, each artifact counted once.
  function artifactFacts() {
    const artifacts = summary?.totals?.artifacts ?? {};
    const kinds: Array<[ArtifactKind, string]> = [
      ["vod", "Uploads"],
      ["clip", "Clips"],
      ["dvr", "Recordings"],
    ];
    return facts(
      kinds.map(([kind, label]) => {
        const entry = artifacts[kind];
        return [
          label,
          value(entry?.count) === undefined && value(entry?.bytes) === undefined
            ? UNAVAILABLE
            : `${formatNumber(entry?.count)} · ${formatBytes(entry?.bytes)}`,
        ];
      }),
      "map-facts artifact-facts"
    );
  }

  async function ensureCountries() {
    if (countryPlaces || countriesLoading) return;
    countriesLoading = true;
    try {
      countryPlaces = await loadCountryPlaces();
      if (disposed) return;
      redraw();
      renderInsights();
    } catch {
      /* Country names and positions are optional; codes stay readable without them. */
    } finally {
      countriesLoading = false;
    }
  }

  async function loadTopology() {
    try {
      const next = await fetchTopology(options.source, topologyController.signal);
      if (disposed) return;
      topologyFailed = !next.status;
      if (next.status) topology = next.status;
      if (next.vantages) vantages = dedupeVantages(next.vantages);
      const state = topology ? overallStatus(topology.clusters) : "unknown";
      statusDot.style.setProperty("--status-color", STATUS_COLORS[state] ?? STATUS_COLORS.unknown);
      statusDot.title = `Network ${state}`;
      fwStatus[0] = topologyFailed
        ? "Topology is temporarily unavailable."
        : `Updated ${new Date().toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })}`;
      fwStatus[1] = topologyFailed;
      setStatus();
      if (!framed && map && topology) {
        const bounds = options.frame?.(topology.clusters);
        if (bounds) {
          frameBounds = bounds;
          map.fitBounds(bounds, { padding: 56, maxZoom: 4, duration: 0 });
        }
        framed = true;
      }
      if (view === "frameworks") renderFrameworksRail();
      redraw();
    } catch {
      if (disposed) return;
      topologyFailed = true;
      fwStatus[0] = "Topology is temporarily unavailable.";
      fwStatus[1] = true;
      setStatus();
      if (!topology) renderFrameworksRail();
    }
  }

  async function loadSummary() {
    summaryController?.abort();
    const controller = new AbortController();
    summaryController = controller;
    try {
      const next = parseSummary(
        await options.source.networkSummary(summaryWindow(hours), controller.signal)
      );
      if (next?.window.name !== summaryWindow(hours)) throw new Error("Invalid summary");
      if (disposed || controller.signal.aborted) return;
      summary = next;
      summaryFailed = false;
    } catch {
      if (disposed || controller.signal.aborted) return;
      summaryFailed = true;
      if (summary && summary.window.name !== summaryWindow(hours)) summary = undefined;
    }
    renderCounters();
    renderInsights();
    if (view === "frameworks") renderFrameworksRail();
    redraw();
  }

  function refreshAll() {
    refreshButton.disabled = true;
    void Promise.allSettled([loadTopology(), loadSummary(), panel?.refresh()]).then(() => {
      if (!disposed) refreshButton.disabled = false;
    });
  }

  function changePeriod(key: string) {
    if (key === period) return;
    const chosen = PERIODS.find(([name]) => name === key) ?? PERIODS[2];
    period = periodChoice.input.value = chosen[0];
    hours = chosen[1];
    persist({});
    if (summary?.window.name !== summaryWindow(hours)) {
      summary = undefined;
      summaryFailed = false;
      void loadSummary();
    }
    renderCounters();
    renderInsights();
    if (view === "frameworks") renderFrameworksRail();
    redraw();
    void panel?.refresh();
  }
  periodChoice.input.onchange = () => changePeriod(periodChoice.input.value);
  colorChoice.input.onchange = () => {
    colorBy = colorChoice.input.value as ColorBy;
    persist({});
    redraw();
  };
  const countriesInput = layerInputs.get("countries");
  if (countriesInput)
    countriesInput.addEventListener("change", () => {
      if (countriesInput.checked) void ensureCountries();
    });

  if (options.livepeer && !teaser)
    panel = mountLivepeerPanel(host, { ...options.livepeer, source: options.source });
  setView(view);
  renderFrameworksRail();
  renderCounters();
  renderInsights();
  if (layers.get("countries")) void ensureCountries();

  void loadMapLibre()
    .then((module) => {
      if (disposed) return;
      const basemap = readRuntimePublicConfig().basemap;
      map = new module.Map({
        container: mapContainer,
        ...basemapMapOptions(basemap),
        center: [10, 25],
        zoom: 2,
        minZoom: 1.5,
        maxZoom: 10,
        scrollZoom: false,
        doubleClickZoom: false,
        ...options.viewport?.camera,
      });
      unbindViewport = bindExplorerViewport(map, options.viewport);
      unbindScroll = bindModifierScrollZoom(map, () => {
        zoomHint.hidden = true;
      });
      map.addControl(new module.NavigationControl({ showCompass: false }));
      addRequiredAttribution(map, basemap);
      map.on("load", () => {
        mapReady = true;
        if (!framed && topology) {
          const bounds = options.frame?.(topology.clusters);
          if (bounds) {
            frameBounds = bounds;
            map?.fitBounds(bounds, { padding: 56, maxZoom: 4, duration: 0 });
          }
          framed = true;
        }
        redraw();
      });
    })
    .catch(() => {
      if (disposed) return;
      mapNotice.hidden = false;
      mapNotice.append(
        node("strong", "Map temporarily unavailable"),
        node("p", "The clusters and Livepeer workers are still listed beside the map.")
      );
    });

  void loadTopology();
  void loadSummary();
  const topologyTimer = setInterval(() => void loadTopology(), 30000);
  const summaryTimer = setInterval(() => void loadSummary(), 60000);
  return () => {
    disposed = true;
    clearInterval(topologyTimer);
    clearInterval(summaryTimer);
    topologyController.abort();
    summaryController?.abort();
    panel?.stop();
    container.removeEventListener("keydown", escape);
    if (oldOverflow !== undefined) document.body.style.overflow = oldOverflow;
    unbindScroll();
    unbindViewport();
    map?.remove();
    container.replaceChildren();
  };
}
