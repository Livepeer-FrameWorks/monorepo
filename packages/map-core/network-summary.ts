// Public platform summary served by Bridge at GET /v1/network/summary. Only public-topology clusters contribute and
// no tenant appears. A numeric field the backend cannot source truthfully is omitted, so every reader treats a
// missing or non-numeric value as unavailable, never as zero.

export type SummaryWindow = "24h" | "7d" | "30d" | "90d";
export type SummaryLive = {
  streams?: number;
  viewers?: number;
  ingress_mbps?: number;
  egress_mbps?: number;
  egress_capacity_mbps?: number;
  // Nodes with a heartbeat in the last five minutes.
  nodes_healthy?: number;
  nodes_total?: number;
  clusters?: number;
  livepeer_orchestrators_active?: number;
};
export type ArtifactKind = "vod" | "clip" | "dvr";
export type SummaryTotals = {
  viewer_hours?: number;
  // Approximate distinct viewers.
  unique_viewers?: number;
  // Playback and restream delivery.
  egress_bytes?: number;
  stream_hours?: number;
  // Most distinct playback sessions in any five-minute window; absent for 90d, whose five-minute data is not kept.
  peak_viewers?: number;
  transcode_seconds?: { livepeer?: number; local?: number };
  transcode_seconds_by_codec?: Record<string, number | undefined>;
  // Resident bytes on node disks (hot) and in object storage (cold). A synced artifact is in both, so the tiers
  // are never added together.
  storage?: { hot_bytes?: number; cold_bytes?: number };
  // Each artifact counted once.
  artifacts?: Partial<Record<ArtifactKind, { count?: number; bytes?: number }>>;
};
export type SummaryAreaLive = {
  streams?: number;
  viewers?: number;
  ingress_mbps?: number;
  egress_mbps?: number;
};
export type SummaryAreaTotals = {
  viewer_hours?: number;
  egress_bytes?: number;
  stream_hours?: number;
  transcode_seconds?: number;
};
export type SummaryRegion = {
  region: string;
  cluster_ids?: string[];
  live?: SummaryAreaLive;
  totals?: SummaryAreaTotals;
};
export type SummaryCluster = {
  cluster_id: string;
  region?: string;
  live?: SummaryAreaLive;
  totals?: SummaryAreaTotals;
};
export type SummaryPoint = {
  ts: string;
  viewer_hours?: number;
  peak_viewers?: number;
  egress_bytes?: number;
  stream_hours?: number;
  transcode_seconds_livepeer?: number;
  transcode_seconds_local?: number;
  storage_hot_bytes?: number;
  storage_cold_bytes?: number;
};
export type NetworkSummary = {
  generated_at: string;
  window: { name: SummaryWindow; start: string; end: string; interval: string };
  live?: SummaryLive;
  totals?: SummaryTotals;
  regions?: SummaryRegion[];
  clusters?: SummaryCluster[];
  series?: SummaryPoint[];
  // Playback by viewer country; country egress covers playback only. "ZZ" collects the rest.
  countries?: Array<{ country_code: string; viewer_hours?: number; egress_bytes?: number }>;
};

export const SUMMARY_WINDOWS: ReadonlyArray<{ name: SummaryWindow; hours: number }> = [
  { name: "24h", hours: 24 },
  { name: "7d", hours: 168 },
  { name: "30d", hours: 720 },
  { name: "90d", hours: 2160 },
];

// summaryWindow picks the summary period for the explorer's shared period. The summary only knows four periods, so
// a shorter period reads the 24-hour summary and a longer one the 90-day summary; the charts name the period they
// show whenever it differs from the map's.
export function summaryWindow(hours: number): SummaryWindow {
  return (
    SUMMARY_WINDOWS.find((entry) => hours <= entry.hours)?.name ??
    SUMMARY_WINDOWS[SUMMARY_WINDOWS.length - 1].name
  );
}

export function summaryWindowLabel(name: SummaryWindow): string {
  return { "24h": "24 hours", "7d": "7 days", "30d": "30 days", "90d": "90 days" }[name];
}

export function value(input: unknown): number | undefined {
  return typeof input === "number" && Number.isFinite(input) ? input : undefined;
}

// parseSummary accepts a response only when it carries the window it describes; everything else in it is optional.
export function parseSummary(input: unknown): NetworkSummary | undefined {
  if (typeof input !== "object" || input === null) return undefined;
  const summary = input as NetworkSummary;
  const window = summary.window;
  if (
    !window ||
    !SUMMARY_WINDOWS.some((entry) => entry.name === window.name) ||
    !Number.isFinite(Date.parse(window.start)) ||
    !Number.isFinite(Date.parse(window.end))
  )
    return undefined;
  return {
    ...summary,
    regions: Array.isArray(summary.regions) ? summary.regions : [],
    clusters: Array.isArray(summary.clusters) ? summary.clusters : [],
    series: Array.isArray(summary.series) ? summary.series : [],
    countries: Array.isArray(summary.countries) ? summary.countries : [],
  };
}

export function intervalSeconds(interval: string): number {
  const match = /^(\d+)([mhd])$/.exec(interval);
  if (!match) return 3600;
  return Number(match[1]) * { m: 60, h: 3600, d: 86400 }[match[2] as "m" | "h" | "d"];
}

export const UNAVAILABLE = "Unavailable";

export function formatNumber(input: unknown, digits = 0): string {
  const number = value(input);
  if (number === undefined) return UNAVAILABLE;
  return number.toLocaleString(undefined, {
    maximumFractionDigits: digits,
    ...(Math.abs(number) >= 100000 ? { notation: "compact" as const } : {}),
  });
}

export function formatBytes(input: unknown): string {
  const number = value(input);
  if (number === undefined) return UNAVAILABLE;
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  let scaled = number,
    unit = 0;
  while (Math.abs(scaled) >= 1000 && unit < units.length - 1) {
    scaled /= 1000;
    unit++;
  }
  return `${scaled.toLocaleString(undefined, { maximumFractionDigits: scaled >= 100 || unit === 0 ? 0 : 1 })} ${units[unit]}`;
}

export function formatMbps(input: unknown): string {
  const number = value(input);
  if (number === undefined) return UNAVAILABLE;
  if (number >= 1000)
    return `${(number / 1000).toLocaleString(undefined, { maximumFractionDigits: 1 })} Gbps`;
  return `${number.toLocaleString(undefined, { maximumFractionDigits: 1 })} Mbps`;
}

export function formatHours(input: unknown): string {
  const number = value(input);
  if (number === undefined) return UNAVAILABLE;
  return `${number.toLocaleString(undefined, {
    maximumFractionDigits: number >= 10 ? 0 : 1,
    ...(number >= 100000 ? { notation: "compact" as const } : {}),
  })} h`;
}

export function secondsToHours(input: unknown): number | undefined {
  const number = value(input);
  return number === undefined ? undefined : number / 3600;
}

// ratio renders "a / b" only when both parts are known; one known part is shown alone, labelled by the caller.
export function ratio(left: unknown, right: unknown, format = formatNumber): string {
  const a = value(left),
    b = value(right);
  if (a === undefined) return UNAVAILABLE;
  return b === undefined ? format(a) : `${format(a)} / ${format(b)}`;
}

// title explains what the figure counts and is shown as the counter's tooltip.
export type Counter = { id: string; label: string; value: string; note?: string; title?: string };

// summaryCounters is the counter strip: the live state of the public clusters, then the totals of the period.
export function summaryCounters(summary: NetworkSummary | undefined): {
  live: Counter[];
  totals: Counter[];
} {
  const live = summary?.live ?? {};
  const totals = summary?.totals ?? {};
  const transcode = totals.transcode_seconds ?? {};
  const livepeerHours = secondsToHours(transcode.livepeer);
  const localHours = secondsToHours(transcode.local);
  return {
    live: [
      { id: "streams", label: "Live streams", value: formatNumber(live.streams) },
      { id: "viewers", label: "Viewers", value: formatNumber(live.viewers) },
      { id: "ingress", label: "Ingress", value: formatMbps(live.ingress_mbps) },
      {
        id: "egress",
        label: "Egress",
        value: formatMbps(live.egress_mbps),
        note:
          value(live.egress_capacity_mbps) !== undefined
            ? `of ${formatMbps(live.egress_capacity_mbps)} capacity`
            : undefined,
      },
      {
        id: "nodes",
        label: "Healthy nodes",
        value: ratio(live.nodes_healthy, live.nodes_total),
        title: "Nodes with a heartbeat in the last five minutes, of all public nodes",
      },
      { id: "clusters", label: "Clusters", value: formatNumber(live.clusters) },
      {
        id: "orchestrators",
        label: "Livepeer orchestrators",
        value: formatNumber(live.livepeer_orchestrators_active),
        note: value(live.livepeer_orchestrators_active) === undefined ? undefined : "active",
      },
    ],
    totals: [
      { id: "viewer_hours", label: "Viewer hours", value: formatHours(totals.viewer_hours) },
      {
        id: "unique_viewers",
        label: "Unique viewers",
        value:
          value(totals.unique_viewers) === undefined
            ? UNAVAILABLE
            : `≈ ${formatNumber(totals.unique_viewers)}`,
        note: value(totals.unique_viewers) === undefined ? undefined : "approximate",
        title: "Approximate number of distinct viewers in the period",
      },
      {
        id: "peak_viewers",
        label: "Peak viewers",
        value: formatNumber(totals.peak_viewers),
        note:
          value(totals.peak_viewers) === undefined && summary?.window.name === "90d"
            ? "kept for 30 days"
            : undefined,
        title: "Most distinct playback sessions in any five-minute window",
      },
      {
        id: "egress_bytes",
        label: "Delivered",
        value: formatBytes(totals.egress_bytes),
        title: "Playback and restream delivery",
      },
      { id: "stream_hours", label: "Stream hours", value: formatHours(totals.stream_hours) },
      {
        id: "transcode",
        label: "Transcoding",
        // The total is only a sum when both parts are known; one missing part leaves the other shown on its own.
        value:
          livepeerHours !== undefined && localHours !== undefined
            ? formatHours(livepeerHours + localHours)
            : formatHours(livepeerHours ?? localHours),
        note:
          livepeerHours === undefined && localHours === undefined
            ? undefined
            : `Livepeer ${formatHours(livepeerHours)} · local ${formatHours(localHours)}`,
      },
      {
        id: "storage",
        label: "Stored media",
        // Hot and cold storage are different media, so each tier is shown on its own and never summed.
        value:
          value(totals.storage?.hot_bytes) === undefined &&
          value(totals.storage?.cold_bytes) === undefined
            ? UNAVAILABLE
            : `Hot ${formatBytes(totals.storage?.hot_bytes)}`,
        note:
          value(totals.storage?.hot_bytes) === undefined &&
          value(totals.storage?.cold_bytes) === undefined
            ? undefined
            : `Cold ${formatBytes(totals.storage?.cold_bytes)}`,
        title:
          "Resident bytes on node disks (hot) and in object storage (cold); a synced item is in both",
      },
    ],
  };
}
