-- name: NextTenantThumbnailExportKey :one
-- Each source reads at most its first key at or after the cursor through a
-- (tenant, key) index; the smallest of those is the next key.
SELECT asset_key::text AS asset_key
FROM (
    (SELECT a.asset_key FROM foghorn.thumbnail_task_assignment a
     WHERE a.tenant_id = sqlc.arg(tenant_id)::text AND a.asset_key >= sqlc.arg(after_key)::text
       AND (sqlc.arg(inclusive)::boolean OR a.asset_key > sqlc.arg(after_key)::text)
     ORDER BY a.asset_key LIMIT 1)
    UNION ALL
    (SELECT p.asset_key FROM foghorn.thumbnail_active_pointer p
     WHERE p.tenant_id = sqlc.arg(tenant_id)::text AND p.asset_key >= sqlc.arg(after_key)::text
       AND (sqlc.arg(inclusive)::boolean OR p.asset_key > sqlc.arg(after_key)::text)
     ORDER BY p.asset_key LIMIT 1)
    UNION ALL
    (SELECT t.asset_key FROM foghorn.stream_cleanup_obligation t
     WHERE t.tenant_id = sqlc.arg(tenant_id)::text AND t.status = 'pending'
       AND t.asset_key >= sqlc.arg(after_key)::text
       AND (sqlc.arg(inclusive)::boolean OR t.asset_key > sqlc.arg(after_key)::text)
     ORDER BY t.asset_key LIMIT 1)
    UNION ALL
    (SELECT a.artifact_hash FROM foghorn.artifacts a
     WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.has_thumbnails = true
       AND a.artifact_hash >= sqlc.arg(after_key)::text
       AND (sqlc.arg(inclusive)::boolean OR a.artifact_hash > sqlc.arg(after_key)::text)
     ORDER BY a.artifact_hash LIMIT 1)
) AS keys
ORDER BY asset_key
LIMIT 1;
