-- name: GetInspectedAsset :one
SELECT a.artifact_hash, a.artifact_type, COALESCE(a.stream_id::text, '')::text AS stream_id,
       LOWER(COALESCE(a.format, ''))::text AS format,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(a.storage_cluster_id, '')::text AS storage_cluster_id,
       COALESCE(a.status, '')::text AS status, COALESCE(a.sync_status, '')::text AS sync_status,
       COALESCE(a.sync_error, '')::text AS sync_error, a.failure_count, a.last_sync_attempt,
       a.size_bytes, a.retention_until, a.operator_retain_until, a.dtsh_version, COALESCE(a.dtsh_synced, false)::boolean AS dtsh_synced,
       a.durable_backend_local, a.federated_pointer, COALESCE(a.backend_id, '')::text AS backend_id,
       COALESCE(a.active_object_key, '')::text AS active_object_key,
       COALESCE(a.active_dtsh_key, '')::text AS active_dtsh_key,
       COALESCE(a.sync_object_key, '')::text AS sync_object_key,
       COALESCE(a.sync_request_id, '')::text AS sync_request_id,
       COALESCE(a.dtsh_sync_request_id, '')::text AS dtsh_sync_request_id,
       COALESCE(a.s3_url, '')::text AS s3_url, COALESCE(v.s3_key, '')::text AS vod_key,
       COALESCE(v.original_s3_key, '')::text AS original_key,
       COALESCE(a.duration_ms, 0)::bigint AS duration_ms,
       COALESCE(a.origin_type, '')::text AS origin_type, COALESCE(a.origin_id, '')::text AS origin_id,
       COALESCE(a.deletion_cause, '')::text AS deletion_cause, COALESCE(a.purge_verdict, '')::text AS purge_verdict, a.updated_at,
       COALESCE(a.dtsh_media_key, '')::text AS dtsh_media_key
FROM foghorn.artifacts a
LEFT JOIN foghorn.vod_metadata v ON v.artifact_hash = a.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash);

-- name: ListInspectedAssetNodes :many
SELECT n.node_id FROM foghorn.artifact_nodes n
JOIN foghorn.artifacts a ON a.artifact_hash = n.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash)
  AND n.is_complete AND NOT COALESCE(n.is_orphaned, false)
ORDER BY n.node_id;

-- name: ListInspectedAssetNodeCopies :many
SELECT n.node_id, COALESCE(n.size_bytes, 0)::bigint AS size_bytes, COALESCE(n.is_complete, false)::boolean AS is_complete
FROM foghorn.artifact_nodes n
JOIN foghorn.artifacts a ON a.artifact_hash = n.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.artifact_hash = sqlc.arg(artifact_hash)
  AND NOT COALESCE(n.is_orphaned, false)
ORDER BY n.node_id;

-- name: ListInspectedChapters :many
SELECT ch.chapter_id, ch.artifact_hash AS dvr_hash, COALESCE(ch.playback_id, '')::text AS playback_id,
       COALESCE(ch.playback_artifact_hash, '')::text AS playback_artifact_hash, ch.state, ch.start_ms, ch.end_ms
FROM foghorn.dvr_chapters ch
JOIN foghorn.artifacts a ON a.artifact_hash = ch.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND (ch.artifact_hash = sqlc.arg(artifact_hash)::text OR ch.playback_artifact_hash = sqlc.arg(artifact_hash)::text)
  AND (sqlc.arg(chapter_id)::text = '' OR ch.chapter_id = sqlc.arg(chapter_id)::text)
ORDER BY ch.start_ms, ch.chapter_id
LIMIT 1001;

-- name: ListInspectedTrackedObjects :many
SELECT ledger.object_key, 'in_flight'::text AS role
FROM foghorn.freeze_publication_ledger ledger
WHERE ledger.tenant_id = sqlc.arg(tenant_id)::text AND ledger.artifact_hash = sqlc.arg(artifact_hash)::text
  AND ledger.object_key = ANY(sqlc.arg(object_keys)::text[])
  AND (ledger.backend_id IS NULL OR ledger.backend_id = sqlc.arg(backend_id)::text)
UNION ALL
SELECT q.object_key, 'queued'::text AS role
FROM foghorn.staging_cleanup_queue q
JOIN foghorn.artifacts a ON a.artifact_hash = sqlc.arg(artifact_hash)::text
WHERE a.tenant_id::text = sqlc.arg(tenant_id)::text
  AND q.backend_id = sqlc.arg(backend_id)::text AND q.object_key = ANY(sqlc.arg(object_keys)::text[]);

-- name: GetInspectedAssetRestore :one
-- The latest committed operator restore whose file is still the asset's active
-- media; none once other media replaced it.
SELECT r.committed_at::timestamptz AS committed_at,
       COALESCE(r.committed_by, r.actor_user_id)::text AS operator_id,
       COALESCE(r.restored_duration_ms, 0)::bigint AS restored_duration_ms,
       COALESCE(r.replaced_duration_ms, 0)::bigint AS replaced_duration_ms,
       r.source_size_bytes
FROM foghorn.operator_asset_restores r
JOIN foghorn.artifacts a ON a.tenant_id = r.tenant_id AND a.artifact_hash = r.artifact_hash
  AND a.active_object_key = r.candidate_key
WHERE r.tenant_id = sqlc.arg(tenant_id)::uuid AND r.artifact_hash = sqlc.arg(artifact_hash)
  AND r.committed_at IS NOT NULL
ORDER BY r.committed_at DESC
LIMIT 1;
