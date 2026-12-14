# Finalized-fact tables

Companion to [meter-contracts.md](meter-contracts.md). The contracts doc says _what_ each meter promises; this doc says _how_ the underlying `*_final` and 5-min ledger tables are shaped, why the projection model is append-only, and how readers consume them.

## What "finalized" means

A row in a `*_final` table is one logical immutable fact derived from a single upstream event. For Mist viewer sessions that event is `USER_END`; for stream sessions it's `STREAM_END`; for processing it's `LIVEPEER_SEGMENT_COMPLETE` or `PROCESS_AV_VIRTUAL_SEGMENT_COMPLETE`. The finalized fact is what billing reads. Anything that is _not_ a final event observed at the source — heartbeats, polls, in-flight estimates, stale-close synthetics — lives in either provisional tables (`*_anomalous`, `*_current`) or stays in the raw audit journal (`raw_mist_triggers`), but never reaches `*_final`.

A stream session's end has a second source-observed form. Mist does not retry a `STREAM_END` that Helmsman could not accept (Helmsman restarting when the stream ends), so Foghorn then learns of the end only from the source owner's vanish: Helmsman's poll of Mist's own inventory no longer lists the stream. A restarted Helmsman has no previous poll to diff, so a stream that ended during the restart gets no vanish report either; Foghorn then reads the end from the node's lifecycle snapshots, which list every Mist stream: a stream the node listed before its current control connection and has not listed since ended in the gap. For either form Foghorn forwards a `STREAM_END` marked `inferred`, with the vanish's observation time as its end and no counters. Mist's `STREAM_END` and the inferred one carry the same `request_id`/`event_id`, derived from the ingest session they end (the latest confirmed session of the stream on that node started at or before the end event), so `stream_sessions_final_v` keeps one logical row per session. Both carry the authenticated cluster of the node that ran the session, as its control connection stamps it; for an end read from the snapshots, the snapshot's cluster is stored in the durable offline transition. A Foghorn's own cluster is never used for a node, because one Foghorn serves several clusters.

Foghorn also ends confirmed sessions itself, and the node may then never send their `STREAM_END`: the lost-node window (`node_lost`), a lost placement claim, a publisher admitted on another node while the old node is absent (`superseded_by_new_node`), and the settlement of an abandoned admission. The transaction that ends such a session stores an inferred `STREAM_END` for it in the session's durable offline transition: the session's end id, its end time, and its `ended_reason`. The transition forwards that end even when a newer source of the stream superseded its other work, and retries it until Decklog accepts it. A session that never confirmed wrote no `stream_start` and gets no end.

A session can have several ends under its one id, and Periscope projects the same one whatever their arrival order. Mist's `STREAM_END` wins over any inferred end: Mist reports when its stream stopped and the stream's counters, while an inferred end only records when Foghorn saw the stream missing. Between two ends of one kind, the later end time wins, then the greater payload bytes. An end belongs to the latest session started by its time, so an earlier end under the same id can come from the Mist lifetime that the session's publisher replaced. An outranked end is journaled in `raw_mist_triggers` (an inferred end is not, once Mist's is there) but writes no projection, and a later winning end is a correction: its duration or cluster change is recorded as a divergence and becomes a billing adjustment. `stream_event_log` keeps the first `stream_end` per id.

A session starts before its first end is projected, so a repeated end whose start resolves later than that keeps the projected start. `stream_runtime_5m` rebuilds depend on it, because `stream_sessions_final` and `stream_runtime_5m` are sorted by tenant and `projection_version_ms`, not by stream, and only a version bound keeps a read off the rest of the tenant's history. The current finals of a chunk's sessions are read from the chunk's start, since the chunk holds a version of each. Their earlier finals and ledger rows are read from 25 hours before the session's start: 24 hours for an edge clock running ahead, and one hour-long chunk by which a live row's version can trail its window. Before a cell in an older window is changed, the finals that could cover it are read from 25 hours before that window. An end's own lookup by `source_event_id` has no such bound, because the edge and Kafka can deliver an end again at any age. It reads the tenant's finals once per end, for both the ranking and the billing comparison.

This separation is what makes billing auditable. The cursor invariant in [meter-contracts.md](meter-contracts.md) only works because `*_final` has exactly one logical row per actual finalized event.

## The projection model in concrete terms

Every `*_final` and 5-min ledger table follows the same physical shape:

- **Engine**: `MergeTree` (append-only). Not `ReplacingMergeTree`. Not upserted.
- **Identity**: natural key columns explicit in the table, plus the stable cross-pipeline identity `source_event_id` from the edge WAL where one natural key can end more than once. `viewer_sessions_final` is keyed by `(tenant_id, node_id, session_id, source_event_id)`: Mist derives a viewer session id from the stream, viewer address and playback token, so a viewer resuming a playback after Mist ended its session starts another lifecycle under the same id on the same node, and each lifecycle ends with its own `USER_END`.
- **Time**: four columns. `source_started_at_ms` and `source_ended_at_ms` mark the activity window in the source system's frame. `edge_received_at_ms` marks when Helmsman accepted the trigger at the edge. `projection_version_ms` marks when this projection row was written.
- **Ordering**: `ORDER BY (tenant_id, projection_version_ms, …natural-key columns…)` — tenant for pruning, projection time for cursor range scans, then the natural key for prior-projection lookups.
- **Partitioning**: `PARTITION BY toYYYYMM(toDateTime(projection_version_ms / 1000))` — monthly partitions on projection time.

Multiple rows for the same logical fact coexist on disk when a later projection changes it: a divergent payload, or a winning stream end. A redelivered record adds no row (its `ingest_id` is stored), and a repeated `USER_END` that carries the projected rated values, such as one the edge resent after its acknowledgement was lost, writes no projection. Readers materialize the logical fact on read via `min/argMax`, never via FINAL on the hot path.

### Two read shapes, again

`*_final_v` views (defined alongside the tables in `pkg/database/sql/clickhouse/periscope.sql`) are the **semantic surface**:

```sql
SELECT … FROM viewer_sessions_final_v WHERE tenant_id = ? AND session_id = ?
```

This returns the logical fact via `min(projection_version_ms) AS billable_at_ms` and `argMax(field, projection_version_ms)` per column. Use for audits, dashboard rollup rebuilders, and any query that needs "the truth about this session right now."

The **billing cursor** uses a purpose-built helper that hits the table directly, not the view, because `WHERE billable_at_ms BETWEEN …` is a post-aggregation predicate and ClickHouse cannot prune partitions cleanly through it. The cursor instead expresses its time range as `WHERE projection_version_ms ∈ [start, end)` on a CTE that groups by natural key, then `LEFT ANTI JOIN`s against prior projections of the same natural keys. Full query in [meter-contracts.md](meter-contracts.md).

### Why append-only

The earlier sketch of this work used `ReplacingMergeTree(projection_version_ms)` and a SELECT-before-insert in the parser to preserve `billable_at_ms`. That has two problems:

1. **Race.** Two parser instances handling Kafka partitions for the same `source_event_id` (admittedly rare given partition keying, but not impossible during a rebalance) would each see "no existing row" and each write a fresh `billable_at_ms`. The later parts merge wins arbitrarily.
2. **Eventual collapse.** `ReplacingMergeTree` collapses duplicates only during background merges. Until merge, both rows are visible to SELECT. So a SELECT-before-insert reads from a non-collapsed state and can pick the wrong "prior" value.

Append-only `MergeTree` plus `min/argMax` on read sidesteps both. The parser never reads; it only appends. The materialize-on-read pattern is ClickHouse's idiomatic answer to "what is the current truth across N projection versions."

The cost is read overhead: every read of a `*_final` row scans all projection rows for the natural key and aggregates. In steady state most natural keys have exactly one row (parser ran once, no reproject) so the aggregate is trivial. Worst case is a long-retention table with many reprojections per key, which we'd handle with periodic `OPTIMIZE TABLE … FINAL` or migration to `AggregatingMergeTree` with `argMaxState` columns.

## Anomaly tables

`viewer_sessions_anomalous`, `stream_sessions_anomalous`, and `restream_sessions_anomalous` are physically separate tables. They are written by the stale-close worker in `api_analytics_ingest/internal/handlers/stale_close.go`.

The worker scans `viewer_sessions_current` for sessions whose `last_updated` is older than `stale_close_timeout` (default 4h) and that have no row in `viewer_sessions_final`. Each hit becomes one anomaly row with `closed_reason='stale'`. The stream arm reads `stream_state_current`; the restream arm reads sanitized non-terminal observations from `restream_sessions_current` and excludes identities already present in either `restream_sessions_final` or `restream_sessions_anomalous`.

**The rated billing read path never touches these tables.** That's the entire purpose of the physical separation: an operator who joins the wrong tables cannot accidentally bill anomalous minutes. The operational meter `stale_session_minutes` exists for visibility, but it lives on a separate dashboard query.

## Divergence guardrail

`projection_divergences` is an append-only audit table written when the parser detects that a new projection of an already-seen logical fact carries a different rated-field value beyond a per-meter epsilon. The divergence row is written **before** the new projection is appended to the `*_final` table; if the divergence row cannot be written, the projection insert is refused and the Kafka message retries (see [meter-contracts.md](meter-contracts.md)). Once recorded, the new projection row is still appended, and the divergence is surfaced with:

- a Prometheus counter `periscope_projection_divergence_total{table, meter, field}`,
- an audit row in `projection_divergences` with the prior value, new value, `source_event_id`, and a stable per-divergence `occurrence_id` for replay-safe correction identity.

This makes "silent corrections" impossible: every divergence is observable on a dashboard, and operators have a queryable backlog for explicit credit/debit adjustments.

The implementation lives in `api_analytics_ingest/internal/handlers/final_fact_parser.go`: `checkViewerSessionDivergence`, `checkStreamSessionDivergence`, and `checkProcessingSegmentDivergence`. All three `*_final` projection paths run the guarded check. The lookup is one short `argMax`-grouped SELECT per insert. We accept that per-insert cost because material divergence is expected to be rare; if it becomes a bottleneck the rebuilder can batch the lookups. Per-meter epsilons:

- viewer/stream `duration_seconds` / `viewer_seconds`: 1 second
- `uploaded_bytes` / `downloaded_bytes`: 1 KiB
- processing `media_seconds`: 50 ms
- `cluster_id`: any change is a divergence (attribution drift)

## Layout in `periscope.sql`

Finalized-fact and canonical-ledger tables live in one section, following this layout — table, view (where applicable), in natural reading order:

- `viewer_sessions_final` + `viewer_sessions_final_v`
- `restream_sessions_current`
- `restream_sessions_final` + `restream_sessions_final_v`
- `stream_sessions_final` + `stream_sessions_final_v`
- `processing_segments_final` + `processing_segments_final_v`
- `viewer_sessions_anomalous`
- `stream_sessions_anomalous`
- `restream_sessions_anomalous` + `restream_sessions_anomalous_v`
- `ledger_rebuild_cursors` + `ledger_rebuild_cursors_v2`
- `delivery_usage_5m` + `delivery_usage_5m_v`
- `viewer_usage_5m` + `viewer_usage_5m_v`
- `stream_runtime_5m` + `stream_runtime_5m_v`
- `storage_gb_seconds_5m` + `storage_gb_seconds_5m_v`
- `processing_5m` + `processing_5m_v`
- `api_usage_5m` + `api_usage_5m_v`
- `projection_divergences`

When the file outgrows a single domain we split, not before.

## Related

- [meter-contracts.md](meter-contracts.md) — meter-by-meter contract, cursor invariant, corrections section
- [trigger-durability.md](trigger-durability.md) — how triggers reach `raw_mist_triggers` in the first place
- [analytics-pipeline.md](analytics-pipeline.md) — end-to-end shape of the analytics path
- `pkg/database/sql/clickhouse/periscope.sql` — DDL
- `api_analytics_ingest/internal/handlers/final_fact_parser.go` — projection writers
- `api_analytics_ingest/internal/handlers/ledger_rebuilders.go` — 5-min ledger workers
- `api_analytics_ingest/internal/handlers/stale_close.go` — anomaly writer
