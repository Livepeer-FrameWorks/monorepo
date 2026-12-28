# Metrics Semantic Contract

This document defines the authoritative units and semantics for all metrics in the FrameWorks platform.

## Naming Conventions

| Suffix            | Meaning                                                                                            | Example                                  |
| ----------------- | -------------------------------------------------------------------------------------------------- | ---------------------------------------- |
| `_bytes`          | Byte quantity; metric type determines cumulative counter vs current gauge                          | `uploaded_bytes`, `control_outbox_bytes` |
| `_bps`            | Bits per second (rate); legacy client fields below explicitly use bytes/s                          | `bitrate_bps`                            |
| `_bytes_per_sec`  | Bytes per second (rate)                                                                            | `up_speed`, `down_speed`                 |
| `_gb`             | **GiB** (bytes / 1024³)                                                                            | `egress_gb`, `display_storage_gb`        |
| `_gb_seconds`     | GiB-seconds for time-weighted storage meters                                                       | `storage_gb_seconds_cold`                |
| `_mbps`           | Decimal Mbit/s (bps / 1,000,000) for network rates; billing rate fields retain Mibps (bps / 1024²) | `peak_bandwidth_mbps`                    |
| `_ms`             | Milliseconds                                                                                       | `stream_buffer_ms`, `latency_ms`         |
| `_pct` or `_rate` | Ratio 0.0-1.0                                                                                      | `packet_loss_rate`, `buffer_health`      |

## Foghorn Operations

`foghorn_operations_*` uses the same readings as `cluster doctor --operations`.
Its `scope` label identifies an outbox, queue, processing kind, pool, or node.
Windowed counts and upload rates in the scraped series use a 24-hour lookback.
Missing readings are omitted. Use a single value per cell for database-backed
queues because replicas of a cell read the same rows.

## Data Categories

### 1. Node Metrics (Infrastructure Health)

**Source:** network-interface counters (NIC), with MistServer `/metrics.json` fallback (MIST) → Helmsman poller → ClickHouse `node_metrics_samples`

**Important:** In ClickHouse, `node_metrics_samples.bandwidth_in` / `bandwidth_out` are legacy Mist **cumulative byte counters** (not rates). Admission uses `up_speed` / `down_speed` (bytes/sec), measured from the NIC when available. NIC egress includes S3 and relay traffic and excludes local DVR writes. Counter resets and invalid samples must not manufacture zero load.

| Field (ClickHouse `node_metrics_samples`) | Unit      | Type    | Description                                          |
| ----------------------------------------- | --------- | ------- | ---------------------------------------------------- |
| `bandwidth_in`                            | bytes     | Counter | Cumulative bytes received (resets on server restart) |
| `bandwidth_out`                           | bytes     | Counter | Cumulative bytes sent (resets on server restart)     |
| `up_speed`                                | bytes/sec | Gauge   | Measured node egress rate over the sample window     |
| `down_speed`                              | bytes/sec | Gauge   | Measured node ingress rate over the sample window    |
| `connections_current`                     | count     | Gauge   | Current active viewer connections                    |
| `stream_count`                            | count     | Gauge   | Current active stream count on the node              |
| `cpu_usage`                               | 0-100     | Gauge   | CPU utilization percentage                           |
| `ram_current`                             | bytes     | Gauge   | Current RAM usage                                    |
| `ram_max`                                 | bytes     | Gauge   | Total RAM available                                  |
| `disk_used_bytes`                         | bytes     | Gauge   | Current disk usage                                   |
| `disk_total_bytes`                        | bytes     | Gauge   | Total disk capacity                                  |
| `shm_used_bytes`                          | bytes     | Gauge   | Shared memory usage                                  |
| `shm_total_bytes`                         | bytes     | Gauge   | Total shared memory                                  |
| `operational_mode`                        | enum      | Gauge   | Node mode: `normal`, `draining`, or `maintenance`    |

Mist reports `mem_total`, `mem_used` and shared-memory counters in KiB.
Helmsman converts them to bytes and sets the lifecycle unit marker. Consumers
normalize unmarked legacy reports from KiB. Historical ClickHouse samples carry
`memory_unit_bytes`: legacy rows default to 1024; normalized writes explicitly use
`1`. Queries multiply by that marker so histories remain consistent across the
unit change.

`node_state_snapshots.egress_budget` is the effective node budget in bytes/s;
`budget_source` is DEFAULT or OPERATOR. Node metadata carries NIC/MIST measurement
provenance and validity. The default is 125,000,000 bytes/s (1 Gbit/s), and the
shared capacity model admits up to 85% of that budget. Foghorn health RPC network
fields ending in `_mbps` use decimal Mbit/s; its RAM `_mb` fields use MiB. Budget
revisions composed and applied by the node are separate from measurement freshness.

### 2. Viewer Session Metrics (Billing Source)

**Source:** MistServer `USER_END` trigger → `raw_mist_triggers` → `viewer_sessions_final` (append-only projection). Billing cursors read the finalized fact; `viewer_usage_5m` is the source-time dashboard ledger. See [meter-contracts.md](../architecture/meter-contracts.md).

| Field               | Unit    | Type      | Description                                                       |
| ------------------- | ------- | --------- | ----------------------------------------------------------------- |
| `bytes_transferred` | bytes   | Counter   | Total bytes for session (`max(0, up_bytes) + max(0, down_bytes)`) |
| `session_duration`  | seconds | Counter   | Session duration                                                  |
| `ingress_gb`        | GiB     | Aggregate | Sum of uploaded bytes / 1024³ from finalized session facts        |
| `egress_gb`         | GiB     | Aggregate | Sum of downloaded bytes / 1024³ from finalized session facts      |
| `viewer_hours`      | hours   | Aggregate | Dashboard display value: sum of duration / 3600                   |

**Aggregation Pipeline:**

```
USER_END trigger (uploaded/downloaded bytes total)
  → raw_mist_triggers
  → viewer_sessions_final
     ├→ billing.usage_reports (Kafka, rated path)
     └→ viewer_usage_5m canonical ledger → dashboard rollups
```

### 2a. Restream Delivery Metrics (Billing Source, Not Audience)

**Source:** Helmsman sanitized `RESTREAM_STATUS_FINAL` → `raw_mist_triggers` →
`restream_sessions_final`; the billing cursor reads that finalized fact while
`delivery_usage_5m` feeds source-time delivery dashboards. A restream is
viewer-like for outbound capacity and delivery usage, but it is not a human
viewer and never contributes to viewer counts, unique viewers, audience
geography, viewer hours, or playback QoE.

| Field               | Unit    | Type      | Description                                                                   |
| ------------------- | ------- | --------- | ----------------------------------------------------------------------------- |
| `bytes_sent`        | bytes   | Counter   | Explicit per-attempt Mist byte total; missing observations are quarantined    |
| `duration_ms`       | ms      | Counter   | Final attempt duration                                                        |
| `egress_gb`         | GiB     | Aggregate | Restream bytes sent / 1024³ with `delivery_kind=restream`                     |
| `delivered_minutes` | minutes | Aggregate | Restream duration / 60,000 with `delivery_kind=restream` and bounded platform |

There is no restream-specific quota. Every active destination reserves one slot
from the tenant's existing `max_viewers` delivery-capacity pool. Playback usage
retains its legacy dimension-free identity; an absent `delivery_kind` means
playback. Only restream usage adds the bounded delivery dimensions, without
changing audience semantics.

Restream billing is effective at the release-defined
**2026-09-04T00:00:00Z** cutover. Eligibility is based on the first sanitized
final-fact projection timestamp, which is the replay-stable billing cursor.
Historical raw `PUSH_END` records are never backfilled or rated: they can contain
credentials and lack the fenced structured byte-observation contract. Corrections
to facts first projected before the cutover are also excluded.

Operational convergence is exposed through bounded labels only:

| Metric                                                                                    | Labels                    | Meaning                                                                                                                                                                                                    |
| ----------------------------------------------------------------------------------------- | ------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `foghorn_restream_reconcile_total`                                                        | `operation`, `outcome`    | Activation/deactivation dispatch and correlated convergence results                                                                                                                                        |
| `foghorn_restream_final_fence_total`                                                      | `outcome`                 | Final-fact Mist-ID bind, accepted-unbound compatibility, mismatch, or missing-ID fence outcomes                                                                                                            |
| `foghorn_absent_resource_reports_total`                                                   | none                      | Durable resource reports acknowledged only after definitive identity absence; trigger type is recorded in sanitized logs, never resource identifiers in labels                                             |
| `foghorn_offline_effect_dead_letters_total`                                               | `outcome`                 | Exhausted offline obligations retained for diagnosis and late acknowledgements that revive them                                                                                                            |
| `foghorn_live_viewer_no_publisher_total`                                                  | `path`, `state`, `logged` | Live viewer resolves refused because the stream has no present publisher; `logged="true"` marks the one refusal per stream per minute that is also logged                                                  |
| `foghorn_rolling_upgrade_fallbacks_total`                                                 | `contract`                | Optional-field compatibility branches still used by mixed-version control-plane calls                                                                                                                      |
| `foghorn_push_target_status_outbox_outcomes_total`                                        | `outcome`                 | Durable status delivery, retry, deleted-target tombstone, supersession, and storage errors                                                                                                                 |
| `periscope_ingest_handler_writes_total{table="restream_sessions_anomalous"}`              | `table`, `status`         | Final restream facts quarantined because required trustworthy usage fields were absent or invalid                                                                                                          |
| `periscope_metering_projection_divergence_billing_total`                                  | `outcome`, `table`        | Billing-reader duplicate, orphan, and malformed divergence rows skipped without wedging a slice                                                                                                            |
| `periscope_ingest_handler_writes_total{status="quarantined_span"}`                        | `table`, `status`         | A finalized fact exceeded the bounded ledger projection span and was not expanded                                                                                                                          |
| `periscope_ingest_ledger_rebuild_leader`                                                  | `ledger`                  | One only while this replica holds the named rebuild lease; zero after release or a lost election                                                                                                           |
| `periscope_ingest_ledger_rebuild_cursor_lag_seconds`                                      | `ledger`                  | Wall-clock age, at scrape time, of the shared cursor this replica last read; every replica reads it each pass, so the minimum is the cursor's age                                                          |
| `periscope_metering_billing_malformed_facts_skipped_total`                                | `fact_kind`, `reason`     | Malformed canonical facts skipped without wedging an otherwise billable slice                                                                                                                              |
| `commodore_field_decrypt_failures_total`                                                  | `purpose`, `format`       | Fail-closed application-field opens grouped by bounded field purpose and envelope version                                                                                                                  |
| `purser_foreign_tenant_compat_reads_total`, `commodore_foreign_tenant_compat_reads_total` | `method`                  | Reduced answers about another tenant that a user token still gets for a gateway of the previous release; stays at zero once every gateway is on the current release (`docs/architecture/identity-auth.md`) |

The labels never contain tenant, stream, node, target, platform, destination, or
error text. Target and stream identifiers belong in sanitized logs, not metric
labels.

### 3. Stream Health Metrics (QoE)

**Source:** MistServer `STREAM_BUFFER` trigger **and** Helmsman poller (stream lifecycle updates) → `stream_health_samples`

| Field (ClickHouse `stream_health_samples`) | Unit        | Type  | Description                                                                  |
| ------------------------------------------ | ----------- | ----- | ---------------------------------------------------------------------------- |
| `bitrate`                                  | kbps        | Gauge | Primary video bitrate (`StreamTrack.bitrate_kbps`)                           |
| `fps`                                      | frames/sec  | Gauge | Primary video FPS; Mist `0` means unknown/dynamic and is treated as absent   |
| `width` / `height`                         | pixels      | Gauge | Primary video dimensions                                                     |
| `codec`                                    | string      | Gauge | Primary video codec                                                          |
| `buffer_size`                              | ms          | Gauge | Overall buffer in ms (`stream_buffer_ms` / lifecycle `buffer_ms`)            |
| `max_keepaway_ms`                          | ms          | Gauge | Mist's maximum viewer distance from live; retained as the health denominator |
| `buffer_health`                            | 0.0-1.0     | Gauge | `buffer_size / max_keepaway_ms` (clamped to 1.0)                             |
| `buffer_state`                             | enum string | Gauge | Buffer state (`FULL`, `EMPTY`, `DRY`, `RECOVER`, …)                          |
| `quality_tier`                             | string      | Gauge | Rich tier label (e.g. `"1080p60 H264 @ 6Mbps"`)                              |
| `has_issues`                               | boolean     | Gauge | Issue flag (Mist + Helmsman derived)                                         |
| `issues_description`                       | string      | Gauge | Human-readable issue summary                                                 |
| `track_count`                              | count       | Gauge | Track count                                                                  |
| `track_metadata`                           | JSON        | Gauge | Serialized typed tracks (includes per-track jitter/buffer/bitrate_bps, etc.) |

**Track bitrate units**

`StreamTrack.bitrate_bps` is bits/s and `bitrate_kbps` decimal kbit/s for every
Mist payload. Mist's own fields differ: a track's `bps` (LIVE_TRACK_LIST,
RECORDING_END summary, stream JSON) is bytes/s, and the health `kbits`
(STREAM_BUFFER, poller health) is `bps * 8 / 1024`. `pkg/mist/track_bitrate.go`
holds the conversions. Code that hands a bitrate back to Mist or compares it with
Mist selectors (rendition retention `TrackInfo.Bps`) uses Mist bytes/s.
Before v0.3.16, bitrates parsed from Mist `bps` were stored at one eighth of the
bit rate: `track_list_events` (`track_list` JSON `bitrate_bps`/`bitrate_kbps`,
`primary_video_bitrate`, `primary_audio_bitrate`, `quality_tier`) and the
recording track summary on `foghorn.artifacts.tracks` (`bitrate_kbps`).

**Where packet loss + jitter live**

- Packet loss rate is derived from client QoE rollups (`client_qoe_5m.pkt_loss_rate`).
- Stream-wide jitter is stored in `stream_health_samples.frame_jitter_ms` from both `StreamBufferTrigger.stream_jitter_ms` and the primary 10-second `StreamLifecycleUpdate.jitter_ms` producer. It has 5m rollups in `stream_health_5m.avg_frame_jitter_ms` and `stream_health_5m.max_frame_jitter_ms`. Per-track jitter is also available inside `track_metadata`.
- Presence and value are independent for `buffer_size`, `buffer_health`,
  `max_keepaway_ms`, and `frame_jitter_ms`: a
  producer-supplied zero is retained as zero, while an absent field remains `NULL`.
  This distinction is required for correct source fidelity and must not be implemented
  with a `value > 0` presence check.
- Historical `stream_health_samples` written before the v0.3.0 fidelity change may
  represent a supplied zero as `NULL`. Because ClickHouse averages ignore `NULL`,
  aggregates spanning that deployment boundary are not strictly comparable to
  post-change aggregates that correctly include zero-valued samples.

### 4. Real-time Viewer Metrics (Live Dashboard)

**Source:** Helmsman client poller → `ClientLifecycleUpdate` → Signalman subscription

| Field             | Unit      | Type  | Description                             |
| ----------------- | --------- | ----- | --------------------------------------- |
| `bandwidthInBps`  | bytes/sec | Gauge | Sent to the viewer (Mist upbps)         |
| `bandwidthOutBps` | bytes/sec | Gauge | Received from the viewer (Mist downbps) |

### 5. Platform Overview Metrics

**Source:** `stream_state_current` (real-time snapshots) + finalized viewer usage ledgers (`viewer_usage_5m_v`) + canonical dashboard rollups (`tenant_usage_hourly/daily`, `client_qoe_5m`) via Periscope Query

| Field                | Unit  | Type  | Description                            |
| -------------------- | ----- | ----- | -------------------------------------- |
| `totalUploadBytes`   | bytes | Gauge | Sum of ingest bytes across all streams |
| `totalDownloadBytes` | bytes | Gauge | Sum of egress bytes across all streams |

## Future: QoE Metrics

Reserved fields for quality-of-experience tracking:

| Field                    | Unit  | Type    | Description                           |
| ------------------------ | ----- | ------- | ------------------------------------- |
| `time_to_first_frame_ms` | ms    | Gauge   | Stream startup latency                |
| `glass_latency_ms`       | ms    | Gauge   | End-to-end latency (camera to screen) |
| `rebuffer_count`         | count | Counter | Number of rebuffering events          |
| `rebuffer_duration_ms`   | ms    | Counter | Total time spent rebuffering          |
| `video_startup_time_ms`  | ms    | Gauge   | Time from play request to first frame |
| `seek_latency_ms`        | ms    | Gauge   | Time to complete seek operation       |

### Player Boot Telemetry (landed)

Time-to-first-frame is captured by the browser player as a one-shot boot waterfall
(`player_boot_samples`; see analytics-pipeline.md → "Player boot telemetry"). All
span fields are **ms**; `total_ttf_ms` is the headline TTFF. Percentiles are computed
at read time (`quantileIf` over boots that reached first frame), not pre-rolled.

| Field                | Unit | Description                             |
| -------------------- | ---- | --------------------------------------- |
| `total_ttf_ms`       | ms   | boot_start → first painted frame (rVFC) |
| `gateway_resolve_ms` | ms   | GraphQL `resolveViewerEndpoint` only    |
| `mist_hydrate_ms`    | ms   | MistServer `json_*.js` hydration        |
| `player_select_ms`   | ms   | Player/source selection                 |
| `connect_ms`         | ms   | Player init / network connect           |
| `prebuffer_ms`       | ms   | Initial buffering before first frame    |

Ingest exposes `periscope_player_boot_events_total{status}` (Counter; `processed`/`error`).

### Client Session Correlation (landed)

`client_session_id` is an opaque, attach-scoped diagnostic identifier. The browser
generates it only when `telemetry.session` is enabled and sends it as `fwsid` on Mist
playback and stream-info URLs. It has no unit, must match `[A-Za-z0-9._-]{1,64}`, and
must never be interpreted as a viewer, account, billing, or globally unique identity.
It may be absent or ambiguous when Mist reuses a token-backed session, so all joins are
best-effort and bounded by tenant, content, and time.

Stored request URLs are diagnostic dimensions, not authentication records. Ingest rebuilds
the retained query from an explicit allowlist containing only a validated `fwsid`; every
other parameter, URL userinfo, and the fragment are discarded. If only the query is malformed,
ingest retains a safely reparsed scheme/host/path prefix; an unparseable path stores an empty URL.
Session-detail reads must collapse both source tables before joining;
joining raw browser beacons to raw Mist connection events multiplies rows and corrupts
additive QoE counters. The collapsed browser-session surface is keyset-paginated before
connection lookup; only IDs on the selected page participate in that lookup. Unmatched
connection dimensions use semantic empty values, not storage-type defaults such as
NUL-padded `FixedString` bytes.

## Counter vs Gauge Semantics

### Counter

Cumulative value that only increases (may reset on restart).

**Aggregation rules:**

- Time window totals: Use `max - min` in the window
- Rolling rates: Compute delta between samples and divide by elapsed time
- Cross-window sums: Sum of per-window totals

**Examples:** `bandwidth_out`, `bytes_transferred`, `rebuffer_count`

### Gauge

Point-in-time measurement that can go up or down.

**Aggregation rules:**

- Average over time: Use `avg()`
- Peak value: Use `max()`
- Current state: Use latest value

**Examples:** `cpu_usage`, `connections_current`, `buffer_health`

## Reset Handling

| Scope               | Resets On      | Safe for Cumulative Storage? | Mitigation                        |
| ------------------- | -------------- | ---------------------------- | --------------------------------- |
| Node-level counters | Server restart | Yes                          | Detect restart via timestamp gaps |
| Per-stream counters | Stream end     | **NO**                       | Derive from session aggregates    |
| Session counters    | Never          | Yes                          | Each session is independent       |

### Per-Stream Counter Warning

MistServer's per-stream counters (`streams[x].bw`, `streams[x].tot`) reset when the stream goes offline. **Do not store these as cumulative values.** Instead:

- Use `USER_END` session data projected into `viewer_sessions_final` / `viewer_usage_5m` for accurate bandwidth per stream
- Aggregate from canonical ledgers into dashboard rollups such as `stream_analytics_daily`

## MistServer Data Sources

### Node-level JSON (`/metrics.json`)

| Field  | Type    | Indices                                              | Description                                                                                |
| ------ | ------- | ---------------------------------------------------- | ------------------------------------------------------------------------------------------ |
| `bw`   | Counter | `[out, in]`                                          | Cumulative bytes transferred (server-wide); index 0 = bytes sent, index 1 = bytes received |
| `curr` | Gauge   | `[viewers, incoming, outgoing, unspecified, cached]` | Current active connections                                                                 |
| `tot`  | Counter | `[viewers, incoming, outgoing, unspecified]`         | Cumulative session counts                                                                  |
| `pkts` | Counter | `[sent, lost, retrans]`                              | Packet counters                                                                            |

### Triggers

**USER_NEW** - Viewer connects

- `stream name`, `host` (client IP/host), `connector`, `session_id`, `request_url`

**USER_END** - Viewer disconnects (authoritative for billing)

- `session identifier`, `stream name`, `connector`
- `duration in seconds` (session length)
- `uploaded bytes total` (egress - bytes sent TO viewer)
- `downloaded bytes total` (ingress - bytes received FROM viewer)

**STREAM_BUFFER** - Stream health changes

- `stream_name`, `buffer_state` (EMPTY, FULL, DRY, RECOVER)
- `health` (JSON parsed into typed fields): stream buffer/jitter, max keepaway, issues, and typed tracks (codec/fps/bitrate_kbps/bitrate_bps/jitter/buffer + frame timing)

## Frontend Display Guidelines

### Unit Conversions

| Backend Field      | Unit      | Frontend Display | Conversion                  |
| ------------------ | --------- | ---------------- | --------------------------- |
| `totalUploadBytes` | bytes     | "1.2 GB"         | `formatBytes(value)`        |
| `bandwidthInBps`   | bytes/sec | "1.2 Mbps"       | `value * 8 / 1_000_000`     |
| `up_speed`         | bytes/sec | "1.2 MB/s"       | `formatBytes(value) + '/s'` |
| `primary_bitrate`  | kbps      | "6.0 Mbps"       | `value / 1000`              |
| `buffer_health`    | 0.0-1.0   | "85%"            | `value * 100`               |
| `packet_loss_rate` | 0.0-1.0   | "0.5%"           | `value * 100`               |
| `ingress_gb`       | GiB       | "1.2 GiB"        | Display as-is               |
| `egress_gb`        | GiB       | "1.2 GiB"        | Display as-is               |

### Rate vs Cumulative Display

- **Rate fields** (`_bps`, `_bytes_per_sec`): Display with `/s` suffix
- **Counters** (normally `_total`, including byte-total counters): Display as totals, never with `/s`
- **Gauges** (including current-size metrics such as `control_outbox_bytes`): Display the current value

### Helmsman durability metrics

| Metric                                                       | Type    | Meaning                                                                                                    |
| ------------------------------------------------------------ | ------- | ---------------------------------------------------------------------------------------------------------- |
| `helmsman_control_outbox_pending`                            | Gauge   | Durable media-control rows pending or awaiting same-epoch confirmation                                     |
| `helmsman_control_outbox_bytes`                              | Gauge   | Current bytes occupied by pending and unconfirmed control rows                                             |
| `helmsman_control_outbox_quarantined`                        | Gauge   | Rows quarantined after decode or repeated read failure                                                     |
| `helmsman_control_outbox_quarantined_bytes`                  | Gauge   | Current bytes occupied by quarantined rows                                                                 |
| `helmsman_control_delivery_outcomes_total`                   | Counter | Delivery outcomes by durability class, including persisted/sent/confirmed                                  |
| `helmsman_control_response_drops_total`                      | Counter | Late or duplicate inbound replies discarded without blocking receive                                       |
| `helmsman_control_outbox_scan_errors_total`                  | Counter | Read, decode, metric, and quarantine errors by phase                                                       |
| `helmsman_trigger_wal_pending`                               | Gauge   | Final/accounting Mist triggers awaiting a positive Foghorn acknowledgement                                 |
| `helmsman_trigger_wal_appends_total`                         | Counter | Trigger-WAL append, duplicate, and error outcomes                                                          |
| `helmsman_trigger_ack_errors_total`                          | Counter | Failed Foghorn trigger acknowledgements, by error code                                                     |
| `helmsman_trigger_ack_outcomes_total`                        | Counter | Foghorn trigger acknowledgement outcomes                                                                   |
| `helmsman_credential_cleanup_pending`                        | Gauge   | `1` while an accepted enrollment is waiting for the root-owned env scrub                                   |
| `helmsman_credential_cleanup_pending_seconds`                | Gauge   | Age of the oldest known pending credential scrub request; retries and observation failures do not reset it |
| `helmsman_credential_cleanup_observation_error`              | Gauge   | `1` when Helmsman cannot safely read or trust the cleanup state directory                                  |
| `helmsman_credential_cleanup_last_success_timestamp_seconds` | Gauge   | Timestamp of the last scrub seen by this process or restored from a trusted durable completion record      |
| `helmsman_credential_cleanup_outcomes_total`                 | Counter | Cleanup outcomes emitted within the current Helmsman process                                               |

`HelmsmanCredentialCleanupStuck` reports a readable request that has not drained.
`HelmsmanCredentialCleanupObservationFailed` separately reports an unreadable,
untrusted, or incorrectly mounted state directory; it must not be diagnosed as a
slow scrubber. Both conditions are fail-closed and require operator attention.

### Helmsman object-storage upload metrics

`helmsman_recording_upload_limit_bytes_per_second` is the rate that uploads of finished
recordings currently share on the node (see
[Node bandwidth budgets](../architecture/viewer-routing.md#node-bandwidth-budgets)).

| Metric                                   | Labels                       | Meaning                                  |
| ---------------------------------------- | ---------------------------- | ---------------------------------------- |
| `helmsman_storage_upload_attempts_total` | `kind`, `attempt`, `outcome` | Presigned PUT attempts to object storage |

`kind` is `thumbnail`, `dvr_segment`, `clip`, `vod` (multipart parts of a
freeze), `dtsh` (media index), or `other`. `attempt` is `1`, `2`, `3` or `4+`.
For thumbnails and freezes it counts the retries inside one upload; a DVR
segment is retried by later sync passes, so its attempt counts those passes.
`outcome` is `success`, `timeout`, `canceled`, `status_4xx`, `status_5xx`, or
`transport_error`. A `timeout` on attempt 1 followed by a `success` on attempt 2
of the same kind is a recovered upload; failures that end an upload are logged
as `Presigned upload failed` (or the DVR segment upload warnings)
with the same `artifact_kind`, `attempt` and `outcome` fields. Labels never
carry tenant, stream, artifact or object identifiers.

### Helmsman stream WebSocket metrics

| Metric                                | Type    | Meaning                                                                |
| ------------------------------------- | ------- | ---------------------------------------------------------------------- |
| `helmsman_stream_ws_connections`      | Gauge   | `1` while the MistController change-detector socket is open            |
| `helmsman_stream_ws_reconnects_total` | Counter | Reconnect attempts after the initial WebSocket dial                    |
| `helmsman_stream_ws_nudges_total`     | Counter | Relevant status/input/output changes queued for targeted refresh       |
| `helmsman_stream_ws_refreshes_total`  | Counter | Batched filtered `active_streams` API requests made by the accelerator |

These metrics describe latency acceleration, not source-of-truth health. Alerting
must retain the normal poll/control-trigger signals. A sustained zero connection
gauge plus increasing reconnects indicates that Helmsman is operating on its
unchanged polling backstop. Helmsman sends periodic WebSocket pings and requires
pongs within a bounded read window, so a half-open or wedged controller connection
is closed, reflected in the gauge, and reconnected instead of remaining indefinitely
reported as open.

Each configured Mist node is owned by one immutable Helmsman runtime generation: node
identity, authoritative and accelerator API-client lanes, cancellation, serialized
requests, WebSocket queue, edge-API request lifetime, and spawned poll work change
together. Replacement cancels the old generation, publishes the new one without waiting
on an active transport write, and joins retired work asynchronously; shutdown joins all
current and retired work before returning. A different node clears
vanish/admission/observation maps; re-registering the same node preserves pending offline
and reconciliation evidence. Observation IDs remain monotonic across both paths.
Node-metric forwarding
runs in a joined worker with a bounded deadline and one-slot wake coalescing, so a slow
control send cannot block the monitor update consumer. Because gRPC streaming sends have no
per-message cancellation, every send—including context-free heartbeat, relay, and outbox
writes—gets an independent 15-second transport watchdog that begins only after it owns the
send lane. The ordinary non-blocking send budget remains five seconds, so transient
flow-control backpressure can outlive a caller without immediately recycling the shared
stream. A caller context governs lane acquisition. After ownership, explicit cancellation is
not transport-failure evidence; a caller deadline may stop waiting while the serialized
write retains the lane until it completes or reaches the transport watchdog. Non-blocking
Mist webhooks do not inherit browser/request disconnects. If an active write
exceeds its transport deadline, Helmsman cancels its owning control stream; the serialized
send lane is released and the normal reconnect loop creates a fresh stream. Node-runtime
cancellation is propagated through lifecycle sends, so replacement and shutdown cannot wait
forever on an unread control connection.
Once shutdown marks the monitor stopped under its node-lifecycle lock, later desired-state
add/remove callbacks are ignored and cannot register new retirement work while shutdown waits.

The controller's initial stream dump has a fixed connect-relative warm-up deadline, so
continuous traffic cannot extend bootstrap indefinitely. Deadline expiry requests one
authoritative full sweep. Until that succeeds, first-seen tail frames remain bootstrap
snapshot data while changes to already observed streams stay actionable; this recovers
warm-up transitions without turning a slow dump tail into targeted-refresh bursts. Full polls and targeted
refreshes carry monotonic observation IDs; the per-stream claim is held through trigger
send so rows cannot publish out of order. A targeted read newer than an in-flight poll is
merged into one stable presence snapshot used by source leases, vanish detection, admitted
runtime reconciliation, and freshness pruning. It suppresses absence only for that stream;
the next authoritative poll confirms or removes it, and boot reconciliation still completes.
Failed targeted refreshes request a full sweep without reserving freshness
or stamping the refresh throttle. Failed full sweeps retry with bounded jittered exponential
backoff; CAS contention waits briefly for the already-running poll instead of being classified
as a Mist failure, and that poll's success completes bootstrap. Stream-end frames rely on the
normal vanish diff rather than requesting an all-stream replay. Successful fallback sweeps are debounced
to one per two seconds, and stream-frame dedup survives socket reconnects so a repeated
initial dump is not emitted as a fresh change set. Socket dedup, refresh-throttle,
pending-name, and observation maps are bounded; authoritative inventories prune reconnect
dedup entries for streams no longer present, but only when those entries are not newer
than the inventory snapshot. Targeted response ordering is assigned at request start and
registered only after a successful response, preventing a slow pre-poll request from
reviving state removed by the newer poll. Observation-cap overflow switches the
accelerator to poll-only mode until a bounded authoritative inventory clears it.

Source leases use a 10-second continuous-missing dwell and admitted runtime streams use
a 20-second continuous-missing dwell after their 30-second minimum age. These are time
windows rather than poll counts, so accelerator sweeps cannot shorten reconciliation.

`helmsman_control_delivery_outcomes_total` uses these bounded pairs:
`durable/{persisted,sent,confirmed,persist_failed}`, `bounded/evicted`, and
`ephemeral/dropped`. Alert on `persist_failed`, `evicted`, and `dropped`.
`helmsman_control_outbox_scan_errors_total.phase` is one of `drain_read`,
`drain_decode`, `quarantine_rename`, `metrics_readdir`, `metrics_stat`,
`quarantine_stat`, or `quarantine_remove`.

Foghorn exposes `foghorn_artifact_deletion_outcomes_total{outcome}` for point
deletion decisions (`applied`, `fenced`, `absent`, `parent_missing`, or
`error`). `fenced` means a newer node-clock placement defeated the deletion;
`absent` is an idempotent replay, while `parent_missing` identifies a signal
for an artifact no longer in the local catalog. Navigator exposes
`navigator_config_seed_apply_ack_outcomes_total{state,outcome}`; `state` is
`applied` or `pending_apply`, and `outcome` is `accepted`, `stale`, `revoked`,
`missing_parent`, `filtered`, or `error`. `stale` means the seed/delivery fence
did not advance; `revoked` means the tenant/cluster authority carries a
revocation tombstone, so a revocation racing an ACK is distinguishable from an
ordinary replay; `missing_parent` means alias authority disappeared before the
ACK acquired its parent lock. Navigator's DNS worker also exposes
`navigator_dns_write_back_cas_misses_total` (in_dns write-backs skipped because
an ACK advanced the row mid-publish — a sustained rate means something keeps
moving rows under the publisher),
`navigator_dns_legacy_continuity_rides_total` (publish-pass occurrences of
versionless pre-upgrade rows retained as continuity members — sustained
non-zero after a rollout means edges never re-ACKed a revision), and
`navigator_dns_legacy_continuity_expired_total` (continuity members demoted by
the 30-day age bound). Navigator's DNS manager exposes
`navigator_dns_without_healthy_nodes_since_timestamp_seconds{cluster,service_type}`:
the Unix time since which a cluster service has registered nodes but none
healthy, so its published DNS is kept unchanged. The labelset exists only while
that state lasts; `time() - value` is how long it has lasted. Navigator logs the
state at warn when it begins and once an hour while it lasts, and at info when
a node is healthy again. `filtered` means local or connected authority
excluded a tenant bundle; `error` counts only unresolved tenant outcomes
deferred by an authority failure before the database write. A mixed batch can
increment both without double-counting an outcome. Foghorn exposes
`foghorn_config_seed_apply_ack_outbox_pending`,
`foghorn_config_seed_apply_ack_outbox_oldest_pending_seconds`, and
`foghorn_config_seed_apply_ack_outbox_quarantined`, and
`foghorn_config_seed_apply_ack_outbox_outcomes_total{outcome}`. The bounded
outcomes are `enqueued`, `deduplicated`, `stale`, `enqueue_error`, `delivered`,
`retry`, `retry_error`, `settle_error`, `superseded`, `quarantined`,
`quarantine_error`, and `scan_error`. `stale` is an older seed rejected by the
per-node durable row; `deduplicated` is an equivalent current-seed projection.
Quarantined
rows are retained but are not pending; a future same- or newer-seed result can
repair them. Alert on sustained pending age and on `enqueue_error`,
`retry_error`, `settle_error`, `quarantine_error`, or `scan_error` increases;
the quarantine gauge and `quarantined` outcome require inspection of retained rows.

### Helmsman local callers

| Metric                                            | Type    | Labels               | Meaning                                                                            |
| ------------------------------------------------- | ------- | -------------------- | ---------------------------------------------------------------------------------- |
| `helmsman_local_auth_refusals_total`              | Counter | `endpoint`, `reason` | Requests to a loopback listener refused because the caller did not know the secret |
| `helmsman_local_auth_old_triggers_accepted_total` | Counter | none                 | Trigger calls accepted without the token while Mist moves to URLs that have it     |
| `helmsman_local_auth_old_triggers_accepted`       | Gauge   | none                 | `1` while trigger calls without the token are accepted, `0` while they are refused |

`endpoint` is the registered route, never the requested path, and `reason` is
`missing`, `wrong` or `proxied` (a trigger call that crossed a reverse proxy).
Every pair is pre-initialised. On a settled edge any increase of the refusals is
a probe or an outdated CLI. The log has one line per route and reason a minute,
with the number of refusals it left out.

### Helmsman playback grant refusals

| Metric                                   | Labels   | Meaning                                                             |
| ---------------------------------------- | -------- | ------------------------------------------------------------------- |
| `helmsman_playback_grant_refusals_total` | `reason` | Viewer requests and sessions the edge refused on its playback grant |

`reason` is bounded and pre-initialised: `no-grant`, `grant-expired`,
`new-sessions-blocked` (prepaid balance spent), `connected-policy` (webhook
policy, decided only by Foghorn), `revoked` (a held session of a stream whose
authority was revoked), `stopped` (a held session Foghorn stopped), the origin
reasons `origin-unobservable`, `origin-missing`, `origin-not-allowed`, the token
reasons Foghorn's evaluator uses (`missing-token`, `no-active-keys`, `jwt-*`),
and `other`. A new session refused while Foghorn could not decide counts once;
a held session refused on a newer grant counts once, and the `USER_NEW` Mist
re-runs for it, answered from the stored refusal, does not count again. The
matching log lines carry the token's key ID and never the token.

### Periscope Ingest write batching

Periscope Ingest inserts each Kafka poll batch's rows with one ClickHouse INSERT per statement (see [analytics-pipeline.md](../architecture/analytics-pipeline.md), "Write batching").

| Metric                                          | Type      | Labels            | Meaning                                                                                                                                                    |
| ----------------------------------------------- | --------- | ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `periscope_ingest_write_batch_records`          | Histogram | none              | Kafka records per poll batch whose rows were inserted together                                                                                             |
| `periscope_ingest_clickhouse_inserts_total`     | Counter   | `table`, `status` | INSERT statements sent to ClickHouse, batched or direct; `status` is `success` or `error`                                                                  |
| `periscope_ingest_write_insert_rows`            | Histogram | `table`           | Rows per successful INSERT                                                                                                                                 |
| `periscope_ingest_handler_writes_total`         | Counter   | `table`, `status` | Handler write outcomes: `attempt`, `success`/`inserted` (rows accepted for insert), `error`, and quarantine or skip classifications; not INSERT statements |
| `periscope_ingest_write_flush_duration_seconds` | Histogram | none              | Time to insert one poll batch's rows, including retries of transient ClickHouse failures                                                                   |
| `periscope_ingest_ingest_delay_seconds`         | Histogram | none              | Per record, seconds from its Kafka timestamp to the INSERT of its poll batch: end-to-end ingest lag                                                        |
| `periscope_ingest_duplicate_rows_total`         | Counter   | `table`           | Rows of a redelivered or mirrored Kafka record dropped because their `ingest_id` was already stored or already in the batch                                |

`periscope_ingest_kafka_consumer_lag` remains the backlog in records; `ingest_delay_seconds` is the same lag in time.

### Foghorn node inventory persistence

Foghorn writes each node's reported inventory to the placement table through a per-node writer with a write lane and a presence-refresh lane (see [durable-media-storage.md](../architecture/durable-media-storage.md), "Durable inventory writes").

| Metric                                  | Type      | Labels           | Meaning                                                                                                                                                                                                                                                                  |
| --------------------------------------- | --------- | ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `node_inventory_snapshots_total`        | Counter   | `outcome`        | Accepted snapshots: `unchanged` (no write needed), `queued` for the write lane, or `coalesced` into a snapshot already waiting                                                                                                                                           |
| `node_inventory_writes_total`           | Counter   | `kind`, `result` | Database writes: `kind` is `full`, `diff`, `refresh`, or `warm` (presence of a node whose first write on this replica is still queued); `result` is `ok`, `stale` (a newer report owns the node), `failed`, or `mismatch` (a refresh found fewer copies and re-verifies) |
| `node_inventory_write_duration_seconds` | Histogram | `kind`           | Duration of one database write, including its follow-up statistics and in-progress updates; a `refresh` or `warm` runs from its batch's start to the end of the transaction that refreshed that node, without the batch's later parts or stale-copy sweep                |
| `node_inventory_pending_nodes`          | Gauge     | none             | Nodes with a snapshot waiting for the write lane                                                                                                                                                                                                                         |
| `node_inventory_presence_age_seconds`   | Gauge     | none             | Age of the oldest presence refresh among still-reporting nodes; relay and federation stop serving an origin copy older than 90 s                                                                                                                                         |

Alert on `node_inventory_presence_age_seconds` above 60 and on sustained `failed` or `mismatch` writes.

### Foghorn unsaved recordings

| Metric                                | Type  | Labels | Meaning                                                                                                                                                                                         |
| ------------------------------------- | ----- | ------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `unsaved_artifact_oldest_age_seconds` | Gauge | none   | Time since creation of the oldest `ready` clip or VOD that has never had a copy in object storage; 0 when there is none. A failed read keeps the last value. Every replica reads the whole cell |

`FoghornArtifactUnsaved` fires above 6 hours. The asset is named in the logs, never in a label.

### Foghorn abuse signals

| Metric                                  | Type    | Labels                                                                   | Meaning                                                                                                                                                                   |
| --------------------------------------- | ------- | ------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `foghorn_abuse_stream_viewers`          | Gauge   | `tenant_id`, `stream_id`, `playback_id`, `rules`, `severity`, `evidence` | Viewers of a live stream whose abuse findings alert. Only flagged streams have a series; it is deleted when the stream stops matching or ends                             |
| `foghorn_abuse_publish_refusals_total`  | Counter | `tenant_id`, `reason`                                                    | Refused publishes whose reason is `account_suspended` or contains `block`, and push targets or pull sources refused as `blocklisted_target`; tenant empty when unresolved |
| `foghorn_abuse_evaluation_errors_total` | Counter | `source`                                                                 | Abuse evaluator reads that failed: `quartermaster` (tenant age) or `commodore` (titles and endpoint hosts)                                                                |

These are the one exception to the no-tenant, no-stream label rule: the alert has to name the
account and stream an operator must act on, and Lookout builds the incident from the labels. The
series stay bounded because only flagged streams and suspended or blocklisted actors have one, and
`evidence` is cut at 160 bytes. See [lookout.md](../architecture/lookout.md#abuse-incidents).

## Prometheus Metric Wiring Policy

These rules govern how service-side Prometheus metrics are declared, updated, and cleaned up. They apply to every `*_total` counter, `*_seconds` histogram, and gauge exposed on a service's `/metrics` endpoint.

### Pre-initialization of bounded labelsets

For metrics whose label cardinality is bounded and known ahead of time (e.g. `status="ok"|"error"`, fixed operation enums), pre-initialize each expected labelset to zero at service startup so the series appears immediately in `/metrics`:

```go
counter.WithLabelValues("create", "ok").Add(0)
counter.WithLabelValues("create", "error").Add(0)
```

This must ship in the same change that wires the actual increment site — never earlier. Pre-initializing a metric that has no real updater paints a permanent zero series and hides the missing wiring. A declared-but-never-updated metric showing as null in Grafana is a feature: it surfaces unwired code paths.

### Dynamic labelsets

For labels with unbounded or runtime-dependent values (`tenant_id`, `stream_id`, `node_id`, `partition`), do not pre-initialize. Dashboard queries must tolerate cold series with `… or vector(0)` or similar.

### Stale labelset cleanup for gauges

A `GaugeVec` keyed by a dynamic label accumulates dead labelsets forever unless the application explicitly deletes them. Two patterns:

- **Per-cycle truth (poller/reconciler):** Track the set of label values observed in the current cycle. Diff against the previous cycle and call `vec.DeleteLabelValues(...)` for each labelset that disappeared. Helmsman's `emitClientLifecycle` is the reference implementation (`api_sidecar/internal/handlers/poller.go`).
- **Lifecycle-driven:** Pair every `Inc()` with a matching `Dec()` on the corresponding teardown path. The Dec must run on the real lifecycle event (connection close, client retire), not in a resolver `defer` that fires when the resolver returns.

Use the **app-declared labels** of the GaugeVec — never scrape-target labels added by vmagent (`instance`, `node_id`-as-target-label, etc.) which do not exist in the vec.

### When to remove a metric

Remove only when the architecture cannot produce the event. Examples:

- A `kafka_consumer_lag` gauge in a service that has no Kafka consumer.
- A `dns_queries_total` counter in a service that does not run a DNS server.

Do not remove a metric simply because production has not exercised the code path yet.

### Counter vs gauge for connection-pool / system stats

For Go `database/sql` connection-pool stats, register `prometheus.NewGaugeFunc` / `NewCounterFunc` that read `db.Stats()` at scrape time. Do not start a background goroutine + ticker — that introduces sampling drift, a context lifecycle, and a goroutine to leak.

Register every pool of a service in one `RegisterDBStats` call. Each series carries a `pool` label: `primary` for a service with one pool; Commodore, Quartermaster and Bosun split theirs into `foreground` and `background`; Foghorn splits its budget into `foreground` (request paths), `background` (periodic jobs, outbox drains, recovery loops), `live` (thumbnails of live streams) and `inventory` (node inventory persistence). Dashboards and alerts select by metric name and sum or split by `pool`.

Standard names:

| Metric                                     | Type        | Source                              |
| ------------------------------------------ | ----------- | ----------------------------------- |
| `<service>_db_open_connections`            | GaugeFunc   | `db.Stats().OpenConnections`        |
| `<service>_db_in_use_connections`          | GaugeFunc   | `db.Stats().InUse`                  |
| `<service>_db_idle_connections`            | GaugeFunc   | `db.Stats().Idle`                   |
| `<service>_db_wait_count_total`            | CounterFunc | `db.Stats().WaitCount`              |
| `<service>_db_wait_duration_seconds_total` | CounterFunc | `db.Stats().WaitDuration.Seconds()` |

The wait counters say that a pool ran short, not who held it. Every pool opened by `database.Connect` also
exposes its connection holds, labelled `service`, `pool` (`database.Config.Pool`, the same names as above),
`routine` (the function that started the goroutine, such as `jobs.(*ChapterSweeper).run`) and `caller` (the
first function outside `database/sql`, the driver and `pkg/database` that took the connection, often the sqlc
query):

| Metric                                              | Type    | Meaning                                                   |
| --------------------------------------------------- | ------- | --------------------------------------------------------- |
| `frameworks_database_connection_holds_total`        | Counter | Connections handed out                                    |
| `frameworks_database_connection_hold_seconds_total` | Counter | Time from hand-out to return, waits for the pool excluded |
| `frameworks_database_connection_long_holds_total`   | Counter | Holds of at least one second                              |

`topk(10, sum by (routine) (rate(frameworks_database_connection_hold_seconds_total{service="foghorn",pool="background"}[5m])))`
names the work that keeps a pool busy.

### gRPC metrics interceptor placement

Public node-bound source lookups expose
`foghorn_source_authorization_rejected_total{reason}`. The bounded reasons are
`authority_unavailable` (stream ownership could not be resolved within the
lookup budget) and `cluster_not_authorized` (the signed caller cluster is not
usable for the resolved stream tenant). The metric is incremented before local
origin selection, federation, replication scheduling, or source-success event
emission and never labels tenant, stream, node, or cluster IDs. Quartermaster's
method-level lifecycle/read denials use the existing
`quartermaster_grpc_requests_total{method,status}` counter; alert on sustained
`PermissionDenied` or `Unauthenticated` changes by bounded method name.

The remaining edge-hardening signals are likewise bounded:

| Metric                                                     | Labels                     | Meaning                                                                                                                                                                                                  |
| ---------------------------------------------------------- | -------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `quartermaster_node_identity_rejections_total`             | `reason`                   | Strict fingerprint proof rejection (`keyless`, `invalid_stored_key`, or `key_mismatch`)                                                                                                                  |
| `quartermaster_billing_entitlement_stale_total`            | none                       | Purser observation rejected by Quartermaster's timestamp fence                                                                                                                                           |
| `quartermaster_dns_backstop_repairs_total`                 | `resource`, `action`       | Desired/applied alias or custom-domain drift repaired                                                                                                                                                    |
| `quartermaster_navigator_outbox_failures_total`            | `resource`                 | Alias/custom-domain delivery failed and remains retryable                                                                                                                                                |
| `quartermaster_navigator_outbox_pending`                   | `resource`                 | Incomplete alias/custom-domain hand-offs awaiting convergence                                                                                                                                            |
| `quartermaster_health_poller_suppressed_rounds_total`      | none                       | Health poll rounds that got a healthy answer from at most one host while instances on two or more other hosts failed, and so kept those instances healthy (`docs/architecture/multiregion.md`)           |
| `quartermaster_health_poller_held_verdicts_total`          | none                       | Failed health probes that suppressed rounds did not record as unhealthy                                                                                                                                  |
| `purser_tier_access_reconciliation_failures_total`         | `operation`                | Tier access or DNS entitlement reconcile failed (`reconcile`, `revoke`, `sweep`, or `sweep_item`)                                                                                                        |
| `purser_operator_grant_expiry_failed_items`                | none                       | Gauge of subscriptions with failed grant expiry, including cancelled subscriptions; replicated global count, aggregate with max rather than sum; retains the last successful count when a read fails     |
| `commodore_tenant_account_closure_failed_items`            | none                       | Gauge of tenant closures awaiting Quartermaster after a failed attempt; replicated global count, aggregate with max; retains the last successful count when a read fails                                 |
| `purser_operator_grant_expiry_repeatedly_failed_items`     | none                       | Gauge of outstanding grant expiries with at least two failed attempts; used by the recovery alert, aggregate replicas with max                                                                           |
| `commodore_tenant_account_closure_repeatedly_failed_items` | none                       | Gauge of outstanding Quartermaster synchronizations with at least two failed attempts; used by the recovery alert, aggregate replicas with max                                                           |
| `purser_operator_grant_expiry_read_failures_total`         | none                       | Counter of failed expiry-queue or failed-item count reads; the recovery alert also fires for repeated read failures over two minutes sustained for five minutes, aggregated with max across replicas     |
| `purser_free_fallback_repeatedly_failed_items`             | `stage` (`move`, `notice`) | Outstanding Free fallback work with at least two failed attempts; aggregate replicas with max; the last good count survives inventory read failures                                                      |
| `purser_free_fallback_read_failures_total`                 | none                       | Failed reads of the Free fallback queue or failure counts; initialized at startup; repeated failures also drive its recovery alert                                                                       |
| `purser_operator_grant_notice_repeatedly_failed_items`     | none                       | Operator grant ending (seven days ahead) or ended emails not yet sent after at least two failed attempts; aggregate replicas with max; the last good count survives read failures                        |
| `purser_operator_grant_notice_read_failures_total`         | none                       | Failed reads or writes of the operator grant notice queue                                                                                                                                                |
| `commodore_tenant_account_closure_read_failures_total`     | none                       | Counter of failed closure-queue count reads; the recovery alert also fires for repeated read failures over two minutes sustained for five minutes, aggregated with max across replicas                   |
| `commodore_tenant_erasures_open_items`                     | none                       | Gauge of account erasure requests that have not completed, or whose daily recheck found data that is not confirmed gone; replicated global count, aggregate with max                                     |
| `commodore_tenant_erasures_stalled_items`                  | none                       | Gauge of open account erasures in which no service erased a row or finished for a week, and of completed ones whose recheck got no clean answer for a week; drives the erasure alert, aggregate with max |
| `commodore_tenant_erasure_read_failures_total`             | none                       | Counter of failed erasure-queue count reads; repeated failures also drive the erasure alert                                                                                                              |
| `commodore_tenant_suspension_sync_failed_items`            | none                       | Gauge of suspension changes Quartermaster has not confirmed after a failed delivery; replicated global count, aggregate with max; retains the last successful count when a read fails                    |
| `commodore_tenant_suspension_sync_repeatedly_failed_items` | none                       | Gauge of the same changes with at least two failed deliveries; used by the delivery alert, aggregate replicas with max                                                                                   |
| `commodore_tenant_suspension_sync_read_failures_total`     | none                       | Counter of failed reads of those counts; the delivery alert also fires for repeated read failures                                                                                                        |
| `commodore_account_ingest_stop_oldest_pending_seconds`     | `cell`                     | Seconds since the oldest pending session stop was first enqueued, per cell its last attempt failed on; `unknown` when no cell was reached; a cell's series is removed once it holds no stop              |
| `purser_media_authority_refresh_pending`                   | none                       | Current incomplete media-authority refresh obligations                                                                                                                                                   |
| `purser_media_authority_refresh_oldest_pending_seconds`    | none                       | Seconds since the oldest incomplete obligation was first enqueued, unaffected by delivery retries                                                                                                        |
| `purser_media_authority_refresh_failures_total`            | `stage`                    | Refresh delivery, reconciliation, completion-fence, or queue-observation failure                                                                                                                         |
| `purser_media_authority_refresh_completions_total`         | `outcome`                  | Completed refresh attempts (`delivered` or safely `superseded`)                                                                                                                                          |
| `purser_media_authority_refresh_worker_ready`              | none                       | `1` only while the durable worker has both database and Commodore dependencies                                                                                                                           |
| `purser_fx_rate_reference_age_seconds`                     | `currency`                 | Seconds since the start of the newest stored ECB reference date; missing observations remove the series so database outages cannot freeze a healthy value; conversions refuse beyond 5 days              |

Quartermaster's media-authority refresh outbox exposes the same queue signals as
Purser's: `quartermaster_media_authority_refresh_pending`,
`quartermaster_media_authority_refresh_oldest_pending_seconds` (measured from the
oldest unfinished obligation, so folding a newer change into a row does not make
a stuck queue look young), and
`quartermaster_media_authority_refresh_failures_total{stage}` with stages
`commodore_delivery`, `complete`, `superseded_release`, `completion_fence_miss`,
and `observe`.

Commodore's media-authority refresh queue holds one obligation per target and
lane (`event`, `bulk`, `ingest_revocation`, `object_deadline`, `tenant_deadline`), so every series
below is bounded by lane, target kind, settlement outcome, or publish cause. The
gauges are refreshed every thirty seconds from partial indexes; none of them
reads a table in proportion to the catalog:

| Metric                                                      | Labels                    | Meaning                                                                                                                                                                                                                                                                                                                                                                                                           |
| ----------------------------------------------------------- | ------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `commodore_media_authority_refresh_pending`                 | `lane`                    | Obligations that are due and not yet settled; ingest_revocation includes delivery waiting in backoff                                                                                                                                                                                                                                                                                                              |
| `commodore_media_authority_refresh_oldest_pending_seconds`  | `lane`                    | Seconds the oldest due obligation has waited (ingest_revocation measures from first enqueue, including backoff); a scheduled renewal counts from its due time, not from when it was scheduled                                                                                                                                                                                                                     |
| `commodore_media_authority_refresh_parked`                  | `target_kind`             | Targets that cannot compile until source state changes (`tenant`, `live_stream`, `artifact`, `tenant_media_objects`)                                                                                                                                                                                                                                                                                              |
| `commodore_media_authority_refresh_settlements_total`       | `lane`, `outcome`         | How a claimed obligation settled: `completed` (published), `noop` (unchanged), `superseded`, `transient`, `parked`, or `dormant` (a renewal of an authority nobody uses)                                                                                                                                                                                                                                          |
| `commodore_media_authority_expired_warm`                    | `authority_kind`          | Authorities still being renewed whose current version has run out; zero unless renewal is failing to reach an authority in use                                                                                                                                                                                                                                                                                    |
| `commodore_media_authority_revocation_check_failures_total` | `stage`                   | Failed compile-failure access checks: `previous_read`, `previous_decode`, `playback_source_read`, `placement_read`, or `deny_publish`. Authority IDs are in logs, not metric labels. Any increase raises `MediaAuthorityRevocationCheckFailed`; it resolves after ten minutes without another failure.                                                                                                            |
| `commodore_media_authority_versions_published_total`        | `authority_kind`, `cause` | Why a version was published: `content`, `targets`, `validity`, or `renewal`. `noop` settlements publish nothing                                                                                                                                                                                                                                                                                                   |
| `commodore_media_authority_early_renewals_total`            | `authority_kind`          | Renewals published while the replaced version had used less than a quarter of its validity (renewal is due at a third); any sustained rate is a scheduling defect                                                                                                                                                                                                                                                 |
| `commodore_media_authority_rejected_deliveries`             | `authority_kind`          | Current-version deliveries a cell refused on a precondition; retrying cannot converge them                                                                                                                                                                                                                                                                                                                        |
| `foghorn_media_authority_fetches_total`                     | `outcome`, `lookup`       | What came of each decision that asked Commodore for an authority (every path: triggers, placement and federation, playback API, background refresh): `applied`, `nothing` (none for this cell, or recently asked), `unavailable`, `not_installed` (no Commodore to ask, or one that predates fetching). `lookup` is the key kind asked by: `by_authority`, `by_playback`, `by_internal_name`, `by_tenant`, `none` |
| `foghorn_media_authority_managed_stream_sets_total`         | `outcome`                 | One outcome per cluster set filtered from a local desired-set read: `complete`, `incomplete`, `unmarked` (no readiness marker); one per failed read: `error` (query failed) or `cancelled`. An incomplete set preserves other tenants and cannot retract sources.                                                                                                                                                 |
| `foghorn_placement_membership_snapshot_age_seconds`         | none                      | Seconds since Quartermaster last confirmed the placement membership (cell clusters, active flags, edge-node admission) this replica places from, through its watch stream or 60-second read; before a first membership, seconds since process start; zero while Quartermaster predates membership and inventory is read per request. `FoghornPlacementMembershipUnconfirmed` fires above 120                      |
| `foghorn_placement_pair_reads_total`                        | `result`                  | Placement authority pair reads on one Foghorn replica: `hit` (a kept pair, at most one second old, or a read already in flight), `miss` (read from the cell database and kept), `bypass` (read and not kept: absent, failed, hard-expired, or changed during the read)                                                                                                                                            |

`commodore_media_authority_observation_timestamp_seconds` is the Unix timestamp
of the last successful complete queue observation (no labels). Its stale alert
detects database timeouts that would otherwise leave refresh/expiry gauges frozen.
Negative authority lookups count as `nothing`, not a fetch outage.

The node-identity census itself is the secret-free scanned/skipped count emitted
by the required `quartermaster_node_identity_keys_v0_3_0` data migration. Node,
tenant, cluster, hostname, fingerprint, and token values never appear as metric
labels.

When a service exposes `<svc>_grpc_requests_total{method,status}` + `<svc>_grpc_request_duration_seconds`, wire it as a `grpc.UnaryServerInterceptor` placed **outermost** in the interceptor chain. Sitting after the auth interceptor hides every `Unauthenticated` / `PermissionDenied` rejection, which is precisely the failure-rate signal we want to see.

Chain order: `GRPCMetricsInterceptor → GRPCLoggingInterceptor → GRPCAuthInterceptor → handler`. The status label is `"ok"` on success, otherwise `status.Code(err).String()` (e.g. `"Unauthenticated"`).

### Naming and double-prefix trap

`pkg/monitoring/metrics.go` `NewCounter` / `NewGauge` / `NewHistogram` already prepend `serviceName + "_"`. Never pass a name that itself begins with the service name — the result is a double-prefixed metric (`<svc>_<svc>_*`).

### Purser provider recovery

Purser provider recovery exports `purser_provider_webhook_inbox_repeatedly_failed_items`
(gauge, recovery items with repeated failures or settlement waits over fourteen days) and
`purser_provider_webhook_inbox_read_failures_total` (counter, inventory read failures).
The gauge retains its last good value on a failed read. Both have no labels.
`PurserProviderWebhookInboxStuck` takes the maximum across replicas and covers
provider activation or paid tier upgrades held by incomplete metering, scheduled
downgrades the provider has not confirmed, expired checkout
cancellation, tenant billing closure, refunds, and repeated inventory read failures. A single failure
is quiet; pending reservations and bank-transfer settlement waits under fourteen days
are not failures. Failure and wait counts accumulate separately; switching between
waiting and failure never resets the unresolved age or repeated-failure count.
Use `frameworks admin billing recovery list` for retry status and errors.

`purser_tier_downgrades_held_items` (gauge, no labels) counts downgrades the provider
confirmed that are still unapplied 26 hours after their effective time, past the daily
applier cycle. It is read on the same 30-second cycle as the inventory and retains its
last good value on a failed read. A failed read increments
`purser_tier_downgrades_held_read_failures_total` (counter, no labels), not the inbox
read-failure counter, so it does not raise `PurserProviderWebhookInboxStuck`. `PurserTierDowngradeHeld` takes the maximum
across replicas. Those customers are refused tier changes, usually because the closing
invoice is held in manual review. `frameworks admin billing recovery list` lists the
held downgrades, and `frameworks admin billing recovery downgrade --tenant-id <uuid>
--reason <text>` shows what holds one and, once confirmed, closes the period and applies
it. `frameworks admin billing set-tier` remains the override.

`purser_payment_reversals_flagged_total` (counter, label `reason`: `won_dispute`,
`refund_failed`, `exceeds_payment`, `after_won_dispute`) counts payment reversals as they are flagged for
operator review. `PurserPaymentReversalFlagged` fires for an hour after each flag, summed
across replicas per reason. `purser_payment_reversals_needing_review_items` (gauge, no
labels) counts every reversal still flagged, read on the inventory cycle; a failed read
keeps the last good value. `frameworks admin billing recovery list` lists them.

### Purser Livepeer gateway funding

Purser reads each Livepeer gateway's TicketBroker balances every five minutes, label
`gateway` (wallet address). `livepeer_deposit_eth`, `livepeer_reserve_eth` and
`livepeer_eth_balance` are gauges in ETH. `livepeer_deposit_low` and `livepeer_reserve_low`
read 1 while that balance is below `LIVEPEER_DEPOSIT_LOW_THRESHOLD`, the top-up policy
threshold at which Purser refills it from the top-up wallet; they do not mean payments fail.
Aggregate replicas with max. `livepeer_funding_alerts_total` (counter, label `reason`)
counts top-ups that were needed and did not happen; `livepeer_eth_topups_total` counts sent
top-ups. The estimated runway at the recent drain rate is logged, not exported.

### Shared-package metrics

A metric registered by a shared package carries the service as a `service` label instead of a name prefix, so one dashboard query covers every service.

| Metric                                  | Type    | Labels    | Meaning                                                                                                                                                                  |
| --------------------------------------- | ------- | --------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `config_reload_failures_total{service}` | Counter | `service` | SIGHUP reloads that failed (`pkg/server`). The previous configuration stays in effect; the Error log names the keys and `/debug/config` shows the last failure and time. |

## Publisher admission latency

`foghorn_publisher_admission_duration_seconds{phase,outcome}` is a histogram in
seconds. Its bounded phases are `queue`, `total`, `authority_preflight`, `lease`,
`prepare`, `redis_cas`, `confirm`, and `settle`; outcomes are `success`, `error`,
`deadline`, and `cancelled`. No tenant, stream, node or execution identifiers are
labels. Compare total/phase tails with the edge's remaining response lifetime.
Database phases include pool and lock waiting; use the existing pool metrics
and database diagnostics to separate those causes. The lease phase includes the
central call and exceptional ended-owner recovery. SQL call-count bounds are
checked by the WAN regression rather than inferred from histogram samples.

`foghorn_publisher_admission_recovery_oldest_pending_seconds{queue}` is the age
in seconds of the oldest pending item. Its bounded queues are `settlement`,
`abandonment`, and `lease_release`. Settlement starts when an abandonment marker
is created or an unconfirmed admission's response window expires; abandonment
starts at its marker, and lease release starts when its session ends. A long
running publisher therefore does not create an old backlog when it first ends.
The leader advances the age from its last successful observation during database
or authority outages and retry backoff. Empty queues and followers publish zero;
tenant, node, stream and execution identifiers are never labels.

### Bootstrap, reservation attribution and placement replicas

`foghorn_federation_placement_replica_duration_seconds{phase,outcome}` measures
one remote placement attempt. `phase` is `observe` or `prepare`; `outcome` is a
gRPC status code. Structured logs carry cell, address, attempt index, authority
and generation fences, duration and remaining caller/attempt budget. Tenant,
stream, node and replica identities are never metric labels.

Periscope metering exposes `periscope_metering_billing_reservation_tenant_snapshots_total`
with `outcome=blocked_attribution|send_failed|acknowledged`. Acknowledged means
Kafka accepted that tenant's reports; PostgreSQL bookkeeping can still fail and
cause idempotent replay. Its `billing_reservation_unresolved_tenants` and
`billing_reservation_unresolved_oldest_age_seconds` gauges, under the same
service prefix, describe the last successfully read source snapshot. Query or
scan failure preserves the previous gauges and fails the worker; it cannot
turn missing input into zero holds. Neither gauge has tenant labels.

### Interactive session revocation projections

`auth_session_revocation_feed_connected` reports an established event source for
this replica. Backend sources are independent Kafka partition readers; a consumer
shared between replicas is insufficient. `auth_session_revocation_snapshot_synchronized`
reports whether the last recovery read confirmed named and user-wide coverage.
`auth_session_revocation_snapshot_timestamp_seconds` is the local start time of
the last successful complete recovery read. `auth_session_revocation_projection_ready`
reports a hydrated projection within the two-minute authority freshness bound.
`auth_session_revocation_entries` counts retained named and user-wide revocations;
`auth_session_revocation_feed_failures_total` counts event and recovery failures.
These series have no tenant, user, session or token labels.

The shared feed's connectivity gauge describes sources it owns. Bridge and
Signalman apply events through their existing subscription/consumer adapters;
their adapter connectivity metrics describe those paths. The backend doctor
requires connectivity only for the seven projections with owned Kafka readers.

Source connectivity alone does not prove authority freshness or outbox health.
The doctor requires connected, synchronized and ready backend projections. A
fresh snapshot can still serve requests briefly through an event outage, but the
outage is not reported as healthy. Known revocations survive degraded delivery;
otherwise valid interactive requests return Unavailable when the projection is
unhydrated or the authority bound expires.

### Network observation delivery

The network-observer `/metrics` endpoint reports `network_observer_health_read_success`
(gauge), `network_observer_inbox_pending_records` and
`network_observer_inbox_oldest_pending_seconds` (gauges by observer), and
`network_observer_inbox_rejected_records_total` (durable counter of rejected
observations by observer/code).
Prober control health supplies `network_observer_prober_last_work_timestamp_seconds`,
`network_observer_prober_pending_records`,
`network_observer_prober_oldest_pending_seconds`,
`network_observer_prober_clock_skew_seconds` (gauges; clock offset is the minimum
proved by the control request interval, excluding transit uncertainty), and
`network_observer_prober_dropped_records_total` and
`network_observer_prober_quarantined_records_total` (durable counters). Observer identities
are bounded by enrollment limits; no endpoint URI or customer identity is a label.
Backlog does not disable intake readiness: reception must remain available to drain
retained measurements. Collection health and intake readiness are distinct signals.
