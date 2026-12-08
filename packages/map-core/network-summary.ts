import { withoutNulls } from "./network-graphql";

// Public platform summary served by Bridge's networkSummary query. Only public-topology clusters contribute and no
// tenant appears. A numeric field the backend cannot source truthfully is null; parseSummary drops nulls, so every
// reader treats a missing or non-numeric value as unavailable, never as zero.

export type SummaryWindow = "LAST_24H" | "LAST_7D" | "LAST_30D" | "LAST_90D";
export type SummaryLive = {
  streams?: number;
  viewers?: number;
  ingressMbps?: number;
  egressMbps?: number;
  egressCapacityMbps?: number;
  // Nodes with a heartbeat in the last five minutes.
  nodesHealthy?: number;
  nodesTotal?: number;
  clusters?: number;
  livepeerOrchestratorsActive?: number;
  // Distinct accounts with a live stream now.
  activeBroadcasters?: number;
};
export type ArtifactKind = "vod" | "clip" | "dvr";
export type SummaryTotals = {
  viewerHours?: number;
  // Approximate distinct viewers.
  uniqueViewers?: number;
  // Distinct accounts that streamed or had media processed in the window; exact.
  activeBroadcasters?: number;
  // Broadcasters, accounts whose streams were watched and accounts that called the API; exact.
  activeAccounts?: number;
  // Playback and restream delivery.
  egressBytes?: number;
  streamHours?: number;
  // Most distinct playback sessions in any five-minute window; absent for 90d, whose five-minute data is not kept.
  peakViewers?: number;
  transcodeSeconds?: { livepeer?: number; local?: number };
  transcodeSecondsByCodec?: Record<string, number | undefined>;
  // Resident bytes on node disks (hot) and in object storage (cold). A synced artifact is in both, so the tiers
  // are never added together.
  storage?: { hotBytes?: number; coldBytes?: number };
  // Each artifact counted once.
  artifacts?: Partial<Record<ArtifactKind, { count?: number; bytes?: number }>>;
};
export type SummaryAreaLive = {
  streams?: number;
  viewers?: number;
  ingressMbps?: number;
  egressMbps?: number;
};
export type SummaryAreaTotals = {
  viewerHours?: number;
  egressBytes?: number;
  streamHours?: number;
  transcodeSeconds?: number;
};
export type SummaryRegion = {
  region: string;
  clusterIds?: string[];
  live?: SummaryAreaLive;
  totals?: SummaryAreaTotals;
};
export type SummaryCluster = {
  clusterId: string;
  region?: string;
  live?: SummaryAreaLive;
  totals?: SummaryAreaTotals;
};
export type SummaryPoint = {
  ts: string;
  viewerHours?: number;
  peakViewers?: number;
  egressBytes?: number;
  streamHours?: number;
  transcodeSecondsLivepeer?: number;
  transcodeSecondsLocal?: number;
  storageHotBytes?: number;
  storageColdBytes?: number;
  activeBroadcasters?: number;
};
export type NetworkSummary = {
  generatedAt: string;
  window: { name: SummaryWindow; start: string; end: string; interval: string };
  live?: SummaryLive;
  totals?: SummaryTotals;
  regions?: SummaryRegion[];
  clusters?: SummaryCluster[];
  series?: SummaryPoint[];
  // Playback by viewer country; country egress covers playback only. "ZZ" collects the rest.
  countries?: Array<{ countryCode: string; viewerHours?: number; egressBytes?: number }>;
};

export const SUMMARY_WINDOWS: ReadonlyArray<{ name: SummaryWindow; hours: number }> = [
  { name: "LAST_24H", hours: 24 },
  { name: "LAST_7D", hours: 168 },
  { name: "LAST_30D", hours: 720 },
  { name: "LAST_90D", hours: 2160 },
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
  return { LAST_24H: "24 hours", LAST_7D: "7 days", LAST_30D: "30 days", LAST_90D: "90 days" }[
    name
  ];
}

export function value(input: unknown): number | undefined {
  return typeof input === "number" && Number.isFinite(input) ? input : undefined;
}

// parseSummary accepts a response only when it carries the window it describes; everything else in it is optional.
export function parseSummary(input: unknown): NetworkSummary | undefined {
  if (typeof input !== "object" || input === null) return undefined;
  const summary = withoutNulls(input) as NetworkSummary;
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

const PLATFORM_ACCOUNTS_NOTE = "Accounts the platform itself operates are not counted.";

// title explains what the figure counts and is shown as the counter's tooltip.
export type Counter = { id: string; label: string; value: string; note?: string; title?: string };

// summaryCounters is the counter strip: the live state of the public clusters, then the totals of the period.
export function summaryCounters(summary: NetworkSummary | undefined): {
  live: Counter[];
  totals: Counter[];
} {
  const live = summary?.live ?? {};
  const totals = summary?.totals ?? {};
  const transcode = totals.transcodeSeconds ?? {};
  const livepeerHours = secondsToHours(transcode.livepeer);
  const localHours = secondsToHours(transcode.local);
  return {
    live: [
      { id: "streams", label: "Live streams", value: formatNumber(live.streams) },
      { id: "viewers", label: "Viewers", value: formatNumber(live.viewers) },
      { id: "ingress", label: "Ingress", value: formatMbps(live.ingressMbps) },
      {
        id: "egress",
        label: "Egress",
        value: formatMbps(live.egressMbps),
        note:
          value(live.egressCapacityMbps) !== undefined
            ? `of ${formatMbps(live.egressCapacityMbps)} capacity`
            : undefined,
      },
      {
        id: "liveBroadcasters",
        label: "Broadcasting accounts",
        value: formatNumber(live.activeBroadcasters),
        title: `Distinct accounts with a live stream on the public clusters now. ${PLATFORM_ACCOUNTS_NOTE}`,
      },
      {
        id: "nodes",
        label: "Healthy nodes",
        value: ratio(live.nodesHealthy, live.nodesTotal),
        title: "Nodes with a heartbeat in the last five minutes, of all public nodes",
      },
      { id: "clusters", label: "Clusters", value: formatNumber(live.clusters) },
      {
        id: "orchestrators",
        label: "Livepeer orchestrators",
        value: formatNumber(live.livepeerOrchestratorsActive),
        note: value(live.livepeerOrchestratorsActive) === undefined ? undefined : "active",
      },
    ],
    totals: [
      {
        id: "uniqueViewers",
        label: "Unique viewers",
        value:
          value(totals.uniqueViewers) === undefined
            ? UNAVAILABLE
            : `≈ ${formatNumber(totals.uniqueViewers)}`,
        note: value(totals.uniqueViewers) === undefined ? undefined : "approximate",
        title: "Approximate number of distinct viewers on the public clusters in the period",
      },
      {
        id: "activeBroadcasters",
        label: "Active broadcasters",
        value: formatNumber(totals.activeBroadcasters),
        title: `Distinct accounts that streamed live or had media processed (recordings, clips, uploads, transcoding) on the public clusters in the period. ${PLATFORM_ACCOUNTS_NOTE}`,
      },
      {
        id: "activeAccounts",
        label: "Active accounts",
        value: formatNumber(totals.activeAccounts),
        title: `Distinct accounts that broadcast, whose streams were watched on the public clusters, or that called the API in the period. API calls count for any account, wherever its media runs. ${PLATFORM_ACCOUNTS_NOTE}`,
      },
      { id: "viewerHours", label: "Viewer hours", value: formatHours(totals.viewerHours) },
      {
        id: "peakViewers",
        label: "Peak viewers",
        value: formatNumber(totals.peakViewers),
        note:
          value(totals.peakViewers) === undefined && summary?.window.name === "LAST_90D"
            ? "kept for 30 days"
            : undefined,
        title: "Most distinct playback sessions in any five-minute window",
      },
      {
        id: "egressBytes",
        label: "Delivered",
        value: formatBytes(totals.egressBytes),
        title: "Playback and restream delivery",
      },
      { id: "streamHours", label: "Stream hours", value: formatHours(totals.streamHours) },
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
          value(totals.storage?.hotBytes) === undefined &&
          value(totals.storage?.coldBytes) === undefined
            ? UNAVAILABLE
            : `Hot ${formatBytes(totals.storage?.hotBytes)}`,
        note:
          value(totals.storage?.hotBytes) === undefined &&
          value(totals.storage?.coldBytes) === undefined
            ? undefined
            : `Cold ${formatBytes(totals.storage?.coldBytes)}`,
        title:
          "Resident bytes on node disks (hot) and in object storage (cold); a synced item is in both",
      },
    ],
  };
}
