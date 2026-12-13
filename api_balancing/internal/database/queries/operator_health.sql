-- name: ListOperatorOutboxHealth :many
SELECT 'artifact_events'::text AS queue, COUNT(*)::bigint AS pending,
       COUNT(*) FILTER (WHERE last_error IS NOT NULL)::bigint AS with_errors,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at)), 0)::float8 AS oldest_seconds
FROM foghorn.artifact_event_outbox WHERE completed_at IS NULL
UNION ALL
SELECT 'domain_events', COUNT(*)::bigint, COUNT(*) FILTER (WHERE last_error IS NOT NULL)::bigint,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(enqueued_at)), 0)::float8
FROM foghorn.domain_event_outbox WHERE completed_at IS NULL;

-- name: ListOperatorEdgeDeliveryHealth :many
SELECT node_id, COALESCE((lifecycle->'delivery_health')::text, '')::text AS delivery_health
FROM foghorn.node_lifecycle
WHERE last_updated >= sqlc.arg(fresh_after)::timestamptz
ORDER BY node_id;

-- name: GetOperatorCleanupHealth :one
SELECT COUNT(*)::bigint AS pending, COUNT(*) FILTER (WHERE last_error IS NOT NULL)::bigint AS with_errors,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(enqueued_at)), 0)::float8 AS oldest_seconds
FROM foghorn.staging_cleanup_queue;

-- name: GetOperatorChapterHealth :one
-- Pending chapters and recent failures are read from separate partial indexes.
SELECT pending.pending, pending.oldest_seconds, failed.missing_source, failed.permanent_failure
FROM (SELECT COUNT(*)::bigint AS pending,
             COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at)), 0)::float8 AS oldest_seconds
      FROM foghorn.dvr_chapters
      WHERE state IN ('closed', 'finalizing')) AS pending,
     (SELECT COUNT(*) FILTER (WHERE state = 'failed_source_missing')::bigint AS missing_source,
             COUNT(*) FILTER (WHERE state = 'failed_permanent')::bigint AS permanent_failure
      FROM foghorn.dvr_chapters
      WHERE state IN ('failed_source_missing', 'failed_permanent')
        AND last_finalize_ended_at >= sqlc.arg(since_at)::timestamptz) AS failed;

-- name: GetOperatorDVRPressure :one
-- Unuploaded, recently uploaded and recently lost segments are each read from
-- their own partial index; one OR over all three scans every segment.
SELECT unuploaded.segments AS unuploaded_segments, unuploaded.bytes AS unuploaded_bytes,
       unuploaded.oldest_seconds AS oldest_unuploaded_seconds,
       uploaded.bytes AS recently_uploaded_bytes, lost.segments AS lost_segments
FROM (SELECT COUNT(*)::bigint AS segments, COALESCE(SUM(size_bytes), 0)::bigint AS bytes,
             COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at)), 0)::float8 AS oldest_seconds
      FROM foghorn.dvr_segments
      WHERE status IN ('pending', 'failed_upload')) AS unuploaded,
     (SELECT COALESCE(SUM(size_bytes), 0)::bigint AS bytes
      FROM foghorn.dvr_segments
      WHERE uploaded_at >= sqlc.arg(since_at)::timestamptz) AS uploaded,
     (SELECT COUNT(*)::bigint AS segments
      FROM foghorn.dvr_segments
      WHERE status = 'lost_local' AND dropped_at >= sqlc.arg(since_at)::timestamptz) AS lost;

-- name: ListOperatorProcessingHealth :many
-- Open jobs and jobs finished in the window are read from separate indexes.
SELECT job_type, COUNT(*) FILTER (WHERE status = 'queued')::bigint AS pending,
       COUNT(*) FILTER (WHERE status IN ('dispatched', 'processing'))::bigint AS running,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at) FILTER (WHERE status = 'queued')), 0)::float8 AS oldest_seconds,
       COUNT(*) FILTER (WHERE status = 'failed')::bigint AS failed,
       COUNT(*) FILTER (WHERE status = 'completed')::bigint AS completed
FROM (SELECT job_type, status, created_at FROM foghorn.processing_jobs
      WHERE status IN ('queued', 'dispatched', 'processing')
      UNION ALL
      SELECT job_type, status, created_at FROM foghorn.processing_jobs
      WHERE status IN ('failed', 'completed') AND completed_at >= sqlc.arg(since_at)::timestamptz) AS jobs
GROUP BY job_type ORDER BY job_type;
