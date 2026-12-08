import { renderLatencyChart, renderCheckTimeline, type CheckBucket } from "./network-charts";
import {
  livepeerOrchestratorURL,
  OBSERVATIONS_NOT_CONFIGURED_NOTE,
  observationsFailure,
} from "./network-explorer";
import { observingRegions, orchestratorGroups, roleImage } from "./network-map-model";
import { SEQUENTIAL, sequentialColor, type ColorBy } from "./network-topology";
import { sumWork, workMinutes, workAmount, isPartialWork, type WorkSummary } from "./network-work";
import { orchestratorChainFacts } from "./network-leaderboard";
import type {
  Map as MapLibreMap,
  GeoJSONSource,
  MapLayerMouseEvent,
  CircleLayerSpecification,
} from "maplibre-gl";
import type { Endpoint, Cohort, Response, Options, GatewayCluster } from "./network-data";
import {
  graphqlField,
  graphqlRequest,
  GraphQLRequestError,
  LIVEPEER_DIAGNOSTICS_QUERY,
  LIVEPEER_NETWORK_QUERY,
  withoutNulls,
} from "./network-graphql";
import { button, disclosure, facts, iconButton, node, select } from "./network-dom";
import "./network-dashboard.css";

function time(value?: string) {
  if (!value || value.startsWith("0001-") || !Number.isFinite(Date.parse(value)))
    return "Not observed";
  return new Date(value).toLocaleString(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}
function short(value: string) {
  return value.length > 22 ? `${value.slice(0, 10)}…${value.slice(-6)}` : value;
}
function quantity(value: number, noun: string) {
  return `${value} ${noun}${value === 1 ? "" : "s"}`;
}
function statusLabel(status: string) {
  return status === "up"
    ? "Reachable"
    : status === "unavailable"
      ? "Unreachable"
      : "Coverage unknown";
}
function formatPrice(p: Endpoint) {
  const q = p.price;
  if (!q) return "No price observed";
  if (
    !/^\d{1,20}$/.test(q.numerator) ||
    !/^\d{1,20}$/.test(q.denominator) ||
    BigInt(q.denominator) === 0n
  )
    return "Price unavailable";
  const n = BigInt(q.numerator),
    d = BigInt(q.denominator);
  if (q.currency.toLowerCase() === "wei" && q.unit === "pixel") {
    const scaled = (n * 10000n) / (d * 1000n);
    if (n > 0n && scaled === 0n) return "<0.0001 gwei / MP";
    return `${scaled / 10000n}.${
      String(scaled % 10000n)
        .padStart(4, "0")
        .replace(/0+$/, "") || "0"
    } gwei / MP`;
  }
  return `${q.numerator} / ${q.denominator} ${q.currency}/${q.unit}`;
}
function freshPrice(p: Endpoint) {
  if (!p.price) return false;
  const age = Date.now() - Date.parse(p.price.observedAt);
  return Number.isFinite(age) && age >= -60000 && age <= Math.max(180, 2 * p.cadenceSeconds) * 1000;
}

export type LivepeerLayer = "livepeer-endpoints" | "gateway-clusters" | "prober-sites";

// LivepeerHost is the part of the network explorer the Livepeer panel draws into: the explorer owns the one map,
// the shared period, the layer switches, the colour choice, the tooltip and the page query; the panel owns the
// Livepeer data, its filters, its rail views and its map layers.
export type LivepeerHost = {
  initial: URLSearchParams;
  map(): MapLibreMap | undefined;
  rail: HTMLElement;
  toolbar: HTMLElement;
  below: HTMLElement;
  legend: HTMLElement;
  windowHours(): number;
  layerVisible(id: LivepeerLayer): boolean;
  colorBy(): ColorBy;
  showTooltip(event: MapLayerMouseEvent, title: string, lines: string[]): void;
  hideTooltip(): void;
  setStatus(text: string, warning: boolean): void;
  // activate brings the Livepeer view forward when a Livepeer selection starts from the map in another view.
  activate(): void;
  gatewayClusters(): GatewayCluster[];
  persist(entries: Record<string, string>): void;
  onData(): void;
};

// LivepeerPanelContext is what a Livepeer module, such as the orchestrator leaderboard, gets to work with: its own
// empty slot under the map, the current observations response and the panel's selection actions.
export type LivepeerPanelContext = {
  slot: HTMLElement;
  data(): Response | undefined;
  onData(listener: (data: Response) => void): () => void;
  // The panel's output profile filter; empty for all profiles.
  profile(): string;
  // The orchestrator identity open in the inspector, directly or through one of its workers.
  inspectedOrchestrator(): string | undefined;
  onSelection(listener: (orchestrator: string | undefined) => void): () => void;
  selectEndpoint(id: string): void;
  selectOrchestrator(address: string): void;
  windowHours(): number;
  // Writes the module's own query keys into the page query; an empty value removes the key.
  persist(entries: Record<string, string>): void;
  livepeerExplorerURL?: string;
};
// A LivepeerModule mounts into its slot and returns its cleanup.
export type LivepeerModule = (context: LivepeerPanelContext) => () => void;

export type LivepeerPanelOptions = Options & {
  modules?: LivepeerModule[];
};

export type LivepeerPanel = {
  refresh(): Promise<void>;
  redraw(): void;
  setActive(active: boolean): void;
  // escape closes the open directory or inspector and reports whether it did.
  escape(): boolean;
  showDirectory(): void;
  hasInventory(): boolean;
  stop(): void;
};

// mountLivepeerPanel draws the Livepeer observations (workers, gateways and probers) on the explorer's map, with
// their overview, directory and inspector in the explorer's rail.
export function mountLivepeerPanel(
  host: LivepeerHost,
  options: LivepeerPanelOptions
): LivepeerPanel {
  const initial = host.initial;
  const regionChoice = select("History region", [["", "All regions"]]);
  const profileChoice = select("Output profile", [["", "All profiles"]]);
  const inactive = node("input");
  inactive.type = "checkbox";
  inactive.checked = initial.get("lp_inactive") === "true";
  const inactiveLabel = node("label", undefined, "map-check map-filter");
  inactiveLabel.append(inactive, node("span", "Include inactive workers"));
  host.toolbar.append(regionChoice.wrapper, profileChoice.wrapper, inactiveLabel);
  const rail = node("div", undefined, "livepeer-rail");
  const overview = node("aside", undefined, "network-overview");
  overview.setAttribute("aria-label", "Livepeer overview");
  const overviewBody = node("div");
  const browse = button("Browse workers", () => showDirectory(), "rail-action");
  overview.append(overviewBody, browse);
  const directory = node("aside", undefined, "worker-directory");
  directory.hidden = true;
  directory.setAttribute("aria-label", "Worker directory");
  const directoryHeader = node("div", undefined, "inspector-header");
  directoryHeader.append(
    node("h3", "Workers"),
    iconButton("Back to network overview", "close", closeSelection)
  );
  const searchLabel = node("label", undefined, "worker-search");
  searchLabel.append(node("span", "Find a worker", "filter-label"));
  const search = node("input");
  search.type = "search";
  search.placeholder = "Address, IP or hostname";
  search.setAttribute("aria-label", "Find a worker");
  searchLabel.append(search);
  const list = node("div", undefined, "worker-list");
  directory.append(directoryHeader, searchLabel, list);
  const detail = node("aside", undefined, "worker-inspector detail");
  detail.hidden = true;
  detail.setAttribute("aria-label", "Selected worker");
  rail.append(overview, directory, detail);
  host.rail.append(rail);
  const foot = disclosure("About these observations", "map-methodology");
  foot.append(
    node(
      "p",
      "Reachable means at least one location can connect. Grey means no recent result. Use the filters for regional history. Workers are network addresses, not GPU counts. Prices are quotes; work totals come from FrameWorks gateways."
    )
  );
  const moduleSlots = node("div", undefined, "livepeer-modules");
  host.below.append(moduleSlots, foot);
  function livepeerExplorerLink(address: string) {
    const href = options.livepeerExplorerURL
      ? livepeerOrchestratorURL(options.livepeerExplorerURL, address)
      : undefined;
    if (!href) return undefined;
    const link = node("a", "View on Livepeer Explorer", "text-action explorer-link");
    link.href = href;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    return link;
  }
  let data: Response | undefined;
  let selected = initial.get("lp_endpoint") ?? "";
  type ExplorerSelection = { kind: "region" | "orchestrator" | "site"; id: string };
  let explorerSelection: ExplorerSelection | undefined;
  const focusKind = initial.get("lp_focus");
  const focusId = initial.get("lp_focus_id");
  if (["region", "orchestrator", "site"].includes(focusKind || "") && focusId && !selected)
    explorerSelection = { kind: focusKind as ExplorerSelection["kind"], id: focusId };
  let directoryIDs: Set<string> | undefined;
  let detailTab = "overview";
  const performanceSelection = new Map<string, { region: string; profile: string }>();
  let restoreFilters = true;
  let disposed = false;
  let active = true;
  let controller: AbortController | undefined;
  let fetchVersion = 0;
  const dataListeners = new Set<(data: Response) => void>();
  const selectionListeners = new Set<(orchestrator: string | undefined) => void>();
  const moduleStops: Array<() => void> = [];
  const endpointHistory = new Map<string, Response["history"]>();
  const pendingHistory = new Set<string>();
  const knownRegions = new Set<string>(initial.get("lp_region") ? [initial.get("lp_region")!] : []);
  let lastStatus: [string, boolean] = ["Loading observations…", false];
  function status(text: string, warning: boolean) {
    lastStatus = [text, warning];
    if (active) host.setStatus(text, warning);
  }
  function inspectedOrchestrator() {
    return explorerSelection?.kind === "orchestrator"
      ? explorerSelection.id
      : data?.inventory.endpoints.find((p) => p.id === selected)?.resource.id;
  }
  function persist() {
    const orchestrator = inspectedOrchestrator();
    for (const listener of selectionListeners) listener(orchestrator);
    host.persist({
      lp_region: regionChoice.input.value,
      lp_profile: profileChoice.input.value,
      lp_inactive: inactive.checked ? "true" : "",
      lp_endpoint: selected,
      lp_focus: explorerSelection?.kind || "",
      lp_focus_id: explorerSelection?.id || "",
    });
  }
  function closeSelection() {
    explorerSelection = undefined;
    selected = "";
    directoryIDs = undefined;
    detail.hidden = directory.hidden = true;
    overview.hidden = false;
    host.hideTooltip();
    persist();
    updateMap();
    browse.focus({ preventScroll: true });
  }
  function showDirectory(ids?: string[], title?: string) {
    host.activate();
    explorerSelection = undefined;
    selected = "";
    directoryIDs = ids ? new Set(ids) : undefined;
    directoryHeader.querySelector("h3")!.textContent =
      title || (ids ? `${ids.length} workers here` : "Workers");
    persist();
    search.value = "";
    detail.hidden = overview.hidden = true;
    directory.hidden = false;
    host.rail.scrollTop = 0;
    renderList();
    updateMap();
  }
  function escape() {
    if (detail.hidden && directory.hidden) return false;
    closeSelection();
    return true;
  }
  const filtered = (values: Cohort[] = data?.history.cohorts ?? []) =>
    values.filter(
      (c) =>
        (!regionChoice.input.value || c.region === regionChoice.input.value) &&
        (!profileChoice.input.value ||
          ["discovery", "state", "coverage"].includes(c.kind) ||
          c.profileKey === profileChoice.input.value)
    );
  function historyKey(id: string) {
    return `${id}|${regionChoice.input.value}`;
  }
  function endpointHistoryFor(p: Endpoint) {
    return endpointHistory.get(historyKey(p.id)) ?? data!.history;
  }
  function endpointCohorts(p: Endpoint, summaries = false) {
    const history = endpointHistoryFor(p);
    return filtered(summaries ? history.summaries : history.cohorts).filter(
      (c) => c.resourceId.toLowerCase() === p.resource.id.toLowerCase() && c.ip === p.ip
    );
  }
  function endpointErrors(p: Endpoint) {
    return endpointCohorts(p, true)
      .filter((c) => c.kind === "segment" || c.kind === "discovery")
      .reduce((n, c) => n + c.failures, 0);
  }
  function segments(p: Endpoint) {
    return endpointCohorts(p, true)
      .filter((c) => c.kind === "segment")
      .reduce((n, c) => n + c.samples, 0);
  }
  function observations(p?: Endpoint) {
    return (p ? endpointHistoryFor(p).observations : (data?.history.observations ?? [])).filter(
      (o) =>
        (!p || (o.resourceId.toLowerCase() === p.resource.id.toLowerCase() && o.ip === p.ip)) &&
        (!regionChoice.input.value || o.region === regionChoice.input.value)
    );
  }
  function renderErrors(target: HTMLElement, p?: Endpoint) {
    const errors = observations(p)
      .filter((o) => !o.success && o.failureKind)
      .sort((a, b) => Date.parse(b.timestamp) - Date.parse(a.timestamp));
    const rows = node("div", undefined, "observation-events");
    if (!errors.length) rows.append(node("p", "No errors in the returned data.", "muted"));
    for (const error of errors.slice(0, 6)) {
      const row = node("div", undefined, "observation-event");
      const title = node("div");
      title.append(
        node("strong", error.failureKind!.replace(/_/g, " ")),
        node("span", error.region || "Region unknown", "region-label")
      );
      row.append(
        title,
        node(
          "p",
          `${time(error.timestamp)} · ${error.kind}${error.qualifying ? " · failed check" : " · not counted as downtime"}`,
          "muted"
        )
      );
      if (!p) {
        const endpoint = data?.inventory.endpoints.find(
          (e) => e.resource.id.toLowerCase() === error.resourceId.toLowerCase() && e.ip === error.ip
        );
        if (endpoint)
          row.append(
            button(`${endpoint.ip} →`, () => pick(endpoint.id, true), "observation-worker")
          );
        else row.append(node("code", error.uri || short(error.resourceId), "observation-target"));
      }
      rows.append(row);
    }
    target.append(rows);
  }
  function renderOverview() {
    if (!data) return;
    const regionsOpen =
      overviewBody.querySelector<HTMLDetailsElement>('[aria-label="Observing regions"]')?.open ??
      true;
    const identitiesOpen =
      overviewBody.querySelector<HTMLDetailsElement>('[aria-label="Orchestrator identities"]')
        ?.open ?? false;
    overviewBody.replaceChildren();
    const endpoints = data.inventory.endpoints;
    const summary = facts(
      [
        ["Observed workers", String(endpoints.length)],
        ["Reachable", String(endpoints.filter((p) => p.status === "up").length)],
        ["Unreachable", String(endpoints.filter((p) => p.status === "unavailable").length)],
        [
          "Coverage unknown",
          String(endpoints.filter((p) => !["up", "unavailable"].includes(p.status)).length),
        ],
      ],
      "network-counts"
    );
    const heading = node("div", undefined, "rail-heading");
    heading.append(node("span", "NETWORK OVERVIEW", "map-eyebrow"), node("h3", "Livepeer workers"));
    overviewBody.append(heading, summary);
    const coverage = node("section", undefined, "rail-section");
    const sites = data.inventory.observers ?? [];
    const regions = new Set(sites.map((site) => site.region).filter(Boolean));
    coverage.append(
      node("h4", "Measurement coverage"),
      node(
        "p",
        `${new Set(data.inventory.resources.map((r) => r.id)).size} catalog identities · ${regions.size} registered regions`,
        "muted"
      )
    );
    const navigation = node("nav", undefined, "network-hierarchy");
    const regionsPanel = disclosure("Observing regions", "hierarchy-section");
    regionsPanel.setAttribute("aria-label", "Observing regions");
    regionsPanel.open = regionsOpen;
    for (const group of observingRegions(data)) {
      const row = hierarchyRow(
        group.id || "Region unknown",
        quantity(group.sites.filter((s) => s.kind === "gateway").length, "gateway") +
          " · " +
          quantity(group.sites.filter((s) => s.kind === "prober").length, "prober"),
        quantity(group.endpoints.length, "worker") +
          " observed · " +
          [...new Set(group.sites.map((s) => s.collectionStatus || "unverified"))].join(", "),
        () => explore("region", group.id)
      );
      row.dataset.region = group.id;
      regionsPanel.append(row);
    }
    const identities = disclosure("Orchestrator identities", "hierarchy-section");
    identities.setAttribute("aria-label", "Orchestrator identities");
    identities.open = identitiesOpen;
    for (const group of orchestratorGroups(data)) {
      const row = hierarchyRow(
        short(group.id),
        hostname(group.uri),
        quantity(group.endpoints.length, "worker endpoint"),
        () => explore("orchestrator", group.id)
      );
      row.dataset.orchestrator = group.id;
      identities.append(row);
    }
    navigation.append(regionsPanel, identities);
    overviewBody.append(navigation);
    const unknown = endpoints.filter((p) => !p.location.known).length;
    if (unknown)
      coverage.append(
        button(
          `${unknown} ${unknown === 1 ? "worker" : "workers"} without a known location →`,
          () =>
            showDirectory(
              endpoints.filter((p) => !p.location.known).map((p) => p.id),
              "Location unknown"
            ),
          "text-action"
        )
      );
    overviewBody.append(coverage);
    const activity = node("section", undefined, "rail-section");
    activity.append(node("h4", "Recent error observations"));
    renderErrors(activity);
    overviewBody.append(activity);
  }
  function visibleEndpoints() {
    const query = search.value.trim().toLowerCase();
    return [...(data?.inventory.endpoints ?? [])]
      .filter((p) => !directoryIDs || directoryIDs.has(p.id))
      .filter(
        (p) =>
          !query ||
          `${p.ip} ${p.resource.id} ${p.resource.uri} ${p.location.country ?? ""}`
            .toLowerCase()
            .includes(query)
      )
      .sort((a, b) => a.resource.id.localeCompare(b.resource.id) || a.ip.localeCompare(b.ip));
  }
  function renderList() {
    list.replaceChildren();
    for (const p of visibleEndpoints()) {
      const row = button("", () => pick(p.id, true), "worker-row");
      row.dataset.endpoint = p.id;
      const identity = node("div");
      identity.append(node("strong", p.ip || "Unknown IP"), node("code", short(p.resource.id)));
      const address = node("span", p.authority || p.resource.uri, "worker-address");
      const signal = node("div");
      signal.append(
        node("span", statusLabel(p.status), `worker-status status-${p.status}`),
        node(
          "span",
          p.location.known ? p.location.country || "Location known" : "Location unknown",
          "muted"
        )
      );
      row.append(identity, address, signal);
      list.append(row);
    }
    if (!list.childElementCount)
      list.append(
        node(
          "p",
          data ? "No workers match this search." : "Waiting for network observations…",
          "rail-section muted"
        )
      );
    const discovered = new Set(data?.inventory.endpoints.map((p) => p.resource.id.toLowerCase()));
    const missing =
      data?.inventory.resources.filter((r) => r.active && !discovered.has(r.id.toLowerCase())) ??
      [];
    if (missing.length && !search.value && !directoryIDs) {
      const entries = disclosure(
        `${missing.length} identities without an observed worker`,
        "catalog-unknown"
      );
      entries.append(node("p", "Listed onchain, but no worker found yet.", "muted"));
      for (const resource of missing) entries.append(node("code", short(resource.id)));
      list.append(entries);
    }
  }
  function appendWork(target: HTMLElement, title: string, total?: WorkSummary) {
    const section = node("section", undefined, "inspector-section");
    section.append(node("h4", title));
    if (!total) {
      section.append(node("p", "No work data for this selection.", "muted"));
      target.append(section);
      return;
    }
    const known = total.accountedAttempts > 0 || total.acceptedSegments > 0;
    const acceptedKnown = total.acceptedSegments ? total.acceptedDurationSamples > 0 : known;
    const dispatchedKnown = total.dispatchedAttempts ? total.dispatchedDurationSamples > 0 : known;
    section.append(
      facts([
        [
          "Accepted source minutes",
          acceptedKnown ? workMinutes(total.acceptedSourceMs) : "No data",
        ],
        [
          "Submitted source minutes",
          dispatchedKnown ? workMinutes(total.dispatchedSourceMs) : "No data",
        ],
        ["Accepted segments", String(total.acceptedSegments)],
        ["Returned output pixels", total.returnedAttempts ? total.returnedPixels : "Not observed"],
        ["Known service charges", workAmount(total.serviceCharge)],
        [
          "Expected ticket credit sent",
          total.ticketCreditIncomplete ? "Incomplete" : workAmount(total.ticketCreditSent),
        ],
      ])
    );
    if (isPartialWork(total))
      section.append(
        node("p", "Some work data is missing. Totals may be incomplete.", "evidence-note")
      );
    target.append(section);
  }
  function renderDetail(p: Endpoint) {
    detail.setAttribute("aria-label", "Selected worker");
    const focusedTab = detail.querySelector<HTMLButtonElement>('[role="tab"]:focus')?.id;
    detail.hidden = false;
    overview.hidden = directory.hidden = true;
    const top = node("div", undefined, "inspector-header");
    top.append(
      node("span", "WORKER", "map-eyebrow"),
      iconButton("Close worker details", "close", closeSelection)
    );
    const heading = node("div", undefined, "worker-heading");
    heading.append(
      node("h3", p.ip || "Unknown endpoint"),
      node("span", statusLabel(p.status), `worker-status status-${p.status}`),
      node("code", p.resource.id)
    );
    const tabs = node("div", undefined, "inspector-tabs");
    tabs.setAttribute("role", "tablist");
    tabs.setAttribute("aria-label", "Worker information");
    for (const [id, label] of [
      ["overview", "Overview"],
      ["observations", "Observations"],
      ["work", "Work"],
    ]) {
      const tab = button(
        label,
        () => {
          detailTab = id;
          renderDetail(p);
          detail.querySelector<HTMLButtonElement>(`#worker-tab-${id}`)?.focus();
        },
        "inspector-tab"
      );
      tab.setAttribute("role", "tab");
      tab.setAttribute("aria-selected", String(detailTab === id));
      tab.id = `worker-tab-${id}`;
      tab.setAttribute("aria-controls", "worker-tab-content");
      tab.tabIndex = detailTab === id ? 0 : -1;
      tab.onkeydown = (event) => {
        const keys = ["overview", "observations", "work"];
        const next =
          event.key === "Home"
            ? 0
            : event.key === "End"
              ? 2
              : event.key === "ArrowRight"
                ? (keys.indexOf(id) + 1) % 3
                : event.key === "ArrowLeft"
                  ? (keys.indexOf(id) + 2) % 3
                  : -1;
        if (next < 0) return;
        event.preventDefault();
        detailTab = keys[next];
        renderDetail(p);
        detail.querySelector<HTMLButtonElement>(`#worker-tab-${detailTab}`)?.focus();
      };
      tabs.append(tab);
    }
    const content = node("div", undefined, "inspector-content");
    content.id = "worker-tab-content";
    content.setAttribute("role", "tabpanel");
    content.setAttribute("aria-labelledby", `worker-tab-${detailTab}`);
    content.tabIndex = 0;
    detail.replaceChildren(top, heading, tabs, content);
    if (focusedTab)
      detail.querySelector<HTMLButtonElement>(`#${focusedTab}`)?.focus({ preventScroll: true });
    const history = endpointHistoryFor(p);
    if (detailTab === "work") {
      const work = data?.history.work;
      if (!work || work.truncated) {
        content.append(
          node(
            "p",
            work?.truncated
              ? "Too much work history to load. Try a shorter period or one region."
              : "No work data available.",
            "evidence-note"
          )
        );
        return;
      }
      const values = work.summaries.filter(
        (v) =>
          v.resourceId.toLowerCase() === p.resource.id.toLowerCase() &&
          (!regionChoice.input.value || v.region === regionChoice.input.value) &&
          (!profileChoice.input.value || v.profileKey === profileChoice.input.value)
      );
      if (work.ticketCreditTruncated)
        content.append(
          node(
            "p",
            "Ticket totals are incomplete. Work and charges are still available.",
            "evidence-note"
          )
        );
      appendWork(content, "This worker", sumWork(values.filter((v) => v.ip === p.ip)));
      const allWorkers = disclosure("All workers on this orchestrator", "inspector-disclosure");
      appendWork(allWorkers, "Orchestrator across all observed workers", sumWork(values));
      content.append(allWorkers);
      content.append(
        node("p", `FrameWorks traffic · ${time(work.start)} – ${time(work.end)}`, "evidence-note")
      );
      const counting = disclosure("How work is counted", "inspector-disclosure");
      counting.append(
        node(
          "p",
          "Accepted work counts results we used. Submitted work includes retries and parallel attempts. Charges and ticket credit aren’t confirmed earnings.",
          "evidence-note"
        )
      );
      content.append(counting);
      return;
    }
    if (detailTab === "overview") {
      renderPerformance(content, p);
      content.append(
        facts([
          [
            "Location",
            p.location.known
              ? [p.location.city, p.location.country].filter(Boolean).join(", ") || "Known location"
              : "Location unknown",
          ],
          ["Last successful check", time(p.lastSuccess)],
          ["Last checked", time(p.lastCheck)],
          ["Observed segments", segments(p) ? String(segments(p)) : "No returned samples"],
          [
            "Observed errors",
            endpointCohorts(p, true).some((c) => c.kind === "segment" || c.kind === "discovery")
              ? String(endpointErrors(p))
              : "No returned samples",
          ],
          ["Advertised price", formatPrice(p)],
        ])
      );
      if (p.price)
        content.append(
          node(
            "p",
            `${freshPrice(p) ? "Price observed" : "Stale / undated quote"} ${time(p.price.observedAt)}`,
            "evidence-note"
          )
        );
      const address = disclosure("Orchestrator & discovery", "inspector-disclosure");
      address.append(
        facts([
          ["Onchain identity", p.resource.id],
          ["Advertised URI", p.resource.uri],
          ["Scheduled checks", `${p.cadenceSeconds}s`],
        ])
      );
      const explorerLink = livepeerExplorerLink(p.resource.id);
      if (explorerLink) address.append(explorerLink);
      const siblings = data!.inventory.endpoints.filter(
        (entry) => entry.resource.id.toLowerCase() === p.resource.id.toLowerCase()
      );
      for (const sibling of siblings)
        address.append(
          button(
            `${sibling.ip} · ${statusLabel(sibling.status)}`,
            () => pick(sibling.id, true),
            "measurement-site"
          )
        );
      content.append(address);
      const regions = [
        ...new Set(
          endpointCohorts(p, true)
            .map((c) => c.region)
            .filter(Boolean)
        ),
      ];
      content.append(node("h4", "Observed from"));
      const chips = node("div", undefined, "region-chips");
      for (const region of regions)
        chips.append(button(region, () => chooseRegion(region), "region-chip"));
      if (!regions.length) chips.append(node("p", "No regional history yet.", "muted"));
      content.append(
        chips,
        node("p", "Results vary by region. No data doesn’t mean offline.", "evidence-note")
      );
      return;
    }
    content.append(node("h4", "Recent errors"));
    renderErrors(content, p);
    content.append(node("h4", "Discovery over time"));
    const timelineBuckets: CheckBucket[] = [];
    const start = Date.parse(history.start),
      end = Date.parse(history.end);
    const checks = observations(p).filter((o) => o.kind === "discovery");
    const cohorts = endpointCohorts(p);
    for (let i = 0; i < 48; i++) {
      const a = start + ((end - start) * i) / 48,
        b = start + ((end - start) * (i + 1)) / 48;
      const raw = checks.filter((c) => Date.parse(c.timestamp) >= a && Date.parse(c.timestamp) < b);
      const buckets = cohorts.filter(
        (c) => c.kind === "discovery" && Date.parse(c.bucket) >= a && Date.parse(c.bucket) < b
      );
      const samples = history.rolledUp ? buckets.reduce((n, c) => n + c.samples, 0) : raw.length;
      const successes = history.rolledUp
        ? buckets.reduce((n, c) => n + c.successes, 0)
        : raw.filter((c) => c.success).length;
      const failures = history.rolledUp
        ? buckets.reduce((n, c) => n + c.failures, 0)
        : raw.filter((c) => !c.success && c.qualifying).length;
      timelineBuckets.push({
        start: new Date(a).toISOString(),
        end: new Date(b).toISOString(),
        samples,
        successes,
        failures,
      });
    }
    renderCheckTimeline(content, timelineBuckets);
    content.append(node("h4", "Regional discovery latency"));
    drawChart(
      content,
      cohorts.filter((c) => c.kind === "discovery"),
      history
    );
    renderPerformance(content, p);
    if (history.truncated)
      content.append(
        node("p", "Some history was left out. Try a shorter period or one region.", "evidence-note")
      );
    if (options.diagnostics && history.details?.length) {
      const diagnostics = disclosure("Operator diagnostics", "inspector-disclosure");
      for (let i = 0; i < history.observations.length; i++) {
        const event = history.observations[i],
          extra = history.details[i];
        if (
          event.resourceId.toLowerCase() === p.resource.id.toLowerCase() &&
          event.ip === p.ip &&
          extra &&
          Object.keys(extra).length
        )
          diagnostics.append(node("pre", JSON.stringify({ event, correlation: extra }, null, 2)));
      }
      content.append(diagnostics);
    }
  }
  function renderPerformance(target: HTMLElement, p: Endpoint) {
    const section = node("section", undefined, "worker-performance");
    target.append(section);
    const history = endpointHistoryFor(p);
    const matches = (c: Cohort) =>
      c.resourceId.toLowerCase() === p.resource.id.toLowerCase() &&
      c.ip === p.ip &&
      (c.kind === "attempt" || c.kind === "segment") &&
      c.samples > 0;
    const samples = history.cohorts.filter(matches);
    const summaries = history.summaries.filter(matches);
    const available = [...summaries, ...samples];
    const draw = () => {
      section.replaceChildren(node("h4", "Transcoding performance"));
      if (!available.length) {
        section.append(
          node(
            "p",
            "No transcoding data for this period. Discovery checks only tell us whether we can connect.",
            "evidence-note"
          )
        );
        return;
      }
      const saved = performanceSelection.get(p.id);
      const profiles = [...new Set(available.map((c) => c.profileKey))].sort();
      const profile = select(
        "Worker performance profile",
        profiles.map((value) => [value, value || "Unspecified profile"])
      );
      profile.wrapper.querySelector("span")!.textContent = "Output profile";
      profile.input.value = saved && profiles.includes(saved.profile) ? saved.profile : profiles[0];
      const regions = [
        ...new Set(
          available.filter((c) => c.profileKey === profile.input.value).map((c) => c.region)
        ),
      ].sort();
      const region = select(
        "Worker performance region",
        regions.map((value) => [value, value || "Region unknown"])
      );
      region.wrapper.querySelector("span")!.textContent = "Measured from";
      region.input.value = saved && regions.includes(saved.region) ? saved.region : regions[0];
      performanceSelection.set(p.id, { region: region.input.value, profile: profile.input.value });
      const controls = node("div", undefined, "performance-controls");
      controls.append(profile.wrapper, region.wrapper);
      section.append(controls);
      for (const input of [profile.input, region.input])
        input.onchange = () => {
          performanceSelection.set(p.id, {
            region: region.input.value,
            profile: profile.input.value,
          });
          const label = input.getAttribute("aria-label");
          draw();
          section
            .querySelector<HTMLSelectElement>(`[aria-label="${label}"]`)
            ?.focus({ preventScroll: true });
        };
      const path = (c: Cohort) =>
        c.region === region.input.value && c.profileKey === profile.input.value;
      const rows = samples.filter(path);
      const totals = summaries.filter(path);
      const kind = [...totals, ...rows].some((c) => c.kind === "attempt") ? "attempt" : "segment";
      const summary = totals.find((c) => c.kind === kind);
      const latest = rows
        .filter((c) => c.kind === kind)
        .sort((a, b) => Date.parse(b.bucket) - Date.parse(a.bucket))[0];
      const value = summary ?? latest;
      if (value) {
        section.append(
          facts(
            [
              [
                "p95 response time",
                value.qualifiedSamples > 0 ? Math.round(value.p95Ms) + " ms" : "No timed samples",
              ],
              [
                "Video time used (p95)",
                value.durationSamples > 0
                  ? (value.p95DurationRatio * 100).toFixed(1) + "%"
                  : "No duration samples",
              ],
              ["Successful results", value.successes + " / " + value.samples],
              ["Errors", String(value.failures)],
              ["Missed deadlines", String(value.deadlineMisses)],
              ["Retries", String(value.retries)],
            ],
            "performance-metrics"
          )
        );
        section.append(
          node(
            "p",
            (summary ? "Selected period" : "Latest measured interval: " + time(value.bucket)) +
              " · " +
              quantity(value.samples, "sample") +
              " · lower times are better",
            "evidence-note"
          )
        );
      }
      drawChart(
        section,
        rows.filter((c) => c.kind === kind && c.qualifiedSamples > 0),
        history
      );
      const explanation = disclosure("How to read performance", "inspector-disclosure");
      explanation.append(
        node(
          "p",
          "p95: 95% of measured requests finished within this time. Video time: 100% means processing took as long as the video itself. Lower is faster. Times include the network trip from FrameWorks gateways.",
          "evidence-note"
        )
      );
      section.append(explanation);
      if (history.truncated)
        section.append(node("p", "Some chart points are missing.", "evidence-note"));
    };
    draw();
  }
  function drawChart(target: HTMLElement, cohorts: Cohort[], history: Response["history"]) {
    renderLatencyChart(target, cohorts, history);
  }
  function pick(id: string, locate = false, activate = true) {
    if (!data) return;
    if (selected !== id) {
      detailTab = "overview";
      host.rail.scrollTop = 0;
    }
    if (activate) host.activate();
    explorerSelection = undefined;
    selected = id;
    host.hideTooltip();
    persist();
    const endpoint = data.inventory.endpoints.find((p) => p.id === id);
    if (!endpoint) {
      closeSelection();
      return;
    }
    if (
      locate &&
      endpoint.location.known &&
      Number.isFinite(endpoint.location.latitude) &&
      Number.isFinite(endpoint.location.longitude)
    )
      host.map()?.easeTo({
        center: [endpoint.location.longitude, endpoint.location.latitude],
        duration: 500,
      });
    renderDetail(endpoint);
    updateMap();
    const key = historyKey(id);
    if (endpointHistory.has(key) || pendingHistory.has(key)) return;
    const version = fetchVersion;
    pendingHistory.add(key);
    void loadNetwork(
      { ...requestVariables(), resource: endpoint.resource.id, ip: endpoint.ip },
      controller?.signal
    )
      .then((next) => {
        if (disposed || version !== fetchVersion) return;
        if (next.historyStatus === "UNAVAILABLE") throw new Error("History unavailable");
        endpointHistory.set(key, next.history);
        if (selected === id && historyKey(id) === key) {
          renderDetail(endpoint);
          updateMap();
        }
      })
      .catch(() => {
        if (!disposed && version === fetchVersion && selected === id && historyKey(id) === key)
          detail
            .querySelector(".inspector-content")
            ?.append(
              node(
                "p",
                "Worker history is unavailable; showing returned network samples.",
                "evidence-note"
              )
            );
      })
      .finally(() => {
        if (version === fetchVersion) pendingHistory.delete(key);
      });
  }
  function hostname(uri: string) {
    try {
      return new URL(uri).host;
    } catch {
      return uri;
    }
  }
  function hierarchyRow(title: string, subtitle: string, value: string, action: () => void) {
    const row = button("", action, "hierarchy-row");
    const top = node("div");
    top.append(node("strong", title), node("span", "↗", "hierarchy-arrow"));
    row.append(top, node("span", subtitle, "muted"), node("span", value, "hierarchy-value"));
    return row;
  }
  function explore(kind: ExplorerSelection["kind"], id: string) {
    selected = "";
    explorerSelection = { kind, id };
    host.activate();
    host.hideTooltip();
    host.rail.scrollTop = 0;
    renderExplorerSelection();
    const heading = detail.querySelector<HTMLElement>("h3");
    if (heading) {
      heading.tabIndex = -1;
      heading.focus({ preventScroll: true });
    }
    persist();
    updateMap();
    const group = kind === "region" ? observingRegions(data!).find((g) => g.id === id) : undefined;
    if (group?.anchor) host.map()?.easeTo({ center: group.anchor, zoom: 3, duration: 500 });
  }
  function regionalWork(ids: Set<string>, region?: string) {
    if (!data?.history.work || data.history.work.truncated) return undefined;
    const rows = data.history.work.summaries.filter(
      (w) =>
        (!region || w.region === region) &&
        (!profileChoice.input.value || w.profileKey === profileChoice.input.value) &&
        data!.inventory.endpoints.some(
          (e) =>
            ids.has(e.id) &&
            e.resource.id.toLowerCase() === w.resourceId.toLowerCase() &&
            e.ip === w.ip
        )
    );
    return sumWork(rows);
  }
  function renderExplorerSelection() {
    if (!data || !explorerSelection) return;
    const restoreFocus = detail.contains(document.activeElement);
    const focus = explorerSelection;
    const region =
      focus.kind === "region"
        ? observingRegions(data).find((g) => g.id === focus.id)
        : focus.kind === "site"
          ? observingRegions(data).find((g) => g.sites.some((s) => s.id === focus.id))
          : undefined;
    const site =
      focus.kind === "site" ? data.inventory.observers?.find((s) => s.id === focus.id) : undefined;
    const identity =
      focus.kind === "orchestrator"
        ? orchestratorGroups(data).find((g) => g.id === focus.id)
        : undefined;
    if (!region && !identity) {
      closeSelection();
      return;
    }
    const endpoints = region?.endpoints ?? identity!.endpoints;
    detail.setAttribute(
      "aria-label",
      site
        ? "Selected measurement site"
        : region
          ? "Selected observing region"
          : "Selected orchestrator"
    );
    overview.hidden = directory.hidden = true;
    detail.hidden = false;
    const top = node("div", undefined, "inspector-header");
    top.append(
      node(
        "span",
        site
          ? site.kind === "prober"
            ? "PROBER"
            : "GATEWAY"
          : region
            ? "Observing region"
            : "ORCHESTRATOR",
        "map-eyebrow"
      ),
      iconButton("Close exploration details", "close", closeSelection)
    );
    const heading = node("div", undefined, "worker-heading");
    heading.append(
      node(
        "h3",
        site
          ? site.kind === "prober"
            ? "Prober"
            : "Gateway"
          : region
            ? region.id || "Region unknown"
            : short(identity!.id)
      ),
      node(
        "p",
        site
          ? site.kind === "prober"
            ? "Checks discovery and reachability"
            : "Reports real transcoding traffic"
          : region
            ? "Where observations originate"
            : hostname(identity!.uri),
        "muted"
      )
    );
    const identityLink = identity ? livepeerExplorerLink(identity.id) : undefined;
    if (identityLink) heading.append(identityLink);
    const content = node("div", undefined, "inspector-content");
    if (site)
      content.append(
        facts([
          ["Region", site.region || "Unknown"],
          ["Last seen", time(site.lastSeen)],
          [
            "Location",
            site.location.known
              ? [site.location.city, site.location.country].filter(Boolean).join(", ") ||
                "Published location"
              : "Location unknown",
          ],
        ]),
        node("p", "Results below cover this region.", "evidence-note")
      );
    content.append(
      node(
        "h4",
        endpoints.length + (endpoints.length === 1 ? " worker observed" : " workers observed")
      )
    );
    const work = regionalWork(
      new Set(endpoints.map((e) => e.id)),
      region?.id || regionChoice.input.value
    );
    content.append(
      facts([
        [
          site ? "Regional accepted segments" : "Accepted segments",
          data.history.work?.truncated
            ? "Incomplete"
            : work
              ? String(work.acceptedSegments)
              : "No work data",
        ],
        [
          "Accepted source minutes",
          work?.acceptedDurationSamples ? workMinutes(work.acceptedSourceMs) : "No data",
        ],
      ])
    );
    if (region) {
      content.append(node("h4", "Measurement sites"));
      for (const item of region.sites) {
        const role = item.kind === "prober" ? "Prober" : "Gateway";
        const row = button("", () => explore("site", item.id), "site-row");
        row.append(
          node("span", "", "role-mark role-" + item.kind),
          node("strong", role),
          node("span", time(item.lastSeen), "muted")
        );
        if (site?.id === item.id) row.setAttribute("aria-current", "true");
        content.append(row);
      }
      if (!region.sites.length)
        content.append(node("p", "Site location unavailable.", "evidence-note"));
      if (region.id)
        content.append(
          button("Filter history to " + region.id, () => chooseRegion(region.id), "text-action")
        );
    } else {
      content.append(
        node("code", identity!.id),
        facts(orchestratorChainFacts(data, identity!.id)),
        node(
          "p",
          "One orchestrator can run several workers. Worker addresses don’t tell us how many GPUs it has.",
          "evidence-note"
        )
      );
    }
    content.append(
      button(
        "Browse these workers →",
        () =>
          showDirectory(
            endpoints.map((e) => e.id),
            region ? region.id + " workers" : "Orchestrator workers"
          ),
        "text-action"
      )
    );
    content.append(
      node("p", "Work totals cover FrameWorks traffic for this period.", "evidence-note")
    );
    if (data.history.truncated)
      content.append(
        node("p", "Some history was left out. Try a shorter period or one region.", "evidence-note")
      );
    detail.replaceChildren(top, heading, content);
    if (restoreFocus) {
      const title = heading.querySelector<HTMLElement>("h3");
      if (title) {
        title.tabIndex = -1;
        title.focus({ preventScroll: true });
      }
    }
  }
  function chooseRegion(region: string) {
    regionChoice.input.value = region;
    regionChoice.input.dispatchEvent(new Event("change"));
  }
  function render() {
    if (!data) return;
    renderOverview();
    renderList();
    if (selected) pick(selected, false, false);
    else if (explorerSelection) renderExplorerSelection();
    status(
      data.historyStatus === "UNAVAILABLE"
        ? "History unavailable · inventory visible"
        : `Updated ${time(data.inventory.generatedAt)}`,
      data.historyStatus === "UNAVAILABLE"
    );
    updateMap();
  }
  // fastestDiscovery is a worker's p95 discovery time from the region that reaches it fastest, or undefined when
  // no region returned a timed check in this period.
  function fastestDiscovery(p: Endpoint) {
    const values = endpointCohorts(p, true)
      .filter((c) => c.kind === "discovery" && c.qualifiedSamples > 0 && Number.isFinite(c.p95Ms))
      .map((c) => c.p95Ms);
    return values.length ? Math.min(...values) : undefined;
  }
  function updateMap() {
    // The host hands out the map only once its style has loaded; isStyleLoaded() is not checked here because it
    // stays false while any GeoJSON source on the shared map, the explorer's included, is still loading.
    const map = host.map();
    if (!data || !map) return;
    const put = (
      id: string,
      features: GeoJSON.Feature[],
      paint: CircleLayerSpecification["paint"],
      setup?: () => void
    ) => {
      const collection: GeoJSON.FeatureCollection = { type: "FeatureCollection", features };
      const source = map!.getSource(id) as GeoJSONSource | undefined;
      if (source) source.setData(collection);
      else {
        map!.addSource(id, { type: "geojson", data: collection });
        map!.addLayer({ id, source: id, type: "circle", paint });
        setup?.();
      }
      map!.setLayoutProperty(
        id,
        "visibility",
        host.layerVisible(id as LivepeerLayer) ? "visible" : "none"
      );
    };
    const point = (
      longitude: number,
      latitude: number,
      properties: Record<string, unknown>
    ): GeoJSON.Feature => ({
      type: "Feature",
      geometry: { type: "Point", coordinates: [longitude, latitude] },
      properties,
    });
    const siteLayer = (id: string, features: GeoJSON.Feature[], color: string) => {
      put(
        id,
        features,
        {
          "circle-radius": 14,
          "circle-color": color,
          "circle-opacity": 0.08,
          "circle-stroke-width": 0,
          "circle-stroke-color": color,
        },
        () => {
          map!.on("click", id, (event) => {
            const p = event.features?.[0]?.properties;
            if (p) explore(p.site_id ? "site" : "region", String(p.site_id || p.region || ""));
          });
          map!.on("mousemove", id, (event) => {
            const p = event.features?.[0]?.properties;
            if (p)
              host.showTooltip(event, String(p.name), [
                String(p.region || "Region unknown"),
                "Click to inspect measurement coverage",
              ]);
          });
          map!.on("mouseleave", id, () => {
            host.hideTooltip();
          });
        }
      );
      const role = id === "gateway-clusters" ? "gateway" : "prober";
      const image = "network-role-" + role;
      if (!map!.hasImage(image)) map!.addImage(image, roleImage(role), { pixelRatio: 2 });
      const symbolId = id + "-role";
      if (!map!.getLayer(symbolId))
        map!.addLayer({
          id: symbolId,
          source: id,
          type: "symbol",
          layout: {
            "icon-image": image,
            "icon-size": 1.5,
            "icon-allow-overlap": true,
            "icon-ignore-placement": true,
          },
        });
      map!.setLayoutProperty(
        symbolId,
        "visibility",
        host.layerVisible(id as LivepeerLayer) ? "visible" : "none"
      );
    };
    const reportingGateways = (data.inventory.observers ?? []).filter(
      (p) =>
        p.kind === "gateway" &&
        p.location.known &&
        Number.isFinite(p.location.latitude) &&
        Number.isFinite(p.location.longitude)
    );
    siteLayer(
      "gateway-clusters",
      [
        ...reportingGateways.map((p) =>
          point(p.location.longitude, p.location.latitude, {
            name: "Gateway",
            site_id: p.id,
            region: p.region,
            lastSeen: p.lastSeen,
          })
        ),
        ...host
          .gatewayClusters()
          .filter(
            (p) =>
              !reportingGateways.some((site) => site.region === p.region) &&
              Number.isFinite(p.latitude) &&
              Number.isFinite(p.longitude) &&
              (p.latitude !== 0 || p.longitude !== 0)
          )
          .map((p) =>
            point(p.longitude, p.latitude, { name: `${p.name} gateway cluster`, region: p.region })
          ),
      ],
      "#7dcfff"
    );
    siteLayer(
      "prober-sites",
      (data.inventory.observers ?? [])
        .filter(
          (p) =>
            p.kind === "prober" &&
            p.location.known &&
            Number.isFinite(p.location.latitude) &&
            Number.isFinite(p.location.longitude)
        )
        .map((p) =>
          point(p.location.longitude, p.location.latitude, {
            name: "Prober",
            site_id: p.id,
            region: p.region,
            lastSeen: p.lastSeen,
          })
        ),
      "#e0af68"
    );
    const selectedEndpoint = data.inventory.endpoints.find((p) => p.id === selected);
    const mapData = selectedEndpoint
      ? { ...data, history: endpointHistoryFor(selectedEndpoint) }
      : data;
    const groups = observingRegions(mapData);
    const focusedRegion =
      explorerSelection?.kind === "region"
        ? explorerSelection.id
        : explorerSelection?.kind === "site"
          ? data.inventory.observers?.find((s) => s.id === explorerSelection?.id)?.region
          : undefined;
    const focusedIdentity =
      explorerSelection?.kind === "orchestrator" ? explorerSelection.id : undefined;
    const focusedEndpoints = selected
      ? data.inventory.endpoints.filter((p) => p.id === selected)
      : focusedIdentity
        ? data.inventory.endpoints.filter((p) => p.resource.id.toLowerCase() === focusedIdentity)
        : focusedRegion
          ? (groups.find((g) => g.id === focusedRegion)?.endpoints ?? [])
          : directoryIDs
            ? data.inventory.endpoints.filter((p) => directoryIDs?.has(p.id))
            : [];
    const focusedIDs = new Set(focusedEndpoints.map((p) => p.id));
    const focused = !!selected || !!explorerSelection || !!directoryIDs;
    const metric = workerMetric(host.colorBy());
    const endpoints = data.inventory.endpoints.filter(
      (p) =>
        p.location.known &&
        Number.isFinite(p.location.latitude) &&
        Number.isFinite(p.location.longitude)
    );
    const latencies = new Map(endpoints.map((p) => [p.id, fastestDiscovery(p)]));
    const slowest = Math.max(0, ...[...latencies.values()].map((v) => v ?? 0));
    const features = endpoints.map((p) => {
      const count = metric === "activity" ? segments(p) : endpointErrors(p);
      const color =
        metric === "latency"
          ? sequentialColor(latencies.get(p.id), slowest)
          : metric === "errors"
            ? count
              ? "#f7768e"
              : "#737aa2"
            : metric === "activity"
              ? count
                ? "#7aa2f7"
                : "#737aa2"
              : p.status === "up"
                ? "#9ece6a"
                : p.status === "unavailable"
                  ? "#f7768e"
                  : "#737aa2";
      return point(p.location.longitude, p.location.latitude, {
        id: p.id,
        color,
        selected: p.id === selected,
        opacity: focused && !focusedIDs.has(p.id) ? 0.18 : 0.95,
        radius:
          metric === "availability" || metric === "latency"
            ? p.lastSuccess && Date.now() - Date.parse(p.lastSuccess) < 7 * 86400000
              ? 6
              : 3
            : Math.min(13, 5 + Math.log2(1 + count)),
        status: p.status,
      });
    });
    put(
      "livepeer-endpoints",
      features,
      {
        "circle-radius": ["get", "radius"],
        "circle-color": ["get", "color"],
        "circle-opacity": ["get", "opacity"],
        "circle-stroke-width": ["case", ["get", "selected"], 3, 1.5],
        "circle-stroke-color": ["case", ["get", "selected"], "#c0caf5", "#16161e"],
      },
      () => {
        map!.on("click", "livepeer-endpoints", (event) => {
          const ids = [
            ...new Set(
              (event.features ?? [])
                .map((feature) => String(feature.properties?.id || ""))
                .filter(Boolean)
            ),
          ];
          host.hideTooltip();
          if (ids.length > 1) showDirectory(ids);
          else if (ids[0]) pick(ids[0], true);
        });
        map!.on("mousemove", "livepeer-endpoints", (event) => {
          const p = data?.inventory.endpoints.find(
            (p) => p.id === event.features?.[0]?.properties?.id
          );
          if (p)
            host.showTooltip(event, p.ip, [
              statusLabel(p.status),
              formatPrice(p) + (p.price && !freshPrice(p) ? " · stale quote" : ""),
              `${p.location.country || "Location known"} · ${segments(p)} observed segments`,
              (event.features?.length ?? 0) > 1
                ? `${event.features!.length} workers here · click to choose`
                : `${endpointErrors(p)} error observations · click to inspect`,
            ]);
        });
        map!.on("mouseenter", "livepeer-endpoints", () => {
          map!.getCanvas().style.cursor = "pointer";
        });
        map!.on("mouseleave", "livepeer-endpoints", () => {
          host.hideTooltip();
          map!.getCanvas().style.cursor = "";
        });
      }
    );
    const legend = host.legend;
    legend.replaceChildren();
    if (metric === "latency") {
      legend.append(node("span", "Discovery p95, fastest region:", "legend-count"));
      SEQUENTIAL.forEach((color, i) => {
        const key = node(
          "span",
          i === 0 ? "faster" : i === SEQUENTIAL.length - 1 ? `≤ ${Math.round(slowest)} ms` : "",
          "legend-key legend-scale"
        );
        key.style.setProperty("--legend-color", color);
        legend.append(key);
      });
      legend.append(node("span", "No timed checks", "legend-key legend-unknown"));
    }
    const entries =
      metric === "latency"
        ? []
        : metric === "availability"
          ? [
              ["good", "Reachable (any region)"],
              ["bad", "Unreachable"],
              ["unknown", "Unknown"],
            ]
          : metric === "errors"
            ? [
                ["bad", "Observed errors"],
                ["unknown", "No returned errors"],
              ]
            : [
                ["activity", "Observed segments"],
                ["unknown", "No returned work"],
              ];
    for (const [kind, label] of entries)
      legend.append(node("span", label, `legend-key legend-${kind}`));
    for (const [id, kind, label] of [
      ["gateway-clusters", "gateway", "Gateways"],
      ["prober-sites", "prober", "Probers"],
    ]) {
      if (host.layerVisible(id as LivepeerLayer))
        legend.append(node("span", label, `legend-key legend-${kind}`));
    }
    legend.append(
      node(
        "span",
        `${endpoints.length} mapped / ${data.inventory.endpoints.length} observed`,
        "legend-count"
      )
    );
  }
  function fillOptions(input: HTMLSelectElement, values: string[], label: string) {
    const current = input.value;
    input.replaceChildren();
    for (const value of ["", ...values]) {
      const option = node("option", value || label);
      option.value = value;
      input.append(option);
    }
    if (values.includes(current)) input.value = current;
  }
  function requestVariables(): Record<string, unknown> {
    const region = regionChoice.input.value || (restoreFilters ? initial.get("lp_region") : "");
    // The window ends on a 15-second boundary, the span of Bridge's livepeerNetwork cache, so visitors share
    // cached results.
    const end = Math.floor(Date.now() / 15000) * 15000;
    return {
      ...(region ? { region } : {}),
      start: new Date(end - host.windowHours() * 3600000).toISOString(),
      end: new Date(end).toISOString(),
      includeInactive: inactive.checked,
      interval: host.windowHours() <= 24 ? "FIVE_MINUTES" : "ONE_HOUR",
    };
  }
  // loadNetwork reads livepeerNetwork, or livepeerNetworkDiagnostics with each observation's correlation record
  // attached to the history as details.
  async function loadNetwork(
    variables: Record<string, unknown>,
    signal?: AbortSignal
  ): Promise<Response> {
    const field = options.diagnostics ? "livepeerNetworkDiagnostics" : "livepeerNetwork";
    const result = await graphqlRequest(
      options.graphqlURL,
      {
        query: options.diagnostics ? LIVEPEER_DIAGNOSTICS_QUERY : LIVEPEER_NETWORK_QUERY,
        operationName: options.diagnostics ? "GetLivepeerNetworkDiagnostics" : "GetLivepeerNetwork",
        variables,
      },
      { headers: options.headers?.(), signal }
    );
    const value = withoutNulls(graphqlField(result, field));
    if (!options.diagnostics) return value as Response;
    const diagnostics = value as {
      network: Response;
      observations?: Array<{ details?: Record<string, unknown> }>;
    };
    return {
      ...diagnostics.network,
      history: {
        ...diagnostics.network.history,
        details: (diagnostics.observations ?? []).map((entry) => entry.details ?? {}),
      },
    };
  }
  async function fetchData() {
    const version = ++fetchVersion;
    controller?.abort();
    controller = new AbortController();
    endpointHistory.clear();
    pendingHistory.clear();
    status("Refreshing network observations…", false);
    try {
      let next: Response;
      try {
        next = await loadNetwork(requestVariables(), controller.signal);
      } catch (error) {
        if (!(error instanceof GraphQLRequestError)) throw error;
        const failure = observationsFailure(error.code, error.message);
        if (disposed || version !== fetchVersion) return;
        if (failure.notConfigured) {
          status(failure.message, false);
          overviewBody.replaceChildren(
            node("div", OBSERVATIONS_NOT_CONFIGURED_NOTE, "rail-section evidence-note")
          );
          return;
        }
        throw new Error(failure.message, { cause: error });
      }
      if (disposed || version !== fetchVersion) return;
      if (!Array.isArray(next.inventory?.endpoints) || !Array.isArray(next.history?.cohorts))
        throw new Error("Invalid network response");
      data = next;
      for (const entry of [
        ...data.history.summaries,
        ...(data.history.work?.summaries ?? []),
        ...(data.inventory.observers ?? []),
      ])
        if (entry.region) knownRegions.add(entry.region);
      if (regionChoice.input.value) knownRegions.add(regionChoice.input.value);
      fillOptions(regionChoice.input, [...knownRegions].sort(), "All regions");
      fillOptions(
        profileChoice.input,
        [
          ...new Set(
            [...data.history.summaries, ...(data.history.work?.summaries ?? [])]
              .map((c) => c.profileKey)
              .filter(Boolean)
          ),
        ].sort(),
        "All profiles"
      );
      if (restoreFilters) {
        for (const [input, key] of [
          [regionChoice.input, "lp_region"],
          [profileChoice.input, "lp_profile"],
        ] as const) {
          const value = initial.get(key);
          if (value && Array.from(input.options).some((o) => o.value === value))
            input.value = value;
        }
        restoreFilters = false;
      }
      render();
      for (const listener of dataListeners) listener(next);
    } catch (error) {
      if (disposed || version !== fetchVersion || controller.signal.aborted) return;
      status(error instanceof Error ? error.message : "Observations unavailable", true);
      if (!data) {
        overviewBody.replaceChildren(
          node(
            "div",
            "Network observations are temporarily unavailable. Use Refresh to try again.",
            "rail-section evidence-note"
          )
        );
      }
    } finally {
      if (!disposed && version === fetchVersion) host.onData();
    }
  }
  search.oninput = renderList;
  inactive.onchange = () => {
    persist();
    void fetchData();
  };
  regionChoice.input.onchange = () => {
    persist();
    void fetchData();
    if (data) {
      renderOverview();
      renderList();
      const p = data.inventory.endpoints.find((p) => p.id === selected);
      if (p) renderDetail(p);
      updateMap();
    }
  };
  profileChoice.input.onchange = () => {
    persist();
    render();
  };
  if (options.modules?.length) {
    const context = (slot: HTMLElement): LivepeerPanelContext => ({
      slot,
      data: () => data,
      onData(listener) {
        dataListeners.add(listener);
        return () => dataListeners.delete(listener);
      },
      profile: () => profileChoice.input.value,
      inspectedOrchestrator,
      onSelection(listener) {
        selectionListeners.add(listener);
        return () => selectionListeners.delete(listener);
      },
      selectEndpoint: (id) => pick(id, true),
      selectOrchestrator(address) {
        explore("orchestrator", address.toLowerCase());
        detail.scrollIntoView?.({ block: "nearest" });
      },
      windowHours: () => host.windowHours(),
      persist: (entries) => host.persist(entries),
      livepeerExplorerURL: options.livepeerExplorerURL,
    });
    for (const module of options.modules) {
      const slot = node("section", undefined, "livepeer-module");
      moduleSlots.append(slot);
      moduleStops.push(module(context(slot)));
    }
  }
  void fetchData();
  const timer = setInterval(() => void fetchData(), 60000);
  return {
    refresh: () => fetchData(),
    redraw: updateMap,
    setActive(next) {
      active = next;
      if (active) host.setStatus(...lastStatus);
    },
    escape,
    showDirectory: () => showDirectory(),
    hasInventory: () => !!data?.inventory.endpoints.length,
    stop() {
      disposed = true;
      clearInterval(timer);
      controller?.abort();
      for (const stop of moduleStops) stop();
      dataListeners.clear();
      selectionListeners.clear();
    },
  };
}

function workerMetric(colorBy: ColorBy): "availability" | "errors" | "activity" | "latency" {
  if (colorBy === "errors") return "errors";
  if (colorBy === "work") return "activity";
  if (colorBy === "latency") return "latency";
  return "availability";
}
