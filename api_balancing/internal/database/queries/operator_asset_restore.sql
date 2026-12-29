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
-- With allow_edge_copies, complete node copies may exist: they are of another
-- size than the published media, so the replaced-version path drops them and
-- keeps them out of routing. A positive duration_ms replaces the stored one.
UPDATE foghorn.artifacts a
SET active_object_key = sqlc.arg(candidate_key)::text, active_dtsh_key = NULL,
    s3_url = sqlc.arg(s3_url)::text, size_bytes = sqlc.arg(size_bytes)::bigint,
    duration_ms = CASE WHEN sqlc.arg(duration_ms)::bigint > 0 THEN sqlc.arg(duration_ms)::bigint ELSE a.duration_ms END,
    duration_seconds = CASE WHEN sqlc.arg(duration_ms)::bigint > 0 THEN (sqlc.arg(duration_ms)::bigint / 1000)::int ELSE a.duration_seconds END,
    dtsh_synced = false, dtsh_version = NULL, dtsh_status = NULL, dtsh_failure_count = 0,
    storage_location = 's3', updated_at = NOW(), catalog_revision = GREATEST(a.catalog_revision + 1, 4503599627370496)
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash)
  AND a.backend_id = sqlc.arg(backend_id)::text AND a.status = 'ready' AND a.sync_status = 'synced'
  AND NOT a.federated_pointer AND a.active_object_key = sqlc.arg(previous_key)::text
  AND COALESCE(a.active_dtsh_key, '') = sqlc.arg(previous_index_key)::text
  AND a.sync_request_id IS NULL AND a.dtsh_sync_request_id IS NULL
  AND (sqlc.arg(allow_edge_copies)::boolean
       OR NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes n WHERE n.artifact_hash = a.artifact_hash AND n.is_complete AND NOT n.is_orphaned));

-- name: SetOperatorRestoreVODDuration :exec
UPDATE foghorn.vod_metadata SET duration_ms = sqlc.arg(duration_ms)::integer
WHERE artifact_hash = sqlc.arg(artifact_hash);

-- name: GetOperatorRepairTarget :one
-- What a repair needs beyond the inspected asset: whether it is a chapter,
-- that chapter's state, and the stored size of each complete node copy.
SELECT COALESCE(a.origin_type, '')::text AS origin_type,
       COALESCE((SELECT c.state FROM foghorn.dvr_chapters c
                 WHERE c.playback_artifact_hash = a.artifact_hash LIMIT 1), '')::text AS chapter_state,
       COALESCE((SELECT array_agg(COALESCE(n.size_bytes, 0) ORDER BY n.node_id) FROM foghorn.artifact_nodes n
                 WHERE n.artifact_hash = a.artifact_hash AND n.is_complete AND NOT COALESCE(n.is_orphaned, false)),
                '{}')::bigint[] AS copy_sizes
FROM foghorn.artifacts a
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash);

-- name: MarkOperatorRestoreCommitted :execrows
-- Runs under the artifact's lock, so the commit written last publishes last.
-- committed_at is the time of this statement, after every restore of the
-- artifact already committed even when this transaction began before them:
-- every reader takes the latest restore by committed_at as the media
-- published last.
UPDATE foghorn.operator_asset_restores SET committed_at = GREATEST(clock_timestamp(),
        (SELECT MAX(l.committed_at) + INTERVAL '1 microsecond' FROM foghorn.operator_asset_restores l
         WHERE l.tenant_id = sqlc.arg(tenant_id)::uuid AND l.artifact_hash = sqlc.arg(artifact_hash)
           AND l.committed_at IS NOT NULL)),
    committed_by = sqlc.arg(actor_user_id)::text,
    segment_repair = sqlc.arg(segment_repair)::boolean
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND attempt_id = sqlc.arg(attempt_id)::uuid AND committed_at IS NULL AND expires_at > NOW();

-- name: RecordOperatorRestoreDurations :exec
-- What a published repair changed the asset's duration from and to; 0 leaves
-- a duration unknown.
UPDATE foghorn.operator_asset_restores
SET restored_duration_ms = NULLIF(sqlc.arg(restored_duration_ms)::bigint, 0),
    replaced_duration_ms = NULLIF(sqlc.arg(replaced_duration_ms)::bigint, 0)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND artifact_hash = sqlc.arg(artifact_hash)
  AND attempt_id = sqlc.arg(attempt_id)::uuid;
