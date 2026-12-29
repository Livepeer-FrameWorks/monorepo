# DVR Continuous Archive — Architecture

## What this delivers

24/7 DVR with no per-artifact lifetime cap. One DVR artifact spans the entire stream session, regardless of whether the stream ran for 10 minutes or 10 months. Live viewers see a tier-bounded rolling window (Mist `targetAge` + `maxEntries` + `nounlink=1`). Replay viewers navigate the recording sliced into **chapter VOD artifacts** — the chapter finalization queue remuxes each closed chapter's TS segment range into a canonical `.mkv` with `.dtsh` + (optional) Chandler thumbnail tracks, and chapter playback uses the same path as any other VOD artifact.

Live DVR is designed as a continuous archive rather than a short rolling buffer or per-broadcast asset rotation. Chapter finalization makes long sessions navigable without splitting the source recording into separate DVR artifacts.

The internal TS writer selects original audio and video with `audio=source&video=source&unmask=1`. Live rendition processing may hide an original from viewers and external pushes after its compatible rendition starts; that visibility mask must not remove the original from archival capture. The source selectors still exclude derived renditions, subtitles and metadata from the segment playlist.

This file is the canonical engineering reference. `docs/architecture/clips-dvr.md` covers the broader artifact storage model; this file is the DVR-specific overlay. Standards (chapter ID stability, mode validation, public addressing) live in `docs/standards/dvr-chapters.md`.

## Three timescales — separated

| Concept             | What it controls                                               | Where it lives                                                              |
| ------------------- | -------------------------------------------------------------- | --------------------------------------------------------------------------- |
| **Live DVR window** | how far back live viewers can seek while recording             | Mist `targetAge` / `maxEntries`, sized per tier                             |
| **Stream session**  | start→end of one logical recording = one DVR artifact lifetime | `foghorn.artifacts` row, `recording → finalizing → completed` state machine |
| **Retention**       | how long a terminal artifact's bytes/rows are kept             | `retention_until` set at FinalizeDVR as `ended_at + dvr_retention_days*24h` |

These never share a clock. A 24/7 stream lasting 90 days is **one** active artifact. Retention only ticks after the artifact reaches a terminal state — it never kills an active recording.

Manual recording starts resolve the stream's fresh active ingest owner, not the tenant's primary cluster. A missing or stale owner is a failed precondition; recording is not dispatched into an unrelated cluster. Helmsman reports the recording start through `DVRProgress` and `DVRStopped`; Foghorn persists the first positive start time only from the authenticated dispatch owner, scoped to the artifact tenant. A terminal acknowledgement can supply an anchor missing because stop raced the first progress report.

Finalization claims persist the stop time before upload retries. Chapter IDs, retention and terminal events use that persisted time; chapter queries truncate timestamps to milliseconds consistently with Go. List/retrieve requests with omitted chapter settings inherit the recording's policy. UTC-aligned fixed-interval boundaries stay unchanged even when recording begins midway through the first interval.

Chapter settings travel in the stream's signed authority. Saving chapter mode or
interval queues a durable refresh even when recording-enabled stays unchanged.
A connected new publisher cannot use an older recording configuration while that
publication is pending; it receives a retryable recording-settings message through
the existing lease call. Publication rechecks the saved settings before committing,
so an initial compile cannot publish defaults over an intervening chapter edit.
Active recordings retain their accepted snapshot. A fixed 86400-second interval
is independent of the tier's shorter live rewind window. Managed-source and local
ingest-context adapters preserve the signed mode and interval, including explicit
`none`; neither may silently replace those fields with window-sized chapters.

Manual starts require a successful billing-policy read and successful processing,
chapter and retention resolution before dispatching a recording. Window limits and
the retention tier bound come from that same billing response; a failed required
read does not substitute a default. These interactive policy reads use one
fail-fast attempt rather than waiting for an unavailable service to reconnect.
The recording-creation RPC retains its durable intent and recovery behavior.
Explicit `none` and explicit zero retention
(keep forever, subject to the tier bound) remain distinct from omitted values.
The federation `CreateRemoteDVR` wire method returns `Unimplemented` after the
normal service-authentication and federation checks: its stream/tenant-only
request cannot carry the complete recording policy. Recording creation uses the
owner-facing recording API and its existing active-ingest owner routing.

`make verify-dvr-policy` exercises the adapters, duration quantization and the
publication/admission contracts on PostgreSQL and Yugabyte. Stack scenario 81
saves daily chapters immediately after creation, records briefly in both cells,
and checks that a later settings edit leaves each accepted recording unchanged.
Scenario 82 stops only the isolated stack's billing service, verifies that a
manual start creates nothing, then checks recovery with the saved chapter and
retention settings. It is not safe for rollout smoke against a live cluster.

## Source of truth: `foghorn.dvr_segments`

The per-segment ledger is the durable timeline. Every Mist `RECORDING_SEGMENT` becomes one row, written by Foghorn via the helmsman control stream. The trigger's start/end fields are stream-relative milliseconds, not Unix time. Helmsman reads the segment's absolute timing from the local playlist's `PROGRAM-DATE-TIME`, advancing subsequent entries by `EXTINF` exactly as reconciliation does. A missing playlist entry or clock anchor is retried by reconciliation; neither filenames nor receipt time establish chapter placement:

```
artifact_hash    VARCHAR(32)   -- = dvr_hash
segment_name     TEXT
sequence         BIGINT        -- Foghorn-assigned, monotonic per artifact
media_start_ms   BIGINT
media_end_ms     BIGINT
duration_ms      BIGINT
size_bytes       BIGINT
s3_key           TEXT
status           VARCHAR(20)   -- pending | uploaded | failed_upload | deleted_local | orphan_unreachable | lost_local | reclaimed
drop_reason      VARCHAR(32)   -- disk_pressure | retention_expired | operator_cleanup | upload_failed | upload_unfinished | node_removed | chapter_reclaim | ...
```

Ledger writes are batched per recording and node, because an edge sends the records and upload reports of all its recordings at once after a reconnect and the database leader may be a region away (Foghorn-us runs about 110 ms from its Yugabyte leader). `RecordDVRSegment` requests of one recording from one node that arrive within 50 ms of the first (up to 256) share one holder check, one transaction that locks the recording's row once and inserts, heals or reads every named segment with one statement each (`control.InsertDVRSegments`), one artifact_nodes refresh and one progress write. At most four such batches run at once, and a batch's 20 s deadline starts with its first record, inside the 30 s Helmsman waits for each reply. `MarkDVRSegmentUploaded` and `DVRSegmentDropped` reports are also applied in batches per recording and node. A recording's STREAM_END stop claim (`control.StopDVRForEndedSource`) waits for that row behind at most one batch and one progress write, and has 10 s for it.

Restart reconciliation (`RestoreLocalSegmentIndex`, up to 500 names per request) reads the ledger on the background pool, 100 names per statement, with at most two requests of one node at a time and 25 s per request including the wait for a slot. A request that cannot be answered gets an empty reply, so Helmsman leaves its segments as they are.

There are **no chapter manifests in S3**. The per-segment freeze exists as a temporary recovery bridge for chapter finalization (so the remux can recover from local segment loss) and is deleted by the reclaim sweep once the chapter artifact + `.dtsh` are durable on S3.

## Stable physical S3 layout

```
s3://bucket/dvr/{tenant_id}/{stream_internal_name}/{dvr_artifact_id}/segments/{segment_name}   -- temp recovery
s3://bucket/vod/{tenant_id}/{chapter_artifact_hash}.mkv                                        -- chapter artifact
s3://bucket/vod/{tenant_id}/{chapter_artifact_hash}.mkv.dtsh                                   -- chapter .dtsh
```

DVR segment objects are recovery-only — they're never read for playback. Once every chapter overlapping a segment reaches `state='frozen'` and the finalized artifact of the chapter that owns it holds it, the reclaim sweep deletes the local TS file and the S3 segment object together. A segment no chapter artifact holds keeps both copies (see [Reclaim sweep](#reclaim-sweep-foghorn)).

## Lifecycle states and transitions

Three state machines make up a recording: the recording row (`foghorn.artifacts`, `artifact_type='dvr'`), its segment ledger (`foghorn.dvr_segments`) and its chapters (`foghorn.dvr_chapters`, each with a chapter VOD artifact). Every non-terminal state has a job that moves it on without an operator.

### Recording

| Status                                 | Entered by                                                                                                                                                  | Leaves by                                                                                                                                                                                                    |
| -------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `requested` → `starting` → `recording` | StartDVR intent, dispatch to the ingest node, the node's first `DVRProgress`                                                                                | `DVRStopped` or a stop claim; the DVR recovery drain re-dispatches unstarted intents                                                                                                                         |
| `stopping`                             | Source ended or stop requested: the row carries a `stop_pending` obligation                                                                                 | `DVRStopped` from the node; the recovery drain re-sends the stop and settles an unacknowledged one from the ledger after 30 min (2 h with awaited segments)                                                  |
| `finalizing`                           | `ClaimDVRFinalization` (FinalizeDVR) from an active status, or `ReclaimRepairableFailedDVR` (repair of a `failed` recording)                                | FinalizeDVR's settlement. A row left `finalizing` more than 10 minutes (Foghorn restart during the upload wait, a ledger error, a repair past its deadline) is finalized by the settled-recording repair job |
| `completed`                            | FinalizeDVR: stored segments and none lost                                                                                                                  | Retention expiry → `deleted`                                                                                                                                                                                 |
| `completed_partial`                    | FinalizeDVR: stored segments and some `lost_local`, `pending` or `failed_upload`; or the writer outcome is unknown (`recording_source_handoff_interrupted`) | `RepairPartialDVR` → `completed` once nothing is lost (not for an unknown writer outcome); retention expiry                                                                                                  |
| `failed` (`no playable segments`)      | FinalizeDVR: no segment `uploaded`, `deleted_local` or `reclaimed`                                                                                          | `RepairFailedDVR` → `finalizing` once a segment is stored; retention expiry                                                                                                                                  |
| `deleted`                              | Retention (`retention_until`, set at settlement) or tenant deletion                                                                                         | Purge                                                                                                                                                                                                        |

FinalizeDVR claims the row, waits up to `FinalizeRetrySeconds` (60 s) for uploads still running, records the segments still not stored `lost_local` with `upload_unfinished`, counts the ledger, closes the terminal chapter and settles the row with its retention in one transaction. A ledger statement that fails returns the error and leaves the row `finalizing`; only a ledger that holds no stored segment fails the recording. Finalization counts a `reclaimed` segment as stored: the reclaim sweep frees a segment only after the finalized chapter that owns it holds its media. A recording whose segments were reclaimed settles with `sync_status = synced`, `storage_location = s3` and `s3_url` at the DVR prefix; `size_bytes` keeps its stored value. The S3 durability check (`verifyDurableDVRCopy`) expects objects only for `uploaded`/`deleted_local` segments.

**Repairs.** A stored segment turns a settled recording back toward `completed`:

- An upload report that changes ledger rows of a `failed` recording runs `control.RepairFailedDVR`: `ReclaimRepairableFailedDVR` moves the recording to `finalizing` only while it is still `failed` with `no playable segments` and holds a stored segment, so concurrent repairs and finalizers do the work once. FinalizeDVR then runs its own steps. A stop obligation still outstanding on the row is kept. A completion to `completed` enqueues `recording.repaired` in the same transaction.
- An upload report that changes ledger rows of a `completed_partial` recording runs `control.RepairPartialDVR`: under the recording's chapter mutation lock, `CompleteRepairedPartialDVR` moves it to `completed` only while it is still `completed_partial`, was not left partial for an unknown writer outcome, and holds no `lost_local`, `pending` or `failed_upload` segment, and enqueues `recording.repaired`.
- Both repairs return the recording's `failed_source_missing` chapters that own a stored segment to `closed` in the same transaction.
- The settled-recording repair job (`jobs.SettledDVRRepairer`, every 5 minutes, 10 recordings per step) covers what no report triggered (`control.RepairSettledDVRs`). It finalizes recordings left `finalizing` longer than 10 minutes (`ListStaleFinalizingDVRs`) with the stop obligation they carry; runs `RepairFailedDVR`/`RepairPartialDVR` for the settled recordings the two fences accept (`ListRepairableSettledDVRs`, oldest change first); and requeues `failed_source_missing` chapters that gained a stored segment or failed within the last 30 minutes (`ListDVRsWithSourceMissingChaptersSince`).

Operators run a repair with `frameworks cluster diagnose dvr <hash> --refinalize` (Foghorn `RefinalizeDVR`, platform-operator only).

### Segment ledger

| Status               | Entered by                                                                                                                                                                     | Leaves by                                                                                                                                                                                       |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `pending`            | `RecordDVRSegment` from the holding node, or a re-offer healing a `lost_local` row with the same timing                                                                        | Upload report → `uploaded`; drop report → `lost_local`; FinalizeDVR's upload window → `lost_local` (`upload_unfinished`)                                                                        |
| `failed_upload`      | Foghorn writes no row with it; such rows are treated as `pending`                                                                                                              | As `pending`                                                                                                                                                                                    |
| `uploaded`           | Upload report from the holding node, once Foghorn finds the object in storage with the reported size; or a drop report without upload for a segment whose object storage holds | Reclaim Phase A → `deleted_local`; holder removed → `orphan_unreachable`                                                                                                                        |
| `lost_local`         | Drop report without upload, proof of loss (`node_removed`, `retention_expired`), or `upload_unfinished` (a presumption, still awaited)                                         | Re-offer heal → `pending`; upload report → `uploaded`; with `upload_unfinished`, a local delete report → `deleted_local`; with a node's report or `node_removed`, reclaim Phase B → `reclaimed` |
| `deleted_local`      | Local delete acknowledged (`DVRSegmentDropped(was_uploaded=true)`); the S3 object remains if the segment was uploaded                                                          | Reclaim Phase B → `reclaimed`                                                                                                                                                                   |
| `orphan_unreachable` | Reclaim of a segment whose holder left the cluster                                                                                                                             | Reclaim Phase B → `reclaimed`; node rejoin → `deleted_local`                                                                                                                                    |
| `reclaimed`          | Reclaim Phase B deleted the S3 object of a segment whose local copy is known gone; the owning chapter artifact holds the media                                                 | Upload report → `uploaded`; the reclaimed-segment repair (object exists → `uploaded`, else → `lost_local`)                                                                                      |

"Stored" means `uploaded` or `deleted_local` (an S3 object exists); for recording settlement `reclaimed` also counts. "Awaited" means `pending`, `failed_upload`, or `lost_local` with `upload_unfinished`.

### Chapter

| State                   | Entered by                                                                                                          | Leaves by                                                                                                                                                                                                                              |
| ----------------------- | ------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `open`                  | Chapter sweeper at a boundary of a recording that runs                                                              | Sweeper at the next boundary, or the terminal close in FinalizeDVR → `closed`                                                                                                                                                          |
| `closed`                | Boundary, terminal close, a failed or capacity-refused attempt, a requeue                                           | Finalize queue → `finalizing` (after backoff; ledger covers the range or the writer moved past it); five failed attempts since reset → `failed_permanent`; nothing stored in range → `failed_source_missing`                           |
| `finalizing`            | Dispatch of a finalize job (`MarkChapterFinalizing`)                                                                | Result → `finalized`, or back to `closed`/failed; an attempt the node never reports is expired on its reconnect or after max(2× chapter length, 30 min), at most 24 h                                                                  |
| `finalized` → `frozen`  | Result handler; freeze pipeline once `.mkv` and `.dtsh` are in S3                                                   | A left-out segment reaching storage → `closed` (requeue, artifact stays `ready`); reclaim → `reclaimed`                                                                                                                                |
| `reclaimed`             | Reclaim sweep once every eligible segment is `reclaimed`                                                            | Terminal                                                                                                                                                                                                                               |
| `failed_source_missing` | No stored segment in range at dispatch, a `reclaimed` segment in range, or the node reported the source unavailable | A stored segment the failed attempt lacked (one stored after its dispatch or left out by it, or any when it was never dispatched) → `closed`, from the upload report, a repair, or the settled-recording repair job; an operator reset |
| `failed_permanent`      | Five failed attempts since reset, or an inconsistent ledger                                                         | Operator reset (`--reset-failed-chapters`)                                                                                                                                                                                             |

A chapter whose playback artifact is `ready` keeps serving that version through every later state, including a failed new attempt; such a failure emits no `recording.chapter_failed`, whose contract is that the span keeps no replayable media.

## Chapter pipeline

A chapter is a `(start_ms, end_ms)` slice of the artifact's ledger, finalized into its own VOD artifact. Mode is configured per-stream and snapshotted at StartDVR:

```
window_sized_chapters    default; chapters as long as the recording's dvr_window_seconds, from started_at
fixed_interval           UTC-only interval_seconds buckets (24..259200 s) anchored at unix epoch 0
(NULL)                   NONE: live rewind only, no chapters, no recording.ready
```

`commodore.streams.dvr_chapter_mode` defaults to `window_sized_chapters`; NULL is NONE. Commodore sends NONE to Foghorn as an explicit `none` on `ValidateStreamKeyResponse`, `ResolveStreamContextResponse` and manual StartDVR, because Foghorn's StartDVR records `window_sized_chapters` for a request without a mode (`control.ResolveRecordingChapterPolicy`). `dvr_chapter_interval` is read only for `fixed_interval` (`control.EffectiveChapterInterval`).

A finalized recording with a chapter mode and `dvr_chapter_backfill_complete = false` gets its terminal chapter set materialized once by the chapter sweeper (`control.BackfillTerminalChapters`), when no chapter reaches `ended_at` yet and an `uploaded`/`deleted_local` segment remains. This recovers a terminal close that failed during FinalizeDVR and the recordings the v0.3.11 backfill moved from NULL to `window_sized_chapters`.

The recording's own statuses, its finalization and its repairs are in [Lifecycle states and transitions](#lifecycle-states-and-transitions).

A stopped recording's own playback ID resolves to its most recent finalized chapter (gRPC `ResolveViewerEndpoint` and HTTP `/play`); with none yet, HTTP answers `409 DVR_CHAPTERS_PENDING` and gRPC `FailedPrecondition`.

`explicit_range` is retired. `setDVRChapterPolicy` is retired. Mode changes take effect at the next recording.

**UTC-only API surface.** Civil-time (e.g. "yesterday in Europe/Amsterdam") is resolved by the webapp to UTC `(start_ms, end_ms)` before submission. Foghorn stores and operates on UTC epoch ms only.

### Chapter state machine

The chapter states and their transitions are in [Lifecycle states and transitions](#chapter). `finalizing` means a processing job is in flight (Mist remuxes TS to the canonical `.mkv` via `processing+<hash>`); `finalized` means the chapter VOD artifact exists on the producing node and waits for freeze and `.dtsh` sync; `frozen` means the artifact and its `.dtsh` are durable in S3, so its source segments may be reclaimed; `reclaimed` keeps the chapter row as range metadata.

A chapter is **playable** at `finalized` or later — the canonical `.mkv` is the playback target. A chapter that goes back to `closed`/`finalizing` to build a new version of its artifact (see [Proof of loss and re-finalization](#proof-of-loss-and-re-finalization)) stays playable from its previous version while its playback artifact is `ready`, including when that new attempt fails. Before its first finalize a chapter is not playable on its own; while the recording runs, viewers rewind it through the rolling `dvr+` surface.

### Pipeline workers (Foghorn)

| Worker                          | Cadence | Job                                                                                                                                                                             |
| ------------------------------- | ------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `chapter_sweeper.go`            | 60s     | Rotates chapter boundaries on active DVRs: closes the current chapter, opens the next.                                                                                          |
| `chapter_finalization_queue.go` | 30s     | Picks up `state='closed'` chapters; allocates the playback artifact hash; mints the Commodore public playback ID; dispatches the finalize job.                                  |
| `chapter_reclaim_sweep.go`      | 60s     | Once a chapter reaches `frozen`, runs the two-phase reclaim (Helmsman local delete, then S3 temp-segment delete); on the leader, corrects `reclaimed` rows storage contradicts. |

### Finalize dispatch

`chapter_finalization_queue.dispatchChapter`:

1. Read parent DVR (tenant, stream, origin cluster, recording node, whether it still records).
2. While the recording still accepts segments, wait until the ledger covers the chapter: the rows overlapping `[start_ms, end_ms)` run without a hole from the later of `start_ms` and the first recorded media to `end_ms`. A space up to `dvrpolicy.SegmentGapToleranceMs` (1 s) between one segment's end and the next one's start is playlist timing drift, not a hole; Helmsman uses the same constant. The sweeper closes a chapter at its boundary, before the segment that runs across it has finished, and a segment owned by this chapter belongs to no other; dispatching early drops its media. No timer decides that a hole is final. The chapter dispatches with a hole once the ledger holds a segment that starts at or after `end_ms` (`DVRSegmentRecordedFrom`): the writer has moved past the chapter, so no segment of it is still being written. The hole is then a recording gap or a segment whose report is late. A late segment gets the next ledger sequence, above the attempt's `source_max_sequence`, so once it is stored the chapter is finalized again with it (see Proof of loss and re-finalization). A stopped recording dispatches at once: its ledger is closed.
3. If the recording origin is alive and processing-capable but has no free processing slot, the chapter stays `closed` for a later tick. It is not sent to another node, which would leave out the segments only the origin holds.
4. Range-query `foghorn.dvr_segments`; abort with `failed_source_missing` if the range is empty. If the range holds an _awaited_ segment (one that has not reached storage and may still: `pending`, `failed_upload`, or `lost_local` with `drop_reason='upload_unfinished'`), first look for proof that it never will (`settleAwaitedSegments`): the recording's `retention_until` has passed, or the node holding the segment is not connected and Quartermaster lists it `retired`/`evicted` or no longer lists it. Each ledger row carries the node that recorded or reported it (`dvr_segments.node_id`), so a recording that moved between nodes settles each segment by its own node's membership. A row from before the column existed is settled only when every node that held the recording is removed. Proof records the awaited segments `lost_local` with `drop_reason` `retention_expired` or `node_removed`. A node that is offline but still a cluster member proves nothing, however long it is away, and neither does a failed lookup.
5. Build per-segment refs. Uploaded / deleted_local rows carry a presigned recovery URL minted by Foghorn. A `pending`/`failed_upload` row is a local ref only when the job goes to the node that holds it (its `node_id`); otherwise it is left out, as is such a row without a `node_id`. Every `lost_local` row is left out. A left-out segment is a gap in the chapter, written as an HLS discontinuity by Helmsman; its sequence is recorded in `source_omitted_sequences`. A `reclaimed` row in range fails the chapter `failed_source_missing`. When nothing in range is stored yet and a segment is still awaited, the chapter waits on `closed` instead of failing. A presign error is fail-retryable — the chapter rolls back to `closed`.
6. Resolve the tenant's `dvr_finalize` `processes_json` via Commodore, then fill the Livepeer `hardcoded_broadcasters` list from the cluster's gateway instances (`ApplyLivepeerBroadcasters`) + cache for the STREAM_PROCESS trigger. A miss here is fail-retryable; the chapter stays `closed` rather than finalizing without the tenant's configured pipeline.
7. `MarkChapterFinalizing` — transitions `closed → finalizing` with the chapter's playback artifact hash, `source_max_sequence` (the highest ledger sequence among the dispatched segments) and `source_omitted_sequences`, and enqueues the `PROCESSING` lifecycle. A chapter finalized again (its playback artifact already `ready`) enqueues no `PROCESSING`: its previous version keeps serving. Segments insert under the recording's row lock with the next sequence, so one recorded after this read is above it.
8. Pick the dispatch target: recording origin if alive, otherwise an alternate processing-capable node with a free slot selected via `routeProcessingJob`. Refs built for an alternate node all carry a recovery URL, so its Mist reads from S3. Replay does not wait for an offline origin: the chapter finalizes from what storage holds, with `has_gaps`, and is finalized again when the rest arrives.
9. Dispatch `ProcessingJobRequest{job_type='dvr_chapter_finalize'}` with the resolved processes_json. When the target's slots filled up since it was picked, nothing is sent and `RefuseChapterFinalizeForCapacity` rolls back to `closed` without counting the attempt. On any other send error, `RetryChapterFinalize` rolls back to `closed`.

A tick reads up to 200 dispatchable chapters and sends at most 20, so chapters of other nodes are reached while a backlog waits for one node's slots.

**Processing slots.** Every processing job a node runs (chapter finalize, VOD and clip transcode, thumbnail, index rebuild) holds one of its `video_transcode` slots. A node reports its slot total: `HELMSMAN_MAX_TRANSCODES` when set, otherwise half its CPUs and at most one job per GiB of its processing memory budget, at least one (`mist.DefaultProcessingSlots`). Live-stream transcodes do not hold slots; the CPU half the default leaves free is theirs. Foghorn treats a node that reports no total (a Helmsman from before slots were sized) as having `mist.UnreportedProcessingSlots` (2). `control.SendProcessingJob` takes a slot in Foghorn's view of the node before it sends and the node's next report replaces the count, so dispatchers that route between two reports cannot send more jobs than the node has free slots. Helmsman holds the bound itself: a job that arrives with every slot taken is not started and is answered `retryable` with `retry_cause=processing_slots_full`, which spends no chapter attempt and no processing-job retry. A clip of the live buffer or the rolling DVR window is the exception: it takes no slot, and the node bounds these clips separately (see [processing-pipeline.md](processing-pipeline.md)).

### Helmsman finalize handler

**Recording gaps.** A recording has gaps wherever no segment was written:
an RTMP/SRT encoder that disconnects and reconnects to the same stream
(`PUSH_INPUT_CLOSE`, then the DVR restarts on the same `dvr_hash` a few
seconds later) leaves seconds without segments, and so does a ledger hole
Foghorn stopped waiting for. A space between consecutive segments larger than
`dvrpolicy.SegmentGapToleranceMs` is such a gap. Helmsman finalizes the chapter
with it: the first segment after the gap opens an `#EXT-X-DISCONTINUITY`
sequence (the media timestamps restart after a reconnect) and keeps its own
`PROGRAM-DATE-TIME`, so the remuxed `.mkv` holds the gap at its wall-clock
length. The result carries `chapter_has_gaps=true` and `chapter_gap_ranges`
(comma-separated `startMs-endMs` Unix ms ranges); Foghorn stores `has_gaps` on
the chapter row and logs the ranges. The output-duration gate subtracts the
gaps from the media span. A segment whose start lies before the previous
segment's end (Mist re-stamped it after a clock-offset shift) starts in the
manifest where the previous one ended.

A ledger that lists one segment twice cannot describe one timeline. It is
reported as `ledger_inconsistent`, with `LEDGER_INCONSISTENT` in the stored
failure detail. Foghorn marks that attempt `failed_permanent` rather than
`failed_source_missing`: the same ledger cannot produce a verified remux, but
its source files may still exist. This does not authorize source reclamation
or clock correction. Recovery-fetch transport errors remain retryable;
confirmed unavailable segments retain the source-missing classification.

**Failed chapters.** Every transition to `failed_source_missing` or
`failed_permanent` (`control.MarkChapterFailed`) logs `DVR chapter failed` at
Warn with the chapter, its `dvr_hash`, the reason and the last attempt's error,
and increments `foghorn_dvr_chapters_failed_total{state}`; the
`FoghornDVRChapterFailed` alert fires on any increase. The same transaction
enqueues `recording.chapter_failed` unless the chapter's playback artifact is
`ready`: a chapter finalized again keeps serving its previous version, so its
span is not lost. A `failed_source_missing` chapter returns to `closed` on its
own once a segment its failed attempt lacked is stored (see the
[chapter table](#chapter)). Once the cause is fixed,
`frameworks cluster diagnose dvr <dvr_hash> --reset-failed-chapters` (optionally
`--chapter <id>`) returns the recording's failed chapters to `closed` with a
fresh attempt budget and their failed playback artifacts to `finalizing`; the
finalize queue dispatches them again from the segments still held locally or
in S3 (the reclaim sweep and storage-pressure eviction keep every segment under
a chapter that is not frozen, until the recording itself expires). A chapter whose
source segments are gone fails again as `failed_source_missing`.

**Retries.** A failed or retryable attempt returns the chapter to `closed`
with the attempt's error in `last_failure_reason`. The queue dispatches it
again after a backoff measured from `last_finalize_ended_at`: 5 minutes after
the first failure since the chapter's last reset, doubling per failure up to
1 hour (`ListDVRChaptersNeedingFinalization`). A chapter that fails five
attempts since its last reset is marked `failed_permanent` with
`max attempts (5) exceeded; last failure: <error>`, so the stored reason keeps
what failed. A finalize refused for lack of a processing slot, by Foghorn
before sending or by the node on arrival, is not an attempt: the chapter
returns to `closed` with `finalize_attempts_at_reset` moved up by one, and
`last_failure_reason` and `last_finalize_ended_at` keep the last real failure,
whose backoff still applies. Helmsman logs each published result with its
status, and a failed one at Warn with its error.

`processing_chapter.go::handleChapterFinalize`:

1. Reserve disk via `admission.Decide(IntentDVRChapterFinalization, estBytes)` — sum of source segment sizes is the floor.
2. For each segment, prefer the local TS file at `storage/dvr/<stream>/<dvr_hash>/segments/<name>`; fall back to the presigned recovery URL when the local file is gone.
3. Build a temp HLS VOD playlist at `storage/processing/<chapter_artifact_hash>.m3u8`. Each entry carries `#EXT-X-PROGRAM-DATE-TIME` rendered from `media_start_ms` directly (absolute Unix ms), so Mist's `input_hls → UTCOffset → output_ebml` chain preserves wall-clock end-to-end into the `.mkv`; the entry after a recording gap is preceded by `#EXT-X-DISCONTINUITY`.
4. The active pending job lets STREAM_SOURCE resolve `processing+<chapter_artifact_hash>` to its locally staged HLS path; a STREAM_PROCESS override carries the thumbs-only `processes_json`. Mist boots `processing+<hash>`; MistProcThumbs generates fresh poster/sprite tracks for the chapter timeline during this boot.
5. Push to a per-attempt staging file, `storage/processing/<chapter_artifact_hash>.finalize-<job>.mkv`. Wait for `PUSH_END` (success) or `PROCESS_EXIT` on a critical process (terminal). Non-critical exits, retries, and clean exits don't break the wait loop.
6. Validate the output via `waitForProcessingOutput` and `chapterOutputError`: the output duration must cover the chapter's media without its recording gaps, and the output must hold every media kind the processing input read from the segments (video, audio; `dvrpolicy.IsMediaTrack`, so still-image thumbnail, preview and cover-art tracks and the thumbnail VTT index do not count), each track's written span covering that media within `dvrpolicy.ChapterOutputShortfallMs` (`dvrpolicy.ChapterOutputCoverageError`). Each kind is held to the span it has in the input: after readiness Helmsman reads the index Mist wrote for the chapter's HLS input (`<hash>.m3u8.dtsh`; the processing stream's own stream info is a realtime feed and holds only what it has played) and reports, per kind, the earliest `firstms` and latest `lastms` over its media tracks as `source_{video,audio}_{first,last}_ms`. A kind is then held to the chapter's media less the part of the input's span (the union over kinds) it does not cover itself (`dvrpolicy.InputKindAbsenceMs`), so a source whose video starts 30 s after its audio, or stops before it, is complete with video that much shorter, while video the input holds over the whole chapter must cover it. Without those outputs (unreadable index) every kind is held to the whole chapter. A remux that kept only the audio, or video that stopped early, still has the full duration, and the reclaim sweep deletes the sources by the media range the job reports. A refused output is a failed attempt. Then publish it (`publishProcessedOutput`, shared with VOD and clip processing): rename the staging file over `storage/vod/<chapter_artifact_hash>.mkv`, stop the `vod+<chapter_artifact_hash>` input (an input that opened the previous version could still write its index after the rename) and wait until Mist reports it gone, then remove that path's `.dtsh`/`.gop`, which describe the previous bytes. Viewers of the previous version on this node are disconnected with its input and reconnect to the new one. Every failure before the rename removes only the staging file, so a chapter finalized again keeps serving its previous version and its `.dtsh`, and an interrupted first finalize leaves no partial file at the served path. Send `ProcessingJobResult{status='completed', output_path}`.
7. Trigger DTSH generation: boot `vod+<chapter_artifact_hash>` so Mist's input writes the `.dtsh` sidecar that the freeze pipeline uploads alongside the `.mkv`. This boot is for DTSH only — it does NOT generate thumbnails (that's the processing pipeline's job above).

### Foghorn result handler

`dvr_chapter_finalize_hook.go::handleChapterFinalizeResult`:

1. Update `foghorn.artifacts.status='ready'`, format/size/sync_status, warm-cache registration on the producing node.
2. Check the completion's track summary with the same `dvrpolicy.ChapterOutputCoverageError` against the media kinds of its input (the stream-info outputs), its media range without `chapter_gap_ranges` and the per-kind input spans (`source_{video,audio}_{first,last}_ms`; absent from an older Helmsman, which holds every kind to the whole range). A completion that fails it is not recorded: the chapter returns to `closed` as a failed attempt (`RetryChapterFinalize`, reason `output validation failed: ...`), so a node whose Helmsman lacks the check cannot record a range its artifact does not hold. A completion without a track summary (`tracks_present` false) is refused the same way (reason `output validation failed: completion carried no track summary`): nothing shows what the remux holds. Every current Helmsman sends the summary, so during a rolling edge update only an attempt on a node still running an older Helmsman is refused; the chapter is dispatched again and keeps its source segments until an attempt with a track summary finalizes it.
3. `MarkChapterFinalized` — transitions `finalizing → finalized` with `segment_count`, the actual media span and `has_gaps`. `has_gaps` is Helmsman's recording gaps OR a segment the ledger holds for the chapter's range that the artifact lacks: one in `source_omitted_sequences`, one outside the media span, or one above `source_max_sequence` (recorded after the dispatch).
   A chapter finalized again (its playback artifact already `ready`) emits neither `recording.chapter_ready` nor `recording.ready` a second time: the public contract has no event for an updated chapter. It enqueues only the internal `COMPLETED` lifecycle with the new size. After commit Foghorn sends `VodDelete` with `current_size_bytes` set to the new size to every heartbeating node except the one that built the new version (`SendReplacedChapterToClusterNodes`). A node's copy or peer relay cache of the chapter is identified as a version only by its size. Helmsman (`DropReplacedVOD`) drops a canonical copy of another size with its `.dtsh`/`.gop` and the chapter's block caches, keeps a copy of the current size, and records no deletion of the artifact, so the chapter can be finalized on that node again; a copy kept by a lease stays until Foghorn asks again. After the drop the node's next fetch gets the new version. Relay caches filled from S3 are keyed by the object key, which the new freeze changes. Foghorn also records every in-memory copy of another size on another node as a previous version, which artifact routing (`FindNodesByArtifactHash`) never picks. A node that misses the delete (offline or cut off from Foghorn) reports the previous version at its old size when it returns. After each durable artifact report Foghorn checks the node's chapter copies against the chapter's current size (`ListSupersededChapterCopies`: a ready chapter at `finalized`, `frozen` or `reclaimed`, never the node that built the current version unless an operator restore published the current version after that node's finalize ended), keeps every mismatched copy out of routing and sends that node the same `VodDelete` with the current size again on each report until the copy is gone.

   The same tellings also reach every node that reports a relay block cache of the chapter: each Helmsman reports its `.blocks` caches with the object size their meta names (`NodeLifecycleUpdate.relay_caches`, stored in `foghorn.node_relay_caches`), and Foghorn tells a node whose cache names another size than the current version to drop it. Every telling is recorded per node in `foghorn.replaced_copy_drops`, and the node answers each with `VodVersionDropResult`: dropped, not held, or refused with the reason (a lease, a stream that would not stop). Each Foghorn replica sends a refused or unanswered telling to its connected nodes again with a backoff while that size is still the current version. `asset inspect` lists each node's relay caches and its answer, and `asset restore --repair` waits until no relay cache of another size is listed and every online node told has answered dropped or not held.

   Helmsman's relay does not depend on the drop arriving: it serves a whole local copy of a VOD (and the `.dtsh` next to it) only when its size is the current version's, which Foghorn's relay resolution carries (`RelayResolveResponse.current_size_bytes`, from an answer at most a minute old; for a node of another cell that plays the chapter, its Foghorn forwards the size from the origin cell's `PrepareArtifact` answer, so that node is held to the origin's current version too), the last `VodDelete` named, or the node itself just published. A copy of another size is not served; the relay reads the current version from its source instead and drops the stale copy, and a block cache whose meta names another size is dropped the same way. It also refuses an index Mist stores back next to a copy of a previous version.

4. Upsert `foghorn.vod_metadata` from Helmsman's stream-info outputs (duration, resolution, codecs, fps) so the chapter behaves like any other VOD on the player side.

When the freeze pipeline observes the chapter artifact's `sync_status='synced' AND dtsh_synced=true`, the chapter advances to `state='frozen'` and `frozen_at=NOW()` is set.

## Reclaim sweep (Foghorn)

Two phases; both gated by `MarkChapterReclaimStarted` (5-min freshness) so concurrent workers don't issue duplicate orders:

A segment is eligible only when every chapter overlapping it is `frozen` or `reclaimed` and the finalized artifact of the chapter that owns it (the one whose range holds its media start) holds it: the segment lies inside that chapter's `actual_media_start_ms..actual_media_end_ms`, its sequence is at most the chapter's `source_max_sequence` and not in its `source_omitted_sequences` (`segmentInChapterArtifact`). Both phases delete a copy of the segment, and Phase B deletes the last one, so a segment the artifact lacks is never ordered deleted on the node and its S3 object stays. A chapter finalized before `source_max_sequence` existed records neither that nor its left-out segments, so nothing proves its artifact holds any segment and reclaim keeps them all. While every segment such a chapter owns is in storage (and still `uploaded` once its reclaim started), the sweep finalizes it again (`RequeueUnprovenancedDVRChapter`) so its next version records its provenance; otherwise its source stays until the recording expires.

An `uploaded` row is what eviction and reclaim delete a node's copy on, so a node's report alone does not make it. `applyDVRUploadedBatch` looks up each reported segment's object (`HeadObjectInfo` on the row's `s3_key`) and records only those storage holds with the size the node reported; a missing or differently sized object leaves the row awaited for the node's retry, and a failed lookup has the report delivered again. The reverse holds for a node's report that a segment was lost before upload (`DVRSegmentDropped(was_uploaded=false)`, from a pre-upload eviction or the startup reconcile of a missing file): the upload may have reached storage while its report did not, so Foghorn looks up the object first and records a stored one `uploaded` instead of lost.

Before a reclaim pass starts, `chapterSourceSettled` checks the segments of the chapter the artifact lacks. While one of them is awaited, the chapter's source is kept (after looking for proof of loss as in dispatch step 3). When one is in storage, the chapter is finalized again (see below) instead of reclaimed. Only lacking segments that are proven lost let reclaim go on, and those stay in the ledger and S3 until the recording expires.

Helmsman deletes whatever segment names the order lists (`EvictUploadedSegments`, skipping segments in the live rolling manifest or pinned by an active read); it does not check that a segment was uploaded, because a `pending` segment the chapter artifact holds is safe to delete. Foghorn's eligibility rule is the only guard.

- **Phase A — Helmsman-side local delete.** For each segment that may still be on its node (`uploaded`, `pending`, `failed_upload`, or `lost_local` with `upload_unfinished`), Foghorn sends `ReclaimDVRSegment(dvr_hash, segment_names)` to the Helmsman of the node that holds each segment (`dvr_segments.node_id`), through the HA command relay when the replica that claimed the chapter does not hold that node's stream. A recording that moved between nodes has its earlier segments deleted on the earlier node. A row from before the column existed may be on any node that held the recording, so it is ordered deleted on each live one. Helmsman deletes the local TS file (working both with an active DVR job and post-stop via a deterministic `storage/dvr/*/<dvr_hash>/segments` scan) and emits `DVRSegmentDropped(was_uploaded=true)`, which moves the ledger row to `deleted_local`, a presumed loss (`upload_unfinished`) included. One pass orders at most 500 segments of a chapter (`chapterReclaimOrderMax`), always the oldest ones still awaiting deletion whose holders are live, so a pass that runs before the reports land repeats the same segments instead of adding more. Foghorn applies these reports from a bounded queue on the background pool: two workers, one owner check and one `UPDATE` per recording, node and reason for up to 500 segments. A report's deadline starts when a worker takes it, so queueing never makes Helmsman resend it. Reports of segments lost before upload are applied one at a time, because each may insert its own ledger row.
- **Phase B — Foghorn S3 delete.** For each segment whose local copy is known gone (`deleted_local`, `orphan_unreachable`, or `lost_local` reported by its node or `node_removed`), Foghorn deletes the temporary S3 segment object and transitions the row to `reclaimed`; `MarkDVRSegmentsReclaimed` refuses every other row. A presumed loss (`upload_unfinished`) is never reclaimed without its node's delete report: its node may still hold the file and upload it. A `lost_local` row the recording's retention settled (`retention_expired`) is left to the retention purge and does not hold the chapter back. A pass stops when its 30 s per chapter (`chapterReclaimPerArtifact`) is spent and leaves the remaining segments to the next one.

Each segment follows its own holder. When that node is offline but still a cluster member, its segments wait for it: their delete orders go out when it returns, while the segments of live nodes proceed. When Quartermaster lists it `retired`/`evicted` or no longer lists it, Foghorn marks its eligible segments `orphan_unreachable`; a row from before `node_id` existed is marked so once every node that held the recording is removed, or when no node is known to hold it. `orphan_unreachable` is a separate authority from `deleted_local` (which only means Helmsman acknowledged the delete via `DVRSegmentDropped`). Phase B accepts both for S3 delete. Both go through `segmentInChapterArtifact`, so neither removes media that no artifact holds. On node rejoin, startup reconcile sees `orphan_unreachable + present file`, deletes the file, and emits `DVRSegmentDropped` so the row reconciles to `deleted_local` ahead of Phase B.

When every eligible segment overlapping the chapter is `reclaimed`, the chapter advances to `state='reclaimed'`; segments no artifact holds do not hold it back.

A `reclaimed` row therefore means both copies are gone and the artifact holds the media. Two paths keep that true for rows that break it:

- An upload report for a `reclaimed` row (an upload that finished after the row was reclaimed) stores it again (`uploaded`). `RefinalizeChaptersForStoredSegments` first returns a `reclaimed` chapter that owns such a row to `frozen` (`ReopenReclaimedDVRChaptersOwningSegments`, keeping its reclaim fence), so reclaim deletes the segment again when the artifact holds it, or the chapter is finalized again with it when it lacks it (under the requeue rules in Proof of loss and re-finalization).
- The reclaimed-segment repair runs in the reclaim sweep on the cell leader. Each tick it checks one page of 20 recordings that hold `reclaimed` rows (`ListDVRsWithReclaimedSegmentsAfter`), walking on through the hash order and starting over at the end. It reads a recording's `reclaimed` rows in pages of 1000 by sequence (`ListReclaimedDVRSegmentsFrom`) with the chapters of each page (`ListDVRChapterArtifactsBetween`), at most 20 pages and 500 object lookups a tick, and goes on within a long recording on the next tick. It looks up the S3 object of each row whose node never acknowledged a local delete (`upload_unfinished`) and of each row the owning chapter's artifact provably lacks (outside its media span, left out, recorded after its dispatch, or no owning chapter). An existing object makes the row `uploaded`; a missing one returns it to `lost_local` with its recorded reason (a presumed loss stays awaited, so the node that may still hold the file can upload it after a restart). The chapters that own them return to `frozen` and are finalized again when every segment they own is stored. A corrected row is no longer `reclaimed`, so it is looked up once; a failed lookup keeps the row and ends the tick, and the next tick goes on behind it. A recording whose rows cannot be read or corrected is skipped until its next turn. Rows reclaimed before reclaim checked the chapter artifact (prod 2026-12-10/11) are corrected this way.

## Proof of loss and re-finalization

There is no time limit on a segment that has not reached storage. It is awaited for as long as it can still arrive, and becomes a permanent gap only on proof that it cannot:

| Proof                                                                                                                                                                                                                           | Recorded as                         |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------- |
| The node reports the file missing or evicted (`DVRSegmentDropped(was_uploaded=false)`: a sync pass finding a playlist entry without its file, or startup reconcile finding a missing file whose loss Foghorn had only presumed) | `lost_local` with the node's reason |
| The node holding the segment is removed from its cluster (Quartermaster `retired`/`evicted`, or no longer listed)                                                                                                               | `lost_local`, `node_removed`        |
| The recording's `retention_until` passes                                                                                                                                                                                        | `lost_local`, `retention_expired`   |

Every segment report counts only from the node that holds the segment: `RecordDVRSegment`, `MarkDVRSegmentUploaded` and `DVRSegmentDropped` (lost or deleted) are matched against the row's `node_id`, identified by the control stream's authenticated node identity, never by a field of the report. A row from before `node_id` existed accepts any node that held the recording: one with an `artifact_nodes` row for it, or its dispatched node. After a recording moves, the node it moved from still records, uploads and drops the segments on its disk, so they settle as `uploaded` instead of waiting for a proof of loss that never comes; the node it moved to cannot settle them. A report for a segment another node holds changes nothing and is logged (`Refusing DVR segment uploaded`, `Refusing DVR segment dropped`, `Refused DVR segment record`). A refused upload or drop report is final, so Helmsman does not resend it; a refused record is answered `not_segment_holder`. A segment the ledger has no row for yet is added by a record only from a node that held the recording, and by a loss report only from the recording's dispatched node. A record checks the holder under the recording's row lock, and `MarkDVRSegmentsUploaded`, `HealLostDVRSegments`, `MarkDVRSegmentsDropped` and `UpsertLostDVRSegment` repeat the check in SQL, so a concurrent re-offer from another node is not overwritten.

`lost_local` with `upload_unfinished` (FinalizeDVR's upload window closed first) is a presumption, not proof: the row is still awaited, a later offer heals it, an upload report from the node holding it stores it (an upload that finished after the window closed), and a node report replaces its reason. `RestoreLocalSegmentIndex` marks such rows `loss_unconfirmed`, so a restarting Helmsman that no longer has the file reports it missing instead of skipping it.

Replay does not wait on awaited segments: the chapter finalizes from what storage holds, marked `has_gaps`. When a segment that a `finalized`/`frozen` chapter left out reaches storage, the uploaded-segment report (`refinalizeChaptersAfterUpload`) and the reclaim sweep run `control.RefinalizeChaptersForStoredSegments`. Under the recording's chapter mutation lock, `RequeueDVRChaptersForStoredSegments` returns such a chapter to `closed` with a fresh attempt budget, as the failed-chapter reset does. It does this only when its playback artifact is `ready` and every segment its current artifact holds is in storage, so the new build loses nothing. A chapter whose reclaim started qualifies only once its reclaim fence is stale (`control.ChapterReclaimFreshness`, 5 minutes, longer than a pass runs) and every segment its artifact holds is still `uploaded`: Phase B deletes a `deleted_local` segment's S3 object before it records the row `reclaimed`, so such a row may name an object that is gone. The requeue clears the fence. A chapter whose reclaim already took a held segment off its node keeps its version; its late segment stays in the ledger and S3 until the recording expires. The playback artifact stays `ready` and keeps serving. The queue then builds the chapter again. The result handler accepts a `ready` artifact, and the freeze pipeline publishes the new `.mkv` under a new attempt key and moves `active_object_key` to it in one step. The chapter freezes again and reclaim proceeds. A clip cut from a chapter (`ListDVRChapterOverlaps`) uses the served version: a chapter back on `closed` with a `ready` artifact is a source, a `finalizing` one is not because its row describes the attempt in flight rather than the served version, which that attempt replaces when it completes, and the clip's coverage is the longest part of the overlap without a segment the version left out. Each upload report triggers at most one requeue per chapter; a chapter already back on `closed` is not requeued again.

The same lock transaction runs `RequeueSourceMissingDVRChaptersForStoredSegments`, which returns a `failed_source_missing` chapter to `closed` with a fresh attempt budget (and a failed playback artifact to `finalizing`) when it owns a stored segment its failed attempt lacked: one stored after the attempt's dispatch, one the attempt left out, or any when no attempt was dispatched (the chapter's range held nothing stored when the writer moved past it). A chapter that owns a `reclaimed` segment stays failed, because no build can hold that segment again. The settled-recording repair job runs the same requeue for recordings whose such chapters gained a stored segment or failed within the last 30 minutes, which covers an upload stored while the failing attempt ran.

## Addressing — `playbackId`

Chapter VOD artifacts are addressed by the Commodore-minted, externally shareable `playback_id` stored in `commodore.dvr_chapter_playback` and cached on `foghorn.dvr_chapters.playback_id`. The ID is not an allow: chapter registration snapshots the parent DVR's playback policy onto the derived VOD. The cache is non-authoritative; `commodore.dvr_chapter_playback` is the single source of truth.

- Raw artifact hashes are never accepted as chapter playback IDs on the public surface. Foghorn's `ResolveContent` only accepts Commodore-minted opaque keys.
- `dvr+<chapter_id>` is retired. The only legal `dvr+` token is `dvr+<dvr_internal_name>` (rolling-DVR surface for active recordings).
- Policy inheritance: protected chapter playback resolves through `DVRChapterPolicyPlaybackID` → parent DVR's playback policy.

## Bounded operations — invariant for unbounded artifact lifetime

A DVR artifact may run indefinitely. **All operational paths must be bounded.** No code path enumerates an entire DVR artifact except admin/export jobs with explicit limits.

| Path                           | Bound                                                                                          |
| ------------------------------ | ---------------------------------------------------------------------------------------------- |
| Foghorn ledger queries         | always `WHERE artifact_hash = $1 AND media_start_ms < $end AND media_end_ms > $start`, indexed |
| Chapter sweeper                | one boundary close per active DVR per tick                                                     |
| Chapter finalization queue     | durable finalizing CAS; per-tick batch capped at `chapterFinalizationDispatchBatchMax`         |
| Chapter reclaim sweep          | per-chapter time and order caps; per-tick batch (`chapterReclaimBatchMax`)                     |
| Sidecar restart reconciliation | walks local `dvr/` tree, batches names into pages of 500; Foghorn reads 100 names per query    |
| Segment record batches         | one transaction per recording and node per 50 ms window, at most 256 records                   |
| FinalizeDVR                    | bounded retry of pending/failed_upload via keyset cursor; classification via `COUNT(*) FILTER` |
| Retention soft-delete          | acts on terminal artifacts only                                                                |
| Chapter listing for player UI  | paginated; default 200, max 1000                                                               |

The `dvrc` transaction-scoped advisory lock covers chapter-row reads and writes
only. The sweeper and terminal-close paths use the lock-owning transaction for
their complete database mutation. Finalization RPCs and reclaim calls run after
commit and are owned by durable compare-and-set transitions, so a stalled node
or control-plane call cannot pin a Foghorn connection or chapter lock.

`dvr_segments` sizing: 1 year × 6s segments × 1 stream ≈ 5.26M rows. At 100 concurrent always-on streams, ~526M rows. Existing indexes (`(artifact_hash, sequence)` unique; `(artifact_hash, media_start_ms, sequence)` for ledger walks; partials on status) handle it. Partitioning by `artifact_hash` is partition-compatible if vacuum cost ever becomes material.

## Sidecar (Helmsman) responsibilities

- Forwards Mist triggers (`RECORDING_SEGMENT`, `RECORDING_END`, etc.) to Foghorn over the control stream.
- Uploads segment bytes to S3 against presigned URLs minted by Foghorn (recovery bridge, not playback).
- Sends `DVRStopped` only after the writer's last segment is in the ledger: Foghorn rejects segments once the stop claims the recording. When Mist ends the push itself, Helmsman syncs the playlist before the report; on a Foghorn stop it first waits (up to 10 s) for the stopped writer to leave Mist's push list, since Mist closes the final segment as the writer exits. The trigger path and the playlist sync time a segment identically (`dvrPlaylistClocks`).
- Keeps offering a stopped recording's segments that the final sync could not settle, or all of them when the control stream was down at the stop, every 10 s with the periodic sync's retry delays, for up to 24 hours (`syncStoppedRecording`). FinalizeDVR waits about a minute (`FinalizeRetrySeconds`) for outstanding uploads and then records the rest `lost_local` with `drop_reason='upload_unfinished'`; a later offer with the same timing heals such a row and its upload stores the segment. The chapter owning it does not wait: it finalizes with a gap and is finalized again once the segment is stored. A segment the recording refuses as terminal is not offered again. Past the 24 hours, startup reconciliation offers the segments again.
- Reports a playlist entry whose file is gone before it was synced as `DVRSegmentDropped(reason='missing_pre_upload', was_uploaded=false)` with its timing, which is Foghorn's proof that the segment cannot reach storage. Mist lists an entry only once its file is complete and never deletes it, and Helmsman deletes only files whose segment is in storage. While the writer runs, the newest entry is left alone; the final sync and the stopped recording's sync report every entry.
- Journals the ledger timing of every playlist entry with a wall-clock anchor (`<recording dir>/.segment-clocks`) on each periodic pass, before any ledger call and also while the control stream is down. Mist's DVR playlist is a rolling window (`targetAge`/`maxEntries`) that keeps the files it prunes (`nounlink`), so a segment whose record did not succeed while the playlist listed it (control stream down, records refused or timing out) would otherwise keep its file and lose its only timing. The periodic pass offers journaled segments the playlist no longer lists while their file is on disk, and startup reconciliation records a file without a ledger row with its journaled timing. An entry is dropped once its segment is synced or its file is gone and the playlist no longer lists it. Appends are fsynced and a line a crash cut short is cut off before the next append and never read. The file is capped at 16 MiB (about 250,000 entries): an append that would pass the cap rewrites the journal (temp file, fsync, rename) from the entries still known, and if it still does not fit the new clocks are not journaled and those segments are timed only while the playlist lists them.
- Holds the segment files the ledger does not hold (no row and no timing, or `lost_local` while the file is on disk and the row cannot heal) in `<recording dir>/.held-segments.json`, written by startup reconciliation (temp file, fsync, rename). A hold stops only this node's own space reclaim: chapter reclaim, disk-pressure eviction, `DropUnsyncedSegment` and the disk-pressure directory cleanup keep a held file, and the directory cleanup keeps a directory with any held file or an unreadable hold file. A `DVRDeleteRequest` is a decision to remove the data (Foghorn sends it for a tenant's delete and, through the orphan cleanup, for every recording it marked deleted: retention end, account erasure), so it removes the whole recording directory, held files, hold file and journal included, and confirms only once nothing is left. A hold ends when the ledger holds the segment in any state but `lost_local` (a repair recorded it; the next reconciliation pass releases it), when the file is gone, or when an operator releases it with `ReleaseDVRSegmentHolds` (Foghorn → Helmsman; empty `segment_names` releases the whole recording). Operator releases are remembered, so a later pass does not hold the files again. Past 100,000 names the hold file holds every file of the directory instead of listing them, until a pass holds 100,000 or fewer again or an operator releases the recording.
- Emits `DVRSegmentDropped(was_uploaded=…)` for forced evictions and post-stop reclaim orders.
- The disk-pressure cleanup removes a stopped recording's whole directory only when Foghorn's `CanDelete` approves it. A recording settles as `synced` once any segment is stored, so `CanDelete` also refuses (`dvr_segments_awaiting_upload`) while the requesting node, or a row recorded before segments carried their node, holds a segment still awaited (`pending`, `failed_upload`, or `lost_local` with `upload_unfinished`): the directory is the only copy of those.
- Maintains a per-segment local cache index (`api_sidecar/internal/control/local_segment_index.go`); rebuilds it from disk on restart via `RestoreLocalSegmentIndex` RPC.
- Owns the chapter finalize processing path (`handleChapterFinalize`): temp HLS, MistProc, push, validate, DTSH boot.
- **Never writes chapter manifests.** Chapter playback is the chapter VOD artifact's own playback path.

## Foghorn responsibilities

- Owns `foghorn.dvr_segments` (per-segment ledger), `foghorn.dvr_chapters` (range + state + playback_id cache), and `foghorn.artifacts` rows for both the parent DVR and the chapter artifact.
- Mints presigned PUT URLs for segment uploads, presigned GETs for chapter-finalize recovery.
- Runs the chapter pipeline workers (sweeper, finalize queue, reclaim sweep) and dispatches finalize jobs.
- Mints chapter playback IDs via Commodore at finalize dispatch (the mint is the dispatch contract — fail-retryable, no fallback).
- Drives `FinalizeDVR` for the parent DVR: bounded retry of pending uploads, classification, retention computation, terminal-chapter close.
- Sends the first `DVRStop` of a committed stop at once, on its own workers and the request-path database pool. The periodic drain below and nodes that do not answer cannot hold it up.
- Bounds a stop the recording node never acknowledges. The DVR recovery drain (`jobs.DVRStartingRecoveryJob`) re-sends `DVRStop` for every `stop_pending` obligation and stamps `stop_pending_since` the first time it sees one. A live recording whose obligation is older than 30 minutes and whose ledger holds no `pending`/`failed_upload` segment (or older than 2 hours regardless) is settled from the ledger: `ended_at` becomes the end of the last stored segment, then `FinalizeDVR` runs as a control-plane caller. The obligation is kept, so the drain keeps sending the stop and the node's later `DVRStopped` against the terminal row releases it.
- Schedules every stop re-send in the obligation itself (`stop_next_attempt_at`, `stop_resend_attempts` on `dvr_start_dispatch`), so the schedule survives a Foghorn restart. A live recording's stop is re-sent every scan interval (1 minute). A terminal recording (`completed`, `completed_partial`, `failed`) only waits for the node's acknowledgement, so its re-sends back off from 1 minute, doubling to at most 1 hour; after the first three of them the re-send is logged at debug. Each scan takes rows the drain has never handled first, then due obligations by `stop_next_attempt_at`, 50 per pass, and skips obligations not yet due: a new obligation is sent on the next pass however many older ones are open, and every due obligation is reached in turn.
- Federation: chapter playback goes through Commodore (which holds the playback ID and policy snapshot) and then through normal artifact playback routing — there's no chapter-specific federation surface anymore.

## Stream session semantics

One stream session = one DVR artifact (one `dvr_hash`). A stream that genuinely ends and resumes later is a **new** DVR artifact. Chapter views are scoped to one artifact.

Mist's `append=1 + noendlist=1` keeps the local rolling playlist appendable across sidecar restarts; segments accumulate in S3 and the ledger across the artifact's lifetime regardless of restart count.

## Retention model (post-end only)

- An active DVR is **never killed** by retention. While `status IN ('starting', 'recording', 'finalizing')` the row is invisible to the retention job.
- `retention_until` for a DVR is computed at FinalizeDVR as `ended_at + dvr_retention_days*24h`. The persisted `dvr_retention_days` column on `foghorn.artifacts`, snapshotted at DVR start, drives the days. The live tier is **never re-resolved at end**.
- Every start, whether manual, automatic, replayed from a durable intent or for a managed source, in any cell, registers the recording with Commodore, and `RegisterDVRResponse.recording_retention_days` carries the retention Commodore resolved for that stream: stream override → account default for recordings → system default → plan cap. Foghorn stores that value. The `dvr_policy` in a stream context or a signed tenant authority holds the plan's cap only.
- When registration carries no retention (the plan or the choice could not be read, or Commodore does not send it), the value in the start request bounds the recording: the plan's cap, or the resolved value of a manual start. If that is absent too, the recording gets no expiry. An unknown retention never becomes a number of days.
- Commodore records the choice on its own row (`retention_choice_days`, or `retention_unresolved` when it could not be read) and settles finished recordings, clips and uploads in a sweep every five minutes. An asset is due when `retention_settled_at` is `NULL`: it was created with an unknown retention, it predates the recorded choice, or its cell projected a `retention_until` that falls short of the choice, which is what a cell that does not know the choice does when it finalizes. The sweep corrects the origin cell through `OverrideArtifactRetention`. It replaces a horizon only when the retention was recorded as unknown; any other horizon is only extended, and an asset whose plan or cell cannot be reached stays due.
- A resumed or handed-over recording continues its artifact and keeps the retention snapshotted at its start.
- Chapters carry the recording's `retention_until`; it is written to them when the recording finalizes and whenever the recording's retention is overridden.

## Pointers

- Chapter standards (ID stability, mode validation, lost-segment semantics, public addressing): `docs/standards/dvr-chapters.md`
- Operator runbook (`DVR_CLUSTER_MAX_*` envs, sweeper tuning, `completed_partial` triage): `website_docs/src/content/docs/operators/dvr.mdx`
- Public chapter API: `website_docs/src/content/docs/builders/dvr-chapters.mdx`
- Tier policy resolver: `pkg/dvrpolicy/resolve.go`
- Segment ledger repo: `api_balancing/internal/control/dvr_segments_repo.go`
- Chapter row repo: `api_balancing/internal/control/dvr_chapters_repo.go`
- Chapter sweeper: `api_balancing/internal/jobs/chapter_sweeper.go`
- Chapter finalization queue: `api_balancing/internal/jobs/chapter_finalization_queue.go`
- Chapter reclaim sweep: `api_balancing/internal/jobs/chapter_reclaim_sweep.go`
- Chapter finalize Helmsman path: `api_sidecar/internal/handlers/processing_chapter.go`
- Chapter finalize Foghorn hook: `api_balancing/internal/control/dvr_chapter_finalize_hook.go`
- Commodore chapter playback registry: `commodore.dvr_chapter_playback` (RPCs `MintChapterPlaybackID`, `ResolveChapterPlaybackID`)
