-- name: GetTenantAuthorityForErasure :one
SELECT lifecycle::text AS lifecycle, (valid_until <= NOW())::boolean AS expired
FROM foghorn.tenant_authority_projection
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: IsTenantInactiveInCell :one
-- Media of a closed account is never brought back. The signed authority says
-- the same of a closed and a suspended tenant, so media of a suspended account
-- waits until the suspension is lifted.
SELECT (EXISTS (SELECT 1 FROM foghorn.tenant_erasures erasure WHERE erasure.tenant_id = sqlc.arg(tenant_id)::uuid)
        OR EXISTS (SELECT 1 FROM foghorn.tenant_authority_projection authority
                   WHERE authority.tenant_id = sqlc.arg(tenant_id)::uuid AND authority.lifecycle <> 'active'))::boolean AS inactive;

-- name: ListErasedTenants :many
SELECT tenant_id::text AS tenant_id
FROM foghorn.tenant_erasures
WHERE tenant_id = ANY(sqlc.arg(tenant_ids)::text[]::uuid[]);

-- name: StartTenantErasure :exec
INSERT INTO foghorn.tenant_erasures (tenant_id)
VALUES (sqlc.arg(tenant_id)::uuid)
ON CONFLICT (tenant_id) DO NOTHING;

-- Records every asset key of the tenant that a row still names. Thumbnails of a
-- live stream are kept under the stream's ID.
-- name: RecordTenantErasureAssets :execrows
INSERT INTO foghorn.tenant_erasure_assets (asset_key, tenant_id, artifact_type)
SELECT asset.asset_key, sqlc.arg(tenant_id)::uuid, min(asset.artifact_type)
FROM (
    SELECT artifact_hash::text AS asset_key, artifact_type::text AS artifact_type
    FROM foghorn.artifacts WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION ALL
    SELECT stream_id::text, 'stream'
    FROM foghorn.artifacts WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND stream_id IS NOT NULL
    UNION ALL
    SELECT stream_id::text, 'stream'
    FROM foghorn.ingest_sessions WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND stream_id IS NOT NULL
    UNION ALL
    SELECT stream_id::text, 'stream'
    FROM foghorn.media_object_authority_projection WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND stream_id IS NOT NULL
    UNION ALL
    SELECT asset_key::text, 'stream'
    FROM foghorn.thumbnail_task_assignment WHERE tenant_id = sqlc.arg(tenant_id)::uuid::text
    UNION ALL
    SELECT asset_key::text, 'stream'
    FROM foghorn.stream_cleanup_obligation WHERE tenant_id = sqlc.arg(tenant_id)::uuid::text
) AS asset
WHERE asset.asset_key <> ''
GROUP BY asset.asset_key
ON CONFLICT (asset_key) DO NOTHING;

-- name: RecordTenantErasureStoredAssets :execrows
-- Records assets that only an object key under the tenant's own prefix still
-- names. One that another tenant's row names stays out.
INSERT INTO foghorn.tenant_erasure_assets (asset_key, tenant_id, artifact_type)
SELECT stored.asset_key, sqlc.arg(tenant_id)::uuid, sqlc.arg(artifact_type)::text
FROM (SELECT DISTINCT unnest(sqlc.arg(asset_keys)::text[]) AS asset_key) AS stored
WHERE NOT EXISTS (
    SELECT 1 FROM foghorn.artifacts artifact
    WHERE artifact.artifact_hash = stored.asset_key AND artifact.tenant_id <> sqlc.arg(tenant_id)::uuid
)
ON CONFLICT (asset_key) DO NOTHING;

-- name: ListTenantArtifactsToErase :many
SELECT artifact_hash, artifact_type, COALESCE(status, '')::text AS status,
       COALESCE(origin_type, '')::text AS origin_type, federated_pointer
FROM foghorn.artifacts
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND COALESCE(status, '') NOT IN ('deleted', 'aborting')
ORDER BY (artifact_type = 'dvr') DESC, artifact_hash
LIMIT sqlc.arg(page_size)::int;

-- An artifact no delete call takes: a pointer to another cell's artifact, or a
-- chapter whose recording is gone.
-- name: DeleteTenantArtifactForErasure :execrows
UPDATE foghorn.artifacts
SET status = 'deleted', deletion_cause = 'other', sync_request_id = NULL, sync_node_id = NULL, updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND status IS DISTINCT FROM 'deleted';

-- name: CancelTenantProcessingJobs :execrows
UPDATE foghorn.processing_jobs
SET status = 'failed', error_message = 'account erased', updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND status IN ('queued', 'dispatched', 'processing');

-- Streams with thumbnails and no cleanup recorded yet.
-- name: ListTenantStreamsWithThumbnails :many
SELECT DISTINCT assignment.asset_key::text AS asset_key
FROM foghorn.thumbnail_task_assignment AS assignment
WHERE assignment.tenant_id = sqlc.arg(tenant_id)::uuid::text
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifacts artifact WHERE artifact.artifact_hash = assignment.asset_key)
  AND NOT EXISTS (SELECT 1 FROM foghorn.stream_cleanup_obligation obligation WHERE obligation.asset_key = assignment.asset_key)
ORDER BY 1
LIMIT sqlc.arg(page_size)::int;

-- media_deleted_at holds while every artifact of the tenant is deleted. An
-- artifact that comes back clears it, so its copies are confirmed again.
-- name: SettleTenantErasureMedia :one
UPDATE foghorn.tenant_erasures AS erasure
SET media_deleted_at = CASE
    WHEN EXISTS (
        SELECT 1 FROM foghorn.artifacts artifact
        WHERE artifact.tenant_id = erasure.tenant_id AND artifact.status IS DISTINCT FROM 'deleted'
    ) THEN NULL
    ELSE COALESCE(erasure.media_deleted_at, NOW())
END
WHERE erasure.tenant_id = sqlc.arg(tenant_id)::uuid
RETURNING media_deleted_at,
    (media_deleted_at IS NOT NULL
     AND media_deleted_at <= NOW() - CAST(sqlc.arg(upload_window) AS text)::interval)::boolean AS uploads_expired;

-- The tenant's deleted artifacts with the nodes that still have a copy on
-- record and the nodes that confirmed after media_deleted_at that they hold none.
-- name: ListTenantErasureCopies :many
SELECT artifact.artifact_hash, artifact.artifact_type,
       COALESCE(artifact.created_at AT TIME ZONE 'UTC', 'epoch')::timestamptz AS created_at,
       COALESCE((SELECT chapter.artifact_hash FROM foghorn.dvr_chapters chapter
                 WHERE artifact.origin_type = 'dvr_chapter' AND chapter.chapter_id = artifact.origin_id), '')::text AS recording_hash,
       ARRAY(SELECT node.node_id::text FROM foghorn.artifact_nodes node
             WHERE node.artifact_hash = artifact.artifact_hash)::text[] AS holders,
       ARRAY(SELECT gone.node_id::text FROM foghorn.artifact_node_deletion_watermark gone
             WHERE gone.artifact_hash = artifact.artifact_hash
               AND gone.updated_at >= erasure.media_deleted_at)::text[] AS confirmed
FROM foghorn.artifacts artifact
JOIN foghorn.tenant_erasures erasure ON erasure.tenant_id = artifact.tenant_id
WHERE artifact.tenant_id = sqlc.arg(tenant_id)::uuid
  AND artifact.status = 'deleted'
  AND erasure.media_deleted_at IS NOT NULL
  AND artifact.artifact_hash > sqlc.arg(after_hash)::text
ORDER BY artifact.artifact_hash
LIMIT sqlc.arg(page_size)::int;

-- Which of the nodes ever connected to this cell. A registration writes the row
-- before the node gets anything from the cell.
-- name: ListConnectedBefore :many
SELECT node_id FROM foghorn.node_control_fence_counter
WHERE node_id = ANY(sqlc.arg(node_ids)::text[]);

-- From when ListConnectedBefore misses nobody. No row: since the database was
-- created.
-- name: GetNodeConnectionRecordStart :one
SELECT isfinite(complete_since)::boolean AS known,
       (CASE WHEN isfinite(complete_since) THEN complete_since ELSE 'epoch' END)::timestamptz AS complete_since
FROM foghorn.node_connection_record
ORDER BY complete_since DESC
LIMIT 1;

-- The one read that skips the retention of deleted artifacts. It answers only
-- for a tenant with an erasure on record, whose artifacts are all deleted, and
-- only rows whose deletion the catalog acknowledged and no node has a copy of.
-- A pointer has no catalog entry of its own.
-- name: ListErasedTenantPurgeableArtifacts :many
SELECT a.artifact_hash, a.artifact_type, a.tenant_id::text,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(a.format, '')::text AS format,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(v.s3_key, '')::text AS vod_s3_key,
       COALESCE(v.original_s3_key, '')::text AS original_s3_key,
       COALESCE(a.s3_url, '')::text AS s3_url,
       COALESCE(a.sync_object_key, '')::text AS sync_object_key,
       COALESCE(a.active_object_key, '')::text AS active_object_key,
       COALESCE(a.active_dtsh_key, '')::text AS active_dtsh_key,
       COALESCE(a.durable_backend_local, false) AS durable_backend_local,
       COALESCE(a.backend_id, '')::text AS backend_id,
       a.status, a.federated_pointer
FROM foghorn.artifacts a
JOIN foghorn.tenant_erasures erasure ON erasure.tenant_id = a.tenant_id AND erasure.media_deleted_at IS NOT NULL
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND a.artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
  AND a.status = 'deleted'
  AND (a.federated_pointer OR (a.catalog_revision > 0 AND a.catalog_synced_rev >= a.catalog_revision))
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifact_nodes node WHERE node.artifact_hash = a.artifact_hash)
ORDER BY a.artifact_hash;

-- As AdoptCellStoreForUnattributedPurgeableArtifacts, for one erased tenant.
-- name: AdoptCellStoreForErasedTenantArtifacts :execrows
UPDATE foghorn.artifacts AS a
SET backend_id = ident.backend_id,
    durable_backend_local = a.durable_backend_local OR NOT a.federated_pointer
FROM foghorn.cell_storage_identity AS ident
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND COALESCE(a.backend_id, '') = ''
  AND a.status = 'deleted'
  AND EXISTS (SELECT 1 FROM foghorn.tenant_erasures erasure WHERE erasure.tenant_id = a.tenant_id)
  AND (a.durable_backend_local OR a.federated_pointer
       OR COALESCE(NULLIF(TRIM(a.storage_cluster_id), ''), sqlc.arg(local_cluster_id)::text) = sqlc.arg(local_cluster_id)::text
          AND (NULLIF(TRIM(a.storage_cluster_id), '') IS NOT NULL
               OR COALESCE(NULLIF(TRIM(a.origin_cluster_id), ''), sqlc.arg(local_cluster_id)::text)
                  = ANY(sqlc.arg(served_cluster_ids)::text[] || sqlc.arg(local_cluster_id)::text)));

-- name: CountTenantErasureArtifacts :one
SELECT count(*) FILTER (WHERE artifact.status IS DISTINCT FROM 'deleted') AS undeleted,
       count(*) FILTER (WHERE artifact.status = 'deleted' AND NOT artifact.federated_pointer
                          AND NOT (artifact.catalog_revision > 0 AND artifact.catalog_synced_rev >= artifact.catalog_revision)) AS unacknowledged,
       count(*) AS total,
       (SELECT count(*) FROM foghorn.stream_cleanup_obligation obligation
        WHERE obligation.tenant_id = sqlc.arg(tenant_id)::uuid::text AND obligation.status = 'pending') AS thumbnail_sweeps
FROM foghorn.artifacts artifact
WHERE artifact.tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListUnsweptTenantErasureAssets :many
SELECT asset_key FROM foghorn.tenant_erasure_assets
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND swept_at IS NULL
ORDER BY asset_key
LIMIT sqlc.arg(page_size)::int;

-- name: CountUnsweptTenantErasureAssets :one
SELECT count(*) FROM foghorn.tenant_erasure_assets
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND swept_at IS NULL;

-- name: MarkTenantErasureAssetSwept :exec
UPDATE foghorn.tenant_erasure_assets SET swept_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND asset_key = sqlc.arg(asset_key);

-- name: DeleteErasedAssetCleanupRows :exec
DELETE FROM foghorn.staging_cleanup_queue
WHERE starts_with(object_key, 'thumbnails/' || sqlc.arg(asset_key)::text || '/');

-- name: CloseTenantErasure :execrows
UPDATE foghorn.tenant_erasures AS erasure
SET closed_at = COALESCE(erasure.closed_at, NOW())
WHERE erasure.tenant_id = sqlc.arg(tenant_id)::uuid
  AND NOT EXISTS (SELECT 1 FROM foghorn.artifacts artifact WHERE artifact.tenant_id = erasure.tenant_id)
  AND NOT EXISTS (SELECT 1 FROM foghorn.tenant_erasure_assets asset WHERE asset.tenant_id = erasure.tenant_id AND asset.swept_at IS NULL);

-- name: ListTenantErasureNames :many
SELECT DISTINCT name::text AS name FROM (
    SELECT stream_internal_name AS name FROM foghorn.artifacts WHERE artifacts.tenant_id = sqlc.arg(tenant_id)::uuid
    UNION ALL
    SELECT internal_name FROM foghorn.artifacts WHERE artifacts.tenant_id = sqlc.arg(tenant_id)::uuid
    UNION ALL
    SELECT stream_internal_name FROM foghorn.ingest_sessions WHERE ingest_sessions.tenant_id = sqlc.arg(tenant_id)::uuid
    UNION ALL
    SELECT internal_name FROM foghorn.media_object_authority_projection WHERE media_object_authority_projection.tenant_id = sqlc.arg(tenant_id)::uuid
) AS named
WHERE name IS NOT NULL AND name <> '';

-- name: TenantIsErased :one
SELECT EXISTS (
    SELECT 1 FROM foghorn.tenant_erasures
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND closed_at IS NOT NULL
);

-- The assets among hashes that belong to an erased tenant.
-- name: ListErasedAssets :many
SELECT asset_key, artifact_type
FROM foghorn.tenant_erasure_assets
WHERE asset_key = ANY(sqlc.arg(asset_keys)::text[]) AND artifact_type <> 'stream';

-- name: ListTenantErasureAssetKeys :many
SELECT asset_key FROM foghorn.tenant_erasure_assets
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListTenantErasureHolders :many
SELECT DISTINCT node.node_id::text AS node_id
FROM foghorn.artifact_nodes node
JOIN foghorn.artifacts artifact ON artifact.artifact_hash = node.artifact_hash
WHERE artifact.tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY 1;

-- Forgets the copies of deleted artifacts on nodes that left the platform, so
-- the artifacts can be purged.
-- name: ForgetTenantErasureCopies :execrows
DELETE FROM foghorn.artifact_nodes AS node
USING foghorn.artifacts AS artifact, foghorn.tenant_erasures AS erasure
WHERE artifact.artifact_hash = node.artifact_hash
  AND artifact.tenant_id = sqlc.arg(tenant_id)::uuid
  AND artifact.status = 'deleted'
  AND erasure.tenant_id = artifact.tenant_id
  AND node.node_id = ANY(sqlc.arg(node_ids)::text[]);

-- name: RecordTenantErasureUnconfirmed :exec
INSERT INTO foghorn.tenant_erasure_unconfirmed AS unconfirmed (tenant_id, kind, name, copies, detail)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(kind), sqlc.arg(name), sqlc.arg(copies), sqlc.arg(detail))
ON CONFLICT (tenant_id, kind, name) DO UPDATE
SET copies = GREATEST(unconfirmed.copies, EXCLUDED.copies), detail = EXCLUDED.detail;

-- name: ListTenantErasureUnconfirmed :many
SELECT kind, name, copies, detail
FROM foghorn.tenant_erasure_unconfirmed
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY kind, name;
