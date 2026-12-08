// FrameWorks topology for the network explorer: the public GraphQL networkStatus (anonymous callers see the
// public-topology clusters; a signed-in caller also sees subscribed and owned clusters, with service instances for
// owned ones) and the gateway-observed Livepeer orchestrator vantages.
import { associationPath } from "./network-map-model";
import type { NetworkSummary, SummaryCluster } from "./network-summary";
import { value } from "./network-summary";

export type TopologyCluster = {
  clusterId: string;
  name: string;
  region: string;
  latitude: number;
  longitude: number;
  nodeCount: number;
  healthyNodeCount: number;
  peerCount: number;
  status: string;
  clusterType?: string;
  shortDescription?: string | null;
  currentStreams?: number;
  currentViewers?: number;
  egressMbps?: number;
  egressCapacityMbps?: number;
  ingressMbps?: number;
  services?: string[];
};
export type TopologyNode = {
  nodeId: string;
  name: string;
  nodeType: string;
  latitude: number | null;
  longitude: number | null;
  status: string;
  clusterId: string;
};
export type PeerConnection = {
  sourceCluster: string;
  targetCluster: string;
  connected: boolean;
  connectionType: string;
};
export type ServiceInstance = {
  instanceId: string;
  serviceId: string;
  clusterId: string;
  nodeId?: string | null;
  status: string;
  healthStatus: string;
};
export type NetworkStatus = {
  clusters: TopologyCluster[];
  nodes: TopologyNode[];
  peerConnections: PeerConnection[];
  serviceInstances: ServiceInstance[];
  totalNodes: number;
  healthyNodes: number;
  updatedAt?: string;
};
export type Vantage = {
  orchAddr: string;
  resolvedIp: string;
  gatewayId: string;
  gatewayRegion: string;
  latitude: number;
  longitude: number;
  city?: string;
  countryCode?: string;
  geoSource?: string;
  latestLatencyMs: number;
  score: number;
  dialedRecently: boolean;
};

const CLUSTER_FIELDS =
  "clusterId name region latitude longitude nodeCount healthyNodeCount peerCount status clusterType shortDescription currentStreams currentViewers egressMbps egressCapacityMbps ingressMbps services";

export function networkStatusQuery(serviceInstances: boolean): string {
  return `query NetworkExplorerStatus { networkStatus { clusters { ${CLUSTER_FIELDS} } peerConnections { sourceCluster targetCluster connected connectionType } nodes { nodeId name nodeType latitude longitude status clusterId }${
    serviceInstances
      ? " serviceInstances { instanceId serviceId clusterId nodeId status healthStatus }"
      : ""
  } totalNodes healthyNodes updatedAt } }`;
}

export const VANTAGES_QUERY =
  "query NetworkExplorerVantages { orchestratorVantages { orchAddr resolvedIp gatewayId gatewayRegion latitude longitude city countryCode geoSource latestLatencyMs score dialedRecently } }";

async function graphql(
  url: string,
  query: string,
  operationName: string,
  headers: Record<string, string>,
  signal: AbortSignal
) {
  const response = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ query, operationName }),
    signal,
  });
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
  return (await response.json()) as { data?: Record<string, unknown> };
}

// fetchTopology issues the status and vantage queries separately, so a failing vantage query cannot null-bubble
// through the GraphQL root and hide the clusters, and the reverse.
export async function fetchTopology(
  url: string,
  options: { serviceInstances: boolean; headers?: Record<string, string>; signal: AbortSignal }
): Promise<{ status?: NetworkStatus; vantages?: Vantage[] }> {
  const headers = options.headers ?? {};
  const [status, vantages] = await Promise.allSettled([
    graphql(
      url,
      networkStatusQuery(options.serviceInstances),
      "NetworkExplorerStatus",
      headers,
      options.signal
    ),
    graphql(url, VANTAGES_QUERY, "NetworkExplorerVantages", headers, options.signal),
  ]);
  const raw = status.status === "fulfilled" ? status.value.data?.networkStatus : undefined;
  const list =
    vantages.status === "fulfilled" ? vantages.value.data?.orchestratorVantages : undefined;
  return {
    status:
      raw && typeof raw === "object" && Array.isArray((raw as NetworkStatus).clusters)
        ? {
            ...(raw as NetworkStatus),
            nodes: (raw as NetworkStatus).nodes ?? [],
            peerConnections: (raw as NetworkStatus).peerConnections ?? [],
            serviceInstances: (raw as NetworkStatus).serviceInstances ?? [],
          }
        : undefined,
    vantages: Array.isArray(list) ? (list as Vantage[]) : undefined,
  };
}

// located returns [longitude, latitude] for a usable coordinate pair. 0,0 is the zero value of an unresolved
// location rather than a place, so it is treated as unknown.
export function located(latitude: unknown, longitude: unknown): [number, number] | undefined {
  if (typeof latitude !== "number" || typeof longitude !== "number") return undefined;
  if (!Number.isFinite(latitude) || !Number.isFinite(longitude)) return undefined;
  if (Math.abs(latitude) > 90 || Math.abs(longitude) > 180) return undefined;
  if (latitude === 0 && longitude === 0) return undefined;
  return [longitude, latitude];
}

// dedupeVantages keeps one recently dialed vantage per orchestrator instance, preferring one with a location, then
// the lowest latency, then the highest score.
export function dedupeVantages(vantages: Vantage[] | undefined): Vantage[] {
  const byInstance = new Map<string, Vantage>();
  for (const vantage of vantages ?? []) {
    if (!vantage.dialedRecently) continue;
    const key = `${vantage.orchAddr}:${vantage.resolvedIp}`;
    const current = byInstance.get(key);
    const known = !!located(vantage.latitude, vantage.longitude);
    const currentKnown = current ? !!located(current.latitude, current.longitude) : false;
    const latency = Number(vantage.latestLatencyMs || 0),
      currentLatency = Number(current?.latestLatencyMs || 0);
    if (
      !current ||
      (known && !currentKnown) ||
      (known === currentKnown &&
        (latency < currentLatency ||
          (latency === currentLatency && Number(vantage.score || 0) > Number(current.score || 0))))
    )
      byInstance.set(key, vantage);
  }
  return [...byInstance.values()];
}

export type ColorBy = "status" | "load" | "egress" | "work" | "latency" | "errors";
export const COLOR_BY: ReadonlyArray<[ColorBy, string]> = [
  ["status", "Status"],
  ["load", "Live load"],
  ["egress", "Egress"],
  ["work", "Livepeer work"],
  ["latency", "Latency"],
  ["errors", "Observed errors"],
];

export const STATUS_COLORS: Record<string, string> = {
  healthy: "#9ece6a",
  degraded: "#e0af68",
  down: "#f7768e",
  unknown: "#737aa2",
};
// One-hue sequential ramp, dark to bright, so a larger value reads as more prominent on the dark basemap.
export const SEQUENTIAL = ["#34477a", "#4b68b0", "#6b93ec", "#a9c3ff"];

export function statusColor(status: string | undefined): string {
  const key = (status || "").toLowerCase();
  if (key === "healthy" || key === "active" || key === "online" || key === "running")
    return STATUS_COLORS.healthy;
  if (key === "degraded" || key === "draining" || key === "maintenance")
    return STATUS_COLORS.degraded;
  if (key === "down" || key === "offline" || key === "unhealthy" || key === "failed")
    return STATUS_COLORS.down;
  return STATUS_COLORS.unknown;
}

// sequentialColor bins a value against the largest value on the map into four steps; an unknown value is grey.
export function sequentialColor(input: number | undefined, max: number): string {
  if (input === undefined || !Number.isFinite(input)) return STATUS_COLORS.unknown;
  if (max <= 0) return SEQUENTIAL[0];
  return SEQUENTIAL[Math.min(3, Math.floor((Math.max(0, input) / max) * 4))];
}

export function overallStatus(clusters: TopologyCluster[]): string {
  if (!clusters.length) return "unknown";
  if (clusters.every((cluster) => cluster.status === "healthy")) return "healthy";
  if (clusters.some((cluster) => cluster.status === "down")) return "down";
  return "degraded";
}

export function summaryCluster(
  summary: NetworkSummary | undefined,
  clusterId: string
): SummaryCluster | undefined {
  return summary?.clusters?.find((cluster) => cluster.cluster_id === clusterId);
}

// clusterMetric is the live value a cluster is coloured by: viewers for load, egress for egress. It comes only from
// the summary; a cluster the summary does not cover stays unknown.
export function clusterMetric(
  summary: NetworkSummary | undefined,
  clusterId: string,
  colorBy: ColorBy
): number | undefined {
  const live = summaryCluster(summary, clusterId)?.live;
  if (colorBy === "load") return value(live?.viewers);
  if (colorBy === "egress") return value(live?.egress_mbps);
  return undefined;
}

type Point = GeoJSON.Feature<GeoJSON.Point>;
function point(coordinates: [number, number], properties: Record<string, unknown>): Point {
  return { type: "Feature", geometry: { type: "Point", coordinates }, properties };
}

export function clusterFeatures(
  status: NetworkStatus | undefined,
  summary: NetworkSummary | undefined,
  colorBy: ColorBy
): Point[] {
  const clusters = status?.clusters ?? [];
  const sequential = colorBy === "load" || colorBy === "egress";
  const max = Math.max(
    0,
    ...clusters.map((cluster) => clusterMetric(summary, cluster.clusterId, colorBy) ?? 0)
  );
  return clusters.flatMap((cluster) => {
    const at = located(cluster.latitude, cluster.longitude);
    if (!at) return [];
    const metric = clusterMetric(summary, cluster.clusterId, colorBy);
    return [
      point(at, {
        id: cluster.clusterId,
        name: cluster.name,
        color: sequential ? sequentialColor(metric, max) : statusColor(cluster.status),
        radius: Math.max(9, Math.min(20, 8 + (cluster.nodeCount || 0) * 1.5)),
        core: ["core", "central"].includes((cluster.clusterType || "").toLowerCase()),
        label: String(cluster.nodeCount ?? ""),
      }),
    ];
  });
}

export function nodeFeatures(status: NetworkStatus | undefined, services: boolean): Point[] {
  const running = new Map<string, number>();
  for (const instance of status?.serviceInstances ?? [])
    if (instance.nodeId) running.set(instance.nodeId, (running.get(instance.nodeId) ?? 0) + 1);
  return (status?.nodes ?? []).flatMap((node) => {
    const at = located(node.latitude, node.longitude);
    if (!at) return [];
    return [
      point(at, {
        id: node.nodeId,
        name: node.name,
        color: statusColor(node.status),
        core: (node.nodeType || "").toLowerCase() === "core",
        services: services ? (running.get(node.nodeId) ?? 0) : 0,
      }),
    ];
  });
}

// linkFeatures draws the peering and assignment connections between clusters as arcs that take the short way
// around the date line.
export function linkFeatures(status: NetworkStatus | undefined): GeoJSON.Feature[] {
  const clusters = new Map((status?.clusters ?? []).map((cluster) => [cluster.clusterId, cluster]));
  return (status?.peerConnections ?? []).flatMap((link) => {
    const from = clusters.get(link.sourceCluster),
      to = clusters.get(link.targetCluster);
    const a = from && located(from.latitude, from.longitude),
      b = to && located(to.latitude, to.longitude);
    if (!a || !b) return [];
    return [
      {
        type: "Feature",
        geometry: { type: "LineString", coordinates: associationPath(a, b) },
        properties: {
          type: link.connectionType === "assignment" ? "assignment" : "peering",
          connected: link.connected,
        },
      },
    ];
  });
}

export function vantageFeatures(vantages: Vantage[], colorBy: ColorBy): Point[] {
  const latency = colorBy === "latency";
  const max = Math.max(0, ...vantages.map((v) => Number(v.latestLatencyMs || 0)));
  return vantages.flatMap((vantage) => {
    const at = located(vantage.latitude, vantage.longitude);
    if (!at) return [];
    return [
      point(at, {
        id: `${vantage.orchAddr}:${vantage.resolvedIp}`,
        color: latency
          ? sequentialColor(Number(vantage.latestLatencyMs || 0), max)
          : STATUS_COLORS.healthy,
      }),
    ];
  });
}

export type CountryPlace = { code: string; name: string; at: [number, number] };

// loadCountryPlaces reads the ISO 3166 alpha-2 codes, common names and reference coordinates of world-countries
// only when the viewer-countries layer is first shown.
export async function loadCountryPlaces(): Promise<Map<string, CountryPlace>> {
  const module = await import("world-countries");
  const countries = (module.default ?? module) as unknown as Array<{
    cca2: string;
    name: { common: string };
    latlng: [number, number];
  }>;
  const places = new Map<string, CountryPlace>();
  for (const country of countries) {
    const at = located(country.latlng?.[0], country.latlng?.[1]);
    if (at) places.set(country.cca2, { code: country.cca2, name: country.name.common, at });
  }
  return places;
}

export function countryFeatures(
  summary: NetworkSummary | undefined,
  places: Map<string, CountryPlace> | undefined
): Point[] {
  if (!places) return [];
  const rows = (summary?.countries ?? []).filter((row) => value(row.viewer_hours) !== undefined);
  const max = Math.max(0, ...rows.map((row) => row.viewer_hours!));
  return rows.flatMap((row) => {
    const place = places.get(row.country_code.toUpperCase());
    if (!place) return [];
    return [
      point(place.at, {
        id: place.code,
        name: place.name,
        viewer_hours: row.viewer_hours,
        // Area, not radius, tracks the value.
        radius: max > 0 ? 4 + 18 * Math.sqrt(row.viewer_hours! / max) : 4,
      }),
    ];
  });
}
