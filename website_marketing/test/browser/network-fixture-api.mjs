// Synthetic network API for the browser layout fixtures. It answers the routes the network explorer reads
// (/v1/network/livepeer, /v1/network/summary and the networkStatus / orchestratorVantages GraphQL queries) with
// contract-shaped data that is generated relative to the current time, so the explorer renders its full layout
// without a backend. Nothing here describes the real network: every name is a fixture name, the addresses are
// documentation ranges (192.0.2.0/24) and every response carries X-Fixture-Data: synthetic.

import http from "node:http";

const places = [
  ["Amsterdam", "NL", 52.37, 4.9, "eu-west"],
  ["Frankfurt", "DE", 50.11, 8.68, "eu-central"],
  ["London", "GB", 51.51, -0.13, "eu-west"],
  ["New York", "US", 40.71, -74.01, "us-east"],
  ["Los Angeles", "US", 34.05, -118.24, "us-west"],
  ["Singapore", "SG", 1.35, 103.82, "ap-southeast"],
];
const HOUR = 3600000;
const iso = (ms) => new Date(ms).toISOString();
const slug = (place) => place[0].toLowerCase().replaceAll(" ", "-");
const loc = (place) => ({
  known: true,
  city: place[0],
  country: place[1],
  latitude: place[2],
  longitude: place[3],
  source: "fixture",
});
const wei = (value) => ({
  numerator: String(value),
  denominator: "1",
  currency: "ETH",
  unit: "wei",
});

function livepeer(url) {
  const now = Date.now();
  const end = url.searchParams.get("end") || iso(now);
  const start = url.searchParams.get("start") || iso(now - 24 * HOUR);
  const endpoints = places.flatMap((place, i) =>
    [0, 1].map((j) => {
      const status = i === 4 && j === 1 ? "unavailable" : "up";
      return {
        id: `fixture-worker-${i}-${j}`,
        resource: {
          id: "0x" + (i + 1).toString(16).padStart(40, "0"),
          uri: `https://${slug(place)}.fixture-orchestrator.example:8935`,
          active: true,
          // Every other orchestrator has chain economics; the rest stay unknown.
          ...(i % 2 === 0
            ? {
                economics: {
                  total_stake: String(BigInt(1000000 + i * 250000) * 10n ** 18n),
                  reward_cut_ppm: 40000 + i * 10000,
                  fee_share_ppm: 500000,
                  last_reward_round: 4432 - i,
                  current_round: 4432,
                  block: 531447552,
                },
              }
            : {}),
        },
        authority: `worker-${j + 1}.${slug(place)}.fixture-orchestrator.example:8935`,
        ip: `192.0.2.${i * 2 + j + 1}`,
        status,
        location: loc(place),
        last_check: iso(now - 45000),
        last_success: iso(now - (status === "up" ? 60000 : 2 * HOUR)),
        cadence_seconds: 300,
        price: {
          numerator: String(110 + i * 30),
          denominator: "1",
          currency: "wei",
          unit: "pixel",
          observed_at: iso(now - 90000),
        },
      };
    })
  );
  const resources = [...new Map(endpoints.map((e) => [e.resource.id, e.resource])).values()];
  const sites = [places[0], places[3], places[5]];
  const observers = sites.flatMap((place, i) => [
    {
      id: `fixture-gateway-${i}`,
      kind: "gateway",
      region: place[4],
      location: { ...loc(place), latitude: place[2] + 0.6 },
      last_seen: iso(now - 20000),
      collection_status: "reporting",
    },
    {
      id: `fixture-prober-${i}`,
      kind: "prober",
      region: place[4],
      location: { ...loc(place), longitude: place[3] + 0.7 },
      last_seen: iso(now - 30000),
      collection_status: "reporting",
    },
  ]);
  const summaries = [];
  const cohorts = [];
  const observations = [];
  const work = [];
  for (const [index, endpoint] of endpoints.entries()) {
    for (const site of sites) {
      const latency = 80 + Math.abs(endpoint.location.longitude - site[3]) + (index % 3) * 20;
      const failures = endpoint.status === "unavailable" ? 12 : 0;
      const base = {
        bucket: end,
        kind: "segment",
        resource_id: endpoint.resource.id,
        ip: endpoint.ip,
        region: site[4],
        profile_key: "720p",
        samples: 120,
        qualified_samples: 120,
        successes: 120 - failures,
        failures,
        p50_ms: Math.round(latency),
        p95_ms: Math.round(latency * 1.6),
        p99_ms: Math.round(latency * 2),
        duration_samples: 120,
        p95_duration_ratio: 0.2,
        retries: failures,
        fallbacks: 0,
        deadline_misses: 0,
      };
      summaries.push(base, { ...base, kind: "attempt" }, { ...base, kind: "discovery" });
      for (let t = 5; t >= 0; t--) {
        const bucket = iso(now - t * 4 * HOUR);
        cohorts.push({
          ...base,
          bucket,
          samples: 20,
          qualified_samples: 20,
          successes: 20,
          failures: 0,
        });
        observations.push({
          timestamp: bucket,
          kind: "discovery",
          region: site[4],
          resource_id: endpoint.resource.id,
          uri: endpoint.resource.uri,
          ip: endpoint.ip,
          success: endpoint.status !== "unavailable" || t > 0,
          qualifying: true,
          cadence_seconds: 3600,
        });
      }
      const accepted = 120 - failures;
      work.push({
        resource_id: endpoint.resource.id,
        ip: endpoint.ip,
        region: site[4],
        profile_key: "720p",
        accounted_attempts: 120,
        unaccounted_samples: 0,
        dispatched_attempts: 120,
        dispatched_source_ms: "720000",
        returned_attempts: accepted,
        returned_pixels: String(accepted * 5529600),
        accepted_segments: accepted,
        accepted_source_ms: String(accepted * 6000),
        accepted_pixels: String(accepted * 5529600),
        accepted_rendition_ms: String(accepted * 18000),
        service_charge_samples: 120,
        service_charge: wei(accepted * 640000000),
        ticket_credit_samples: 120,
        ticket_credit_sent: wei(accepted * 620000000),
        tickets_sent: String(accepted),
        dispatched_duration_samples: 120,
        accepted_duration_samples: accepted,
        accepted_output_samples: accepted,
      });
    }
  }
  const resourceSummaries = resources.map((resource, i) => ({
    ...summaries.find((s) => s.resource_id === resource.id && s.kind === "segment"),
    ip: "",
    region: "",
    p95_ms: 150 + i * 20,
  }));
  return {
    history_status: "available",
    inventory: { generated_at: iso(now), resources, endpoints, observers },
    history: {
      generated_at: iso(now),
      start,
      end,
      interval_seconds: 3600,
      cohorts,
      summaries,
      resource_summaries: resourceSummaries,
      observations,
      truncated: false,
      rolled_up: false,
      work: {
        scope: "frameworks-gateways",
        start,
        end,
        interval_seconds: 0,
        summaries: work,
        truncated: false,
      },
    },
  };
}

const clusters = [
  ["fixture-eu-1", "Fixture EU 1", "eu", places[0]],
  ["fixture-eu-2", "Fixture EU 2", "eu", places[1]],
  ["fixture-us-1", "Fixture US 1", "us", places[3]],
  ["fixture-ap-1", "Fixture AP 1", "ap", places[5]],
];

function summary(url) {
  const name = ["24h", "7d", "30d", "90d"].includes(url.searchParams.get("window"))
    ? url.searchParams.get("window")
    : "24h";
  const hours = { "24h": 24, "7d": 168, "30d": 720, "90d": 2160 }[name];
  const step = name === "90d" ? 24 * HOUR : HOUR;
  const end = Math.floor(Date.now() / step) * step;
  const start = end - hours * HOUR;
  const series = [];
  for (let t = start, i = 0; t < end; t += step, i++) {
    // Every seventeenth interval is missing, as a gap in collection would be.
    if (i % 17 === 5) continue;
    const wave = 1 + Math.sin(i / 3);
    series.push({
      ts: iso(t),
      viewer_hours: 20 * wave + 4,
      ...(name === "90d" ? {} : { peak_viewers: Math.round(30 * wave + 6) }),
      egress_bytes: Math.round(4e9 * wave + 1e8),
      stream_hours: 3 + wave,
      transcode_seconds_livepeer: 1800 * wave,
      transcode_seconds_local: 3600 + 900 * wave,
      storage_hot_bytes: 4e10 + i * 1e8,
      storage_cold_bytes: 9e10 + i * 3e8,
    });
  }
  const sum = (key) => series.reduce((n, p) => n + (p[key] ?? 0), 0);
  const area = (viewers, egress) => ({
    live: { streams: 2, viewers, ingress_mbps: 6.5, egress_mbps: egress },
    totals: { viewer_hours: 120, egress_bytes: 2e10, stream_hours: 20, transcode_seconds: 36000 },
  });
  return {
    generated_at: iso(Date.now()),
    window: { name, start: iso(start), end: iso(end), interval: name === "90d" ? "1d" : "1h" },
    live: {
      streams: 6,
      viewers: 84,
      ingress_mbps: 25,
      egress_mbps: 310,
      egress_capacity_mbps: 20000,
      nodes_healthy: 7,
      nodes_total: 8,
      clusters: clusters.length,
      livepeer_orchestrators_active: places.length,
    },
    totals: {
      viewer_hours: sum("viewer_hours"),
      unique_viewers: 1240,
      egress_bytes: sum("egress_bytes"),
      stream_hours: sum("stream_hours"),
      ...(name === "90d" ? {} : { peak_viewers: Math.max(...series.map((p) => p.peak_viewers)) }),
      transcode_seconds: {
        livepeer: sum("transcode_seconds_livepeer"),
        local: sum("transcode_seconds_local"),
      },
      transcode_seconds_by_codec: { h264: 100000, hevc: 2000, av1: 0, vp9: 0 },
      storage: { hot_bytes: 4.6e10, cold_bytes: 1.1e11 },
      artifacts: {
        vod: { count: 12, bytes: 4e10 },
        clip: { count: 30, bytes: 2e9 },
        dvr: { count: 4, bytes: 9e10 },
      },
    },
    regions: [
      { region: "eu", cluster_ids: ["fixture-eu-1", "fixture-eu-2"], ...area(60, 220) },
      { region: "us", cluster_ids: ["fixture-us-1"], ...area(24, 90) },
    ],
    clusters: clusters.map(([id, , region], i) => ({
      cluster_id: id,
      region,
      ...area(40 - i * 10, 120 - i * 25),
    })),
    series,
    countries: [
      ["NL", 40],
      ["DE", 22],
      ["US", 18],
      ["GB", 9],
      ["ZZ", 6],
    ].map(([code, hours]) => ({
      country_code: code,
      viewer_hours: hours,
      egress_bytes: hours * 1e8,
    })),
  };
}

function networkStatus() {
  return {
    clusters: clusters.map(([clusterId, name, region, place], i) => ({
      clusterId,
      name,
      region,
      latitude: place[2],
      longitude: place[3],
      nodeCount: 2,
      healthyNodeCount: i === 3 ? 1 : 2,
      peerCount: clusters.length - 1,
      status: i === 3 ? "degraded" : "healthy",
      clusterType: "media",
      shortDescription: `${place[0]} fixture cluster`,
      currentStreams: 2,
      currentViewers: 40 - i * 10,
      egressMbps: 120 - i * 25,
      egressCapacityMbps: 5000,
      ingressMbps: 6.5,
      services: ["foghorn", "helmsman"],
    })),
    peerConnections: clusters.slice(1).map(([id]) => ({
      sourceCluster: clusters[0][0],
      targetCluster: id,
      connected: true,
      connectionType: "peering",
    })),
    nodes: clusters.flatMap(([clusterId, , , place], i) =>
      [0, 1].map((j) => ({
        nodeId: `${clusterId}-node-${j + 1}`,
        name: `${clusterId}-edge-${j + 1}`,
        nodeType: "edge",
        latitude: place[2] + j * 0.3,
        longitude: place[3] + j * 0.4,
        status: i === 3 && j === 1 ? "unhealthy" : "healthy",
        clusterId,
      }))
    ),
    totalNodes: 8,
    healthyNodes: 7,
    updatedAt: iso(Date.now()),
  };
}

function vantages() {
  return places.map((place, i) => ({
    orchAddr: "0x" + (i + 1).toString(16).padStart(40, "0"),
    resolvedIp: `192.0.2.${i * 2 + 1}`,
    gatewayId: "fixture-gateway-0",
    gatewayRegion: "eu-west",
    latitude: place[2],
    longitude: place[3],
    city: place[0],
    countryCode: place[1],
    geoSource: "fixture",
    latestLatencyMs: 80 + i * 10,
    score: 1,
    dialedRecently: true,
  }));
}

// startNetworkFixtureAPI listens on a free loopback port and resolves to its origin and a close function.
export function startNetworkFixtureAPI() {
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://fixture");
    res.setHeader("Content-Type", "application/json");
    res.setHeader("Cache-Control", "no-store");
    res.setHeader("X-Fixture-Data", "synthetic");
    const send = (body, status = 200) => {
      res.statusCode = status;
      res.end(JSON.stringify(body));
    };
    if (url.pathname === "/v1/network/livepeer") return send(livepeer(url));
    if (url.pathname === "/v1/network/summary") return send(summary(url));
    if (url.pathname === "/graphql" && req.method === "POST") {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const body = Buffer.concat(chunks).toString();
      if (body.includes("orchestratorVantages"))
        return send({ data: { orchestratorVantages: vantages() } });
      if (body.includes("networkStatus")) return send({ data: { networkStatus: networkStatus() } });
      return send({ errors: [{ message: "Query not served by the network fixture" }] });
    }
    return send({ error: "Route not served by the network fixture" }, 404);
  });
  return new Promise((resolve, reject) => {
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () =>
      resolve({
        origin: `http://127.0.0.1:${server.address().port}`,
        close: () => new Promise((done) => server.close(done)),
      })
    );
  });
}
