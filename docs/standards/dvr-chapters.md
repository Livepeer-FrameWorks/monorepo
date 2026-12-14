# DVR Chapters — Standards

## Chapter ID stability

```
chapter_id = sha256_hex(
  dvr_artifact_id || mode || interval_seconds || start_ms || end_ms
)[0:32]
```

**Invariants:**

- Same `(dvr_artifact_id, mode, interval_seconds, start_ms, end_ms)` always produces the same `chapter_id`. The chapter sweeper writes the row idempotently on `chapter_id`.
- `stream_id` is intentionally **not** in the hash. `dvr_artifact_id` already namespaces uniquely; including `stream_id` would destabilize the ID across the artifact's `stream_internal_name` rename edge case.
- Historical chapter mode changes that yield different `(start_ms, end_ms)` boundaries produce **new** chapter IDs. Old chapter IDs from prior modes remain valid as long as their finalized VOD artifacts haven't been deleted by retention.

## Mode parameter validation

```
window_sized_chapters    interval_seconds = 0       sequential since started_at, length = tier.MaxWindowSeconds (or dvr_window_seconds)
fixed_interval           24 <= interval_seconds <= 259200   UTC-only, anchored at unix epoch 0
```

- `fixed_interval` takes an interval within `dvrpolicy.ValidChapterInterval`: `MinChapterIntervalSeconds` (24 s) to `MaxChapterIntervalSeconds` (259200 s). Commodore rejects anything else with `InvalidArgument`, Foghorn's chapter list/retrieve do the same, Commodore's StartDVR refuses to dispatch one, and the `chk_streams_chapter_interval` CHECK holds the same bounds.
- Both bounds come from the media path. A chapter finalizes the segments whose start falls inside it (`ListDVRSegmentsOwnedByChapter`), so a chapter shorter than a segment can own none and fails `FAILED_SOURCE_MISSING`; the floor is the longest segment the DVR policy assigns (`LongestSegmentDurationSeconds`). A chapter is finalized from one HLS VOD playlist of its segments and the recording edge keeps them until the chapter freezes, so the ceiling is the platform's DVR horizon (`PlatformAbsoluteMaxSeconds`).
- The live rewind window does not bound the interval; a daily chapter on a 4 h window is valid.
- `explicit_range` is retired. Historical chapter mode is configured per-stream (`commodore.streams.dvr_chapter_mode`) and snapshotted onto the DVR artifact at StartDVR; mid-recording mode changes are not supported.

## UTC-only API surface

The backend stores and operates on UTC epoch milliseconds only. **No timezone columns, no `offset_seconds`, no IANA timezone identifiers anywhere in Foghorn or Commodore.**

Civil-time chapters (e.g. "yesterday in Europe/Amsterdam") are produced by the webapp resolving local time → UTC `(start_ms, end_ms)` _before_ calling the API. DST and IANA rules live entirely at the edge that knows the user's locale.

## Chapter state machine

```
open → closed → finalizing → finalized → frozen → reclaimed
                     ↓
                     └→ failed_source_missing | failed_permanent
```

| State                   | Meaning                                                                                             |
| ----------------------- | --------------------------------------------------------------------------------------------------- |
| `open`                  | Recording in progress; the rolling-DVR surface serves viewers.                                      |
| `closed`                | Boundary reached; the finalization queue will pick up this row on its next tick.                    |
| `finalizing`            | Processing job in flight on the recording origin (Mist remuxes TS → canonical `.mkv`).              |
| `finalized`             | PUSH_END fired and the chapter VOD artifact exists locally. Waiting on freeze + `.dtsh` sync.       |
| `frozen`                | Chapter artifact + `.dtsh` durably on S3. Safe to reclaim source TS segments.                       |
| `reclaimed`             | Source segments deleted; the chapter row remains as range metadata. Playback uses the VOD artifact. |
| `failed_source_missing` | Recovery exhausted — at least one overlapping segment was missing from both local and S3 freeze.    |
| `failed_permanent`      | Automatic processing stopped: retries exhausted or a ledger invariant requires operator review.     |

Ledger validation failures use `failed_permanent` with a `LEDGER_INCONSISTENT`
failure detail. They do not establish physical source loss and do not authorize
reclamation. The processing-result marker is `chapter_failure=ledger_inconsistent`;
source files remain available for operator investigation. Automatic retry does not
rewrite ledger timestamps or ignore internal holes.

A chapter is **playable** (`playableNow=true`) when its state is one of `finalized`, `frozen`, or `reclaimed` — in all three the canonical `.mkv` is the playback target. Earlier / terminal-failure states return no `playbackId`.

## Lost-segment handling

A segment that is not in storage is either _awaited_ or _lost_. It is awaited (`pending`, `failed_upload`, or `lost_local` with `drop_reason='upload_unfinished'`) while it can still arrive, with no time limit. It is lost only on proof: the node holding it reports it missing (`DVRSegmentDropped(was_uploaded=false)`; Foghorn refuses the report from any other node), the recording node is retired or removed from its cluster (`node_removed`), or the recording's retention ends (`retention_expired`).

A chapter finalizes from the segments in storage (plus local ones when the job runs on the node that holds them). Every other segment is left out and recorded in `source_omitted_sequences`; Helmsman writes the hole as an HLS discontinuity and the chapter records `has_gaps`. When a left-out segment reaches storage, the chapter is finalized again into a new version of its playback artifact, which replaces the old one atomically. A chapter fails `failed_source_missing` only when nothing in its range is in storage or awaited, or when a segment it needs was already reclaimed. Reclaim never deletes a segment the chapter's artifact does not hold. See `docs/architecture/dvr-continuous-archive.md`, Proof of loss and re-finalization.

## Bounded operations invariant

For unbounded artifact lifetime (24/7 streams), every chapter operation must stay bounded:

| Operation                        | Bound                                                                                     |
| -------------------------------- | ----------------------------------------------------------------------------------------- |
| `BuildChapterID`                 | constant time per chapter                                                                 |
| `ChapterSweeper.processArtifact` | one boundary close per active DVR per tick                                                |
| `chapter_finalization_queue`     | durable finalizing CAS; bounded by `chapterFinalizationDispatchBatchMax`                  |
| `chapter_reclaim_sweep`          | per-artifact cap (`chapterReclaimPerArtifact`); per-tick batch (`chapterReclaimBatchMax`) |
| `ListDVRChapters`                | paginated; default 200, max 1000 per page                                                 |
| `RetrieveDVRChapter`             | single-row lookup                                                                         |

No code path calls `SELECT * FROM foghorn.dvr_segments WHERE artifact_hash=$1` without a range filter. Admin/export jobs that need the whole artifact use explicit cursors with `--max-rows` flags.

Chapter mutations across replicas are serialized by a transaction-scoped
two-key PostgreSQL advisory lock in the reserved `dvrc` namespace. The lock is
held only while the callback reads and mutates chapter rows through that same
transaction, and is released automatically on commit, rollback, context
cancellation, connection loss, or process exit. RPC, Helmsman, and object-store
work must run after that transaction commits. Finalization and reclaim use their
durable state-transition CAS as the external-work ownership gate; they do not
hold a pooled database connection or advisory lock while waiting on the media
cluster. Each finalization claim increments `finalize_attempts`; that attempt is
encoded in `chapter-finalize-v2-<attempt>-<chapter_id>` and every progress, retry,
failure, and completion write predicates on it. Node identity alone is not an
attempt fence because a stale attempt and its replacement normally use the same
recording-origin node. While media work is active, Helmsman renews the progress
lease throughout recovery, readiness, and completion; the push loop reports
fine-grained progress every five seconds, while otherwise quiet phases resend
the last known progress once per minute. These reports are live lease renewals,
not queued history: Helmsman drops them while its Foghorn control stream is down,
so the remote lease can expire and dispatch a replacement even if local work is
still running. Attempt fencing makes a late superseded completion harmless. The
attempt-fenced Foghorn write
advances `finalize_started_at`, so stale recovery measures lost work rather than
merely slow work. A request whose explicit deadline has already elapsed is
rejected, not granted a fresh local deadline. If a newer attempt reaches the
same Helmsman, it cancels and waits for the older local owner for the shorter of
one minute and the request's remaining deadline before failing that dispatch.
The progress reporter starts after that ownership handoff succeeds, so the
supersession wait is not itself a lease-renewal window. An attempt-less legacy
dispatch may claim an idle stream during rollout but cannot supersede active
work. The lock never
uses the one-key ingest-admission namespace
and there is no explicit session unlock that can leak through the connection
pool.

## Addressing — `playbackId`

Chapter VOD artifacts are addressed by their Commodore-minted, externally shareable `playback_id`, the same way ordinary VOD uploads are. The ID is a locator, not an authorization grant: the derived VOD snapshots and enforces its parent DVR's playback policy. The mapping is stored in `commodore.dvr_chapter_playback(chapter_id, tenant_id, playback_id, artifact_hash)` and cached on `foghorn.dvr_chapters.playback_id` for the chapter-list resolver hot path.

- Raw artifact hashes are **not** accepted as chapter playback IDs anywhere on the public surface. Foghorn's `ResolveContent` only accepts the Commodore-minted opaque key.
- Mint or parent-policy snapshot failure during finalization dispatch is hard-fail: the chapter stays in `closed` and retries on the next tick. There is no fallback that would expose a chapter without its playback ID and policy.
- `dvr+<chapter_id>` no longer resolves anywhere. The only legal `dvr+` token is `dvr+<dvr_internal_name>` (the rolling-DVR surface of an actively recording stream).

## What Foghorn promises about chapters

- A finalized chapter's `playbackId` resolves through the same `resolveViewerEndpoint` path as any other VOD artifact. No chapter-only relay routes.
- Chapter IDs are stable across retries; finalization is idempotent on `chapter_id` (unique partial index on `foghorn.artifacts(origin_id) WHERE origin_type='dvr_chapter'`).
- Chapter listing pages are deterministic for a given `(artifact_hash, mode, interval_seconds, range_start_ms, range_end_ms, page_token)` tuple.
- A chapter that reaches `frozen` survives recording-node loss — the `.mkv` + `.dtsh` are durable on S3.

## What Foghorn does NOT promise

- A whole-artifact manifest. Long archives use chapters; ad-hoc views use clips against the live or rolling-DVR surfaces.
- Mid-recording chapter policy changes. Mode is per-stream config, snapshotted at StartDVR; updates take effect on the next recording.
- Partial chapter artifacts. A chapter either finalizes into a complete `.mkv` or moves to a `failed_*` terminal state.
- Civil-time semantics on the backend. Resolve timezones at the edge.
