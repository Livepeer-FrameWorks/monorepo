-- name: GetRelayArtifact :one
-- dtsh_synced: a stored index is served only while it describes the current
-- media, or was stored before indexes recorded their media.
SELECT COALESCE(s3_url, '')::text AS s3_url, size_bytes, format,
       (COALESCE(dtsh_synced, false) AND (dtsh_media_key IS NULL
            OR dtsh_media_key = COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')))::boolean AS dtsh_synced,
       stream_internal_name, sync_status, origin_cluster_id, storage_cluster_id,
       tenant_id, artifact_type, COALESCE(active_dtsh_key, '')::text AS active_dtsh_key,
       COALESCE(durable_backend_local, false)::boolean AS durable_backend_local,
       COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')::text AS media_key
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND status != 'deleted'
LIMIT 1;

-- name: GetRecordingSource :one
-- The source of an active recording. The caller checks the node that writes it.
SELECT tenant_id::text AS tenant_id,
       COALESCE(dvr_start_dispatch->>'node_id', '')::text AS node_id,
       COALESCE(dvr_start_dispatch->>'source_node_id', '')::text AS source_node_id,
       COALESCE(dvr_start_dispatch->>'source_runtime_name', '')::text AS source_runtime_name,
       COALESCE(dvr_start_dispatch->>'previous_source_runtime_name', '')::text AS previous_source_runtime_name
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND artifact_type = 'dvr'
  AND status IN ('requested', 'starting', 'recording')
  AND federated_pointer = false;

-- name: GetRelayVodMetadata :one
SELECT vm.s3_key, vm.source_url, a.size_bytes, a.tenant_id
FROM foghorn.vod_metadata vm
LEFT JOIN foghorn.artifacts a ON a.artifact_hash = vm.artifact_hash
WHERE vm.artifact_hash = sqlc.arg(artifact_hash)
LIMIT 1;

-- name: ListFreshRelayOriginNodes :many
-- Every node that can be asked for the artifact now, most recently seen first.
-- The caller picks the first one whose cluster may hold the tenant's media.
-- The requesting node is never its own peer; an empty requesting_node_id excludes no node.
-- Only a copy of the artifact's current size is its current version: a node that
-- still holds the previous version of a chapter finalized again would serve
-- those bytes and the .dtsh index that describes them.
SELECT an.node_id, COALESCE(NULLIF(an.base_url, ''), no.base_url, '')::text AS base_url
FROM foghorn.artifact_nodes an
JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash
LEFT JOIN foghorn.node_outputs no ON no.node_id = an.node_id
WHERE an.artifact_hash = sqlc.arg(artifact_hash)
  AND (a.size_bytes IS NULL OR an.size_bytes = a.size_bytes)
  AND an.node_id <> sqlc.arg(requesting_node_id)::text
  AND an.role = 'origin'
  AND an.is_complete = true
  AND an.is_orphaned = false
  AND an.last_seen_at > NOW() - INTERVAL '90 seconds'
ORDER BY an.last_seen_at DESC, an.node_id;
