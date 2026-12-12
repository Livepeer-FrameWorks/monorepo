-- name: GetOperatorAssetRestoreForSource :one
SELECT * FROM foghorn.operator_asset_restores
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash) AND sha256 = sqlc.arg(sha256);

-- name: GetOperatorAssetRestoreAttempt :one
SELECT * FROM foghorn.operator_asset_restores
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash) AND attempt_id = sqlc.arg(attempt_id)::uuid;

-- name: ReserveOperatorAssetRestore :execrows
INSERT INTO foghorn.operator_asset_restores(tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
    backend_id, previous_object_key, candidate_key, actor_user_id, expires_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(artifact_hash), sqlc.arg(sha256), sqlc.arg(attempt_id)::uuid,
    sqlc.arg(source_size_bytes), sqlc.arg(backend_id), sqlc.arg(previous_object_key), sqlc.arg(candidate_key),
    sqlc.arg(actor_user_id), sqlc.arg(expires_at)::timestamptz)
ON CONFLICT (tenant_id, artifact_hash, sha256) DO UPDATE
SET attempt_id = EXCLUDED.attempt_id, source_size_bytes = EXCLUDED.source_size_bytes,
    backend_id = EXCLUDED.backend_id, previous_object_key = EXCLUDED.previous_object_key,
    candidate_key = EXCLUDED.candidate_key, actor_user_id = EXCLUDED.actor_user_id,
    expires_at = EXCLUDED.expires_at, created_at = NOW(), upload_id = NULL
WHERE operator_asset_restores.committed_at IS NULL AND operator_asset_restores.expires_at <= NOW();

-- name: RecordOperatorRestoreCandidate :exec
INSERT INTO foghorn.freeze_publication_ledger (object_key, artifact_hash, tenant_id, request_id, guarded, backend_id)
VALUES (sqlc.arg(candidate_key), sqlc.arg(artifact_hash), sqlc.arg(tenant_id)::text, sqlc.arg(attempt_id)::text, true, sqlc.arg(backend_id)::text);

-- name: SetOperatorRestoreUpload :execrows
UPDATE foghorn.operator_asset_restores SET upload_id = sqlc.arg(upload_id)::text
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND attempt_id = sqlc.arg(attempt_id)::uuid AND upload_id IS NULL AND expires_at > NOW();

-- name: ExpireOperatorRestoreReservation :exec
UPDATE foghorn.operator_asset_restores SET expires_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND attempt_id = sqlc.arg(attempt_id)::uuid AND upload_id IS NULL;

-- name: PublishOperatorRestore :execrows
UPDATE foghorn.artifacts a
SET active_object_key = sqlc.arg(candidate_key)::text, active_dtsh_key = NULL,
    s3_url = sqlc.arg(s3_url)::text, size_bytes = sqlc.arg(size_bytes)::bigint,
    dtsh_synced = false, dtsh_version = NULL, dtsh_status = NULL, dtsh_failure_count = 0,
    storage_location = 's3', updated_at = NOW(), catalog_revision = GREATEST(a.catalog_revision + 1, 4503599627370496)
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash)
  AND a.backend_id = sqlc.arg(backend_id)::text AND a.status = 'ready' AND a.sync_status = 'synced'
  AND NOT a.federated_pointer AND a.active_object_key = sqlc.arg(previous_key)::text
  AND COALESCE(a.active_dtsh_key, '') = sqlc.arg(previous_index_key)::text
  AND a.sync_request_id IS NULL AND a.dtsh_sync_request_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes n WHERE n.artifact_hash = a.artifact_hash AND n.is_complete AND NOT n.is_orphaned);

-- name: MarkOperatorRestoreCommitted :execrows
UPDATE foghorn.operator_asset_restores SET committed_at = NOW(), committed_by = sqlc.arg(actor_user_id)::text
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND attempt_id = sqlc.arg(attempt_id)::uuid AND committed_at IS NULL AND expires_at > NOW();
