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
