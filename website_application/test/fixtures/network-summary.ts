import type { NetworkSummary } from "../../../packages/map-core/network-summary";

// summaryFixture is a complete /v1/network/summary response: every field the Go response type can carry is
// present, which network-summary-shape.test.ts checks against the shape the Go handler test pins.
const now = Date.now();
const iso = (offset: number) => new Date(now - offset * 3600000).toISOString();

export function summaryFixture(): NetworkSummary {
  return {
    generated_at: iso(0),
    window: { name: "24h", start: iso(24), end: iso(0), interval: "1h" },
    live: {
      streams: 0,
      viewers: 12,
      ingress_mbps: 4.5,
      egress_mbps: 40,
      egress_capacity_mbps: 1000,
      nodes_healthy: 3,
      nodes_total: 4,
      clusters: 2,
      livepeer_orchestrators_active: 7,
    },
    totals: {
      viewer_hours: 10,
      unique_viewers: 40,
      egress_bytes: 2e9,
      stream_hours: 3,
      peak_viewers: 20,
      transcode_seconds: { livepeer: 3600, local: 7200 },
      transcode_seconds_by_codec: { h264: 10000, hevc: 800, av1: 0, vp9: 0 },
      storage: { hot_bytes: 4e10, cold_bytes: 9e10 },
      artifacts: {
        vod: { count: 12, bytes: 4e10 },
        clip: { count: 30, bytes: 2e9 },
        dvr: { count: 4, bytes: 9e10 },
      },
    },
    regions: [
      {
        region: "eu",
        cluster_ids: ["media-eu-1"],
        live: { streams: 0, viewers: 12, ingress_mbps: 4.5, egress_mbps: 40 },
        totals: { viewer_hours: 10, egress_bytes: 2e9, stream_hours: 3, transcode_seconds: 10800 },
      },
    ],
    clusters: [
      {
        cluster_id: "media-eu-1",
        region: "eu",
        live: { streams: 0, viewers: 12, ingress_mbps: 4.5, egress_mbps: 40 },
        totals: { viewer_hours: 10, egress_bytes: 2e9, stream_hours: 3, transcode_seconds: 10800 },
      },
    ],
    series: [
      { ts: iso(3), viewer_hours: 4, peak_viewers: 8, egress_bytes: 1e9, stream_hours: 1 },
      {
        ts: iso(1),
        viewer_hours: 6,
        peak_viewers: 20,
        egress_bytes: 1e9,
        stream_hours: 2,
        transcode_seconds_livepeer: 3600,
        transcode_seconds_local: 7200,
        storage_hot_bytes: 4e10,
        storage_cold_bytes: 9e10,
      },
    ],
    countries: [
      { country_code: "NL", viewer_hours: 8, egress_bytes: 1e9 },
      { country_code: "ZZ", viewer_hours: 2, egress_bytes: 1e8 },
    ],
  };
}
