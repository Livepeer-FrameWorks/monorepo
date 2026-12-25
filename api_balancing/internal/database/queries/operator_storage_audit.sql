-- name: LockOperatorStorageAuditArtifact :one
SELECT artifact_hash::text FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND backend_id = sqlc.arg(backend_id)::text AND NOT federated_pointer
FOR UPDATE;

-- name: EnqueueOperatorStorageReclaim :execrows
INSERT INTO foghorn.staging_cleanup_queue(object_key, backend_id)
VALUES (sqlc.arg(object_key), sqlc.arg(backend_id)::text)
ON CONFLICT (object_key) DO NOTHING;

-- name: AuditStorageArtifactRecords :many
-- updated_at is the purge's retention anchor, read in the session time zone the purge compares it in. A row
-- without one never matches the purge.
SELECT a.artifact_hash::text AS artifact_hash, a.tenant_id::text AS tenant_id,
       COALESCE(a.status, '')::text AS status, COALESCE(a.sync_status, '')::text AS sync_status,
       a.operator_retain_until, COALESCE(a.updated_at::timestamptz, NOW())::timestamptz AS updated_at,
       (a.updated_at IS NOT NULL)::boolean AS has_updated_at
FROM foghorn.artifacts a
WHERE a.artifact_hash = ANY(sqlc.arg(asset_keys)::text[]);

-- name: AuditStorageCatalogTombstones :many
SELECT DISTINCT p.artifact_hash::text AS artifact_hash
FROM foghorn.media_object_authority_projection p
WHERE p.artifact_hash = ANY(sqlc.arg(asset_keys)::text[]) AND p.lifecycle = 'tombstone';

-- name: AuditStorageThumbnailPointers :many
SELECT p.asset_key, p.tenant_id FROM foghorn.thumbnail_active_pointer p
WHERE p.asset_key = ANY(sqlc.arg(asset_keys)::text[]);

-- name: AuditStorageThumbnailInFlight :many
SELECT DISTINCT a.asset_key, a.tenant_id FROM foghorn.thumbnail_task_assignment a
WHERE a.asset_key = ANY(sqlc.arg(asset_keys)::text[])
  AND a.status IN ('assigned', 'uploading', 'verifying', 'publishing');

-- name: AuditStorageStreamCleanupObligations :many
SELECT o.asset_key, o.tenant_id, o.status, o.next_attempt_at FROM foghorn.stream_cleanup_obligation o
WHERE o.asset_key = ANY(sqlc.arg(asset_keys)::text[]);
