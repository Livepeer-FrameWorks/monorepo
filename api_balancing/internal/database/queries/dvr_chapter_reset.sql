-- name: RequeueFailedDVRChapters :many
-- Returns failed chapters of one recording to 'closed' for the finalization
-- queue, and their failed playback artifacts to 'finalizing', the state they
-- are allocated in. Only chapters in one of the given states are moved; an
-- empty chapter_id moves every such chapter of the recording, and
-- require_stored_segment keeps only chapters that own a stored segment.
-- finalize_attempts keeps its value as the dispatch identity, so a late result
-- of an earlier attempt still fails the attempt fence; the retry budget
-- restarts above it. The parent must be the tenant's own, non-deleted, local
-- recording.
WITH requeued AS (
    UPDATE foghorn.dvr_chapters c
    SET state = 'closed', last_failure_reason = NULL, finalize_node_id = NULL,
        finalize_attempts_at_reset = c.finalize_attempts
    FROM foghorn.artifacts p
    WHERE c.artifact_hash = sqlc.arg(artifact_hash)
      AND c.state = ANY(sqlc.arg(states)::text[])
      AND (sqlc.arg(chapter_id)::text = '' OR c.chapter_id = sqlc.arg(chapter_id)::text)
      AND (NOT sqlc.arg(require_stored_segment)::boolean OR EXISTS (
          SELECT 1 FROM foghorn.dvr_segments s
          WHERE s.artifact_hash = c.artifact_hash
            AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
            AND s.status IN ('uploaded', 'deleted_local')
      ))
      AND p.artifact_hash = c.artifact_hash
      AND p.tenant_id = sqlc.arg(tenant_id)::uuid
      AND p.artifact_type = 'dvr'
      AND p.federated_pointer = false
      AND p.status <> 'deleted'
    RETURNING c.chapter_id, c.finalize_attempts, c.playback_artifact_hash
), revived AS (
    UPDATE foghorn.artifacts pa
    SET status = 'finalizing', error_message = NULL, updated_at = NOW()
    WHERE pa.artifact_hash IN (SELECT r.playback_artifact_hash FROM requeued r WHERE r.playback_artifact_hash IS NOT NULL)
      AND pa.tenant_id = sqlc.arg(tenant_id)::uuid
      AND pa.origin_type = 'dvr_chapter'
      AND pa.federated_pointer = false
      AND pa.status = 'failed'
    RETURNING pa.artifact_hash
)
SELECT r.chapter_id, r.finalize_attempts
FROM requeued r
ORDER BY r.chapter_id;

-- name: HasDVRChapterLackingStoredSegment :one
-- Whether one of the named segments is in storage while the chapter that owns
-- it lacks it: the finalized artifact lacks it (the dispatch left it out, it
-- lies outside the artifact's media span, or it was recorded after the
-- dispatch), or the chapter failed for missing source before it was stored.
SELECT EXISTS (
    SELECT 1
    FROM foghorn.dvr_segments s
    JOIN foghorn.dvr_chapters c
      ON c.artifact_hash = s.artifact_hash AND c.start_ms <= s.media_start_ms AND c.end_ms > s.media_start_ms
    WHERE s.artifact_hash = sqlc.arg(artifact_hash)
      AND s.segment_name = ANY(sqlc.arg(segment_names)::text[])
      AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
      AND ((c.state IN ('finalized', 'frozen')
          AND (c.reclaim_started_at IS NULL
            OR c.reclaim_started_at < NOW() - make_interval(secs => sqlc.arg(reclaim_stale_seconds)::double precision))
          AND (s.sequence = ANY(c.source_omitted_sequences)
            OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
            OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
            OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)))
        OR (c.state = 'failed_source_missing'
          AND (c.finalize_started_at IS NULL OR s.uploaded_at > c.finalize_started_at
            OR s.sequence = ANY(c.source_omitted_sequences))))
)::boolean AS lacking;

-- name: RequeueDVRChaptersForStoredSegments :many
-- The caller holds the recording mutation lock. Returns to 'closed' the
-- finalized or frozen chapters of one recording whose artifact lacks a segment
-- now in storage, so the queue finalizes them again with it. Only chapters
-- whose reclaim never started qualify, and only while every segment the
-- artifact holds is in storage, so the new version loses none of the old one's
-- media. The playback artifact stays 'ready': the previous version keeps
-- serving until the new one replaces it. An empty chapter_id considers every
-- chapter of the recording. A chapter whose reclaim started qualifies once its
-- reclaim fence is stale, so no reclaim pass runs on it, and only while every
-- segment the artifact holds is still 'uploaded': reclaim deletes the storage
-- object of a deleted_local or orphan_unreachable segment before it records
-- the segment reclaimed, so such a row may name an object that is gone. The
-- requeue clears the fence; the chapter is frozen and reclaimed again after
-- its new version. A chapter whose artifact holds more segments than ledger
-- rows describe its media does not qualify either: the rows of some of its
-- media are gone, so a version built from the ledger would lose that media.
-- Nor does a chapter whose published media an operator restore replaced after
-- its last finalize: the ledger does not describe that media. A recording
-- that takes no more media (deleted, expired, aborted, or its tenant inactive
-- or tombstoned; see GetArrivedDVRSegmentParent) gets no chapter requeued.
WITH requeued AS (
    UPDATE foghorn.dvr_chapters c
    SET state = 'closed', last_failure_reason = NULL, finalize_node_id = NULL,
        finalize_attempts_at_reset = c.finalize_attempts, frozen_at = NULL, reclaim_started_at = NULL
    FROM foghorn.artifacts p
    WHERE c.artifact_hash = sqlc.arg(artifact_hash)
      AND (sqlc.arg(chapter_id)::text = '' OR c.chapter_id = sqlc.arg(chapter_id)::text)
      AND c.state IN ('finalized', 'frozen')
      AND (c.reclaim_started_at IS NULL
        OR c.reclaim_started_at < NOW() - make_interval(secs => sqlc.arg(reclaim_stale_seconds)::double precision))
      AND p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
      AND p.artifact_type = 'dvr' AND p.status NOT IN ('deleted', 'expired', 'aborted') AND NOT p.federated_pointer
      AND NOT EXISTS (SELECT 1 FROM foghorn.tenant_authority_projection t
                      WHERE t.tenant_id = p.tenant_id AND t.lifecycle IN ('inactive', 'tombstone'))
      AND EXISTS (
            SELECT 1 FROM foghorn.artifacts v WHERE v.artifact_hash = c.playback_artifact_hash
              AND v.tenant_id = p.tenant_id AND v.origin_type = 'dvr_chapter' AND NOT v.federated_pointer
              AND v.status = 'ready')
      AND EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
              AND (s.sequence = ANY(c.source_omitted_sequences)
                OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
                OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
                OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)))
      AND NOT EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND (s.s3_key = '' OR s.status NOT IN ('uploaded', 'deleted_local')
                OR (c.reclaim_started_at IS NOT NULL AND s.status <> 'uploaded'))
              AND NOT (s.sequence = ANY(c.source_omitted_sequences)
                OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
                OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
                OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)))
      AND (SELECT COUNT(*) FROM foghorn.dvr_segments s
           WHERE s.artifact_hash = c.artifact_hash
             AND s.media_end_ms > COALESCE(c.actual_media_start_ms, c.start_ms) + 20
             AND s.media_start_ms < COALESCE(c.actual_media_end_ms, c.end_ms) - 20
             AND NOT (s.sequence = ANY(c.source_omitted_sequences)
               OR s.sequence > COALESCE(c.source_max_sequence, s.sequence))) >= c.segment_count
      -- Any operator restore after the last finalize, recorded or not:
      -- segment_count and the ledger describe the version before it, so a
      -- version built from the ledger may hold less than the restored file.
      -- Such a chapter's media is only spliced.
      AND NOT EXISTS (
            SELECT 1 FROM foghorn.operator_asset_restores o
            WHERE o.tenant_id = p.tenant_id AND o.artifact_hash = c.playback_artifact_hash AND o.committed_at IS NOT NULL
              AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz))
    RETURNING c.chapter_id, c.finalize_attempts
)
SELECT chapter_id, finalize_attempts FROM requeued ORDER BY chapter_id;

-- name: ReopenReclaimedDVRChaptersOwningSegments :many
-- Returns to 'frozen' the
-- reclaimed chapters of one recording that own one of the named segments
-- while it is no longer reclaimed: its storage object exists again, or its
-- local copy was never deleted. The reclaim sweep then deletes it if the
-- chapter artifact holds it, or the chapter is finalized again with it. The
-- reclaim fence stays, so a requeue still knows that reclaim took segments.
-- No other writer moves a chapter out of 'reclaimed', so this needs no
-- recording mutation lock.
UPDATE foghorn.dvr_chapters c
SET state = 'frozen'
FROM foghorn.artifacts p
WHERE c.artifact_hash = sqlc.arg(artifact_hash)
  AND c.state = 'reclaimed'
  AND p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
  AND p.artifact_type = 'dvr' AND p.status <> 'deleted' AND NOT p.federated_pointer
  AND EXISTS (
        SELECT 1 FROM foghorn.dvr_segments s
        WHERE s.artifact_hash = c.artifact_hash
          AND s.segment_name = ANY(sqlc.arg(segment_names)::text[])
          AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
          AND s.status <> 'reclaimed')
RETURNING c.chapter_id;

-- name: RequeueUnprovenancedDVRChapter :many
-- The caller holds the recording mutation lock. Returns to 'closed' a frozen
-- chapter finalized before its attempt recorded source_max_sequence, so its
-- next version records which segments it holds and reclaim can prove it. Only
-- while every segment the chapter owns is in storage, so the new version loses
-- nothing the old one may hold; once reclaim started (its fence stale), every
-- such segment must still be 'uploaded'. The playback artifact stays 'ready'
-- and keeps serving until the new version replaces it.
WITH requeued AS (
    UPDATE foghorn.dvr_chapters c
    SET state = 'closed', last_failure_reason = NULL, finalize_node_id = NULL,
        finalize_attempts_at_reset = c.finalize_attempts, frozen_at = NULL, reclaim_started_at = NULL
    FROM foghorn.artifacts p
    WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.chapter_id = sqlc.arg(chapter_id)
      AND c.state = 'frozen' AND c.source_max_sequence IS NULL
      AND (c.reclaim_started_at IS NULL
        OR c.reclaim_started_at < NOW() - make_interval(secs => sqlc.arg(reclaim_stale_seconds)::double precision))
      AND p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
      AND p.artifact_type = 'dvr' AND p.status <> 'deleted' AND NOT p.federated_pointer
      AND EXISTS (
            SELECT 1 FROM foghorn.artifacts v WHERE v.artifact_hash = c.playback_artifact_hash
              AND v.tenant_id = p.tenant_id AND v.origin_type = 'dvr_chapter' AND NOT v.federated_pointer
              AND v.status = 'ready')
      AND EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms)
      AND NOT EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND (s.s3_key = '' OR s.status NOT IN ('uploaded', 'deleted_local')
                OR (c.reclaim_started_at IS NOT NULL AND s.status <> 'uploaded')))
    RETURNING c.chapter_id, c.finalize_attempts
)
SELECT chapter_id, finalize_attempts FROM requeued ORDER BY chapter_id;

-- name: RequeueSourceMissingDVRChaptersForStoredSegments :many
-- The caller holds the recording mutation lock. Returns to 'closed' the
-- chapters of one recording that failed for missing source and own a segment
-- that reached storage after their failed attempt read the ledger: one stored
-- after the attempt was claimed, one the attempt left out, or any stored
-- segment when no attempt was ever claimed (the dispatch found nothing to
-- build). The next attempt reads it, so a chapter requeues once per arrival. A
-- chapter that owns a reclaimed segment stays failed: no build recovers that
-- segment. A failed playback artifact returns to 'finalizing'; a 'ready' one
-- keeps serving its previous version. An empty chapter_id considers every
-- chapter of the recording.
WITH requeued AS (
    UPDATE foghorn.dvr_chapters c
    SET state = 'closed', last_failure_reason = NULL, finalize_node_id = NULL,
        finalize_attempts_at_reset = c.finalize_attempts
    FROM foghorn.artifacts p
    WHERE c.artifact_hash = sqlc.arg(artifact_hash)
      AND (sqlc.arg(chapter_id)::text = '' OR c.chapter_id = sqlc.arg(chapter_id)::text)
      AND c.state = 'failed_source_missing'
      AND p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
      AND p.artifact_type = 'dvr' AND p.status <> 'deleted' AND NOT p.federated_pointer
      AND EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND s.status IN ('uploaded', 'deleted_local') AND s.s3_key <> ''
              AND (c.finalize_started_at IS NULL OR s.uploaded_at > c.finalize_started_at
                OR s.sequence = ANY(c.source_omitted_sequences)))
      AND NOT EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND s.status = 'reclaimed')
    RETURNING c.chapter_id, c.finalize_attempts, c.playback_artifact_hash
), revived AS (
    UPDATE foghorn.artifacts pa
    SET status = 'finalizing', error_message = NULL, updated_at = NOW()
    WHERE pa.artifact_hash IN (SELECT r.playback_artifact_hash FROM requeued r WHERE r.playback_artifact_hash IS NOT NULL)
      AND pa.tenant_id = sqlc.arg(tenant_id)::uuid
      AND pa.origin_type = 'dvr_chapter'
      AND pa.federated_pointer = false
      AND pa.status = 'failed'
    RETURNING pa.artifact_hash
)
SELECT r.chapter_id, r.finalize_attempts
FROM requeued r
ORDER BY r.chapter_id;

-- name: ListDVRsWithSourceMissingChaptersSince :many
-- Lists recordings with a chapter that failed for missing source where a
-- segment the chapter owns was stored since `since`, or the chapter failed on
-- its node since `since`. These are the recordings whose failed chapters
-- RequeueSourceMissingDVRChaptersForStoredSegments may now requeue. Both
-- entry points are bounded by their time index.
SELECT DISTINCT p.artifact_hash, p.tenant_id::text AS tenant_id
FROM foghorn.dvr_segments s
JOIN foghorn.dvr_chapters c
  ON c.artifact_hash = s.artifact_hash AND c.start_ms <= s.media_start_ms AND c.end_ms > s.media_start_ms
JOIN foghorn.artifacts p ON p.artifact_hash = s.artifact_hash
WHERE s.uploaded_at > sqlc.arg(since)::timestamptz
  AND c.state = 'failed_source_missing'
  AND p.artifact_type = 'dvr' AND p.status <> 'deleted' AND NOT p.federated_pointer AND p.tenant_id IS NOT NULL
UNION
SELECT p.artifact_hash, p.tenant_id::text AS tenant_id
FROM foghorn.dvr_chapters c
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash
WHERE c.last_finalize_ended_at > sqlc.arg(since)::timestamptz
  AND c.state = 'failed_source_missing'
  AND p.artifact_type = 'dvr' AND p.status <> 'deleted' AND NOT p.federated_pointer AND p.tenant_id IS NOT NULL
LIMIT sqlc.arg(batch_size);

-- name: RequeueDVRChapterFromStoredSource :many
-- The caller holds the recording mutation lock. A frozen chapter is eligible
-- only before the reclaim worker acquires its fence. The retry consumes a new
-- dispatch identity and keeps the old storage pointers until the normal freeze.
WITH requeued AS (
    UPDATE foghorn.dvr_chapters c
    SET state = 'closed', last_failure_reason = NULL, finalize_node_id = NULL,
        finalize_attempts_at_reset = c.finalize_attempts, frozen_at = NULL
    FROM foghorn.artifacts p
    WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.chapter_id = sqlc.arg(chapter_id)
      AND c.state IN ('failed_permanent', 'failed_source_missing', 'finalized', 'frozen')
      AND c.reclaim_started_at IS NULL
      AND p.artifact_hash = c.artifact_hash AND p.tenant_id = sqlc.arg(tenant_id)::uuid
      AND p.artifact_type = 'dvr' AND p.status <> 'deleted' AND NOT p.federated_pointer
      AND (c.playback_artifact_hash IS NULL OR EXISTS (
            SELECT 1 FROM foghorn.artifacts v WHERE v.artifact_hash = c.playback_artifact_hash
              AND v.tenant_id = p.tenant_id AND v.origin_type = 'dvr_chapter' AND NOT v.federated_pointer
              AND v.status IN ('failed', 'ready', 'finalizing')))
      AND EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND s.s3_key <> '' AND s.status IN ('uploaded', 'deleted_local'))
      AND NOT EXISTS (
            SELECT 1 FROM foghorn.dvr_segments s
            WHERE s.artifact_hash = c.artifact_hash AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
              AND (s.s3_key = '' OR s.status NOT IN ('uploaded', 'deleted_local')))
    RETURNING c.chapter_id, c.finalize_attempts, c.playback_artifact_hash
), revived AS (
    UPDATE foghorn.artifacts pa SET status = 'finalizing', error_message = NULL, updated_at = NOW()
    WHERE pa.artifact_hash IN (SELECT r.playback_artifact_hash FROM requeued r)
      AND pa.tenant_id = sqlc.arg(tenant_id)::uuid AND pa.origin_type = 'dvr_chapter'
      AND NOT pa.federated_pointer AND pa.status IN ('failed', 'ready', 'finalizing')
    RETURNING pa.artifact_hash
)
SELECT chapter_id, finalize_attempts FROM requeued;
