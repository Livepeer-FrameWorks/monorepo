-- name: ListStaleDVRStartObligations :many
-- Rows the drain has never handled come first, then stop obligations by when their next re-send is
-- due, so long-lived obligations cannot crowd a new one out of the batch. A stop obligation whose
-- next re-send lies in the future is not due and is left out.
SELECT a.artifact_hash, a.tenant_id::text AS tenant_id, a.status,
       a.dvr_start_dispatch::text AS dvr_start_dispatch
FROM foghorn.artifacts a
WHERE a.artifact_type = 'dvr'
  AND a.dvr_start_dispatch IS NOT NULL
  AND a.updated_at < NOW() - sqlc.arg(stale_seconds)::bigint * INTERVAL '1 second'
  AND ((a.status IN ('requested', 'starting') AND a.dvr_start_dispatch->>'state' = 'pending')
       OR (a.status = 'recording' AND a.dvr_start_dispatch->>'state' = 'source_handoff_pending')
       OR a.dvr_start_dispatch->>'state' = 'stop_pending')
  AND COALESCE((a.dvr_start_dispatch->>'stop_next_attempt_at')::bigint, 0) <= sqlc.arg(now_unix)::bigint
ORDER BY (a.dvr_start_dispatch ? 'stop_next_attempt_at'),
         COALESCE((a.dvr_start_dispatch->>'stop_next_attempt_at')::bigint, 0),
         a.updated_at
LIMIT sqlc.arg(batch_limit);

-- name: IngestGenerationEnded :one
SELECT (ended_at IS NOT NULL)::boolean AS ended
FROM foghorn.ingest_sessions
WHERE id = sqlc.arg(ingest_generation)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: MarkDVRStopPending :exec
UPDATE foghorn.artifacts
SET dvr_start_dispatch = jsonb_set(COALESCE(dvr_start_dispatch, '{}'::jsonb), '{state}', '"stop_pending"'::jsonb),
    updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND artifact_type = 'dvr'
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND status IN ('requested', 'starting', 'recording');

-- name: StampDVRStopPendingSince :exec
-- Records when the recovery drain first saw a stop obligation, so the drain can bound how long it
-- waits for the recording node's acknowledgement. Only the first stamp sticks, and updated_at is left
-- alone so the stamp does not delay the next drain pass.
UPDATE foghorn.artifacts
SET dvr_start_dispatch = jsonb_set(dvr_start_dispatch, '{stop_pending_since}',
        to_jsonb(FLOOR(EXTRACT(EPOCH FROM NOW()))::bigint))
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND artifact_type = 'dvr'
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND dvr_start_dispatch->>'state' = 'stop_pending'
  AND NOT (dvr_start_dispatch ? 'stop_pending_since');

-- name: ScheduleDVRStopResend :one
-- Sets when the drain next re-sends the stop of an open obligation. A live recording is re-sent every
-- base interval. A recording that is already terminal only waits for its node's acknowledgement, so
-- each re-send doubles the wait up to max_backoff_seconds; stop_resend_attempts counts those re-sends.
-- updated_at is left alone so scheduling does not move the row in other scans.
UPDATE foghorn.artifacts
SET dvr_start_dispatch = dvr_start_dispatch || jsonb_build_object(
        'stop_resend_attempts',
        CASE WHEN status IN ('requested', 'starting', 'recording', 'stopping', 'finalizing') THEN 0
             ELSE COALESCE((dvr_start_dispatch->>'stop_resend_attempts')::int, 0) + 1 END,
        'stop_next_attempt_at',
        sqlc.arg(now_unix)::bigint +
        CASE WHEN status IN ('requested', 'starting', 'recording', 'stopping', 'finalizing')
             THEN sqlc.arg(base_seconds)::bigint
             ELSE LEAST(sqlc.arg(max_backoff_seconds)::bigint,
                        sqlc.arg(base_seconds)::bigint
                        * (1::bigint << LEAST(COALESCE((dvr_start_dispatch->>'stop_resend_attempts')::int, 0), 20))) END)
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND artifact_type = 'dvr'
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND dvr_start_dispatch->>'state' = 'stop_pending'
RETURNING status, (dvr_start_dispatch->>'stop_resend_attempts')::int AS stop_resend_attempts,
          (dvr_start_dispatch->>'stop_next_attempt_at')::bigint AS stop_next_attempt_at;

-- name: RecordDVRStopBoundaryFromLedger :exec
-- Sets the stop boundary of a recording settled without its node's report to the end of the media
-- its ledger holds: the wall-clock end of the last segment, or when the last segment was recorded
-- if it carries a recording-relative time. The finalizer's claim keeps an existing boundary, so the
-- recording's chapters and retention end where its media ends, not when the settle ran.
UPDATE foghorn.artifacts a
SET ended_at = (
        SELECT CASE WHEN s.media_start_ms >= 1000000000000
                    THEN to_timestamp(s.media_end_ms / 1000.0) AT TIME ZONE 'UTC'
                    ELSE s.created_at AT TIME ZONE 'UTC' END
          FROM foghorn.dvr_segments s
         WHERE s.artifact_hash = a.artifact_hash
         ORDER BY s.media_start_ms DESC, s.sequence DESC
         LIMIT 1)
WHERE a.artifact_hash = sqlc.arg(artifact_hash)
  AND a.artifact_type = 'dvr'
  AND a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND a.ended_at IS NULL
  AND a.status IN ('requested', 'starting', 'recording', 'stopping')
  AND a.dvr_start_dispatch->>'state' = 'stop_pending'
  AND EXISTS (SELECT 1 FROM foghorn.dvr_segments s WHERE s.artifact_hash = a.artifact_hash);
