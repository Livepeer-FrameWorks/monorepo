-- name: NextTenantThumbnailExportKey :one
SELECT asset_key::text AS asset_key
FROM (
    SELECT a.asset_key FROM foghorn.thumbnail_task_assignment a
    WHERE a.tenant_id = sqlc.arg(tenant_id)::text AND a.asset_key >= sqlc.arg(after_key)::text
    UNION
    SELECT p.asset_key FROM foghorn.thumbnail_active_pointer p
    WHERE p.tenant_id = sqlc.arg(tenant_id)::text AND p.asset_key >= sqlc.arg(after_key)::text
    UNION
    SELECT t.asset_key FROM foghorn.stream_cleanup_obligation t
    WHERE t.tenant_id = sqlc.arg(tenant_id)::text AND t.status = 'pending'
      AND t.asset_key >= sqlc.arg(after_key)::text
    UNION
    SELECT a.artifact_hash FROM foghorn.artifacts a
    WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.has_thumbnails = true
      AND a.artifact_hash >= sqlc.arg(after_key)::text
) AS keys
WHERE (sqlc.arg(inclusive)::boolean OR asset_key > sqlc.arg(after_key)::text)
ORDER BY asset_key
LIMIT 1;
