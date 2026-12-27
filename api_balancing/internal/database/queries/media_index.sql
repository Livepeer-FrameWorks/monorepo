-- name: GetIndexJobArtifact :one
-- The published asset of a node's own completed index job, with the size and
-- catalog duration (0 when unknown) of its stored media.
SELECT a.artifact_hash, a.artifact_type::text AS artifact_type, COALESCE(a.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(a.duration_ms, 0)::bigint AS duration_ms
FROM foghorn.processing_jobs j
JOIN foghorn.artifacts a ON a.artifact_hash = j.artifact_hash AND a.tenant_id = j.tenant_id
WHERE j.job_id = sqlc.arg(job_id)
  AND j.tenant_id::text = sqlc.arg(tenant_id)
  AND j.processing_node_id = sqlc.arg(node_id)
  AND j.job_type = 'index'
  AND j.status = 'completed';

-- name: GetReportedMediaIndex :one
-- What a node's report of a rebuilt index is compared with. Only an asset
-- this cell stores can take a new index. A node copy of another size than
-- the stored media is a previous version of it.
SELECT a.tenant_id::text AS tenant_id, a.artifact_type::text AS artifact_type,
       LOWER(COALESCE(a.format, ''))::text AS format,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(a.dtsh_synced, false)::boolean AS dtsh_synced, a.dtsh_version,
       EXISTS (
           SELECT 1 FROM foghorn.artifact_nodes n
           WHERE n.artifact_hash = a.artifact_hash AND n.node_id = sqlc.arg(node_id)
             AND n.is_complete = true AND n.is_orphaned = false
             AND (n.size_bytes IS NULL OR a.size_bytes IS NULL OR n.size_bytes = a.size_bytes)
       )::boolean AS node_has_media,
       EXISTS (
           SELECT 1 FROM foghorn.artifact_nodes n
           WHERE n.artifact_hash = a.artifact_hash AND n.node_id = sqlc.arg(node_id)
             AND n.is_orphaned = false AND n.size_bytes <> a.size_bytes
       )::boolean AS node_has_previous_version
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash)
  AND a.artifact_type IN ('clip', 'vod')
  AND a.status = 'ready'
  AND a.sync_status = 'synced'
  AND a.federated_pointer = false
  AND a.durable_backend_local = true
  AND COALESCE(a.sync_object_key, '') <> '';

-- name: CountActiveIndexJobs :one
SELECT COUNT(*)::bigint
FROM foghorn.processing_jobs
WHERE job_type = 'index'
  AND status IN ('queued', 'dispatched', 'processing');

-- name: ListOutdatedMediaIndexes :many
-- Assets this cell stores whose index is older than the version the
-- MistServers of their cluster write, or of unknown version, newest first.
-- The three arrays are parallel: each names a cluster's version of a format.
-- With for_rebuild it leaves out an asset with an active job, one too young to
-- have settled, and one whose last attempt at this version is recent or whose
-- failed attempts at this version are used up.
-- The jobs are read as two sets, not per asset, and the latest job only for
-- the assets that are returned: all assets can be outdated at once.
WITH required AS (
    SELECT unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
           unnest(sqlc.arg(formats)::text[]) AS format,
           unnest(sqlc.arg(versions)::bigint[]) AS version
), active AS MATERIALIZED (
    SELECT DISTINCT j.artifact_hash, j.tenant_id
    FROM foghorn.processing_jobs j
    WHERE sqlc.arg(for_rebuild)::boolean AND j.status IN ('queued', 'dispatched', 'processing')
), attempts AS MATERIALIZED (
    SELECT j.artifact_hash, j.tenant_id, j.source_params->>'index_version' AS version,
           bool_or(j.created_at > NOW() - sqlc.arg(retry_after_seconds)::bigint * INTERVAL '1 second') AS recent,
           COUNT(*) FILTER (WHERE j.status = 'failed') AS failures
    FROM foghorn.processing_jobs j
    WHERE sqlc.arg(for_rebuild)::boolean AND j.job_type = 'index'
    GROUP BY 1, 2, 3
), listed AS MATERIALIZED (
    SELECT a.artifact_hash, a.tenant_id, a.artifact_type, a.dtsh_version, a.size_bytes, a.created_at,
           r.format, r.version AS required_version
    FROM foghorn.artifacts a
    JOIN required r ON r.cluster_id = a.origin_cluster_id AND r.format = LOWER(a.format)
    LEFT JOIN active ON active.artifact_hash = a.artifact_hash AND active.tenant_id = a.tenant_id
    LEFT JOIN attempts t ON t.artifact_hash = a.artifact_hash AND t.tenant_id = a.tenant_id AND t.version = r.version::text
    WHERE a.artifact_type IN ('clip', 'vod')
      AND a.status = 'ready'
      AND a.sync_status = 'synced'
      AND a.federated_pointer = false
      AND a.durable_backend_local = true
      AND COALESCE(a.sync_object_key, '') <> ''
      AND COALESCE(a.internal_name, '') <> ''
      AND COALESCE(a.dtsh_version, -1) < r.version
      AND (NOT sqlc.arg(for_rebuild)::boolean
           OR a.created_at < NOW() - sqlc.arg(min_age_seconds)::bigint * INTERVAL '1 second')
      AND (NOT sqlc.arg(for_rebuild)::boolean
           OR (active.artifact_hash IS NULL AND NOT COALESCE(t.recent, false)
               AND COALESCE(t.failures, 0) < sqlc.arg(max_failures)::bigint))
    ORDER BY a.created_at DESC, a.artifact_hash
    LIMIT sqlc.arg(batch_limit)
)
SELECT c.artifact_hash, c.tenant_id::text AS tenant_id, c.artifact_type::text AS artifact_type,
       c.format::text AS format, c.required_version::bigint AS required_version, c.dtsh_version,
       COALESCE(c.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(latest.status, '')::text AS job_status,
       COALESCE(latest.error_message, '')::text AS job_error
FROM listed c
LEFT JOIN LATERAL (
    SELECT j.status, j.error_message
    FROM foghorn.processing_jobs j
    WHERE j.artifact_hash = c.artifact_hash AND j.tenant_id = c.tenant_id AND j.job_type = 'index'
    ORDER BY j.created_at DESC
    LIMIT 1
) latest ON true
ORDER BY c.created_at DESC, c.artifact_hash;

-- name: CountMediaIndexes :many
-- How many stored assets of each format are current, outdated, unknown and
-- being rebuilt. The arrays are those of ListOutdatedMediaIndexes. The active
-- index jobs are read as one set, not per asset.
WITH required AS (
    SELECT unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
           unnest(sqlc.arg(formats)::text[]) AS format,
           unnest(sqlc.arg(versions)::bigint[]) AS version
), rebuilding AS MATERIALIZED (
    SELECT DISTINCT j.artifact_hash, j.tenant_id
    FROM foghorn.processing_jobs j
    WHERE j.job_type = 'index' AND j.status IN ('queued', 'dispatched', 'processing')
)
SELECT r.format::text AS format,
       COUNT(*) FILTER (WHERE a.dtsh_version >= r.version)::bigint AS current_count,
       COUNT(*) FILTER (WHERE a.dtsh_version < r.version)::bigint AS outdated_count,
       COUNT(*) FILTER (WHERE a.dtsh_version IS NULL)::bigint AS unknown_count,
       COUNT(*) FILTER (WHERE rebuilding.artifact_hash IS NOT NULL)::bigint AS rebuilding_count
FROM foghorn.artifacts a
JOIN required r ON r.cluster_id = a.origin_cluster_id AND r.format = LOWER(a.format)
LEFT JOIN rebuilding ON rebuilding.artifact_hash = a.artifact_hash AND rebuilding.tenant_id = a.tenant_id
WHERE a.artifact_type IN ('clip', 'vod')
  AND a.status = 'ready'
  AND a.sync_status = 'synced'
  AND a.federated_pointer = false
  AND a.durable_backend_local = true
  AND COALESCE(a.sync_object_key, '') <> ''
  AND COALESCE(a.internal_name, '') <> ''
GROUP BY r.format
ORDER BY r.format;

-- name: InvalidateStoredMediaIndex :execrows
-- An operator replaces a stored index that does not describe the stored media.
-- The index stops being served and counts as missing, so the index job's
-- upload, and any node's rebuilt index, is stored whatever its version. An
-- index sync in flight no longer matches an outstanding attempt.
UPDATE foghorn.artifacts
SET dtsh_synced = false, dtsh_version = NULL, dtsh_status = NULL, dtsh_failure_count = 0,
    dtsh_sync_request_id = NULL, dtsh_sync_node_id = NULL, updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id::text = sqlc.arg(tenant_id)
  AND artifact_type IN ('clip', 'vod') AND status = 'ready' AND sync_status = 'synced';

-- name: ListStoredIndexesToVerify :many
-- Stored media with an index in this cell's storage and a catalog duration, in
-- hash order after a cursor, across tenants.
SELECT artifact_hash, tenant_id::text AS tenant_id, artifact_type::text AS artifact_type, active_dtsh_key, duration_ms
FROM foghorn.artifacts
WHERE artifact_type IN ('vod', 'clip') AND status = 'ready' AND sync_status = 'synced'
  AND COALESCE(dtsh_synced, false) AND COALESCE(active_dtsh_key, '') <> '' AND COALESCE(duration_ms, 0) > 0
  AND durable_backend_local = true AND artifact_hash > sqlc.arg(after_hash)::text
ORDER BY artifact_hash
LIMIT sqlc.arg(batch_limit)::int;
