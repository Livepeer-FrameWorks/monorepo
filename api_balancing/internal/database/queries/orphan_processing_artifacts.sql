-- A clip or VOD in queued, requested or processing leaves that state only through a processing
-- job. One with no live job (never created, or failed/completed without settling the artifact)
-- would never finish, so after the grace period it is failed. The predicate is repeated in the
-- guarded update so a job that appears between the scan and the update keeps the artifact live.

-- name: ListOrphanedProcessingArtifacts :many
SELECT a.artifact_hash, a.tenant_id::text AS tenant_id
FROM foghorn.artifacts a
WHERE a.artifact_type IN ('clip', 'vod')
  AND a.status IN ('queued', 'requested', 'processing')
  AND a.federated_pointer = false
  AND a.updated_at < NOW() - sqlc.arg(grace_seconds)::bigint * INTERVAL '1 second'
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.processing_jobs j
      WHERE j.artifact_hash = a.artifact_hash
        AND j.tenant_id = a.tenant_id
        AND j.status IN ('queued', 'dispatched', 'processing')
  )
LIMIT sqlc.arg(batch_limit);

-- name: FailOrphanedProcessingArtifact :one
UPDATE foghorn.artifacts a
SET status = 'failed', error_message = sqlc.arg(error_message)::text, updated_at = NOW()
WHERE a.artifact_hash = sqlc.arg(artifact_hash)
  AND a.tenant_id::text = sqlc.arg(tenant_id)::text
  AND a.artifact_type IN ('clip', 'vod')
  AND a.status IN ('queued', 'requested', 'processing')
  AND a.federated_pointer = false
  AND a.updated_at < NOW() - sqlc.arg(grace_seconds)::bigint * INTERVAL '1 second'
  AND NOT EXISTS (
      SELECT 1 FROM foghorn.processing_jobs j
      WHERE j.artifact_hash = a.artifact_hash
        AND j.tenant_id = a.tenant_id
        AND j.status IN ('queued', 'dispatched', 'processing')
  )
RETURNING a.artifact_type,
          COALESCE(a.stream_id::text, '')::text AS stream_id,
          COALESCE(a.stream_internal_name, '')::text AS stream_internal_name;
