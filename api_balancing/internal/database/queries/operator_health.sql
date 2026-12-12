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
SELECT COUNT(*) FILTER (WHERE state IN ('closed', 'finalizing'))::bigint AS pending,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at) FILTER (WHERE state IN ('closed', 'finalizing'))), 0)::float8 AS oldest_seconds,
       COUNT(*) FILTER (WHERE state = 'failed_source_missing')::bigint AS missing_source,
       COUNT(*) FILTER (WHERE state = 'failed_permanent')::bigint AS permanent_failure
FROM foghorn.dvr_chapters
WHERE state IN ('closed', 'finalizing')
   OR (state IN ('failed_source_missing', 'failed_permanent') AND last_finalize_ended_at >= sqlc.arg(since_at)::timestamptz);

-- name: GetOperatorDVRPressure :one
SELECT COUNT(*) FILTER (WHERE status IN ('pending', 'failed_upload'))::bigint AS unuploaded_segments,
       COALESCE(SUM(size_bytes) FILTER (WHERE status IN ('pending', 'failed_upload')), 0)::bigint AS unuploaded_bytes,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at) FILTER (WHERE status IN ('pending', 'failed_upload'))), 0)::float8 AS oldest_unuploaded_seconds,
       COALESCE(SUM(size_bytes) FILTER (WHERE uploaded_at >= sqlc.arg(since_at)::timestamptz), 0)::bigint AS recently_uploaded_bytes,
       COUNT(*) FILTER (WHERE status = 'lost_local')::bigint AS lost_segments
FROM foghorn.dvr_segments
WHERE status IN ('pending', 'failed_upload') OR uploaded_at >= sqlc.arg(since_at)::timestamptz
   OR (status = 'lost_local' AND dropped_at >= sqlc.arg(since_at)::timestamptz);

-- name: ListOperatorProcessingHealth :many
SELECT job_type, COUNT(*) FILTER (WHERE status = 'queued')::bigint AS pending,
       COUNT(*) FILTER (WHERE status IN ('dispatched', 'processing'))::bigint AS running,
       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at) FILTER (WHERE status = 'queued')), 0)::float8 AS oldest_seconds,
       COUNT(*) FILTER (WHERE status = 'failed')::bigint AS failed,
       COUNT(*) FILTER (WHERE status = 'completed')::bigint AS completed
FROM foghorn.processing_jobs
WHERE status IN ('queued', 'dispatched', 'processing')
   OR (status IN ('failed', 'completed') AND completed_at >= sqlc.arg(since_at)::timestamptz)
GROUP BY job_type ORDER BY job_type;
