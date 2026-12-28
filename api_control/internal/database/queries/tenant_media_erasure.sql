-- name: ListTenantStreamsToDelete :many
SELECT id::text AS stream_id FROM commodore.streams
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND deleted_at IS NULL
ORDER BY id
LIMIT sqlc.arg(page_size)::integer;

-- name: CountTenantStreamRows :one
-- Streams whose deletion has not finished keep their row.
SELECT COUNT(*) FROM commodore.streams WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListTenantMediaClusters :many
-- Every cluster that made, stores or serves an asset of the tenant, deleted
-- assets included. A deleted asset keeps only the marker with its origin.
WITH clusters AS (
    SELECT origin_cluster_id AS id FROM commodore.clips WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT storage_cluster_id FROM commodore.clips WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT thumbnail_serving_cluster_id FROM commodore.clips WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT origin_cluster_id FROM commodore.dvr_recordings WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT storage_cluster_id FROM commodore.dvr_recordings WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT thumbnail_serving_cluster_id FROM commodore.dvr_recordings WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT origin_cluster_id FROM commodore.vod_assets WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT storage_cluster_id FROM commodore.vod_assets WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT thumbnail_serving_cluster_id FROM commodore.vod_assets WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT origin_cluster_id FROM commodore.artifact_catalog_tombstones WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    UNION SELECT origin_cluster_id FROM commodore.artifact_creation_intents WHERE tenant_id = sqlc.arg(tenant_id)::uuid
)
SELECT id::text AS cluster_id FROM clusters WHERE btrim(COALESCE(id, '')) <> '' ORDER BY id;
