import type { NetworkSummary } from "../../../packages/map-core/network-summary";

// summaryFixture is a complete networkSummary result: every field GetNetworkSummary selects is present, which
// network-summary-shape.test.ts checks against the shape the Go GraphQL test pins.
const now = Date.now();
const iso = (offset: number) => new Date(now - offset * 3600000).toISOString();

export function summaryFixture(): NetworkSummary {
  return {
    generatedAt: iso(0),
    window: { name: "LAST_24H", start: iso(24), end: iso(0), interval: "1h" },
    live: {
      streams: 0,
      viewers: 12,
      ingressMbps: 4.5,
      egressMbps: 40,
      egressCapacityMbps: 1000,
      nodesHealthy: 3,
      nodesTotal: 4,
      clusters: 2,
      livepeerOrchestratorsActive: 7,
      activeBroadcasters: 2,
    },
    totals: {
      viewerHours: 10,
      uniqueViewers: 40,
      activeBroadcasters: 5,
      activeAccounts: 9,
      egressBytes: 2e9,
      streamHours: 3,
      peakViewers: 20,
      transcodeSeconds: { livepeer: 3600, local: 7200 },
      transcodeSecondsByCodec: { h264: 10000, hevc: 800, av1: 0, vp9: 0 },
      storage: { hotBytes: 4e10, coldBytes: 9e10 },
      artifacts: {
        vod: { count: 12, bytes: 4e10 },
        clip: { count: 30, bytes: 2e9 },
        dvr: { count: 4, bytes: 9e10 },
      },
    },
    regions: [
      {
        region: "eu",
        clusterIds: ["media-eu-1"],
        live: { streams: 0, viewers: 12, ingressMbps: 4.5, egressMbps: 40 },
        totals: { viewerHours: 10, egressBytes: 2e9, streamHours: 3, transcodeSeconds: 10800 },
      },
    ],
    clusters: [
      {
        clusterId: "media-eu-1",
        region: "eu",
        live: { streams: 0, viewers: 12, ingressMbps: 4.5, egressMbps: 40 },
        totals: { viewerHours: 10, egressBytes: 2e9, streamHours: 3, transcodeSeconds: 10800 },
      },
    ],
    series: [
      {
        ts: iso(3),
        viewerHours: 4,
        peakViewers: 8,
        egressBytes: 1e9,
        streamHours: 1,
        activeBroadcasters: 3,
      },
      {
        ts: iso(1),
        viewerHours: 6,
        peakViewers: 20,
        egressBytes: 1e9,
        streamHours: 2,
        transcodeSecondsLivepeer: 3600,
        transcodeSecondsLocal: 7200,
        storageHotBytes: 4e10,
        storageColdBytes: 9e10,
        activeBroadcasters: 4,
      },
    ],
    countries: [
      { countryCode: "NL", viewerHours: 8, egressBytes: 1e9 },
      { countryCode: "ZZ", viewerHours: 2, egressBytes: 1e8 },
    ],
  };
}
