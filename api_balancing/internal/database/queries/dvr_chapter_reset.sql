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
