-- name: LockOperatorStorageAuditArtifact :one
SELECT artifact_hash::text FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND backend_id = sqlc.arg(backend_id)::text AND NOT federated_pointer
FOR UPDATE;

-- name: EnqueueOperatorStorageReclaim :execrows
INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
VALUES (sqlc.arg(object_key), sqlc.arg(backend_id)::text)
ON CONFLICT (object_key) DO NOTHING;
