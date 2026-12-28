-- name: ListExpiredArtifacts :many
-- recording_hash and anchor_at place a chapter with its recording.
SELECT artifact_hash, artifact_type, stream_internal_name, tenant_id::text AS tenant_id,
       COALESCE(user_id::text, '')::text AS user_id, size_bytes, retention_until,
       COALESCE((SELECT c.artifact_hash FROM foghorn.dvr_chapters c WHERE c.playback_artifact_hash = foghorn.artifacts.artifact_hash LIMIT 1), '')::text AS recording_hash,
       COALESCE((SELECT p.ended_at FROM foghorn.dvr_chapters c JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash
                 WHERE c.playback_artifact_hash = foghorn.artifacts.artifact_hash LIMIT 1),
                CASE WHEN artifact_type = 'dvr' THEN COALESCE(ended_at, created_at) ELSE created_at END)::timestamp AS anchor_at
FROM foghorn.artifacts
WHERE status IN ('completed', 'completed_partial', 'ready', 'failed')
  AND federated_pointer = false
  AND (operator_retain_until IS NULL OR operator_retain_until <= NOW())
  AND (
      (retention_until IS NOT NULL AND retention_until < NOW())
      OR (artifact_type <> 'dvr'
          AND COALESCE(origin_type, '') <> 'dvr_chapter'
          AND retention_until IS NULL
          AND status = 'failed'
          AND NOT foghorn.artifact_has_media(artifact_hash)
          AND created_at < NOW() - make_interval(days => sqlc.arg(retention_days)::integer))
  )
  AND artifact_hash > sqlc.arg(after_hash)::text
ORDER BY artifact_hash
LIMIT sqlc.arg(page_limit);

-- name: ExtendExpiredArtifactRetention :execrows
-- Applies only while the artifact still has the horizon the answer was given for.
UPDATE foghorn.artifacts
SET retention_until = sqlc.narg(retention_until)
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND federated_pointer = false
  AND status IN ('completed', 'completed_partial', 'ready', 'failed')
  AND retention_until = sqlc.arg(expired_at)::timestamp;

-- name: ExpireArtifactIfStillEligible :one
UPDATE foghorn.artifacts
SET status = 'deleted', updated_at = NOW(), purge_verdict = NULL,
    deletion_cause = CASE WHEN retention_until IS NULL THEN 'other' ELSE 'retention' END
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND status IN ('completed', 'completed_partial', 'ready', 'failed')
  AND federated_pointer = false
  AND (operator_retain_until IS NULL OR operator_retain_until <= NOW())
  AND (
      (retention_until IS NOT NULL AND retention_until < NOW())
      OR (artifact_type <> 'dvr'
          AND COALESCE(origin_type, '') <> 'dvr_chapter'
          AND retention_until IS NULL
          AND status = 'failed'
          AND NOT foghorn.artifact_has_media(artifact_hash)
          AND created_at < NOW() - make_interval(days => sqlc.arg(retention_days)::integer))
  )
RETURNING tenant_id::text;

-- name: ListMediaRecoveryTenants :many
SELECT DISTINCT tenant_id::text AS tenant_id FROM foghorn.artifacts
WHERE tenant_id>sqlc.arg(after_tenant_id)::text::uuid AND federated_pointer=false
 AND (operator_retain_until IS NULL OR operator_retain_until <= NOW())
 AND status IN ('completed','completed_partial','ready','failed') AND COALESCE(ended_at,created_at)<NOW()-INTERVAL '30 days'
ORDER BY tenant_id LIMIT 20;

-- name: ListMediaRecoveryArtifacts :many
SELECT artifact_hash,artifact_type,stream_internal_name,tenant_id::text AS tenant_id,
 COALESCE(user_id::text,'')::text AS user_id,size_bytes,retention_until
FROM foghorn.artifacts
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND federated_pointer=false
 AND (operator_retain_until IS NULL OR operator_retain_until <= NOW())
 AND created_at<=sqlc.arg(cutoff_at)::timestamptz AND COALESCE(ended_at,created_at)<NOW()-INTERVAL '30 days' AND status IN ('completed','completed_partial','ready','failed')
ORDER BY artifact_hash LIMIT 500;

-- name: ExpireMediaRecoveryArtifact :one
-- The caller holds the serialized Purser expiry receipt for this tenant and cutoff.
UPDATE foghorn.artifacts SET status='deleted',updated_at=NOW(),deletion_cause='other',purge_verdict=NULL
WHERE tenant_id=sqlc.arg(tenant_id)::text::uuid AND artifact_hash=sqlc.arg(artifact_hash)
 AND (operator_retain_until IS NULL OR operator_retain_until <= NOW())
 AND created_at<=sqlc.arg(cutoff_at)::timestamptz AND COALESCE(ended_at,created_at)<NOW()-INTERVAL '30 days' AND federated_pointer=false
 AND status IN ('completed','completed_partial','ready','failed')
RETURNING tenant_id::text;

-- name: ListRetentionAudit :many
-- Media with a horizon that is there, or that retention deleted while its objects
-- are not freed yet. Deleted chapters follow their recording. An empty tenant_id
-- reads every tenant: the caller is a platform operator.
SELECT a.artifact_hash, a.tenant_id::text AS tenant_id, a.status,
       (CASE WHEN a.origin_type = 'dvr_chapter' THEN 'chapter' ELSE a.artifact_type END)::text AS artifact_type,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name, a.retention_until::timestamp AS retention_until,
       COALESCE(parent.artifact_hash, '')::text AS recording_hash,
       parent.ended_at AS recording_ended_at, a.ended_at, a.created_at
FROM foghorn.artifacts a
LEFT JOIN foghorn.dvr_chapters c ON c.playback_artifact_hash = a.artifact_hash
LEFT JOIN foghorn.artifacts parent ON parent.artifact_hash = c.artifact_hash AND parent.tenant_id = a.tenant_id
WHERE a.federated_pointer = false AND a.retention_until IS NOT NULL
  AND (a.status IN ('completed', 'completed_partial', 'ready', 'failed')
       OR (a.status = 'deleted' AND a.deletion_cause = 'retention' AND a.purge_verdict IS DISTINCT FROM 'purge'
           AND COALESCE(a.origin_type, '') <> 'dvr_chapter'))
  AND (sqlc.arg(tenant_id)::text = '' OR a.tenant_id = NULLIF(sqlc.arg(tenant_id)::text, '')::uuid)
  AND a.artifact_hash > sqlc.arg(after_hash)::text
ORDER BY a.artifact_hash
LIMIT sqlc.arg(page_limit);
