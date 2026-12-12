-- name: GetOperatorRetentionRoot :one
SELECT a.artifact_type, COALESCE(ch.artifact_hash, a.artifact_hash)::text AS root_hash
FROM foghorn.artifacts a
LEFT JOIN LATERAL (
    SELECT p.artifact_hash
    FROM foghorn.dvr_chapters d
    JOIN foghorn.artifacts p ON p.artifact_hash = d.artifact_hash AND p.tenant_id = a.tenant_id
    WHERE d.playback_artifact_hash = a.artifact_hash AND p.artifact_type = 'dvr'
    ORDER BY p.artifact_hash LIMIT 1
) AS ch ON a.artifact_type IN ('vod', 'chapter')
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash)
  AND (COALESCE(a.origin_type, '') <> 'dvr_chapter' OR ch.artifact_hash IS NOT NULL);

-- name: LockOperatorRetentionArtifact :one
SELECT operator_retain_until FROM foghorn.artifacts
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND status IN ('completed', 'completed_partial', 'ready', 'failed') AND NOT federated_pointer
FOR UPDATE;

-- name: ExtendOperatorRetainedArtifact :execrows
UPDATE foghorn.artifacts
SET operator_retain_until = sqlc.arg(retain_until)::timestamptz
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND (operator_retain_until IS NULL OR operator_retain_until < sqlc.arg(retain_until)::timestamptz);

-- name: ExtendOperatorRetainedDVRChapters :execrows
UPDATE foghorn.artifacts a
SET operator_retain_until = sqlc.arg(retain_until)::timestamptz
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.status <> 'deleted' AND NOT a.federated_pointer
  AND a.artifact_type IN ('vod', 'chapter')
  AND (a.operator_retain_until IS NULL OR a.operator_retain_until < sqlc.arg(retain_until)::timestamptz)
  AND EXISTS (SELECT 1 FROM foghorn.dvr_chapters ch
              WHERE ch.artifact_hash = sqlc.arg(dvr_hash) AND ch.playback_artifact_hash = a.artifact_hash);

-- name: RecordOperatorRetentionAudit :exec
INSERT INTO foghorn.operator_retention_audit(tenant_id, actor_user_id, artifact_hash, root_artifact_hash, requested_until)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(actor_user_id), sqlc.arg(artifact_hash), sqlc.arg(root_artifact_hash), sqlc.arg(requested_until)::timestamptz);
