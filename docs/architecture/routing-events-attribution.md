# Routing Events: Tenant + Cluster Attribution

- **Status:** Living document.
- **Scope:** Routing decision telemetry (viewer endpoint resolution) emitted by Foghorn and queried via Periscope/Bridge.

## Summary

“Routing events” represent a _single routing decision_ made by Foghorn when resolving viewer playback endpoints (HTTP or gRPC).
They are persisted in ClickHouse (`periscope.routing_decisions`) and exposed through Periscope-Query and Bridge GraphQL.

This document explains the **current** attribution model:

- `tenant_id` = **infra owner tenant** (cluster operator; dataset ownership / visibility boundary)
- `stream_tenant_id` = **subject tenant** (stream/customer owner; relevance filter)
- `cluster_id` = **emitting cluster** (Quartermaster cluster identifier; slicing/debugging)
- `remote_cluster_id` = **remote cluster** (set only on cross-cluster DTSC source resolution — statuses `pull_federated` and `remote_source`; empty for viewer routing and local-only decisions)

## Data model

### Event payload (Foghorn → Decklog)

Routing decisions are sent as `LoadBalancingData` inside a `MistTrigger` envelope:

- `pkg/proto` (`message LoadBalancingData`)
- `pkg/clients/decklog` (`SendLoadBalancing` wraps into `MistTrigger_LoadBalancingData`)

Key fields:

- `tenant_id`: infra owner tenant (cluster operator)
- `stream_tenant_id`: subject tenant (stream/customer)
- `cluster_id`: emitting cluster id (string)
- `internal_name`: canonical internal stream identifier (no `live+`/`vod+` prefix)
- `selected_node`, `selected_node_id`, `score`, `status`, `details`
- `client_bucket`, `node_bucket`: privacy-preserving location buckets

Privacy note:

- HTTP routing emission may carry raw `client_ip` into the internal `LoadBalancingData` event and ClickHouse table for operational attribution. Public/query-facing Periscope protobufs intentionally omit `client_ip`; location coordinates are bucketized before emission.

### Storage (ClickHouse)

Routing events are stored in:

- `pkg/database/sql/clickhouse` (`CREATE TABLE routing_decisions`)

Columns include:

- `tenant_id UUID` (infra owner tenant)
- `stream_tenant_id Nullable(UUID)` (subject tenant)
- `cluster_id LowCardinality(String)` (emitting cluster)
- `remote_cluster_id LowCardinality(String)` (remote cluster for cross-cluster decisions; empty for local)
- `internal_name String` (stream identifier)
- `client_ip String` (stored internally; not exposed by the Periscope routing event response)

`stream_tenant_id` has a data-skipping index because content-owner reads intentionally cross the
infrastructure-owner partition dimension. The pending v0.3.0 migration materializes that index for
retained parts; it does not relabel unattributed rows. Those rows are deliberately excluded from
content-owner reads and expire with the table's 90-day TTL. Routing decisions are temporary
diagnostic telemetry, so no historical ownership backfill is required.

## Emission paths (Foghorn)

Foghorn emits routing events for **both** viewer-resolve paths.

### 1) HTTP `/play/*` and `/resolve/*`

Generic viewer playback endpoints:

- `api_balancing/cmd/foghorn` (routes `/play/*path` + `/resolve/*path`)
- `api_balancing/internal/handlers` (`HandleGenericViewerPlayback`)

Emission occurs after successful resolution:

- `api_balancing/internal/handlers` (`emitViewerRoutingEvent`)

### 2) gRPC `ResolveViewerEndpoint`

gRPC viewer endpoint resolution:

- `api_balancing/internal/grpc` (`ResolveViewerEndpoint`)

Emission occurs after successful resolution:

- `api_balancing/internal/grpc` (`(*FoghornGRPCServer).emitRoutingEvent`)

## How attribution values are determined

### `cluster_id` (emitting cluster)

Foghorn reads `CLUSTER_ID` from environment and also caches the cluster id returned by Quartermaster during bootstrap:

- `api_balancing/internal/handlers` (`Init` bootstraps service and caches `clusterID`)

Quartermaster bootstrap request supports explicit cluster binding:

- `pkg/proto` (`BootstrapServiceRequest.cluster_id`)
- `api_tenants/internal/grpc` (`BootstrapService`)
  - `cluster_id` is required in the token or request unless exactly one active platform cluster exists. Quartermaster never chooses a customer-owned, private, marketplace or self-hosted cluster itself.

### `tenant_id` (infra owner tenant)

Quartermaster returns the cluster owner tenant id in bootstrap response:

- `pkg/proto` (`BootstrapServiceResponse.owner_tenant_id`)
- `api_tenants/internal/grpc` (`BootstrapService` populates it from `infrastructure_clusters.owner_tenant_id`)

Foghorn caches this value and uses it as the routing event `tenant_id`:

- `api_balancing/internal/handlers` (`ownerTenantID`)

### `stream_tenant_id` (subject tenant)

Foghorn resolves the subject tenant from Commodore during content resolution:

- `api_balancing/internal/control` (`ResolveContent` returns `TenantId`)
- `api_balancing/internal/control` (`ResolveStream` / Commodore resolution)

This tenant is emitted as `LoadBalancingData.stream_tenant_id`.

The same resolution result carries `origin_cluster_id` into the HTTP routing event. Once a request
has an authoritative `StreamTarget`, analytics does not run a second asynchronous identity lookup.
The fallback remains only for older call sites that supplied no resolved identity, and it fills
missing fields without overwriting a known origin when resolution fails.

## Ingestion and querying

### Decklog → Kafka

Decklog publishes routing events as Kafka analytics events with `event_type = "load_balancing"`:

- `api_firehose/internal/grpc` (`unwrapMistTrigger` + `convertProtobufToKafkaEvent`)

### Periscope-Ingest → ClickHouse

Periscope-Ingest writes routing events to ClickHouse:

- `api_analytics_ingest/internal/handlers` (`processLoadBalancing`)

### Periscope-Query → Bridge

Periscope-Query reads routing events and supports optional filters:

- `api_analytics_query/internal/grpc` (`GetRoutingEvents`)
  - content-owner scope via exact `stream_tenant_id = authenticated tenant`
  - deprecated `related_tenant_ids` input is ignored for rolling-upgrade compatibility
  - optional filters:
    - `stream_tenant_id`
    - `cluster_id`

Bridge GraphQL exposes routing events with the same filters:

- `pkg/graphql` (`routingEventsConnection(... subjectTenantId, clusterId ...)`)
- `api_gateway/internal/resolvers` (`DoGetRoutingEventsConnection`)

Typical usage:

- **Content owner:** query with `subjectTenantId = <my tenant id>` (and optionally `stream` or `clusterId`) to see only routing events attributed to owned content.
- **Infrastructure operator:** use the separate owned-cluster workload and traffic fields; content routing events are not widened through subscriptions.

## Troubleshooting

- If routing events show `tenant_id = 00000000-0000-0000-0000-000000000000`, Foghorn likely emitted before caching `owner_tenant_id` or without cluster binding; check:
  - `CLUSTER_ID` is set in environment configuration (config env files + dev compose env wiring)
  - Quartermaster bootstrap response includes `owner_tenant_id`
  - Foghorn logs around bootstrap in `api_balancing/internal/handlers`
