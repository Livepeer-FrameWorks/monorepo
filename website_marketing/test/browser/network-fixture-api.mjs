// Synthetic network API for the browser layout fixtures. It answers the GraphQL queries the network explorer sends
// (networkStatus, orchestratorVantages, networkSummary and livepeerNetwork) with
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

function livepeer(variables) {
  const now = Date.now();
  const end = variables.end || iso(now);
  const start = variables.start || iso(now - 24 * HOUR);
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
                  totalStake: String(BigInt(1000000 + i * 250000) * 10n ** 18n),
                  rewardCutPpm: 40000 + i * 10000,
                  feeSharePpm: 500000,
                  lastRewardRound: 4432 - i,
                  currentRound: 4432,
                  block: 531447552,
                },
              }
            : {}),
        },
        authority: `worker-${j + 1}.${slug(place)}.fixture-orchestrator.example:8935`,
        ip: `192.0.2.${i * 2 + j + 1}`,
        status,
        location: loc(place),
        lastCheck: iso(now - 45000),
        lastSuccess: iso(now - (status === "up" ? 60000 : 2 * HOUR)),
        cadenceSeconds: 300,
        price: {
          numerator: String(110 + i * 30),
          denominator: "1",
          currency: "wei",
          unit: "pixel",
          observedAt: iso(now - 90000),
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
      lastSeen: iso(now - 20000),
      collectionStatus: "reporting",
    },
    {
      id: `fixture-prober-${i}`,
      kind: "prober",
      region: place[4],
      location: { ...loc(place), longitude: place[3] + 0.7 },
      lastSeen: iso(now - 30000),
      collectionStatus: "reporting",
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
        resourceId: endpoint.resource.id,
        ip: endpoint.ip,
        region: site[4],
        profileKey: "720p",
        samples: 120,
        qualifiedSamples: 120,
        successes: 120 - failures,
        failures,
        p50Ms: Math.round(latency),
        p95Ms: Math.round(latency * 1.6),
        p99Ms: Math.round(latency * 2),
        durationSamples: 120,
        p95DurationRatio: 0.2,
        retries: failures,
        fallbacks: 0,
        deadlineMisses: 0,
      };
      summaries.push(base, { ...base, kind: "attempt" }, { ...base, kind: "discovery" });
      for (let t = 5; t >= 0; t--) {
        const bucket = iso(now - t * 4 * HOUR);
        cohorts.push({
          ...base,
          bucket,
          samples: 20,
          qualifiedSamples: 20,
          successes: 20,
          failures: 0,
        });
        observations.push({
          timestamp: bucket,
          kind: "discovery",
          region: site[4],
          resourceId: endpoint.resource.id,
          uri: endpoint.resource.uri,
          ip: endpoint.ip,
          success: endpoint.status !== "unavailable" || t > 0,
          qualifying: true,
          cadenceSeconds: 3600,
        });
      }
      const accepted = 120 - failures;
      work.push({
        resourceId: endpoint.resource.id,
        ip: endpoint.ip,
        region: site[4],
        profileKey: "720p",
        accountedAttempts: 120,
        unaccountedSamples: 0,
        dispatchedAttempts: 120,
        dispatchedSourceMs: "720000",
        returnedAttempts: accepted,
        returnedPixels: String(accepted * 5529600),
        acceptedSegments: accepted,
        acceptedSourceMs: String(accepted * 6000),
        acceptedPixels: String(accepted * 5529600),
        acceptedRenditionMs: String(accepted * 18000),
        serviceChargeSamples: 120,
        serviceCharge: wei(accepted * 640000000),
        ticketCreditSamples: 120,
        ticketCreditSent: wei(accepted * 620000000),
        ticketsSent: String(accepted),
        dispatchedDurationSamples: 120,
        acceptedDurationSamples: accepted,
        acceptedOutputSamples: accepted,
      });
    }
  }
  const resourceSummaries = resources.map((resource, i) => ({
    ...summaries.find((s) => s.resourceId === resource.id && s.kind === "segment"),
    ip: "",
    region: "",
    p95Ms: 150 + i * 20,
  }));
  return {
    historyStatus: "AVAILABLE",
    inventory: { generatedAt: iso(now), resources, endpoints, observers },
    history: {
      generatedAt: iso(now),
      start,
      end,
      intervalSeconds: 3600,
      cohorts,
      summaries,
      resourceSummaries: resourceSummaries,
      observations,
      truncated: false,
      rolledUp: false,
      work: {
        scope: "frameworks-gateways",
        start,
        end,
        intervalSeconds: 0,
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

function summary(variables) {
  const hoursByWindow = { LAST_24H: 24, LAST_7D: 168, LAST_30D: 720, LAST_90D: 2160 };
  const name = variables.window in hoursByWindow ? variables.window : "LAST_24H";
  const hours = hoursByWindow[name];
  const step = name === "LAST_90D" ? 24 * HOUR : HOUR;
  const end = Math.floor(Date.now() / step) * step;
  const start = end - hours * HOUR;
  const series = [];
  for (let t = start, i = 0; t < end; t += step, i++) {
    // Every seventeenth interval is missing, as a gap in collection would be.
    if (i % 17 === 5) continue;
    const wave = 1 + Math.sin(i / 3);
    series.push({
      ts: iso(t),
      viewerHours: 20 * wave + 4,
      ...(name === "LAST_90D" ? {} : { peakViewers: Math.round(30 * wave + 6) }),
      egressBytes: Math.round(4e9 * wave + 1e8),
      streamHours: 3 + wave,
      transcodeSecondsLivepeer: 1800 * wave,
      transcodeSecondsLocal: 3600 + 900 * wave,
      storageHotBytes: 4e10 + i * 1e8,
      storageColdBytes: 9e10 + i * 3e8,
      activeBroadcasters: Math.round(6 * wave + 2),
    });
  }
  const sum = (key) => series.reduce((n, p) => n + (p[key] ?? 0), 0);
  const area = (viewers, egress) => ({
    live: { streams: 2, viewers, ingressMbps: 6.5, egressMbps: egress },
    totals: { viewerHours: 120, egressBytes: 2e10, streamHours: 20, transcodeSeconds: 36000 },
  });
  return {
    generatedAt: iso(Date.now()),
    window: { name, start: iso(start), end: iso(end), interval: name === "LAST_90D" ? "1d" : "1h" },
    live: {
      streams: 6,
      viewers: 84,
      ingressMbps: 25,
      egressMbps: 310,
      egressCapacityMbps: 20000,
      nodesHealthy: 7,
      nodesTotal: 8,
      clusters: clusters.length,
      livepeerOrchestratorsActive: places.length,
      activeBroadcasters: 4,
    },
    totals: {
      viewerHours: sum("viewerHours"),
      uniqueViewers: 1240,
      activeBroadcasters: 31,
      activeAccounts: 58,
      egressBytes: sum("egressBytes"),
      streamHours: sum("streamHours"),
      ...(name === "LAST_90D"
        ? {}
        : { peakViewers: Math.max(...series.map((p) => p.peakViewers)) }),
      transcodeSeconds: {
        livepeer: sum("transcodeSecondsLivepeer"),
        local: sum("transcodeSecondsLocal"),
      },
      transcodeSecondsByCodec: { h264: 100000, hevc: 2000, av1: 0, vp9: 0 },
      storage: { hotBytes: 4.6e10, coldBytes: 1.1e11 },
      artifacts: {
        vod: { count: 12, bytes: 4e10 },
        clip: { count: 30, bytes: 2e9 },
        dvr: { count: 4, bytes: 9e10 },
      },
    },
    regions: [
      { region: "eu", clusterIds: ["fixture-eu-1", "fixture-eu-2"], ...area(60, 220) },
      { region: "us", clusterIds: ["fixture-us-1"], ...area(24, 90) },
    ],
    clusters: clusters.map(([id, , region], i) => ({
      clusterId: id,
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
      countryCode: code,
      viewerHours: hours,
      egressBytes: hours * 1e8,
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
export function startNetworkFixtureAPI({ requireExplorerFields = false } = {}) {
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://fixture");
    res.setHeader("Content-Type", "application/json");
    res.setHeader("Cache-Control", "no-store");
    res.setHeader("X-Fixture-Data", "synthetic");
    const send = (body, status = 200) => {
      res.statusCode = status;
      res.end(JSON.stringify(body));
    };
    if (url.pathname === "/graphql" && req.method === "POST") {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const request = JSON.parse(Buffer.concat(chunks).toString());
      const body = request.query ?? "";
      const variables = request.variables ?? {};
      if (body.includes("orchestratorVantages"))
        return send({ data: { orchestratorVantages: vantages() } });
      if (body.includes("networkStatus")) return send({ data: { networkStatus: networkStatus() } });
      if (body.includes("networkSummary")) {
        if (requireExplorerFields && !/\bartifacts\s*\{/.test(body))
          return send({ errors: [{ message: "Explorer query must request artifact totals" }] });
        return send({ data: { networkSummary: summary(variables) } });
      }
      if (body.includes("livepeerNetwork")) {
        if (requireExplorerFields && !/\bresource\s*\{/.test(body))
          return send({
            errors: [{ message: "Explorer query must request each worker's resource" }],
          });
        return send({ data: { livepeerNetwork: livepeer(variables) } });
      }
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
