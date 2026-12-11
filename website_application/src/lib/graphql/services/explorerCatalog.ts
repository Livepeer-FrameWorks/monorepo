import type { Template } from "./explorer";
import {
  DEMO_CLUSTER_GLOBAL_ID,
  DEMO_DVR_HASH,
  DEMO_PLAYBACK_ID,
  DEMO_SESSION_ID,
  DEMO_STREAM_GLOBAL_ID,
  DEMO_STREAM_RAW_ID,
} from "./demoDefaults";

export type ExplorerExample = {
  id: string;
  title: string;
  description: string;
  operationType: "query" | "mutation" | "subscription";
  templatePath?: string;
  query?: string;
  variables?: Record<string, unknown>;
  tags?: string[];
  expectedPayload?: string;
};

export type ExplorerSection = {
  id: string;
  title: string;
  description: string;
  examples: ExplorerExample[];
};

export type ResolvedExplorerExample = ExplorerExample & {
  template?: Template;
};

export type ResolvedExplorerSection = {
  id: string;
  title: string;
  description: string;
  examples: ResolvedExplorerExample[];
};

export const EXPLORER_CATALOG: ExplorerSection[] = [
  {
    id: "node-capacity",
    title: "Node Capacity",
    description:
      "Read operator-owned directional budgets, defaults, and the revision applied by the edge.",
    examples: [
      {
        id: "node-capacity-read",
        title: "Read Node Capacity",
        description:
          "Use an owned node's Relay ID. Default budgets are 1 Gbit/s; null appliedRevision means the edge has not reported application.",
        operationType: "query",
        templatePath: "operations/queries/GetInfrastructureNode.gql",
        tags: ["infrastructure", "capacity"],
      },
      {
        id: "node-capacity-write",
        title: "Set Node Capacity",
        description:
          "Requires infrastructure:write. Pass the current revision and budgets in whole bytes/s; null restores the default for that direction.",
        operationType: "mutation",
        templatePath: "operations/mutations/SetNodeCapacity.gql",
        variables: {
          input: {
            nodeId: "edge-node-1",
            expectedRevision: 0,
            egressBudgetBytesPerSec: null,
            ingressBudgetBytesPerSec: null,
          },
        },
        tags: ["infrastructure", "capacity"],
      },
    ],
  },
  {
    id: "media-placement",
    title: "Media Placement",
    description:
      "Read policies and try hypothetical routing. Enable Demo for simulated capacity; reviews never save changes.",
    examples: [
      {
        id: "placement-policy",
        title: "Account Placement Policy",
        description:
          "Inspect requested rules, permissions, and rollout separately from confirmed enforcement.",
        operationType: "query",
        templatePath: "operations/queries/GetMediaPlacementPolicy.gql",
        variables: { scope: { kind: "TENANT" } },
        tags: ["placement", "policy"],
      },
      {
        id: "placement-options",
        title: "Available Placement Options",
        description:
          "Search selector targets. Demo targets are synthetic and do not grant real access.",
        operationType: "query",
        templatePath: "operations/queries/GetMediaPlacementOptions.gql",
        variables: { scope: { kind: "TENANT" }, first: 20 },
        tags: ["placement", "infrastructure"],
      },
      {
        id: "placement-us-viewer",
        title: "US Viewer, EU Publisher",
        description:
          "Preview a viewer in San Francisco. Demo uses a simulated EU publisher and evaluates the source pull.",
        operationType: "query",
        templatePath: "operations/queries/PreviewMediaPlacement.gql",
        variables: {
          input: {
            scope: { kind: "TENANT" },
            verb: "SERVE",
            streamId: DEMO_STREAM_RAW_ID,
            protocol: "hls",
            coordinates: { latitude: 37.77, longitude: -122.42 },
          },
        },
        tags: ["placement", "playback", "geo"],
      },
      {
        id: "placement-selfhosted-geographic-hole",
        title: "My Clusters First, Except Geo Holes",
        description:
          "Try a draft preference without saving: prefer owned capacity unless another pool improves a geographic hole by at least 500 km.",
        operationType: "query",
        templatePath: "operations/queries/PreviewMediaPlacement.gql",
        variables: {
          input: {
            scope: { kind: "TENANT" },
            verb: "SERVE",
            expectedRevision: "0",
            expectedParentRevision: "0",
            coordinates: { latitude: 37.77, longitude: -122.42 },
            draftUpdate: {
              verb: "SERVE",
              kind: "SET",
              rules: {
                schemaVersion: 1,
                constraints: {},
                preferences: {
                  groups: [
                    {
                      id: "my-clusters",
                      match: { classes: ["TENANT_PRIVATE"] },
                      spillover: "GEO_HOLE",
                      geoHoleDistanceKm: 2500,
                      minImprovementKm: 500,
                    },
                    { id: "fallback", match: {} },
                  ],
                },
              },
            },
          },
        },
        tags: ["placement", "policy", "geo"],
      },
      {
        id: "placement-review-no-official",
        title: "Review Never Official",
        description:
          "Inspect the exact rule differences and warnings. Demo reviews are simulated and cannot be applied.",
        operationType: "query",
        templatePath: "operations/queries/ReviewMediaPlacementChange.gql",
        variables: {
          input: {
            scope: { kind: "TENANT" },
            expectedRevision: "0",
            expectedParentRevision: "0",
            updates: [
              {
                verb: "SERVE",
                kind: "SET",
                rules: {
                  schemaVersion: 1,
                  constraints: { deny: [{ classes: ["PLATFORM_OFFICIAL"] }] },
                },
              },
            ],
          },
        },
        tags: ["placement", "policy"],
      },
    ],
  },
  {
    id: "streams-playback",
    title: "Streams & Playback",
    description: "Core stream objects, playback routing, credentials, and restream targets.",
    examples: [
      {
        id: "streams-list",
        title: "List Streams",
        description: "Paginated streams with live status metrics.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamsConnection.gql",
        tags: ["core", "stream"],
      },
      {
        id: "stream-detail",
        title: "Stream Detail",
        description: "One stream with metrics and current analytics summary.",
        operationType: "query",
        templatePath: "operations/queries/GetStream.gql",
        variables: {
          id: DEMO_STREAM_GLOBAL_ID,
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "stream"],
      },
      {
        id: "resolve-viewer-endpoint",
        title: "Resolve Viewer Endpoint",
        description: "Resolve playback endpoints for a given content ID.",
        operationType: "query",
        templatePath: "operations/queries/ResolveViewerEndpoint.gql",
        variables: {
          contentId: DEMO_PLAYBACK_ID,
        },
        tags: ["core", "developer", "playback"],
      },

      {
        id: "push-targets",
        title: "Push Targets",
        description: "Restreaming destinations configured on a stream.",
        operationType: "query",
        templatePath: "operations/queries/GetPushTargets.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "stream", "multistream"],
      },
      {
        id: "streaming-config",
        title: "Streaming Config",
        description: "Tenant ingest/playback configuration.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamingConfig.gql",
        tags: ["advanced", "stream"],
      },
    ],
  },
  {
    id: "analytics-overview",
    title: "Analytics Overview",
    description: "Top-level rollups, stream summaries, and billing usage surfaces.",
    examples: [
      {
        id: "platform-overview",
        title: "Platform Overview",
        description: "High-level totals + daily stats.",
        operationType: "query",
        templatePath: "operations/queries/GetPlatformOverview.gql",
        tags: ["core", "analytics"],
      },
      {
        id: "usage-records",
        title: "Usage Records",
        description: "Billing usage line items by time range.",
        operationType: "query",
        templatePath: "operations/queries/GetUsageRecords.gql",
        tags: ["core", "analytics", "billing"],
      },
      {
        id: "stream-analytics-summary",
        title: "Stream Analytics Summary",
        description: "Per-stream range summary with hourly and daily breakdowns.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamAnalyticsSummary.gql",
        variables: {
          id: DEMO_STREAM_GLOBAL_ID,
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "analytics", "stream"],
      },
      {
        id: "viewer-hours-hourly",
        title: "Viewer Hours (Hourly)",
        description: "Hourly viewer hours across streams.",
        operationType: "query",
        templatePath: "operations/queries/GetViewerHoursHourly.gql",
        tags: ["advanced", "analytics"],
      },
      {
        id: "geographic-distribution",
        title: "Geographic Distribution",
        description: "Top countries and cities for recent viewers.",
        operationType: "query",
        templatePath: "operations/queries/GetGeographicDistribution.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "analytics", "audience"],
      },
      {
        id: "storage-usage",
        title: "Storage Usage Snapshots",
        description: "Hot/cold storage usage by artifact class.",
        operationType: "query",
        templatePath: "operations/queries/GetStorageUsage.gql",
        tags: ["advanced", "analytics"],
      },
      {
        id: "processing-usage",
        title: "Processing Usage",
        description: "Transcode/processing usage with summaries.",
        operationType: "query",
        templatePath: "operations/queries/GetProcessingUsage.gql",
        tags: ["advanced", "analytics"],
      },
    ],
  },
  {
    id: "analytics-health",
    title: "Health & QoE",
    description: "Stream health, QoE metrics, and rebuffering.",
    examples: [
      {
        id: "stream-health-summary",
        title: "Stream Health Summary",
        description: "Pre-aggregated health counters for dashboards.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamHealthSummary.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "health"],
      },
      {
        id: "client-qoe-summary",
        title: "Client QoE Summary",
        description: "Pre-aggregated packet loss, bandwidth, and connection timing.",
        operationType: "query",
        templatePath: "operations/queries/GetClientQoeSummary.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "health", "qoe"],
      },
      {
        id: "stream-health-core",
        title: "Stream Health Detail",
        description: "Current stream metrics plus raw health and 5-minute samples.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamHealthCore.gql",
        variables: {
          id: DEMO_STREAM_GLOBAL_ID,
          streamId: DEMO_STREAM_GLOBAL_ID,
          metricsFirst: 25,
        },
        tags: ["advanced", "health"],
      },
      {
        id: "stream-health-timeseries",
        title: "Health 5m Time Series",
        description: "5-minute bitrate, FPS, issue, and rebuffering samples.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamHealth5mTimeSeries.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          first: 48,
        },
        tags: ["advanced", "health"],
      },
      {
        id: "stream-health-lifecycle",
        title: "Buffer & Track Lifecycle",
        description: "Track-list snapshots and buffer transition events.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamHealthLifecycle.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          bufferFirst: 25,
        },
        tags: ["advanced", "health", "lifecycle"],
      },
      {
        id: "rebuffering-events",
        title: "Rebuffering Events",
        description: "Rebuffering transitions for a stream.",
        operationType: "query",
        templatePath: "operations/queries/GetRebufferingEventsConnection.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "health"],
      },
      {
        id: "stream-overview-core",
        title: "Stream Overview Core",
        description: "Core stream fields, live metrics, summary, and viewer time-series.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamOverviewCore.gql",
        variables: {
          id: DEMO_STREAM_GLOBAL_ID,
          streamId: DEMO_STREAM_GLOBAL_ID,
          viewerFirst: 48,
        },
        tags: ["advanced", "analytics", "health"],
      },
      {
        id: "stream-overview-charts",
        title: "Stream Overview Charts",
        description: "Small health snapshot for overview charts.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamOverviewCharts.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          healthFirst: 24,
        },
        tags: ["advanced", "analytics", "health"],
      },
    ],
  },
  {
    id: "analytics-lifecycle",
    title: "Lifecycle & Events",
    description: "Stream, viewer, and artifact lifecycle events.",
    examples: [
      {
        id: "connection-events",
        title: "Viewer Connection Events",
        description: "Connect/disconnect events with geo and session metadata.",
        operationType: "query",
        templatePath: "operations/queries/GetConnectionEvents.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          first: 25,
        },
        tags: ["core", "lifecycle"],
      },
      {
        id: "viewer-sessions",
        title: "Viewer Sessions",
        description: "Paginated viewer sessions for a stream or tenant.",
        operationType: "query",
        templatePath: "operations/queries/GetViewerSessionsConnection.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          first: 25,
        },
        tags: ["advanced", "lifecycle"],
      },
      {
        id: "stream-events",
        title: "Stream Lifecycle Events",
        description: "Raw historical stream lifecycle events from Periscope.",
        operationType: "query",
        templatePath: "operations/queries/GetStreamEvents.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          first: 25,
        },
        tags: ["advanced", "lifecycle"],
      },
      {
        id: "artifact-states",
        title: "Artifact State",
        description: "Latest lifecycle state for artifacts.",
        operationType: "query",
        templatePath: "operations/queries/GetArtifactStatesConnection.gql",
        tags: ["advanced", "lifecycle"],
      },
      {
        id: "artifact-events",
        title: "Artifact Events",
        description: "Historical clip, DVR, and VOD lifecycle events.",
        operationType: "query",
        templatePath: "operations/queries/GetArtifactEventsConnection.gql",
        variables: {
          first: 25,
        },
        tags: ["advanced", "lifecycle", "media"],
      },
      {
        id: "storage-events",
        title: "Storage Events",
        description: "Freeze, relay cache fill, and retention lifecycle events.",
        operationType: "query",
        templatePath: "operations/queries/GetStorageEventsConnection.gql",
        variables: {
          first: 25,
        },
        tags: ["advanced", "lifecycle", "storage"],
      },
    ],
  },
  {
    id: "analytics-infra",
    title: "Infrastructure & Network",
    description: "Nodes, services, routing, federation, and public network status.",
    examples: [
      {
        id: "network-status",
        title: "Public Network Status",
        description: "Topology and service status without tenant-specific analytics.",
        operationType: "query",
        templatePath: "operations/queries/GetNetworkStatus.gql",
        tags: ["core", "infra", "network"],
      },
      {
        id: "infra-overview",
        title: "Infrastructure Overview",
        description: "Clusters, nodes, and node metrics rollups.",
        operationType: "query",
        templatePath: "operations/queries/GetInfrastructureOverview.gql",
        tags: ["core", "infra"],
      },
      {
        id: "nodes",
        title: "Nodes",
        description: "Paginated nodes with cluster and status filters.",
        operationType: "query",
        templatePath: "operations/queries/GetNodesConnection.gql",
        tags: ["core", "infra"],
      },
      {
        id: "node-performance",
        title: "Node Performance (5m)",
        description: "Short-term node performance rollups.",
        operationType: "query",
        templatePath: "operations/queries/GetNodePerformance5m.gql",
        tags: ["advanced", "infra"],
      },
      {
        id: "routing-efficiency",
        title: "Routing Efficiency",
        description: "Pre-aggregated routing success and latency metrics.",
        operationType: "query",
        templatePath: "operations/queries/GetRoutingEfficiency.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "infra", "routing"],
      },
      {
        id: "routing-events",
        title: "Routing Events",
        description: "Load-balancer routing decisions.",
        operationType: "query",
        templatePath: "operations/queries/GetRoutingEvents.gql",
        tags: ["core", "infra"],
      },
      {
        id: "service-instances",
        title: "Service Instances",
        description: "Per-service availability and health.",
        operationType: "query",
        templatePath: "operations/queries/GetServiceInstancesConnection.gql",
        tags: ["advanced", "infra"],
      },
      {
        id: "network-overview",
        title: "Network Overview",
        description: "Tenant-scoped network topology with traffic summaries.",
        operationType: "query",
        templatePath: "operations/queries/GetNetworkOverview.gql",
        tags: ["advanced", "network"],
      },
      {
        id: "cluster-traffic-matrix",
        title: "Cluster Traffic Matrix",
        description: "Cross-cluster routing traffic rollups.",
        operationType: "query",
        templatePath: "operations/queries/GetClusterTrafficMatrix.gql",
        tags: ["advanced", "network", "routing"],
      },
      {
        id: "federation-summary",
        title: "Federation Summary",
        description: "Origin pull, peer connection, and federation failure rollups.",
        operationType: "query",
        templatePath: "operations/queries/GetFederationSummary.gql",
        tags: ["advanced", "network", "federation"],
      },
      {
        id: "federation-events",
        title: "Federation Events",
        description: "Historical federation event stream.",
        operationType: "query",
        templatePath: "operations/queries/GetFederationEvents.gql",
        tags: ["advanced", "network", "federation"],
      },
    ],
  },
  {
    id: "media-storage",
    title: "Media & Storage",
    description: "VOD, clips, DVR, retained artifacts, and storage policy.",
    examples: [
      {
        id: "storage-artifacts",
        title: "Storage Artifacts",
        description: "Artifact storage inventory with retention filters.",
        operationType: "query",
        templatePath: "operations/queries/GetStorageArtifactsConnection.gql",
        tags: ["advanced", "media", "storage"],
      },
      {
        id: "media-retention-policy",
        title: "Media Retention Policy",
        description: "Tenant retention defaults and effective storage horizons.",
        operationType: "query",
        templatePath: "operations/queries/MediaRetentionPolicy.gql",
        tags: ["advanced", "media", "storage"],
      },
    ],
  },
  {
    id: "billing-usage",
    title: "Billing & Usage",
    description: "Plan status, invoices, prepaid balance, and aggregate usage.",
    examples: [
      {
        id: "billing-status",
        title: "Billing Status",
        description: "Current tier, subscription state, and usage summary.",
        operationType: "query",
        templatePath: "operations/queries/GetBillingStatus.gql",
        tags: ["core", "billing"],
      },
      {
        id: "billing-tiers",
        title: "Billing Tiers",
        description: "Available billing tiers and entitlements.",
        operationType: "query",
        templatePath: "operations/queries/GetBillingTiers.gql",
        tags: ["advanced", "billing"],
      },
      {
        id: "invoices",
        title: "Invoices",
        description: "Paginated invoices with payment status.",
        operationType: "query",
        templatePath: "operations/queries/GetInvoices.gql",
        tags: ["advanced", "billing"],
      },
      {
        id: "prepaid-balance",
        title: "Prepaid Balance",
        description: "Current prepaid balance by currency.",
        operationType: "query",
        templatePath: "operations/queries/GetPrepaidBalance.gql",
        tags: ["advanced", "billing"],
      },
      {
        id: "balance-transactions",
        title: "Balance Transactions",
        description: "Prepaid balance ledger entries.",
        operationType: "query",
        templatePath: "operations/queries/GetBalanceTransactions.gql",
        tags: ["advanced", "billing"],
      },
      {
        id: "usage-aggregates",
        title: "Usage Aggregates",
        description: "Aggregated billing usage by time range and granularity.",
        operationType: "query",
        templatePath: "operations/queries/GetUsageAggregates.gql",
        tags: ["advanced", "billing", "usage"],
      },
    ],
  },
  {
    id: "developer-tools",
    title: "Developer Tools",
    description: "API tokens, signing keys, playback auth, and integration helpers.",
    examples: [
      {
        id: "api-tokens",
        title: "API Tokens",
        description: "List developer API tokens and status.",
        operationType: "query",
        templatePath: "operations/queries/GetAPITokensConnection.gql",
        tags: ["core", "developer", "auth"],
      },
      {
        id: "signing-keys",
        title: "Signing Keys",
        description: "List playback signing keys for JWT access.",
        operationType: "query",
        templatePath: "operations/queries/GetSigningKeysConnection.gql",
        tags: ["core", "developer", "auth"],
      },
    ],
  },
  {
    id: "webhooks",
    title: "Webhooks",
    description:
      "Outbound webhook endpoints and their delivery log. Endpoint secrets are returned only by create and rotate.",
    examples: [
      {
        id: "webhook-endpoints",
        title: "Webhook Endpoints",
        description: "List endpoints with status, subscribed types, and failure streak.",
        operationType: "query",
        templatePath: "operations/queries/GetWebhookEndpointsConnection.gql",
        tags: ["developer", "webhooks"],
      },
      {
        id: "webhook-event-types",
        title: "Webhook Event Types",
        description: 'Public event types an endpoint can subscribe to, plus "*".',
        operationType: "query",
        templatePath: "operations/queries/GetWebhookEventTypes.gql",
        tags: ["developer", "webhooks", "events"],
      },
      {
        id: "webhook-failed-deliveries",
        title: "Failed Webhook Deliveries",
        description: "Deliveries whose retries ran out or that were skipped, newest first.",
        operationType: "query",
        templatePath: "operations/queries/GetWebhookDeliveriesConnection.gql",
        variables: { statuses: ["FAILED", "SKIPPED"], first: 20 },
        tags: ["developer", "webhooks"],
      },
      {
        id: "webhook-delivery-attempts",
        title: "Webhook Delivery Attempts",
        description:
          "One delivery with every HTTP attempt: status code, latency, response excerpt.",
        operationType: "query",
        templatePath: "operations/queries/GetWebhookDelivery.gql",
        variables: { id: "demo_webhook_delivery_001" },
        tags: ["developer", "webhooks"],
      },
    ],
  },
  {
    id: "live-subscriptions",
    title: "Live Subscriptions",
    description:
      "Real-time events (Signalman). Combine with historical analytics for full context.",
    examples: [
      {
        id: "live-stream-events",
        title: "Stream Events (Live)",
        description: "Stream lifecycle events as they happen.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/StreamEvents.gql",
        expectedPayload: "Live stream status transitions, buffer updates, and lifecycle events.",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "subscription"],
      },
      {
        id: "live-viewer-metrics",
        title: "Viewer Metrics (Live)",
        description: "Per-stream viewer connect/disconnect pulses.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/ViewerMetricsStream.gql",
        expectedPayload: "Connect/disconnect events with protocol and node metadata.",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["core", "subscription"],
      },
      {
        id: "live-connection-events",
        title: "Connection Events (Live)",
        description: "Viewer connect/disconnect events as they happen.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/ConnectionEventsLive.gql",
        expectedPayload: "Connection events with geo, node, and session metadata.",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "subscription"],
      },
      {
        id: "live-tracklist",
        title: "Track List Updates",
        description: "Live track additions/removals for a stream.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/TrackListUpdates.gql",
        expectedPayload: "Track count + track metadata for audio/video tracks.",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "subscription"],
      },
      {
        id: "live-processing-events",
        title: "Processing Events",
        description: "Live transcode and processing usage events.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/ProcessingEventsLive.gql",
        expectedPayload: "Processing job events and usage records.",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "subscription"],
      },
      {
        id: "live-storage-events",
        title: "Storage Events",
        description: "Live storage lifecycle events.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/StorageEventsLive.gql",
        expectedPayload: "Storage freeze, relay cache fill, upload, and retention events.",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "subscription"],
      },
      {
        id: "live-tenant-events",
        title: "Tenant Events",
        description: "Every public event of your account, as webhooks deliver them.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/TenantEvents.gql",
        expectedPayload:
          "Event ID, type, time, subject, and the registered payload of the type (stream, clip, recording, upload, multistream, API token, billing, account, and custom domain events).",
        tags: ["subscription", "events"],
      },
      {
        id: "live-clip-recording-events",
        title: "Clip and Recording Events",
        description: "Clip and recording events of one stream.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/TenantEvents.gql",
        expectedPayload:
          "clip.requested/ready/failed and recording.started/stopped/ready/failed/chapter_failed/repaired with the artifact.",
        variables: {
          types: [
            "clip.requested",
            "clip.ready",
            "clip.failed",
            "recording.started",
            "recording.stopped",
            "recording.ready",
            "recording.failed",
            "recording.chapter_failed",
            "recording.repaired",
          ],
          streamId: DEMO_STREAM_GLOBAL_ID,
        },
        tags: ["advanced", "subscription", "events"],
      },
      {
        id: "live-upload-events",
        title: "Upload Events",
        description: "VOD upload events: created, completed, ready, failed, aborted.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/TenantEvents.gql",
        expectedPayload: "upload.* events with the artifact, filename, and sizes.",
        variables: {
          types: [
            "upload.created",
            "upload.completed",
            "upload.aborted",
            "upload.ready",
            "upload.failed",
          ],
        },
        tags: ["advanced", "subscription", "events"],
      },
      {
        id: "live-system-health",
        title: "System Health",
        description: "Cluster health pings and outages.",
        operationType: "subscription",
        templatePath: "operations/subscriptions/SystemHealth.gql",
        expectedPayload: "Node health snapshots (cpu/mem/disk/latency).",
        tags: ["advanced", "subscription"],
      },
    ],
  },
  {
    id: "mutations",
    title: "Mutations",
    description: "Create streams, clips, DVR, and assets.",
    examples: [
      {
        id: "create-stream",
        title: "Create Push Stream",
        description: "Create a standard encoder-pushed live stream.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateStream.gql",
        variables: {
          input: {
            name: "Main Stage",
            record: true,
            ingestMode: "PUSH",
          },
        },
        tags: ["core", "mutation", "stream"],
      },
      {
        id: "create-pull-stream",
        title: "Create Pull Stream",
        description: "Create a live stream that pulls from an upstream source.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateStream.gql",
        variables: {
          input: {
            name: "Venue Camera",
            ingestMode: "PULL",
            pullSource: {
              sourceUri: "rtsp://camera.example.net/live",
              enabled: true,
            },
          },
        },
        tags: ["advanced", "mutation", "stream"],
      },
      {
        id: "create-api-token",
        title: "Create API Token",
        description: "Create a scoped developer API token.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateAPIToken.gql",
        variables: {
          input: {
            name: "ci-token",
            permissions: "streams:read",
            expiresIn: null,
          },
        },
        tags: ["core", "mutation", "developer"],
      },
      {
        id: "create-edge-cluster",
        title: "Create Edge Cluster",
        description: "Create a self-hosted edge cluster and enrollment token.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateEdgeCluster.gql",
        variables: {
          input: {
            clusterName: "Amsterdam Edge",
            shortDescription: "Self-hosted edge cluster",
          },
        },
        tags: ["advanced", "mutation", "infra"],
      },
      {
        id: "create-enrollment-token",
        title: "Create Enrollment Token",
        description: "Issue a token for adding another edge to a cluster.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateEnrollmentToken.gql",
        variables: {
          clusterId: DEMO_CLUSTER_GLOBAL_ID,
          name: "Amsterdam edge 02",
          ttl: "30d",
        },
        tags: ["advanced", "mutation", "infra"],
      },

      {
        id: "create-push-target",
        title: "Create Push Target",
        description: "Add a multistream RTMP destination.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreatePushTarget.gql",
        variables: {
          streamId: DEMO_STREAM_GLOBAL_ID,
          input: {
            platform: "custom",
            name: "Backup CDN",
            targetUri: "rtmp://rtmp.example.net/live/stream-key",
          },
        },
        tags: ["advanced", "mutation", "multistream"],
      },
      {
        id: "create-signing-key",
        title: "Create Signing Key",
        description: "Create an ES256 key for JWT playback policies.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateSigningKey.gql",
        variables: {
          input: {
            name: "production-player",
          },
        },
        tags: ["core", "mutation", "auth"],
      },
      {
        id: "test-playback-access",
        title: "Test Playback Access",
        description: "Dry-run playback policy evaluation without starting playback.",
        operationType: "mutation",
        templatePath: "operations/mutations/TestPlaybackAccess.gql",
        variables: {
          input: {
            playbackId: DEMO_PLAYBACK_ID,
            viewerToken: "",
            viewerIp: "203.0.113.10",
            requestUrl: "https://viewer.example.net/watch",
            connector: "hls",
            sessionId: DEMO_SESSION_ID,
            fireWebhook: false,
          },
        },
        tags: ["advanced", "mutation", "auth"],
      },
      {
        id: "set-playback-policy",
        title: "Set Playback Policy",
        description: "Require a signed viewer JWT for playback.",
        operationType: "mutation",
        templatePath: "operations/mutations/SetPlaybackPolicy.gql",
        variables: {
          input: {
            streamId: DEMO_STREAM_GLOBAL_ID,
            policy: {
              type: "JWT",
              jwt: {
                allowedKids: ["kid_example"],
                requiredAudience: ["web-player"],
                requiredClaimsJson: [],
              },
            },
          },
        },
        tags: ["core", "mutation", "auth"],
      },
      {
        id: "set-stream-playback-policy-existing-media",
        title: "Set Stream Policy on Existing Media",
        description:
          "Change a stream's policy and also write it onto its ended recordings, their chapters and its clips.",
        operationType: "mutation",
        templatePath: "operations/mutations/SetPlaybackPolicy.gql",
        variables: {
          input: {
            streamId: DEMO_STREAM_GLOBAL_ID,
            applyToExistingMedia: true,
            policy: { type: "PUBLIC" },
          },
        },
        tags: ["advanced", "mutation", "auth"],
      },
      {
        id: "set-recording-playback-policy",
        title: "Set Recording Playback Policy",
        description: "Change one recording's policy; its chapters follow it.",
        operationType: "mutation",
        templatePath: "operations/mutations/SetPlaybackPolicy.gql",
        variables: {
          input: {
            dvrRecordingId: DEMO_DVR_HASH,
            policy: {
              type: "JWT",
              jwt: { allowedKids: ["kid_example"], requiredAudience: [], requiredClaimsJson: [] },
            },
          },
        },
        tags: ["advanced", "mutation", "auth"],
      },
      {
        id: "set-media-retention-policy",
        title: "Set Media Retention Policy",
        description: "Set tenant retention defaults for VOD, DVR, or clips.",
        operationType: "mutation",
        templatePath: "operations/mutations/SetMediaRetentionPolicy.gql",
        variables: {
          input: {
            targetType: "DVR",
            days: 30,
            clear: false,
          },
        },
        tags: ["advanced", "mutation", "media"],
      },
      {
        id: "start-dvr",
        title: "Start DVR Recording",
        description: "Kick off DVR recording for a stream.",
        operationType: "mutation",
        templatePath: "operations/mutations/StartDVR.gql",
        tags: ["core", "mutation"],
      },
      {
        id: "create-clip",
        title: "Create Clip",
        description: "Create a clip from a stream.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateClip.gql",
        tags: ["core", "mutation"],
      },
      {
        id: "create-vod-upload",
        title: "Create VOD Upload",
        description: "Begin a VOD upload request.",
        operationType: "mutation",
        templatePath: "operations/mutations/CreateVodUpload.gql",
        tags: ["core", "mutation"],
      },
      {
        id: "complete-vod-upload",
        title: "Complete VOD Upload",
        description: "Finalize a VOD upload and trigger ingest.",
        operationType: "mutation",
        templatePath: "operations/mutations/CompleteVodUpload.gql",
        tags: ["advanced", "mutation"],
      },
    ],
  },
];
