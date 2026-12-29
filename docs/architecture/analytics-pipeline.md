# Analytics Pipeline (Periscope)

This document explains the FrameWorks analytics pipeline end-to-end:

```
MistServer → Helmsman → Foghorn → Decklog → Kafka → Periscope-Ingest → ClickHouse
                                                                        ├→ Periscope-Query → Bridge → UI
                                                                        └→ Periscope-Metering → Kafka (billing.usage_reports) → Purser
```

It is written as a “how the system works” reference (vs an audit checklist).

## Glossary (Fields That Show Up Everywhere)

- `tenant_id`: Tenant UUID. **All analytics data must be partitioned and queried by tenant_id.**
- `stream_id`: Public, stable stream identifier exposed via GraphQL (safe to share with tenants/users). On non-live content it names the source stream, if the content has one.
- `artifact_hash`: Content identity of non-live content: uploaded VODs, clips, DVR recordings and DVR chapters. Foghorn resolves it (local media authority, artifact cache, or Commodore) and stamps it on viewer, routing and client QoE events; a node cannot assert it. An uploaded VOD has no stream, so its rows carry the zero `stream_id` and its `artifact_hash`. Viewer connect/disconnect, routing and client QoE events are kept when they name their content by either field. A replay of a clip, DVR or chapter, and an uploaded VOD, runs as its own Mist stream; its lifecycle, buffer and track reports describe that replay, not the source stream Foghorn names beside it. They are kept in `stream_event_log`, `stream_health_samples` and `track_list_events` under their `artifact_hash` with the zero `stream_id`, never written to `stream_state_current`, and left out of the live-stream rollups (`stream_viewer_5m`, `stream_health_5m`, `rebuffering_events`, `quality_tier_daily`). A report with neither field is dropped.
- `internal_name`: Canonical stream identifier inside FrameWorks (not the external stream key). Some upstream payloads may include prefixes like `live+` / `vod+`; ingest normalizes by stripping those known prefixes via `mist.ExtractInternalName(...)` before storing. This value is **not exposed** publicly.
- `node_id`: Node identifier (MistServer instance / edge node).
- `session_id`: Viewer session identifier from MistServer (connect/disconnect lifecycle). Session IDs are node-scoped, so `viewer_sessions_current` keys on `node_id` plus `session_id` to avoid cross-node collisions.
- `event_id`: Event identifier used for pagination/cursors and uniqueness in ClickHouse.
- `request_id`: Clip/DVR workflow identifier.
- `cluster_id`: Authenticated cluster of the node that performed or served the work. This is the serving cluster for viewer delivery and must never be inferred from the stream origin or from the Foghorn process.
- `origin_cluster_id`: Cluster where the stream or artifact originated. Empty means unknown; it does not fall back to `cluster_id`.
- `control_cell_id`: Foghorn/media-authority control cell that made or observed the decision. A control cell may manage nodes in multiple clusters, so this is not a serving-cluster alias.

## Services (What Each Does)

External Livepeer observations enter through trusted probers and gateway telemetry,
then follow Decklog → Kafka → Periscope. V3 observations deduplicate before replacement
rollups and expose a separate public REST projection and private operator diagnostics.
See [network-observations.md](network-observations.md) for ownership, retention and scopes.

- `api_sidecar` (“Helmsman”): Receives MistServer webhooks + polls MistServer APIs; emits typed protobuf triggers into the platform.
- `api_balancing` (“Foghorn”): Enriches triggers (tenant/user/geo), applies redaction rules where appropriate, forwards events for storage/broadcast, and handles some orchestration.
- `api_firehose` (“Decklog”): Normalizes + publishes analytics events to Kafka (`analytics_events` topic).
- `api_analytics_ingest` (“Periscope Ingest”): Consumes Kafka analytics events and writes to ClickHouse.
- `api_analytics_query` (“Periscope Query”): Horizontally scalable, read-only ClickHouse query API.
- `api_analytics_query/cmd/periscope-metering` (“Periscope Metering”): Regional worker colocated with one logical ClickHouse deployment. It aggregates canonical facts, coordinates replicas with PostgreSQL leases/cursors, and publishes reports to central Purser through Kafka.
- `api_gateway` (“Bridge”): GraphQL gateway to the control/query plane; calls Periscope Query and other services.
- `api_realtime` (“Signalman”): Realtime subscription hub (WebSocket/streaming); redacts client IPs for broadcast.
- `api_billing` (“Purser”): Consumes billing usage reports, stores usage records, exposes billing APIs.

Bridge exposes analytics through three access scopes: public topology, tenant analytics, and cluster operations. Tenant analytics stay keyed to the caller's `tenant_id`; cluster operations require ownership of the relevant cluster or node; public topology only exposes official cluster-level status. See [analytics-access-scopes.md](analytics-access-scopes.md).

### Deployment topology

ClickHouse is not sharded today. The current deployment therefore has one
logical ClickHouse metering source and one active `periscope-metering` lease
holder (optionally with hot replicas). When ClickHouse is split by wider
region, each logical regional ClickHouse deployment gets a local worker and a
stable, unique `METERING_SOURCE_ID`; all workers publish to the same central
Purser topic. Query API replicas remain stateless and may scale horizontally
independently. The aggregation boundary is the logical ClickHouse source, not
an individual ClickHouse replica or Query pod.

Production currently uses one centralized ClickHouse dataset, one Purser, and
one metering source for every media cell, including cells in other regions:
`METERING_SOURCE_ID=periscope-default` and
`METERING_SOURCE_REGION=eu-west`. The region is durable source ownership/audit
metadata; it does not route traffic or imply that usage from other regions is
excluded. Each report independently carries the work-performing `cluster_id`.
The CLI pins the worker to aggregator Kafka and routes its ClickHouse reads to
the configured `write_endpoint`. Source IDs are at most 128 characters and
match `^[a-z0-9][a-z0-9._-]*$`.

A source ID survives worker restarts, replica changes, host moves, and physical
ClickHouse replacement. Periscope persists the first non-empty region for an ID
and rejects a later conflicting value. Creating, renaming, or retiring a source
is a coordinated billing lifecycle operation: Purser must activate/deactivate
the corresponding required source and the old and new workers must not own
overlapping facts. A media-cluster split alone is not a source split. Only a
future split into independently owned ClickHouse billing datasets creates new
source IDs and local worker sets.

## 1) Emission: MistServer → Helmsman

Helmsman is the boundary where raw MistServer signals become typed protobuf messages (`pkg/proto`) that the rest of the platform can reason about.

### A) MistServer Webhooks (event-driven)

Examples of “push” signals:

- Viewer connects/disconnects (`USER_NEW`, `USER_END`)
- Stream buffer/health updates (`STREAM_BUFFER`)
- Recording lifecycle (`RECORDING_*`)

Helmsman receives these over HTTP, parses them, and forwards to Foghorn as a typed `pb.MistTrigger`.

Foghorn captures the node owner from authenticated Quartermaster enrollment in the
immutable control session. Typed node telemetry and opaque parse-fallback webhooks
use that owner. Resource events have their tenant assertion cleared at the boundary
and resolve their stream or artifact owner independently. Every durable raw fallback,
including `PUSH_INPUT_CLOSE`, propagates a Decklog delivery failure for retry. Retained signed identity can still attribute a final processing window after
deleting or expiring its live source or artifact; it grants no permission for new
work. A definitively absent resource report without retained accounting ownership
is acknowledged as a terminal discard and increments
`foghorn_absent_resource_reports_total`; transient resolution failures remain retryable.

For terminal accounting trigger classes (`USER_END`, `STREAM_END`, `PUSH_END`, `PUSH_INPUT_CLOSE`, `RECORDING_END`, `RECORDING_SEGMENT`, `LIVEPEER_SEGMENT_COMPLETE`, `PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE`), Helmsman persists a safe parsed record to a local write-ahead log before responding 200 OK to Mist, and a background forwarder retries until Foghorn returns a `MistTriggerAck` once the trigger's effects commit: Decklog's Kafka publish for the triggers Foghorn forwards, and the ingest-session finalize for `PUSH_INPUT_CLOSE`, which never leaves Foghorn. Managed live-restream `PUSH_END` is first correlated to target identity and replaced by a sanitized `RESTREAM_STATUS_FINAL`; its credential-bearing URI and Mist logs never enter the WAL or analytics pipeline. `USER_NEW` is a blocking admission trigger instead: Helmsman gives it the same deterministic identity and Mist is not allowed to establish the connection until Foghorn has synchronously committed the source fact to Kafka. See [trigger-durability.md](trigger-durability.md). The source id used for ack correlation hashes node, trigger type, raw payload, and the preferred Mist natural key (`X-Trigger-UUID` plus `X-Trigger-UnixMillis`) into `MistTrigger.RequestId`; only the derived ID is retained for sanitized restream finals. Decklog derives the typed Kafka `event_id` from that source id as a deterministic UUID so Periscope's UUID-based fact tables stay idempotent.

Once a final/accounting trigger lands in Kafka, Periscope ingests it into `raw_mist_triggers` (durable audit) and then projects it into per-meter `*_final` tables (`viewer_sessions_final`, `stream_sessions_final`, `processing_segments_final`). Those tables are the settlement source for Mist-derived meters. `viewer_sessions_current` plus periodic `CLIENT_LIFECYCLE_UPDATE` samples are only a liveness/reservation overlay: they keep prepaid admission responsive, but never create invoice usage. Missing `USER_END` facts become separately visible anomalies after the stale timeout. Five-minute canonical ledgers (`viewer_usage_5m`, `stream_runtime_5m`, `storage_gb_seconds_5m`, `processing_5m`, `api_usage_5m`) feed analytics and metering. See [finalized-fact-tables.md](finalized-fact-tables.md) and [meter-contracts.md](meter-contracts.md).

### B) MistServer Poller (state snapshots)

Some “state” is better polled (or only available via Mist APIs), e.g.:

- Stream lifecycle snapshots (`STREAM_LIFECYCLE_UPDATE`)
- Client lifecycle snapshots (`CLIENT_LIFECYCLE_UPDATE`)
- Node/system metrics (`NODE_LIFECYCLE_UPDATE`)

Poller outputs are still delivered as typed protobuf triggers, but **often need tenant enrichment downstream** (because Mist doesn’t know FrameWorks tenants).

The always-on stream-change accelerator does not change that authority model.
One authenticated `/ws?streams=1` connection per Mist node observes only
status/input/output changes; viewer-only frames are ignored. A relevant frame
coalesces stream names into one filtered `active_streams` API request, then passes
the full long-form response through the same `processActiveStreamData` conversion
and trigger path as the 10-second poll. Per-stream refreshes are limited to once
every two seconds, with a trailing refresh for a change received inside that
window.

Dedup state survives socket reconnects, so a repeated controller snapshot does
not refresh every unchanged stream. Each successful authoritative inventory
prunes entries for streams no longer present, preventing a long-lived node from
remaining at the dedup cap. Successful fallback sweeps are paced to at most one
every two seconds; failures still use bounded exponential backoff.

The socket is lossy and is never an event source. Its initial dump only warms
dedup state. The full poll remains enabled and exclusively owns vanish-to-offline
synthesis, source-lease reconciliation, and the boot reconciliation gate. A
missing or malformed targeted result asks the CAS-guarded full poll to run
immediately. Stream-end frames do not request an all-stream sweep: the normal
poll's vanish diff remains the sole offline authority. It reports a stream once the stream
stayed out of the inventory for five seconds, because a controller that has just
restarted can answer before it has read the running streams. That report never ends a
publisher's ingest session: only the acknowledged absence report does, which Helmsman
sends after the publisher stayed missing for 20 seconds. Failed sweeps are re-armed
with bounded jittered exponential backoff; contention waits briefly for the
already-running authoritative poll, whose successful inventory also completes
WebSocket bootstrap. Failed targeted refreshes do not reserve freshness or
consume their two-second throttle slot. Per-stream lifecycle rows are ordered from freshness
claim through trigger send. A targeted read newer than an in-flight poll is merged
into one stable presence snapshot for source leases, vanish detection, admitted-runtime
reconciliation, and freshness pruning. It suppresses absence only for that stream;
the next authoritative poll confirms or removes it, while boot reconciliation still
completes. An authoritative poll advances the freshness floor only to its own observation,
so it cannot discard targeted refreshes issued while that poll was in flight.
Targeted observations are registered only after their Mist request succeeds, but
retain the request-start ordering token; a response from a request that began
before a newer authoritative poll cannot revive a stream that poll removed.
Authoritative pruning likewise removes only queue entries observed no later than
the poll snapshot, preserving a nudge received while the poll was in flight.
Bootstrap and per-stream bookkeeping use fixed bounds. Either lifecycle-observation
or WebSocket-dedup cap overflow disables targeted rows until a later authoritative
poll reports a bounded stream set; only the first dedup overflow requests an
accelerated sweep. Full polling and its reconciliation tail continue throughout.
Node-generation fencing and cancellation prevent a late frame,
API response, or edge-API request from a removed/replaced node acting on the new
node.

Source disappearance and runtime-admission reconciliation use elapsed-time dwell,
not a count of poll cycles. Source leases require 10 seconds of continuous absence;
admitted runtime streams require their existing 30-second minimum age plus 20 seconds
of continuous absence. Accelerator-triggered sweeps therefore cannot compress the
reconciliation safety window by increasing poll frequency.

## 2) Enrichment + Routing: Helmsman → Foghorn

Foghorn is where events become "platform-shaped":

- Ensures `tenant_id` / `user_id` are attached where possible (e.g., from Commodore stream lookups).
- Adds geo enrichment (GeoIP lookup + H3 bucketing).
- Passes raw client IPs through for storage; redaction happens at broadcast/API boundaries (Signalman, Bridge).

### Geographic enrichment (H3 bucketing)

Viewer geographic data is normalized using Uber's H3 hexagonal spatial index:

```
Client IP → GeoIP lookup → (country, city, raw lat/lon)
                                       ↓
                              H3 bucket (resolution 5)
                                       ↓
                              Cell centroid lat/lon → ClickHouse
```

**Implementation:**

- GeoIP lookup: `pkg/geoip` (MMDB database)
- H3 bucketing: `api_balancing/internal/geo`
- Resolution 5 = ~253 km² hexagons (~8.5 km edge length)

**Proto contract** (`pkg/proto`):

```protobuf
message GeoBucket {
  uint64 h3_index = 1;   // H3 cell id encoded as uint64
  uint32 resolution = 2; // H3 resolution (e.g., 5)
}
```

The centroid coordinates (not raw lat/lon) are written to ClickHouse. This provides regional analytics capability while preventing precise viewer location tracking.

Events enriched with geo data:

- `USER_NEW` / `USER_END` (viewer connect/disconnect): `api_balancing/internal/triggers`
- Routing decisions: `api_balancing/internal/handlers`, `api_balancing/internal/grpc`

### Tenant attribution (critical)

Many downstream tables and queries rely on tenant_id being correct.

Rule of thumb:

- If an event is associated with a stream, Foghorn should be able to derive tenant context from `internal_name` (or stream key validation paths).
- “Missing tenant” events should not silently sink into a “zero UUID” tenant.
- The stream's owner alone does not attribute a node's report. Any node can name any stream, and tenants run their own private-cluster edges, so Foghorn attributes a node's usage report (USER_END, STREAM_END, PUSH_END, PUSH_INPUT_CLOSE, RECORDING_END/SEGMENT, ProcessBilling samples, client lifecycle samples, the source's stream lifecycle forward) only when the reporting node's cluster, taken from its authenticated session and never the payload, is entitled for the owner. Delivery reports, and reports from storage nodes (recordings, processes of a stored DVR or VOD), need the cluster to be one USER_NEW may serve the tenant from. PUSH_INPUT_CLOSE and transcode samples of a live stream or processing job need a cluster the tenant's media may run on: its official cluster or a granted one. The entitlement comes from the tenant's signed authority in the cell, then from Quartermaster's grants.
- A session admitted on the node for the tenant keeps reporting after the cluster loses access: a viewer recorded at USER_NEW admission for that node and Mist session, or a push or pull ingest session of the stream on that node, open or ended within a day. Only admission writes this evidence.
- A report whose entitlement and session evidence cannot be read is returned as retryable, so a durable trigger stays in Helmsman's WAL until it can be judged. A report that is neither entitled nor session-bound is acknowledged and discarded with a warning naming the node, cluster and claimed tenant, and counted in `node_report_attribution_total{outcome="refused"}`.
- The same check decides whether a node's observation of a stream or artifact reaches routing and storage state. Foghorn drops STREAM_BUFFER, LIVE_TRACK_LIST, PUSH_OUT_START, storage and DVR lifecycle reports, and node-snapshot streams of an owner the node's cluster may not serve, and refuses PUSH_OUT_START so the push does not start. Artifacts of such an owner are left out of the node's inventory unless the cell already recorded that copy on the node; the hourly storage snapshot and artifact advertisements to peer cells skip them too. An entitlement that cannot be read does not refuse state observations, so an outage never blanks running media; best-effort lifecycle samples are dropped.
- An artifact's owner comes from its registry row, never from the stream name a node reports beside it, and a node's inventory only ever claims a cached copy. The origin role is written by the finalizer that accepted the node's result.
- The resolved owner's stream and user IDs replace whatever the node put on the envelope or the billing, client and lifecycle payloads, so an entitled node cannot move a tenant's usage onto another of its streams.

## 3) Kafka Backbone: Foghorn → Decklog → Kafka

Decklog publishes analytics events to Kafka as a single envelope type (see `api_firehose`), including:

- `EventID` (UUID)
- `EventType` (string; canonicalized)
- `TenantID`
- `Timestamp`
- `Source`
- `Data` (a transparent JSON representation of the underlying protobuf payload)

This provides:

- durable buffering and replay
- fan-out to multiple consumers (ClickHouse ingest, realtime pipelines, etc.)

Decklog's full contract — the three gRPC RPCs, tenant fail-closed validation, deterministic `event_id` derivation, the raw-trigger audit topic, envelope region/cluster backfill, and the DLQ/replay model — is documented in [decklog.md](decklog.md).

## 4) Ingest: Kafka → ClickHouse (Periscope Ingest)

Periscope Ingest consumes `analytics_events` and maps each event type into one or more ClickHouse inserts.
It also consumes `service_events` for API usage/audit events (notably `api_request_batch`).

### Kafka event types → ingest handlers → ClickHouse writes

Periscope Ingest routes on Kafka `event_type` (the canonical strings emitted by Decklog):

| Kafka `event_type`                     | Ingest handler                         | Primary ClickHouse writes                                                               |
| -------------------------------------- | -------------------------------------- | --------------------------------------------------------------------------------------- |
| `viewer_connect` / `viewer_disconnect` | `processViewerConnection`              | `viewer_connection_events` (`event_type` stored as `connect` / `disconnect`)            |
| `stream_buffer`                        | `processStreamBuffer`                  | `stream_event_log` + `stream_health_samples`                                            |
| `stream_end`                           | `processStreamEnd`                     | `stream_state_current` (`status='offline'`) + `stream_event_log`                        |
| `push_rewrite`                         | `processPushRewrite`                   | `stream_event_log`                                                                      |
| `play_rewrite`                         | `skipEvent`                            | _(no ClickHouse write; non-canonical)_                                                  |
| `stream_source`                        | `skipEvent`                            | _(no ClickHouse write; non-canonical)_                                                  |
| `push_end` / `push_out_start`          | `skipEvent`                            | _(no ClickHouse write; non-canonical)_                                                  |
| `stream_track_list`                    | `processTrackList`                     | `track_list_events`                                                                     |
| `recording_complete`                   | `skipEvent`                            | _(no ClickHouse write; non-canonical)_                                                  |
| `recording_segment`                    | `skipEvent`                            | _(raw envelope journaled to `raw_mist_triggers`; the segment ledger is Foghorn's)_      |
| `raw_mist_webhook`                     | `skipEvent`                            | _(unparsed durable trigger; raw envelope journaled to `raw_mist_triggers` for reparse)_ |
| `stream_lifecycle_update`              | `processStreamLifecycle`               | `stream_state_current` + `stream_event_log` + primary 10s `stream_health_samples`       |
| `node_lifecycle_update`                | `processNodeLifecycle`                 | `node_state_current` (current state) + `node_metrics_samples` (history)                 |
| `client_lifecycle_batch`               | `processClientLifecycleBatch`          | `client_qoe_samples` (one ClickHouse insert per batch; see "Client QoE sampling" below) |
| `playback_boot`                        | `processPlaybackBootTrace`             | `player_boot_samples`                                                                   |
| `playback_session_qoe`                 | `processPlaybackSessionQoe`            | `client_qoe_session_deltas`                                                             |
| `load_balancing`                       | `processLoadBalancing`                 | `routing_decisions`                                                                     |
| `clip_lifecycle`                       | `processClipLifecycle`                 | `artifact_state_current` (current state) + `artifact_events` (history)                  |
| `dvr_lifecycle`                        | `processDVRLifecycle`                  | `artifact_state_current` (current state) + `artifact_events` (history)                  |
| `storage_lifecycle`                    | `processStorageLifecycle`              | `storage_events`                                                                        |
| `storage_snapshot`                     | `processStorageSnapshot`               | `storage_snapshots`                                                                     |
| `process_billing`                      | `processProcessBilling`                | `processing_events` diagnostic telemetry                                                |
| `vod_lifecycle`                        | `processVodLifecycle`                  | `artifact_state_current` + `artifact_events` (`content_type='vod'`)                     |
| `federation_event`                     | `processFederationEvent`               | `federation_events`                                                                     |
| `orchestrator_discovery_observed`      | `processOrchestratorDiscoveryObserved` | `orchestrator_discovery_samples` + latest dialed `orchestrator_vantage_current`         |
| `orchestrator_state_update`            | `processOrchestratorStateUpdate`       | `orchestrator_state_current` + per-IP `orchestrator_instance_state_current`             |
| `orchestrator_transcode_outcome`       | `processOrchestratorTranscodeOutcome`  | `orchestrator_transcode_outcomes`                                                       |
| `orchestrator_ai_outcome`              | `processOrchestratorAIOutcome`         | `orchestrator_ai_outcomes`                                                              |
| `api_request_batch`                    | `processAPIRequestBatch`               | `api_requests`                                                                          |

_Note: `api_request_batch` also arrives via `service_events` and is written to `api_requests` (with audit rows in `api_events`)._

Decklog derives every event type from `pkg/analyticsevents`. A `MistTrigger` payload is either routed to one of the types above or listed in `analyticsevents.UnroutedTriggerPayloads` with the reason nothing consumes it (for example `push_input_close`, whose source-presence edge stays inside Foghorn, and `client_lifecycle_update`, which Foghorn folds into `client_lifecycle_batch`); Decklog acknowledges an unrouted payload without publishing it, so an older sender still forwarding one sees no error during a mixed-version rollout, and refuses an empty or unknown payload with `InvalidArgument`. A new event type gets its handler in `analyticsEventHandlers` (`api_analytics_ingest/internal/handlers`). `TestEveryDecklogEventTypeHasAnIngestHandler` fails when a routed type has no handler, and `pkg/analyticsevents` tests fail when a new payload is left unclassified.

### Core tables written by ingest

The exact schema is in `pkg/database/sql/clickhouse`, but conceptually:

- `viewer_connection_events`: Viewer connect/disconnect session events retained for support diagnostics. Source milliseconds are retained separately from the second-resolution partition timestamp, so a disconnect followed by a reconnect in the same second stays open regardless of delivery order. An exactly equal source timestamp, or a retained second-only tie, stays closed because its original order cannot be proven. Rows carry authenticated serving `cluster_id`, independent `origin_cluster_id`, and `control_cell_id`. Connect rows also retain a validated, attach-scoped browser `client_session_id` when the player opted into session telemetry. The stored `request_url` uses a fail-closed query allowlist: only that validated `fwsid` may remain; every other query parameter and the fragment are removed. The rated billing source is `viewer_sessions_final`, projected from durable `USER_END` triggers with the same attribution. Connect rows carry `referrer`, the viewer page's lowercase host and path from Mist's `USER_NEW` Referer line (Origin when Referer is absent), and `user_agent`, the request's User-Agent as given with control characters removed, each at most 512 bytes. Foghorn reduces the Origin and Referer to scheme, host and path before the trigger reaches Decklog, so neither `raw_mist_triggers` nor the row ever holds a query string, fragment or credentials, and Periscope reduces them again before writing. Both are empty when Mist did not report the header. Mist writes the client identifier its connector reports (the HTTP or RTSP `User-Agent`, the RTMP `flashVer`; SRT has none) as `USER_NEW` line 10; Mist builds that predate that line leave `user_agent` empty. Abuse review reads them to tell IPTV apps and pirate embeds from the tenant's own player.
- `stream_viewer_5m`: Each live stream's viewers per 5-minute bucket. `max_viewers` is the bucket's peak concurrent viewers across every node serving the stream: Foghorn replaces the reporting node's `total_viewers` with the stream-wide sum before forwarding the source's lifecycle report, and only the source's report reaches `stream_event_log`. Read a bucket as `max(max_viewers)` over its rows, since the view writes one row per insert block.

Viewer credential redaction happens before retention, not only at the ClickHouse writer. The
shared Decklog client sends a sanitized copy of `PLAY_REWRITE`, `USER_NEW` and connection-play
payloads; admission retains its original token and request URL. Event identity is stamped before
copying so a publish retry keeps the same ID. Decklog applies the same redaction again before
Kafka serialization, including events from producers that do not use the shared client.
`viewer_token` is removed, and request URLs retain only scheme/host/path plus a single validated
`fwsid`. Userinfo, fragments, all other query fields and malformed/ambiguous correlation values
are discarded. Unsupported or opaque URL forms are not retained. The Periscope writer uses the
same URL rule as defense in depth; federation identity and session attribution are unchanged.
Helmsman does not log raw viewer rewrite bodies, including parse failures. These changes govern
new events and do not scrub records already retained by an older deployment.

- `stream_event_log`: Stream lifecycle + notable stream events (start/end/errors, etc.).
- `stream_health_samples`: QoE / buffer health samples (bitrate/fps/codec/buffer state, issues), including the raw `max_keepaway_ms` denominator and stream-wide jitter on both Mist-triggered and 10-second lifecycle samples.
- `client_qoe_samples`: Client lifecycle samples; input for rollups like `client_qoe_5m`. Diagnostic-only — see "Client QoE sampling" below for cadence and the explicit non-authority over viewer counts / billing.
- `player_boot_samples`: Browser-originated player startup waterfall (time-to-first-frame split into spans, plus Resource Timing for manifest/segment/CDN). Diagnostic-only — see "Player boot telemetry" below. No rollup MV: percentiles are computed at read time (`quantileIf`) because `quantile()` is not mergeable in a plain MergeTree.
- `node_metrics_samples` and `node_state_current`: Node telemetry and “current state” snapshots.
- `stream_state_current`: Current per-stream snapshot (including derived fields like `current_viewers`) with serving `cluster_id` copied from the authenticated Mist envelope.
- `artifact_events` and `artifact_state_current`: Clip/DVR/VOD lifecycle events + current artifact state. The authoritative durable-storage fields in `artifact_state_current` (`is_synced`, `sync_status`, `storage_location`, `is_finalized`) are set SOLELY by the Foghorn-validated Clip/DVR/Vod lifecycle events (emitted after `processSyncComplete`/freeze validation), and the diagnostic `storage_lifecycle` stream never writes them. `has_local_copy` (placement) is NOT taken from those events — it is derived at read time from present-copy counts in `artifact_node_copy_current` (a node holds a present copy), independent of any lifecycle-written column.
- `artifact_state_current_v2`: latest public lifecycle state per (tenant, artifact) projected from the clip, recording, and upload events on `domain.events`, with no internal names, nodes, paths, or URLs. It replaces rows by `version`: a producer-stamped aggregate version when present, else the UUIDv7 event ID's time order, so a late or mirrored older event never overwrites a newer state. A v0.3.11 postdeploy seeds it from `artifact_state_current`. Transitions without a domain event (queued, progress, DVR started and recording) stay only in `artifact_state_current` and `artifact_events`. See [service-events.md §3.1](service-events.md).
- `routing_decisions`: Load balancing decision telemetry. `cluster_id` is the emitting cluster context, `selected_cluster_id` is the cluster that owns the selected node, `remote_cluster_id` is the cross-cluster target, and `control_cell_id` identifies the decision-maker. Resolved content identity, including origin, is carried into the event synchronously; legacy asynchronous enrichment is fill-only and is skipped when resolution already supplied an identity. A decision that resolved to no content (no `stream_id` and no `artifact_hash`, such as a lookup of an unknown stream key) is not emitted; Foghorn counts it in `routing_events_shed_total{reason="no_content_identity"}`.
- `processing_events`: Transcoding/processing usage telemetry retained for diagnostics. The rated processing source is `processing_segments_final`, projected from durable Livepeer and AV segment-complete triggers.
- `storage_snapshots` and `storage_events`: Storage capacity snapshots and lifecycle actions. `storage_events` is a DIAGNOSTIC stream: the sidecar (Helmsman) emits `storage_lifecycle` (e.g. `ACTION_SYNCED`) before Foghorn validates the sync attempt, so it can reflect a stale, timed-out, or ultimately-rejected attempt. `processStorageLifecycle` therefore writes ONLY `storage_events` and never `artifact_state_current`.
- `federation_events`: Cross-cluster federation telemetry (peering, replication, artifact access, redirects) with geo coordinates. `tenant_id` remains the infrastructure owner; stream-scoped events, including completed origin pulls, also carry `stream_tenant_id`, allowing the content owner to see its own replication without gaining access to unrelated provider traffic.
- Federation summaries preserve `federation_hourly` as the complete infrastructure-owner history. The additive `federation_hourly_v2` rollup supplies only rows where the authenticated content owner differs from the infrastructure owner. Querying those two disjoint sets avoids double counting while retaining pre-upgrade operator history. Cross-tenant content-owner summary coverage begins when v2 is deployed; older events without trustworthy content ownership are not guessed or backfilled.
- `api_requests` and `api_events`: GraphQL/API usage aggregates + audit trail (from `service_events` / `api_request_batch`).
- `api_auth_failures`: platform-scoped counts of public API calls Bridge rejected, per client `/24` or `/48`, route and reason (from `service_events` / `api_auth_failure_batch`; see [service-events.md](service-events.md) §4.1).
- `ListAccountActivity` (`frameworks admin activity`) merges `api_events`, `authorization_denials`, `api_auth_failures` and `ingest_refusals` into one paged feed for operators. `activityKinds` in `api_analytics_query/internal/grpc/account_activity.go` lists the event types it shows; a new type stays out until it is listed there. Of the stored details it reads only the coarse network, the credential type and changed field names.
- `authorization_denials`: platform-scoped records of authenticated API operations Bridge or an owning service refused, one row per GraphQL root field or MCP call, with the target's ownership class and a keyed hash of its ID (from `service_events` / `authorization_denial_batch`; see [service-events.md](service-events.md) §4.1).
- `ingest_refusals`: platform-scoped counts of publishes Foghorn refused at PUSH_REWRITE admission, per publisher `/24` or `/48`, protocol and reason, naming a tenant only when the stream key validated to it (from `service_events` / `ingest_refusal_batch`; see [service-events.md](service-events.md) §4.1).
- `client_qoe_session_deltas` and `vod_retention_buckets`: Browser-originated session QoE deltas and the VOD watch-density histogram (added in the v0.2.82 `session_qoe_telemetry` migration; also in the baseline). Diagnostic-only — see "Viewer-experienced QoE (session deltas)" below for dedup keys and trust boundary.
- `tenant_dim`: Not an ingest-written table but a ClickHouse **dictionary** over `quartermaster.tenants` (via the `quartermaster_pg` named collection, read-only `frameworks_analytics_ro` role — the sanctioned operator-analytics exception to the no-cross-service-DB-reads rule). Labels `tenant_id` columns with name/tier in operator queries via `dictGet('periscope.tenant_dim', 'name', tuple(tenant_id))`; lazy-loaded with a 5–10 min refresh lifetime.

The additive `viewer_sessions_topology_v`, `stream_sessions_topology_v`, and `processing_segments_topology_v` projections join origin/control attribution onto the stable finalized-fact views without changing billing views during an expand rollout. `clusterWorkload` exposes identity-redacted infrastructure telemetry for an ownership-authorized cluster list. Every row declares `measurementKind`: `window` rows contain activity in the requested interval, while `current` rows contain freshness-bounded observations and an `observedAt` source time. These rows must not be summed together. Current viewer and ingest rows use the event-carried serving cluster stored in `viewer_sessions_current` and `stream_state_current`; joining those content-owned rows to `node_state_current` by node name is forbidden because node names are tenant-qualified. Current storage is additionally separated by `storageScope` (`hot` or `cold`); lifecycle-event byte flow is never added to resident-byte stock. Storage snapshots older than two hours and live viewer/ingest observations older than five minutes are omitted as stale.

Signalman copies the MistTrigger placement envelope into realtime `EventData`, so live stream and processing subscriptions carry the same source cluster, origin cluster, control cell, region, and schema-version semantics as historical Periscope reads. A realtime event must not silently fall back to the Signalman or Bridge process location.

### Error handling: commits must not skip failures

If an insert fails (schema mismatch, non-null constraint violation, etc.), committing Kafka offsets past that message can permanently drop data.

The shared Kafka consumer behavior lives in `pkg/kafka`. Transient dependency failures retry in place without committing; permanent handler failures are captured to the `decklog_events_dlq` dead-letter topic before the offset commits — see [decklog.md](decklog.md) for the DLQ + replay contract.

### Write batching: one INSERT per table per poll batch

Periscope Ingest consumes every subscribed topic with one consumer that polls up to 500 records at a time (`pkg/kafka`, `BlockRebalanceOnPoll`). The handlers run per record, but the rows they write go into a write buffer for the poll batch (`periscopeingestdb.WriteBuffer`); after the last record is handled, each INSERT statement's rows are sent as one native ClickHouse batch, and only then are the batch's offsets committed (`kafka.WithBatchFlusher`). A Replicated INSERT costs tens of milliseconds whatever its size, so throughput scales with the poll batch instead of being capped near one event per insert. Batch size follows the backlog: an idle topic flushes each record as it arrives, a backlog flushes 500 at a time. There is no batching setting.

- **Ordering.** Rows keep the order they were written in. A read a handler makes (a stream's current `started_at`, the prior projection of a final fact, the session start of a `STREAM_END`) first inserts the batch's pending rows when they include the rows it must observe, so every read sees what earlier records of the batch wrote.
- **Partitions.** Most tables partition by `(month, tenant_id)`; one INSERT carries at most 100 such partitions (ClickHouse's `max_partitions_per_insert_block`), so a batch spanning more tenants is split.
- **Poison rows.** A row the driver cannot encode, or a batch the server rejects outright, is retried row by row so only the offending rows fail; each failed row's record then goes through the subscription's normal failure policy (dead-letter for analytics, service and domain events; for raw triggers the record is not settled). A transient ClickHouse failure retries the whole flush with backoff and commits nothing until it succeeds.
- **Unsettled records.** A record whose handler or rows failed and that the policy did not dead-letter holds back its partition: the consumer commits only the records before it, seeks the partition back to it, pauses the partition for a backoff that doubles per consecutive failure (0.5 s to 30 s), and fetches it again. Later records of that partition are not handled until it succeeds, and the other partitions keep flowing.
- **Redelivery.** A record delivered again writes the same rows, in a batch cut differently from the first: after a crash between the INSERTs and the offset commit, or as the copy MirrorMaker2 writes to a mirrored topic. Every append-only table the consumer writes stores an `ingest_id`, derived from the record's key and value, the table and the row's position among that record's rows for the table. At flush time the buffer drops rows whose `ingest_id` the batch repeats, looks up the remaining ids with one query per table (bounded by the rows' tenants and time range, then the `ingest_id` bloom-filter index), and drops those already stored, so a redelivery adds no row. A trigger forwarded again, such as a durable `USER_END` the edge resends through another Foghorn replica after its acknowledgement was lost, keeps its `event_id` while its record's bytes can differ, so `viewer_connection_events` also drops a row whose `event_id` another record buffered or stored, and a repeated `USER_END` whose rated values match the projected `viewer_sessions_final` row writes no projection. Replacing tables collapse a redelivery by their key and store no `ingest_id`. A flush is not interrupted by shutdown, and the batch's offsets are committed even when shutdown began during the batch.
- **Rollups over insert blocks.** Insert-triggered materialized views see one INSERT block at a time, so `stream_health_5m`, `stream_viewer_5m` and `client_qoe_5m` hold one row per block and bucket. Besides the block averages they store sums, sample counts and a `uniq` session state, and Periscope Query combines a bucket's rows from those, so averages, loss rates and distinct sessions are the bucket's whatever the batching. Rebuffer starts and ends are transitions between consecutive Mist `STREAM_BUFFER` edges (FULL, DRY, RECOVER, EMPTY) of a stream on one node across inserts: DRY after FULL or RECOVER starts a rebuffer, and RECOVER or EMPTY after DRY ends it (EMPTY when the stream ended while rebuffering). Periscope Query derives them from `stream_health_samples` when it reads them, looking an hour before the requested range for the preceding edge; a stream's first edge on a node has no previous state, which the API reports as `UNKNOWN`. An origin and its edges each hold their own buffer of a stream, so a transition never pairs samples of different nodes. An edge's row stores Mist's millisecond event time (`X-Trigger-UnixMillis`) in `buffer_edge_at`, and transitions and pages follow it, then the record identity (`ingest_id`): `timestamp` has one-second resolution, and a short rebuffer's DRY and RECOVER often share a second. A periodic health sample from Helmsman's poll has a NULL `buffer_edge_at`; its FULL state is derived from a positive buffer, which Mist also reports during a DRY, so it never takes part in a transition. Rows written before the column read as edges at their `timestamp`. The insert-triggered `rebuffering_events` table sees one block at a time, so every row there has an empty previous state; nothing reads it.

## 5) Storage: ClickHouse (Periscope schema)

ClickHouse is the platform’s time-series/event store for analytics, optimized for:

- high write rate
- time-range queries
- rollups via materialized views

### Materialized views (rollups)

Rollups exist so dashboard queries do not scan canonical ledgers for common 24h/7d/30d ranges. They are not billing inputs. Billing walks finalized facts and canonical ledgers directly.

Public rollup names such as `tenant_usage_hourly`, `viewer_hours_hourly`, `viewer_geo_hourly`, `storage_usage_hourly`, `processing_hourly`, and `api_usage_hourly` are deduped read surfaces. If a refreshable materialized view uses `APPEND`, it writes into an internal store table and the public name collapses refresh versions before resolvers read it. A resolver must not query raw append targets. The schema-wide engine and rollup/versioning conventions (the store + `_mv` + deduped-public-name pattern, ratio num/denom decomposition) are in [clickhouse-conventions.md](clickhouse-conventions.md).

Realtime-like derived data:

- `viewer_sessions_current` merges connect + disconnect into a single session record for current viewer calculations.

Operational rollups:

- `client_qoe_5m`, `stream_health_5m`, and other \*\_5m MVs for fast dashboard queries.

### Client QoE sampling

Stream analytics summaries include every five-minute rollup bucket overlapping
the requested half-open interval: the lower boundary is rounded down to five
minutes and bucket starts must precede the end. Peak concurrency, health, QoE,
observed duration and delivery-byte rollups therefore include the whole boundary
bucket, not a prorated fraction. Exact session predicates retain the requested
timestamps. These dashboard aggregates are not exact-range billing ledgers.

The client-side QoE pipeline is rate-shaped at two points:

- **Helmsman polls MistServer's clients API every 60 seconds**, not every 10s. The 10s monitor tick still drives node and stream lifecycle, but `emitClientLifecycle` runs once per 6 ticks. Helmsman generates a UUID per sample so `client_qoe_samples.event_id` is a stable replay-dedup key.
- **The Mist stream WebSocket does not alter sampling cadence.** It can
  add lifecycle rows after status/input/output transitions, but never health-only
  samples or viewer-count changes. Uniform 10-second health rollups remain based
  on the authoritative poll path.
- **Foghorn batches enriched `ClientLifecycleUpdate`s per `(tenant_id, stream_id, artifact_hash, node_id)`** into `ClientLifecycleBatch` triggers (flushed at 1 s or 1000 samples). Decklog publishes one Kafka record per batch; Periscope does one ClickHouse `INSERT INTO client_qoe_samples` per batch. A batch flush failure is logged + counted on `foghorn_client_lifecycle_batch_drops_total` and dropped after one retry — QoE telemetry is intentionally lossy at the edge to keep the trigger processor unblocked.

This makes `client_qoe_samples` (and the derived `client_qoe_5m` MV) **diagnostic-only**, not the source of truth for viewer counts or billing:

- `client_qoe_5m.active_sessions = count(DISTINCT session_id)` per 5-minute bucket is a _sampled_ metric. A session whose entire lifetime falls between two 60s polls produces no QoE rows and is invisible to this rollup.
- For live viewer counts, use final connection lifecycle state derived from `USER_NEW` / `USER_END`. For billing, read `viewer_sessions_final` and derived canonical ledgers — sampled QoE rows are never authoritative.

### Player boot telemetry

Unlike `client_qoe_samples` (server-observed, periodic), `player_boot_samples` is a
**browser-originated, one-shot** record of how a single playback session started.
The npm player records a boot waterfall — `gateway_resolve` (GraphQL) split from
`mist_hydrate` (`json_*.js`), then `player_select`, `connect`, `prebuffer`, to the
first painted frame (`requestVideoFrameCallback`) — plus Resource Timing for the
manifest/first segment. It is always logged locally and emitted as a `bootTrace`
event; an **opt-in** (default-off) `sendBeacon` posts it to Bridge.

Trust boundary — the browser is untrusted:

- The beacon carries only `content_id` + ephemeral `trace_id`/`session_id`. **Bridge**
  resolves `content_id` through Commodore to stamp trusted `tenant_id` /
  `stream_id` / `artifact_hash`, and **mints the canonical `event_id`** (UUIDv7) — a
  client cannot poison dedup keys or claim ownership. Bridge rate-limits per IP and
  drops (204) anything unresolvable or over-limit. Telemetry is lossy by design.
- Serving `node_id` / `serving_cluster_id` are trusted **only** from a signed
  telemetry token (a later beacon cannot prove which edge served it). `resolveViewerEndpoint`
  mints it (bound to the resolved content + serving endpoint, ~10 min TTL) when
  `TELEMETRY_TOKEN_SECRET` is configured — a **platform** key, never a customer
  playback-auth secret (`pkg/telemetrytoken`). The player echoes it on the beacon.
  Without a valid token those fields stay empty and `cluster_attributed = 0`, which
  excludes the row from the cluster-ops read surface. `origin_cluster_id` is
  authoritative from Commodore.
- `TELEMETRY_TOKEN_SECRET` is one shared 32-byte platform secret, encoded as 64
  hexadecimal characters and distributed to every Bridge replica. Non-development
  CLI provision and upgrade validation reject a missing or malformed value. Bridge
  exposes `bridge_player_telemetry_token_configured` and low-cardinality
  `bridge_player_telemetry_events_total{type,outcome}` metrics; neither metric nor
  telemetry intake logs contain tenant identifiers or tokens.
- After Bridge stamps the authoritative fields, Decklog only maps and publishes the
  event to Kafka and Periscope Ingest only persists it in ClickHouse. Neither service
  performs content-owner or serving-cluster enrichment.

Two read surfaces (both diagnostic, never billing/viewer-count truth):

- **Tenant** — `analytics.health.playerBootSummary`: TTF p50/p95/p99 + span averages for
  the tenant that owns the content.
- **Cluster ops** — `analytics.infra.clusterBootOps`: aggregate/redacted per
  serving cluster/node, for operators of clusters they own. Periscope Query checks the
  ownership of every requested cluster with Quartermaster and answers `UNAVAILABLE` when
  it cannot. Token-attributed rows only;
  never exposes content/stream/session/URL/foreign-tenant identifiers.

### Viewer-experienced QoE (session deltas)

Where the boot trace covers _how playback started_, `client_qoe_session_deltas` covers
_how it went_: the viewer's actually-experienced quality after first frame. This is the
authoritative source for rebuffering — the server cannot see it. For HLS/DASH the player
prefetches segments, so the origin buffer (`stream_health_samples`, whose buffer-state
transitions Periscope Query reports as rebuffering events) reads healthy while the viewer's
media buffer underruns on a bad last-mile link; those events are **origin/stream buffer
state, not per-viewer rebuffering**.

The npm player's `SessionQoeReporter` measures, all client-side, at instrumentation time:

- **Rebuffering** — a `waiting` event is classified (initial buffering / seek-induced /
  pause / genuine) and only genuine post-first-frame stalls count. The ratio denominator
  is genuine watch time = the union of `video.played`, never wall-clock.
- **Mid-stream failure** — only a post-first-frame fatal media error (pre-first-frame
  failures are the boot trace's).
- **Rendering** — frame decoded/dropped/corrupted _deltas_ (the browser counters are
  cumulative and non-resettable), with a `frame_stats_supported` flag so 0/0 is not read
  as perfect.
- **Delivery** — time-weighted bitrate (`Σ selected_bitrate × played_seconds`), ABR
  up/down switch counts (sampled from the player adapter `getStats()`), live-edge latency
  (player latency, **not** glass-to-glass), and EBVS (`play_intent ∧ ¬first_frame`).

Every counter is an **additive delta** for the window since the previous beacon. A session
emits periodic heartbeats (~30s, jittered to respect the per-IP limiter) plus a final
beacon on `pagehide`/teardown and a non-terminal flush on `visibilitychange→hidden`, so a
lost final beacon — which correlates with bad QoE and early exit — still leaves correct
partial data under `sum()` instead of biasing results upward. Heartbeats also carry the
non-additive signals — play-intent (EBVS) and VOD reach — not just the delta counters, so
even a session that never reaches first frame or only seeks survives a lost final. The
beacon is opt-in (default-off `telemetry.session`). The player generates one ephemeral
browser session ID per `PlayerController.attach()` and reuses it for the session beacon,
the boot trace, media URLs, and Mist `json_*` HTTP/WebSocket requests. The ID is not a
viewer, account, or billing identity, and a boot-tracer re-anchor does not rotate it.

Same trust boundary as the boot beacon (server-derived attribution, token-gated
`cluster_attributed`), forwarded by Bridge at `/playback/telemetry/session` via the shared
`BeaconIntake`. Anyone who knows a public playback ID can post one, so these rows are viewer
statistics and never billing input, and Bridge holds each report to what one player can have
seen (`beacon_limits.go`): a report with impossible counters is dropped, a timeline or
retention histogram that does not fit the asset is left out, and label text is cut to 64 bytes.

**Dedup is two-sided and the keys are not interchangeable:** the
Bridge-minted `event_id` covers Kafka replay, while a double-fired _client_ beacon is
collapsed by the table's `ReplacingMergeTree` on the client-stable
`(tenant_id, content_id, session_id, beacon_seq)` (Bridge mints a fresh `event_id` per HTTP
request, so `event_id` cannot catch it). Ratios are computed at read time over the deduped
rows; any future rollup must be built from a deduped surface, never summed off the raw
`ReplacingMergeTree` before merges run.

Best-effort support correlation joins that browser session to Mist's connection lifecycle:

- Mist records the session-initial request URL on `USER_NEW`; Periscope Ingest accepts
  `fwsid` only when it matches `[A-Za-z0-9._-]{1,64}` and stores it as
  `viewer_connection_events.client_session_id`. The retained query is rebuilt from an
  explicit allowlist containing only that validated `fwsid`; all other current or future
  parameters, URL userinfo, and the URL fragment are discarded. If a malformed query prevents
  normal parsing, only a separately reparsed scheme/host/path prefix is retained; an unsafe path
  is stored as empty rather than risking credential retention.
- `GetSessionQoeDetail` requires tenant scope, one `content_id`, and an explicit time
  range no wider than 90 days. It collapses and keyset-pages browser beacons once, then
  looks up Mist connection data by the concrete browser IDs retained on that page. This
  bounds both the response and the connection-side aggregation and avoids re-evaluating the
  page CTE for correlation. Media connectors are preferred over HTTP/JSON metadata
  requests, with a deterministic fallback when no media row exists. Every connection
  dimension, including nullable `request_url`, is selected from one canonical row. Raw beacon rows and raw
  connection rows are never joined directly. The page-filtered connection lookup constrains
  the tenant and concrete client-session IDs and scans at most one 90-day source-retention
  window ending at the requested range. `viewer_connection_events.client_session_id` has a
  bloom-filter data-skipping index so the page-ID predicate remains selective even for VOD.
  It does not require `stream_id`: uploaded-VOD sessions carry the zero `stream_id` and
  their `artifact_hash`. Correlation failure is best-effort: the QoE page is still
  returned without connection enrichment. Sessions without a matched connect row return
  an empty country code rather than ClickHouse's NUL-padded `FixedString(2)` default.
- The result is diagnostic, not authoritative. Mist can bundle connections under a reused
  `tkn`, so a reloaded player may leave the first `fwsid` attached to the Mist session;
  `USER_END` carries no request URL, and older/non-player clients have no `fwsid` at all.
  The detail RPC is currently internal gRPC only; public GraphQL exposure is deferred.

The VOD retention heatmap rides the same beacon: for VOD content the player folds a
per-bucket watched-seconds histogram (fixed-width buckets, sparse deltas) into the
session beacon, which ingest fans out into `vod_retention_buckets`. The read layer derives
two **independent** curves per artifact: the density / "most replayed" curve
(`Σ seconds_watched` per bucket, from `vod_retention_buckets`) and the audience-retention
curve (sessions reaching ≥ bucket ÷ total) — a suffix sum of the per-session furthest
bucket reached (`max_bucket_reached` on `client_qoe_session_deltas`), **not** from
`vod_retention_buckets`, since a seek-to-end advances reach without adding density. No 5m
rollup is materialized yet; read-time ratios over the raw deduped tables suffice at current
volume, and any future rollup must be built from a deduped surface (never summed off the
raw `ReplacingMergeTree`).

Read surfaces mirror the boot path's two-surface model: a **tenant** QoE summary +
VOD retention (`analytics.health.sessionQoeSummary` / `.vodRetention`) and a
**cluster-ops** aggregate (`analytics.infra.clusterQoeOps`, token-attributed rows
only). The dashboard surfaces them at `/analytics/qoe` (rebuffering ratio, frame
drops, EBVS, bitrate + a VOD retention heatmap). The 5m num/denom rollup is deferred
until volume demands it — reads compute ratios at read time over the raw deduped
(`FINAL`) tables. The design home for the versioned num/denom aggregate is
[docs/rfcs/federated-settlement-attribution.md](../rfcs/federated-settlement-attribution.md).

> Status: live end-to-end — player → Bridge → Decklog →
> `client_qoe_session_deltas` + `vod_retention_buckets` → Periscope query
> (`GetSessionQoeSummary`/`GetClusterQoeOps`/`GetVodRetention`) → GraphQL →
> `/analytics/qoe` dashboard.
> Attach-to-Mist support correlation is live through the internal
> `GetSessionQoeDetail` gRPC surface; it intentionally has no GraphQL field yet.

## 6) Query: Periscope Query (gRPC API)

Periscope Query is the read API that sits in front of ClickHouse. It provides:

- stream analytics (health, viewers, geo breakdowns)
- platform overview
- connection events (for UX analysis and/or support tooling)
- rollup access (5-minute aggregates, daily tiers, etc.)

Most list endpoints use cursor-based (keyset) pagination for time-series tables.

### Frequently used endpoints (and backing tables)

These live in `api_analytics_query/internal/grpc`:

- `GetStreamStatus` / `GetStreamsStatus`: reads `stream_state_current` for near-realtime stream state + quality fields.
- Primary-video codec, dimensions and quality labels exclude JPEG thumbnail
  tracks in both Helmsman polling and trigger enrichment. Thumbnails remain in
  the full track inventory; they do not replace the stream's moving-video metrics.
- `GetStreamAnalyticsSummary`: finalized viewer usage facts plus current session state for range viewer/session totals, with support rollups such as `stream_health_5m`, `client_qoe_5m`, and `quality_tier_daily` for QoE and quality breakdowns.
- `GetStreamHealthMetrics`: reads `stream_health_samples` (detailed QoE samples) with cursor pagination.
- `GetConnectionEvents`: reads `viewer_connection_events` (includes raw `connection_addr`; redact at API boundary).
- `GetPlatformOverview`: uses `stream_state_current` (snapshot), `client_qoe_5m` (peak bandwidth), `viewer_usage_5m_v` (viewer totals), and `stream_runtime_5m_v` (runtime/peak concurrency).

## 7) API Exposure: Bridge (GraphQL)

Bridge exposes Periscope Query (and other services) via GraphQL:

- GraphQL schema: `pkg/graphql`
- gqlgen mapping: `api_gateway`
- Resolver implementations: `api_gateway/graph`

### Live + historical shape

- Historical analytics read from ClickHouse (Periscope Query).
- Live analytics events stream via Signalman subscriptions.
- GraphQL presents a **single canonical shape** (edges/nodes + subscriptions) so UIs can merge live + historical consistently.

### Demo mode data

Bridge can serve demo/mock analytics data. When adding new analytics fields, also update:

- `api_gateway/internal/demo`

Otherwise demo mode will return `null`/zero for new fields even if prod mode works.

### Privacy + sensitive fields

Privacy policy intent (from schema comments) is:

- Raw client IPs may be stored internally (ClickHouse), but must be redacted from API responses.
- Realtime paths already redact before broadcast (Signalman).

- GraphQL resolvers redact `connectionAddr` / `host` (returning `null`) while raw IPs remain stored in ClickHouse for internal analysis.
- File paths, S3 URLs, node IPs, and stream payloads are **admin/owner‑only**; resolvers return `null` for non‑privileged users.

## 8) Realtime: Signalman (Subscriptions)

Signalman is the realtime hub for dashboard subscriptions:

- viewer metric updates (`ViewerMetrics` / client lifecycle)
- node health events
- stream lifecycle events
- public tenant events on `CHANNEL_EVENTS`, served as the `tenantEvents` subscription: the
  registered public messages from `domain.events` (stream, clip, recording, upload, multistream,
  API token, billing, account, custom domain), delivered only to the owning tenant. Bridge filters
  by exact type and by the payload's stream, and refuses any payload the registry does not mark
  public. Public events carry no progress, file paths, storage URLs, or node IDs; the dashboard
  reads upload state from `vodUploadStatus` and artifact state from the catalog. See
  [service-events.md](service-events.md).

Key rule: do not broadcast raw client IP fields; redact before emit.

## 9) Billing / Metering

Billing's canonical source is the finalized-fact tables (`viewer_sessions_final`, `stream_sessions_final`, `processing_segments_final`) plus the closed hold-constant storage ledger derived from canonical `storage_snapshots`. Purser registers every dimensioned meter even when its current price is zero. Delivery, bandwidth, storage, API, LLM/search/embedding, transcoding/rendition, transcription, and inference remain distinct invoiceable quantities rather than codec multipliers or a single generic processing bucket. See [meter-contracts.md](meter-contracts.md).

```
USER_END / STREAM_END / segment-complete
  → raw_mist_triggers (audit journal, see trigger-durability.md)
  → *_final tables (append-only MergeTree, materialized via min/argMax on projection_version_ms)
  → 5-min canonical ledgers (viewer_usage_5m, stream_runtime_5m, processing_5m, storage_gb_seconds_5m, api_usage_5m)
  → regional periscope-metering worker (5-min aligned cursor, 2-min settlement lag, walks billable_at_ms)
  → Kafka billing.usage_reports
  → source-level window_complete marker after every tenant cursor succeeds
  → Purser (Postgres usage records + completeness ledger)
  → rating engine → invoice line items
```

Dashboards (24h/7d/30d) read separate refreshable-MV rollups (`tenant_usage_hourly/daily`, `viewer_geo_hourly/daily`, etc.) sourced from the same canonical ledgers. Billing never reads dashboard rollups; dashboards never read the billing cursor source. See [finalized-fact-tables.md](finalized-fact-tables.md).

The dashboard rollup contract is part of the billing safety model: replacement refreshes must cover their full published retention, while append refreshes must write to internal versioned stores hidden behind deduped public names. A bounded replacement refresh silently truncates history and is not an acceptable release shape.

Notes:

- Use `docs/standards/metrics.md` for unit conversions (`_bps`, `_gb`, `_bytes`, etc.). Storage is stored as GiB-seconds internally and rated as GiB-months (rating engine divides by 2,628,000, a fixed 730-hour month).
- "Peak bandwidth" is default-unrated and derived from `client_qoe_5m.avg_bw_out`; custom/marketplace pricing can opt in with an explicit meter rule.

### Cross-cluster billing attribution

In multi-cluster deployments, viewer/session, stream-session, and processing final facts carry independent serving, origin, and control-cell attribution. Storage lifecycle events carry the same placement context. Routing decisions additionally distinguish the emitting cluster from the selected-node cluster and remote target. Empty attribution means unknown and is never repaired by copying another field. The regional Periscope Metering worker generates per-cluster usage records for Purser from finalized facts and canonical ledgers, enabling settlement of inter-cluster traffic.

See `docs/architecture/cross-cluster-billing.md` for the billing attribution model and settlement
query. Analytics topology adds control-cell and origin dimensions without changing the canonical
rating authority of finalized facts.

### Artifact node-copy telemetry

Foghorn tracks which nodes hold a local copy of each artifact in `foghorn.artifact_nodes` (media-plane-local). The media plane reads this table directly for routing/serving/relay, but it lives in each cluster's own Foghorn DB and is **not** reachable from the analytics/read surfaces (Bridge never queries the media plane), so it is emitted from `api_balancing/internal/control/repos.go` into this analytics pipeline for cross-cluster, dashboard-facing reads.

**Scope: transient local node copies, not durable storage.** This reports which nodes currently hold a _local copy_ of an artifact — the producer/origin copy or a synced cache copy — as an eventually-consistent projection. It is **not** the durable copy: today the one durable copy lives in object storage (S3), attributed to the artifact's `storageClusterId` and gated on its sync/frozen lifecycle, tracked via the artifact's storage state, not here. Node copies are transient (evicted/orphaned by cleanup). The asset analytics UI composes the two into a "Storage & copies" view: one durable S3 location plus N local node copies. Generalizing the singleton durable location into backend-keyed placement and a tier ladder is a deferred follow-up tracked in `docs/rfcs/placement-policy-engine.md`; node-copy telemetry stays a separate concern.

- **What emits, when.** The `ArtifactNodeCopyEvent` transitions are `GAINED` (a node first holds a copy), `LOST` (it no longer does), and `UPDATED` (still present, but role/completeness changed). The poller emits `GAINED` when a `(artifact, node)` row becomes newly-present (first seen, or restored from orphaned) and `UPDATED` when a present row's role or completeness changes; finalizers (`RegisterOriginArtifact`) emit `GAINED`/`UPDATED` for the origin copy (including cache→origin promotion); the sync-complete path (`AddCachedNode`) emits for a synced cache copy; the stale-orphan sweep, disconnect eviction (`MarkNodeArtifactsOrphaned`) and explicit delete (`DeleteNodeArtifact`) emit `LOST`. `role` is `origin` (producer / peer-relay source) or `cache` (synced pull); `is_complete` marks a full local copy and is sticky once true (a poll reporting unknown completeness can't clear it).
- **Ordering.** Each event carries a **monotonic `version`** assigned from the durable per-`(artifact_hash,node_id)` counter inside the emitting transaction, and the current-state table is `ReplacingMergeTree(version)` — so concurrent updates converge deterministically regardless of commit order (wall-clock ms would tie). The version is also recorded on the row (`artifact_nodes.last_emitted_version`). `timestamp_ms` is event time only, not the ordering key. Within a single write, transition detection locks the stable artifact parent and `(artifact_hash, node_id)` identity before reading prior state, so concurrent duplicate writes of the same transition serialize without PostgreSQL row-system columns.
- **Reconciliation** (`ReconcileNodeCopies`, boot + slow timer). Two idempotent passes: (a) a **stale-present sweep** orphans + emits `LOST` for present rows unseen past the 15-minute threshold — a durable backstop for a disconnect whose one-shot orphaning failed (a gone node never reports again, so nothing else would emit its `LOST`); (b) a **seed** that emits `GAINED` for present copies whose last emit was not a present event (`last_emitted_version = 0`) — rows on a fresh projection, and rows created by raw writers (DVR-start / reconciler / segment inserts) that restore presence without emitting and are healed synchronously by `RefreshNodeCopy` plus this backstop. The seed handles each row under `FOR UPDATE` and skips any row already emitted, so it can't race a concurrent `LOST` (which supersedes with a higher version), never mints fake history for stable rows, and is safe on every replica with no leader lock. This is emission **correctness**, not loss recovery: **this projection is not something to protect against loss.** The durable, authoritative record of which nodes hold a copy is `foghorn.artifact_nodes` itself — a Postgres table re-asserted by every node's ~10s report and read directly by the media plane for routing/serving/relay (operational node selection never touches this ClickHouse projection). The ClickHouse `artifact_node_copy_current` table is a **derived analytics view**, read only by the library "node copies" panel; if it were wiped, the durable truth is untouched and only that panel would omit still-present _stable_ copies until they next transition. There is deliberately **no reseed mechanism** and none is needed. The retained per-copy counter and `last_emitted_version` column are part of the v0.3 baseline.
- **Durability.** The event is written to `foghorn.artifact_event_outbox` **inside the same transaction** as the state change (via `artifactoutbox.EnqueueArtifactNodeCopyTx`); the drain worker delivers it as a `ServiceEvent` (`service_events` topic, `event_type=artifact_node_copy`) with retry. The outbox row id becomes the stable `event_id`. Emission is gated on the outbox being wired, not on the Decklog client, so events are retained even before a client connects. Tenant-lookup failures roll the transaction back rather than committing state without telemetry. Delivered rows are deleted a week after delivery by `HistoryRetentionJob` (`api_balancing/internal/jobs/history_retention.go`), which also deletes ingest sessions ended 30 days ago that no recording references and whose admission obligation is settled.
- Periodic hot and cold storage snapshots use the same durable Foghorn outbox before Decklog delivery. Storage projection only emits a five-minute bucket after a later source-time snapshot closes it; it never extrapolates the last observed byte count indefinitely.
- **Storage + query.** Periscope Ingest validates the `role` (`origin`/`cache`) and `transition` and rejects anything else, then dual-writes `artifact_node_copy_events` (log; `ReplacingMergeTree` keyed on `event_id` for replay-idempotency) + `artifact_node_copy_current` (`ReplacingMergeTree(version)`). Neither table carries a cluster column — the event carries no cluster and Bridge resolves it at read time. Periscope Query exposes `GetArtifactNodeCopies(artifact_hash)` and **fails closed** (returns `Internal`) on a decode error rather than dropping rows. Bridge resolves `node_id → cluster/geo` with one `GetNode` per node, not a full-registry scan; the node's registry cluster is authoritative.
- **Not reported: read-through relay block caches** (`<asset>.blocks/` directories on an edge). This release reports **materialized full local copies only** — a node advertises a copy only when it holds the whole file. Block caches are transient _partial_ holdings; the sidecar poller skips directories, and injecting a partial block cache into the shared artifact index would make the edge advertise a complete copy it doesn't hold (a routing-correctness hazard). What's excluded here (per-edge/per-tier placement incl. `.blocks` occupancy, and backend-keyed durable placement) is deferred to `docs/rfcs/placement-policy-engine.md`. The invariant that survives into this release: **cache/partial state never counts toward durability, and the durability ledger never reads it.**

## Gotchas

- **Session vs envelope event types**: Kafka uses `viewer_connect`/`viewer_disconnect`, but `viewer_connection_events.event_type` stores `connect`/`disconnect`.
- **Clip stages**: ClickHouse stores lowercase stages (`done`, `failed`, …); don't query for enum strings like `STAGE_DONE`.
- **ClickHouse placeholders**: Use `?` placeholders; `$1/$2/...` style is driver-incompatible in this codebase.

## Verification / Debugging Playbook

### A) ClickHouse sanity checks

Tenant poisoning (volume by tenant, look for all-zero UUID):

```sql
SELECT tenant_id, count() FROM periscope.stream_state_current GROUP BY tenant_id ORDER BY count() DESC;
SELECT tenant_id, count() FROM periscope.client_qoe_samples GROUP BY tenant_id ORDER BY count() DESC;
SELECT tenant_id, count() FROM periscope.stream_event_log GROUP BY tenant_id ORDER BY count() DESC;
```

Connection event completeness:

```sql
SELECT event_type, count() FROM periscope.viewer_connection_events GROUP BY event_type;
SELECT min(timestamp), max(timestamp) FROM periscope.viewer_connection_events;
```

Viewer session MV health:

```sql
SELECT countIf(disconnected_at IS NULL) AS still_connected, count() AS total FROM periscope.viewer_sessions_current;
```

Canonical billing facts and dashboard rollups populated:

```sql
SELECT count(), min(billable_at_ms), max(billable_at_ms) FROM periscope.viewer_sessions_final_v;
SELECT window_start, sum(seconds_observed), sum(up_bytes_observed + down_bytes_observed) FROM periscope.viewer_usage_5m_v GROUP BY window_start ORDER BY window_start DESC LIMIT 12;
SELECT toDate(window_start) AS day, sum(seconds_observed) / 3600.0, sum(down_bytes_observed) / 1073741824.0 FROM periscope.viewer_usage_5m_v GROUP BY day ORDER BY day DESC LIMIT 14;
SELECT hour, sum(viewer_count), sum(egress_gb) FROM periscope.viewer_geo_hourly GROUP BY hour ORDER BY hour DESC LIMIT 48;
```

### B) Kafka health

If billing or analytics data appears to “freeze”, check:

- consumer group lag for the relevant group (Periscope Ingest, Purser)
- service logs around handler errors (schema mismatches often show here first)

## Serving attribution for active reservations

`viewer_lifecycle_serving_attribution` retains trusted serving-cluster evidence
from connect events, keyed by tenant, stream, node, session and the exact connect
millisecond. Its connect-only materialized view merges unique cluster evidence;
duplicate delivery is idempotent. One distinct cluster resolves attribution;
missing or conflicting evidence leaves the lifecycle unresolved. Disconnect and
QoE updates do not select a serving cluster, and origin attribution is separate.
The `any` cluster field in `viewer_sessions_current` is not a billing fallback.

This projection retains identity independently of the raw connect table's
90-day TTL, alongside the existing lifecycle projection. The reservation reader
joins the current lifecycle using `lifecycle_connected_at_ms` and preserves the
shared resume, disconnect, final-event and liveness ordering.

The v0.3.15 owner migration
`periscope_viewer_serving_attribution_v0_3_15` copies retained trusted evidence
for current open lifecycles, in checkpointed tenant batches. Its standard
migration state and leases are namespaced by `METERING_SOURCE_ID`. A different
logical ClickHouse dataset cannot inherit this source's completion. An empty
dataset has an explicit verified dataset scope. New connects are captured by the
view while backfill runs. Replaying an interrupted batch merges the same evidence.

Until verified backfill completion, the reader merges retained raw evidence for
active keys with projection evidence, so a partially copied lifecycle cannot
hide a conflicting cluster. After completion it reads durable attribution only.
History no longer retained by any trusted source remains unresolved.

Reservation publication evaluates the complete source snapshot before releasing
old holds. An unresolved tenant receives no fabricated complete or zero report;
other tenants can publish current reservations and previous-key releases. Kafka
publication and PostgreSQL key bookkeeping remain separate: bookkeeping advances
for an acknowledged tenant batch, and retries preserve report IDs and sequences.
Existing hold expiry still applies to a blocked tenant; skipping it does not
extend authorization or hold validity. Finalized USER_END facts remain the source
of invoice usage.

## Edge resource attribution

Authenticated Helmsman sessions establish node, serving-cluster and control-cell
identity. The node owner's tenant is not a content owner on a shared edge, so
Helmsman does not stamp it onto resource envelopes and Foghorn removes legacy
hints at the connection boundary. Resource handlers resolve their own canonical
owner. Explicit ownership assertions in attribution-bearing payloads still fail
closed when they conflict. Node lifecycle and storage-provider accounting retain
their separate node/cluster ownership rules.

Stream context caches use canonical source or artifact namespace keys, independent
of node tenant hints. Tenant-sensitive readers validate the cached owner. Tenant
and content invalidation hold the owner before eviction and recheck ownership at
cache publication, including unknown in-flight keys. Bare content invalidations
cover every resource namespace while preserving other owners' entries.

Processing billing reports identify delivered work. They may use retained signed
source identity or local artifact tombstones after admission has been revoked;
this accounting-only context grants no media permission. A transient ownership
lookup failure is returned through the durable acknowledgment path so the edge
keeps its WAL entry. An authoritative missing resource is a terminal disposition.
