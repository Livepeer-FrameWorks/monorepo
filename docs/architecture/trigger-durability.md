# Trigger durability

Final/accounting Mist triggers (USER_END, STREAM_END, PUSH_END, PUSH_INPUT_CLOSE, RECORDING_END, RECORDING_SEGMENT, LIVEPEER_SEGMENT_COMPLETE, PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE) carry ground-truth lifecycle facts. This page describes the durable delivery contract after Helmsman has accepted one of those HTTP posts. Managed live-restream `PUSH_END` is converted to a URI-free `RESTREAM_STATUS_FINAL` before persistence; its raw body is not a durable record. Mist's asynchronous trigger transport does not read the HTTP response, so the guarantee does not cover a connection failure or Helmsman failure before the local WAL append. A Helmsman self-update keeps the listening socket open: the old program answers the trigger connections it has accepted, for up to three seconds, and later ones wait for the new program; a crash or a restart by the supervisor refuses them.

## Why it exists

Before this layer, `HandleUserEnd` in `api_sidecar/internal/handlers/handlers.go` responded `200 OK` to Mist immediately, then forwarded the parsed trigger to Foghorn (`api_balancing`) over the `HelmsmanControl` bidi stream with `stream.Send(...)`. A successful `Send` only means "queued on the bidi stream"; Helmsman had no way to know whether Foghorn received the message, whether Foghorn forwarded it to Decklog (`api_firehose`), or whether Decklog's Kafka publish committed. A network blip, Foghorn restart, or Kafka backpressure between accept and publish silently dropped the trigger. The accounting downstream then under-billed without surfacing anything.

The durability layer closes the gap with three changes:

1. Helmsman persists the trigger to a local write-ahead log before returning from the webhook handler.
2. Foghorn emits a `MistTriggerAck` only after Decklog's `SendEvent` returns success (Decklog returns success only after its Kafka publish commits — so a positive ack means the trigger is durably ingested).
3. Helmsman waits for the positive ack before truncating the WAL row. On disconnect, restart, or negative-but-retryable ack, the entry stays on disk and replays.

The scope is intentionally narrow: only the eight final/accounting trigger classes above are wrapped. For managed live restreams, a valid locally correlated final is wrapped as `RESTREAM_STATUS_FINAL`; an unmapped or malformed live `PUSH_END` is rejected without copying a possibly credential-bearing raw body to disk. Best-effort triggers (`STREAM_BUFFER`, `LIVE_TRACK_LIST`, `THUMBNAIL_UPDATED`, and `PROCESS_EXIT`) stay on the fire-and-forget path. Blocking policy triggers have their own synchronous outcome contract; see [Mist trigger contract](mist-trigger-contract.md).

## Separate media-control completion outbox

`<HELMSMAN_STATE_DIR>/control-outbox` is a second, distinct durability mechanism.
It protects replay-safe terminal Helmsman-to-Foghorn transitions: terminal
processing results (but not `cache_update` observations), `DVRStopped`,
`SyncComplete`, `ThumbnailUploaded`, `ArtifactDeleted`, DVR segment upload/drop
results, node-update apply results, and config-seed apply results. Processing/DVR
progress, cache-update observations, and storage lifecycle telemetry are live
samples and are dropped while disconnected; they must never evict terminal
transitions from a bounded retry queue.

A successful send only means the frame reached a local socket buffer, so it moves
a row to an in-flight state stamped with the current connection epoch, and every
send carries the row's `durable_delivery_id` (its file name, the same on every
resend and across Helmsman restarts). Reconnect returns every in-flight row of an
older epoch to pending and replays it. How an in-flight row is confirmed is
negotiated per connection from the first message Foghorn sends on it:

- Foghorn sends `ControlCapabilities{durable_delivery_acks}` before it reads
  Register. Helmsman then deletes a row only when Foghorn's
  `DurableDeliveryAck` for its id reports success. Foghorn sends that ack after
  the message's handler returns: the effect committed, the report was final
  (rejected, stale or duplicate), or the remaining retry belongs to Foghorn's own
  durable state (a thumbnail or sync attempt left for its recovery reconciler, a
  chapter finalize attempt). A handler whose database write did not commit
  answers `success=false`; Helmsman returns the row to pending and resends it
  after a backoff. A Foghorn that dies without closing the socket never acks,
  so its rows survive until the next instance acknowledges them.
- Any other first message means a Foghorn that predates acks: a heartbeat sent
  after the row confirms it, as before.
- Until Foghorn's first message arrives, no row is confirmed. The decision rests
  on stream order, never on how long Foghorn takes to answer.

The first refusal of a row waits a random 10 to 20 seconds. The range doubles
with each further refusal, up to 150 to 300 seconds. Only the row's own success
ends its backoff. A reconnect keeps the delay of a waiting row, and a previously
refused row that was in flight waits again. Backoff is held in memory, so after a
restart the send window limits how many old rows go at once. Due rows are sent on
new durable messages, on acks that free space or release a waiting report, and
on every 30-second heartbeat.

On a connection with acks, each message class has at most 64 recently sent,
unanswered rows that were never refused and 64 that were. A failing class
therefore cannot hold back another class, and retries cannot hold back new rows.
Acks refill the window. A row stops counting after a minute without an answer,
but is not resent until the connection ends. Foghorns that confirm by heartbeat
get every due row, because nothing refills a window between heartbeats.

Reports about one DVR segment wait where Foghorn's result depends on their
order. A deletion (`was_uploaded=true`) waits for every earlier report. A loss
waits for an earlier upload, deletion or identical loss, but not for a different
loss, so a report with media timing can pass one refused for lacking it. An
upload report never waits.

Repeated reclaim requests do not add a row each. A `DVRSegmentDropped` report is
merged into the segment's newest stored report only when both state the same fact
and that row is certain to be handled later: it was never sent, or Foghorn
refused every send. Deletions are the same fact when their reason matches;
Foghorn uses no other field of them. Losses must match in reason, path, timing
and size. A row in flight, requeued by a reconnect or found at startup may
already have been handled, and Foghorn would answer its resend from memory. The
new report then gets its own row and id, waits for that row, and takes later
duplicates. Startup removes older copies from runs of identical drop reports and
keeps the newest, which Foghorn can only have handled after all of them were
made. `helmsman_control_delivery_outcomes_total{class="durable",outcome="coalesced"}`
counts both kinds of merge. Row names always increase, also when the clock steps
back, so their order is the order they were stored in.

A Helmsman that predates acks sends no delivery id and ignores
`ControlCapabilities`; Foghorn handles its messages without acknowledging them.
Within one Foghorn instance, a resend of a row still being handled waits for that
handling's outcome, and a resend of a row acknowledged in the last 10 minutes is
acknowledged without running the handler again (keyed by node and delivery id).
Across instances, deduplication is each handler's own replay safety against
Foghorn's durable state (attempt and owner fences, guarded status transitions).
Config-seed apply results add a second durable boundary: Foghorn does not accept
the stream message until it has stored the latest per-node result in its local
`config_seed_apply_ack_outbox`. Navigator delivery then retries from that table,
so a Navigator or Quartermaster outage does not block the media control stream or
lose an equal-version success/failure transition. The retained row's serialized
per-node revision is sent as `delivery_sequence`; Navigator persists it to reject
an older same-seed RPC that outlives its Foghorn lease. Equivalent applied/failed
bundle sets and the top-level success verdict deduplicate even when a Helmsman
restart supplies a fresh observation timestamp. Invalid persisted bytes are quarantined instead of retrying forever;
a same- or newer-seed ACK can replace the quarantined row. If the local write fails,
Foghorn terminates the control stream deliberately; Helmsman's durable control
outbox replays the unconfirmed result after reconnect. A trigger-WAL row instead remains until Foghorn explicitly
acknowledges the downstream Kafka commit. Do not describe the two mechanisms as
providing the same end-to-end guarantee.

Foghorn ordering values compared per node, stream, thumbnail asset, or artifact
copy use counters at that same key. During expand, new counters occupy the `2^52`
namespace and legacy global sequences stay low; moving legacy sequences into the
counter range would allow old and new binaries to issue conflicting authority.

`ArtifactDeleted` carries the original node deletion time in its payload. Durable
replay preserves that value; Foghorn applies the deletion only when the current
placement was not reported after it, so a reconnect cannot erase a copy the same
node has since reacquired. Every successful local file deletion first removes the
copy from Helmsman's inventory index. Foghorn also retains a per-copy deletion
watermark: an older inventory report that commits asynchronously after the
deletion cannot resurrect the placement, while a genuinely newer reacquisition
can. Placement writers preserve the greatest node observation time, so a delayed
sync completion cannot move that fence backward. Watermark rows are created only
by deletion and live until their artifact parent is removed; ordinary placement
refreshes do not create empty tombstones. Missing node timestamps from rolling-upgrade peers use the explicit
control-envelope `SentAt` when available, which is another node-clock reading.
Only a message lacking both timestamps uses zero, the permissive compatibility
value; Foghorn's unrelated wall clock is never substituted. The database
decision gates the corresponding local routing-state removal as well.

The control outbox intentionally has no automatic TTL or drop-oldest bound for
terminal transitions: exhausting local state is preferable to silently claiming
completion. Monitor `helmsman_control_outbox_pending` and
`helmsman_control_outbox_bytes`; investigate growth before the state volume fills.
Interrupted `.pb.tmp` writes and uncertain `.sent.<epoch>` rows are recovered at
local startup, without waiting for Foghorn, and checked again during reconnect. A
file-read error retains the committed row and stops that ordered drain initially;
after three consecutive read failures it is quarantined so one damaged filesystem
entry cannot block every later terminal transition. A row whose bytes cannot be
decoded as a control protobuf is counted separately and quarantined immediately.
If the quarantine rename itself fails, the drain stops and retains the row rather
than pretending that the head-of-line blocker was removed.
Quarantined rows are exposed through `helmsman_control_outbox_quarantined` and
`_quarantined_bytes`, and retained for 30 days for inspection before automatic
removal.

## Source of truth

- The WAL is **durable transport after local acceptance** — once `Append` succeeds, Helmsman retains the trigger until Foghorn acknowledges the committed Kafka publish or classifies it as permanently invalid.
- The **billing source of truth** is the finalized-fact tables (`viewer_sessions_final`, `stream_sessions_final`, etc.) derived from the trigger payloads, not the WAL itself.
- Canonical 5-minute ledgers are deterministic projections of those finalized-fact tables; rollups are caches.

The WAL is therefore an operational safety net, not an authoritative store. Once the trigger has been durably published to Kafka, the WAL row's job is done.

## Source event id

Each trigger gets a stable id derived from the payload at Helmsman:

```
source_event_id = hex(sha256(node_id || 0x00 || trigger_type || 0x00 || payload_raw [|| 0x00 || natural_key]))
```

Implementation: `storage.ComputeSourceEventID` in `api_sidecar/internal/storage/trigger_wal.go`.

The id is stamped onto `MistTrigger.RequestId`; Foghorn uses it to address the ack back, and Decklog derives the typed Kafka `event_id` from it as a deterministic UUID. Periscope's current fact tables dedupe on UUID `event_id`, while `raw_mist_triggers` keeps the full source hash as `source_request_id`.

The preferred natural key is Mist's retry-stable `X-Trigger-UUID` plus `X-Trigger-UnixMillis`, captured for both typed and parse-failure records. This collapses transport retries while keeping two distinct events with identical bodies separate. Legacy requests without those headers fall back to the body-derived key. The WAL is `append-only with idempotent natural key`, not a journal of delivery attempts.

### Transcode billing windows

MistProcAV fires `PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE` once per process about
every second. Helmsman does not journal each sample as its own event. It folds
the samples of one process output into one event per 10-second wall-clock
window (`api_sidecar/internal/control/process_billing_window.go`):

- The process output is identified by Mist's `X-PID` header plus the sink
  stream, track type, codecs and output resolution, so two processes never
  share a window even when their payloads are byte-identical.
- Durations, source/sink media advance, frame deltas and byte deltas are
  summed; cumulative counters, dimensions and timestamps take the latest
  sample; real-time factors, fps and bitrate are recomputed over the window.
  Periscope bills `source_advanced_ms`, so the window bills exactly what its
  samples would have.
- Each sample rewrites the window's running total in `<wal>/staging/` with the
  same write-fsync-rename sequence as an append before Helmsman answers, so no
  accepted sample depends on memory. The forwarder cannot see a staged window.
  It is sealed into the sample lane when the window ends or the process reports
  its final sample (`is_final`); a restart seals every staged window it finds.
- The window's `source_event_id` is
  `ComputeSourceEventID(node_id, trigger_type, process_key, boot_id:window_start_ms)`.
  The boot id keeps a window opened after a restart from reusing the id of one
  already delivered, which downstream deduplication would otherwise drop.

`LIVEPEER_SEGMENT_COMPLETE` stays one event per segment: each event is a
transcoded segment whose segment number, Livepeer session and per-segment
`renditions_json` are billing and audit dimensions that a sum cannot carry.

For push-target status ordering, an absent `X-Trigger-UnixMillis` is also kept
as unknown. Known event times reject older observations and rank a terminal
status above `pushing` at an equal timestamp; unknown-time observations use
arrival order so a later `pushing` report can recover a target previously
reported failed. `PUSH_OUT_START` itself records no status: Mist fires it
before the output connects, and only Helmsman's restream status report, sent
once the output sends media, marks a target `pushing`.

## WAL layout

`api_sidecar/internal/storage/trigger_wal.go`.

- Directory: explicit `FRAMEWORKS_TRIGGER_WAL_DIR`, otherwise `<HELMSMAN_STATE_DIR>/trigger-wal`. Helmsman refuses startup without a durable state root; it never falls back to the reclaimable media volume, a user cache directory, or `/tmp`.
- One file per durable trigger: `<received_at_ms>-<source_event_id>.<class>.pb`
  containing the marshaled `pb.MistTrigger`. The class is `s` for a billing
  sample, `e` for an entry that ends an ingest runtime (`PUSH_INPUT_CLOSE`,
  non-processing `STREAM_END`), and `l` for every other lifecycle entry.
- Writes are atomic: write to `.tmp`, `fsync`, `rename` into place, then fsync the WAL directory. Append returns only after the file and directory entry are durable.
- Startup builds an in-memory index of file paths and source event IDs from the
  directory listing. Only `e` entries are read, to rebuild the runtime index;
  every other lane and identity comes from the file name, so a six-figure
  backlog does not delay startup. Entries written before names carried a class
  are read once in parallel and renamed to their classed name. Payloads remain
  on disk; the index never duplicates the protobuf bodies in memory.
- `Ack(source_event_id)` deletes the indexed file for any `received_at_ms` prefix.
  The removal is not fsynced: a crash that brings the file back only resends an
  entry Foghorn already committed, under the same `source_event_id`.
- `DeadLetter(source_event_id)` renames non-retryable rows to `.dead`; they are no longer retried but remain inspectable on disk.
- The index keeps two lanes. Transcode billing samples
  (`PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE`, `LIVEPEER_SEGMENT_COMPLETE`) form the
  sample lane; every other durable trigger forms the lifecycle lane. The
  forwarder fills free slots from the lifecycle lane first and lets samples hold
  at most 48 of the 64 slots, so a USER_END, STREAM_END or PUSH_END is sent
  within one ack of its append however deep the sample backlog is.
- Online replay reads at most 1,024 decoded entries per lane ahead of the send
  cursor, so a six-figure backlog is never read and unmarshaled in full before
  the first send.
- No TTL — the file stays until it is acked or manually purged. Operators watch the oldest pending age.
- Entries that end an ingest runtime's publisher (`PUSH_INPUT_CLOSE`,
  `STREAM_END`) are also indexed by Mist runtime name, rebuilt from disk at
  startup. A PUSH_REWRITE for a stream key last admitted into that runtime waits
  until those entries are acknowledged. The forwarder delivers them ahead of
  older entries while an admission waits, and skips them when their turn in the
  ordered drain comes. The wait is bounded by the PUSH_REWRITE budget. At the
  deadline the PUSH_REWRITE fails, which Mist answers by refusing the push, and
  `helmsman_triggers_sent_total{status="prior_end_undelivered"}` counts it. See
  viewer-routing.md for why the close must reach Foghorn first.

The package is a Go-only library; tests in `trigger_wal_test.go` cover idempotent append, idempotent ack, crash-restart recovery (open a fresh handle on the same dir), and ordered drain.

## End-to-end flow

```
Mist
  POST /webhooks/mist/user_end (etc.)
    ↓
api_sidecar/internal/handlers (Helmsman)
  - read body
  - parse to *pb.MistTrigger, or wrap parse failures as RawMistWebhookTrigger
  - applyTenantContext()
  - forwardDurable() — stamps source_event_id on RequestId,
                       stamps deterministic UUID on EventId,
                       writes to WAL with fsync, kicks forwarder
  - return 200 only after the durable write succeeds
    ↓ (Mist does not read this response for sync:false)

(asynchronously)
api_sidecar/internal/control trigger_forwarder.go
  - keeps up to 64 entries awaiting their ack on one connection, acks
    matched by source_event_id; each waits up to triggerAckTimeout (30s)
    or until the connection it was sent on ends
  - entries sharing an order key (every end trigger of one stream; one
    viewer session's USER_END) are sent one at a time in WAL order, so
    none overtakes an earlier one; billing samples carry no order key
    ↓
api_balancing/internal/control/server.go (Foghorn)
  - processMistTrigger dispatches to MistTriggerProcessor
  - Processor enriches and forwards via Decklog client; enrichment reads
    the stream's local media-object authority and its tenant authority in
    one statement (Store.ReadPairByInternalName)
  - Decklog.SendTrigger() → api_firehose SendEvent unary RPC
    → producer.PublishTypedEvent() + raw_mist_triggers publish → Kafka publish → ack
  - on Decklog return: sendMistTriggerAck(stream, requestID, err)
    ↓ (control stream)
api_sidecar handleMistTriggerAck
  - on success=true: WAL.Ack(source_event_id) → file deleted
  - on success=false, retryable=true: leave in WAL, hold it (and later
                                      entries with its order key) back
                                      for 10s, then re-send
  - on success=false, retryable=false: dead-letter the WAL file,
                                       log + metric; operator must inspect
  - on timeout: as for a retryable failure
  - on the connection ending: leave in WAL; the next connection's first
    pass re-sends from the oldest entry, runtimes an admission waits on first
```

## MistTriggerAck contract

Proto definition: `pkg/proto/ipc.proto` — `MistTriggerAck` + `TriggerAckErrorCode`.

- `request_id`: the stable `source_event_id` from the originating trigger. Required.
- `success`: true iff the trigger's typed analytics event and raw trigger journal event were durably published to Kafka through Decklog.
- `retryable`: only meaningful when `success=false`. True → Helmsman retries with the same `request_id`; downstream dedupes on the deterministic typed `event_id`. False → Helmsman dead-letters the entry for inspection; no automatic retry.
- `error_code`: enum mapping to the failure class. `retryable` is authoritative and independent of the enum: for example, `INTERNAL` may describe either a retryable infrastructure failure or a deterministic, permanent lifecycle outcome. `KAFKA_PUBLISH` (the event could not be published to Decklog) and `DOWNSTREAM_UNAVAILABLE` (a database or service failed or timed out) are transient. An unrecognized error is a retryable `INTERNAL`. `DATABASE_REJECTED` means the database refuses a value the event writes: every attempt fails until its schema accepts the value, so Helmsman keeps the event, retries it once a minute, and `HelmsmanTriggerDatabaseRejected` alerts at once. `PARSE`, `SCHEMA`, and `TENANT_MISSING` are permanent.
- `error_message`: operator-facing detail, never customer-visible.

Foghorn maps processor errors via `classifyTriggerError` (`api_balancing/internal/control/server.go`).

## Failure modes and recovery

- **api_sidecar crashes between Mist's 200 OK and the next forwarder tick.** WAL is fsynced before the response, so the trigger survives. On restart, the forwarder resumes from the oldest entry. Same `source_event_id` → idempotent across crashes.
- **api_balancing crashes during processing.** The control connection ends, which ends Helmsman's ack wait at once; the reconnected stream re-sends (a Foghorn that stays connected but never answers is covered by the 30s ack timeout). Foghorn re-enriches and re-publishes; downstream dedup on `EventId`.
- **Decklog returns Kafka publish error.** Processor returns the error, Foghorn sends a negative retryable ack. WAL entry stays; next tick retries. This includes the raw trigger journal publish. If the underlying Kafka cluster is unavailable for hours, the WAL accumulates — operators see the pending-depth metric and can intervene.
- **A final restream report whose status cannot be stored.** Foghorn publishes `RESTREAM_STATUS_FINAL` before it changes the target's runtime or status, so a failed status write cannot hold the usage record back. The event is retried for the status, and its repeated publish is deduplicated. The reverse holds too: the status is still applied when the publish fails.
- **An always-on multi-rendition processing stream.** Each rendition is its
  own MistProcAV process, so four renditions produce four samples a second and
  1,440 billing windows an hour. A growing age/depth after downstream recovery
  is not expected. Replay and inspection are bounded so expected cardinality
  cannot wedge recovery.
- **WAL append fails.** Helmsman returns `503` for accurate diagnostics and emits `mist_webhook_requests_total{status="wal_error"}`. Mist does not read asynchronous trigger responses, so this status does not cause Mist to retry. The event was not accepted into the durable boundary.
- **Helmsman parse/schema error after reading the body.** The raw body is wrapped in `RawMistWebhookTrigger` and durably journaled before `200 OK`, so MistServer parser drift cannot silently drop an accounting trigger. The raw envelope is operator-visible in `raw_mist_triggers`; typed final-fact projection simply skips it until the parser is fixed and the raw record is replayed.
- **Downstream non-retryable error (schema/tenant).** The WAL entry is moved to a `.dead` file for inspection and is not retried. Re-sending the same payload would fail the same way. Operator inspects by reading the WAL directory.
- **Missing legacy trigger identity.** If Mist headers are absent, two distinct events with identical `(node_id, trigger_type, payload_raw)` collapse to the same source id. Current Mist supplies a distinct UUID for each logical trigger and reuses it only for that trigger's transport attempts, so the normal path does not have this ambiguity.

## Operational handles

- `helmsman_trigger_wal_oldest_pending_age_seconds{lane}` is the canonical "is
  anything stuck?" signal. It is computed at scrape time from the oldest entry
  of each lane, so it keeps growing while nothing drains. The
  `HelmsmanTriggerWALStuck` alert fires when it exceeds five minutes for two
  minutes. `helmsman_trigger_wal_pending` gives the total depth; a steady
  nonzero depth is normal for an always-on transcoding node.
- `mist_webhook_requests_total{trigger_type, status}` carries `durably_enqueued`, `durably_enqueued_parse_error`, and `wal_error` statuses for each final/accounting handler.
- `GET /triggers/wal` returns total `pending_depth` plus the oldest 100 rows and
  an `entries_truncated` flag; it does not decode the whole backlog.
  `POST /triggers/wal/replay` kicks an immediate drain; it needs the edge's local
  secret as a bearer token (see [Listeners](tls.md)). Replay is safe because
  retries use the same `source_event_id` and deterministic typed `event_id`; the
  WAL itself is idempotent by source id.

## Why not …

- **A new unary RPC.** The bidi stream is the existing control plane and already carries every other control message; adding a parallel transport would split the connection state.
- **Switching to Decklog directly from Helmsman.** Foghorn does tenant/cluster enrichment between Helmsman and Decklog (`ensureTriggerTenantID`, cluster_id population). Skipping it would force every edge node to know how to enrich, replicating Foghorn's identity work.
- **Acking before the Kafka publish.** Foghorn has no durable store for
  trigger publishes; the Helmsman WAL is that store. Acking earlier would need
  a Foghorn outbox written to Yugabyte, which costs the same cross-region round
  trip as the publish it replaces. The publish latency is instead overlapped:
  the forwarder keeps 64 entries in flight, so the per-entry round trip bounds
  latency, not throughput.
- **A SummingMergeTree journal of attempts.** The journal is a `ReplacingMergeTree` because we want exactly one logical row per `source_event_id`; an attempt log is interesting for incident review but not for billing. The forwarder already exposes retry counts via metrics.

## Related

- `pkg/proto/ipc.proto` — proto definitions
- `api_sidecar/internal/storage/trigger_wal.go` — WAL
- `api_sidecar/internal/control/trigger_forwarder.go` — forwarder
- `api_sidecar/internal/handlers/handlers.go` — Helmsman handlers (`forwardDurable`)
- `api_balancing/internal/control/server.go` — Foghorn ack emission (`sendMistTriggerAck`; the durable-set gate is `mist.IsDurableTriggerType` in `pkg/mist/triggers.go`)
- `pkg/clients/decklog/client.go` — Decklog client; respects pre-set `EventId`
- `api_firehose/internal/grpc/server.go` — Decklog server; ack-after-Kafka
- `pkg/database/sql/clickhouse/periscope.sql` — `raw_mist_triggers` projection

## Known limitations (open — not yet ruled)

Behaviors reviewed and left in place pending an explicit decision; listed here
so audits stop rediscovering them.

- **The ConfigSeed ACK outbox retries without a give-up ceiling** (backoff
  capped at 5 minutes). Dropping an undelivered ACK would lose the edge's
  readiness state; alert on `foghorn_config_seed_apply_ack_outbox_oldest_
pending_seconds` instead.
- **Outbox rows are not purged on node disconnect and delivered rows are
  retained.** The pending row may hold the only demotion, and the retained
  row's `revision` is the per-node delivery fence. Row count is bounded by
  node count; a node-retirement protocol is the place to remove them.
- **An unconfigured Navigator accumulates pending ACK work** (bounded by node
  count). Treating "not configured" as delivered would lose the obligation.
- **ConfigSeed apply results are persisted synchronously on the control
  stream's Recv loop** (up to 5 s head-of-line per node; a persistence failure
  tears down the stream, which reconnects and replays). Durability must
  precede the stream's implicit acknowledgment.
