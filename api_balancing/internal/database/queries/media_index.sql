-- name: GetIndexJobArtifact :one
-- The published asset of a node's own completed index job.
SELECT a.artifact_hash, a.artifact_type::text AS artifact_type
FROM foghorn.processing_jobs j
JOIN foghorn.artifacts a ON a.artifact_hash = j.artifact_hash AND a.tenant_id = j.tenant_id
WHERE j.job_id = sqlc.arg(job_id)
  AND j.tenant_id::text = sqlc.arg(tenant_id)
  AND j.processing_node_id = sqlc.arg(node_id)
  AND j.job_type = 'index'
  AND j.status = 'completed';

-- name: GetReportedMediaIndex :one
-- What a node's report of a rebuilt index is compared with. Only an asset
-- this cell stores can take a new index.
SELECT a.tenant_id::text AS tenant_id, a.artifact_type::text AS artifact_type,
       LOWER(COALESCE(a.format, ''))::text AS format,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(a.dtsh_synced, false)::boolean AS dtsh_synced, a.dtsh_version,
       EXISTS (
           SELECT 1 FROM foghorn.artifact_nodes n
           WHERE n.artifact_hash = a.artifact_hash AND n.node_id = sqlc.arg(node_id)
             AND n.is_complete = true AND n.is_orphaned = false
       )::boolean AS node_has_media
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
WITH required AS (
    SELECT unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
           unnest(sqlc.arg(formats)::text[]) AS format,
           unnest(sqlc.arg(versions)::bigint[]) AS version
)
SELECT a.artifact_hash, a.tenant_id::text AS tenant_id, a.artifact_type::text AS artifact_type,
       r.format::text AS format, r.version::bigint AS required_version, a.dtsh_version,
       COALESCE(a.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(latest.status, '')::text AS job_status,
       COALESCE(latest.error_message, '')::text AS job_error
FROM foghorn.artifacts a
JOIN required r ON r.cluster_id = a.origin_cluster_id AND r.format = LOWER(a.format)
LEFT JOIN LATERAL (
    SELECT j.status, j.error_message
    FROM foghorn.processing_jobs j
    WHERE j.artifact_hash = a.artifact_hash AND j.tenant_id = a.tenant_id AND j.job_type = 'index'
    ORDER BY j.created_at DESC
    LIMIT 1
) latest ON true
WHERE a.artifact_type IN ('clip', 'vod')
  AND a.status = 'ready'
  AND a.sync_status = 'synced'
  AND a.federated_pointer = false
  AND a.durable_backend_local = true
  AND COALESCE(a.sync_object_key, '') <> ''
  AND COALESCE(a.internal_name, '') <> ''
  AND COALESCE(a.dtsh_version, -1) < r.version
  AND (NOT sqlc.arg(for_rebuild)::boolean OR (
      a.created_at < NOW() - sqlc.arg(min_age_seconds)::bigint * INTERVAL '1 second'
      AND NOT EXISTS (
          SELECT 1 FROM foghorn.processing_jobs j
          WHERE j.artifact_hash = a.artifact_hash AND j.tenant_id = a.tenant_id
            AND (j.status IN ('queued', 'dispatched', 'processing')
                 OR (j.job_type = 'index' AND j.source_params->>'index_version' = r.version::text
                     AND j.created_at > NOW() - sqlc.arg(retry_after_seconds)::bigint * INTERVAL '1 second'))
      )
      AND (
          SELECT COUNT(*) FROM foghorn.processing_jobs j
          WHERE j.artifact_hash = a.artifact_hash AND j.tenant_id = a.tenant_id
            AND j.job_type = 'index' AND j.status = 'failed'
            AND j.source_params->>'index_version' = r.version::text
      ) < sqlc.arg(max_failures)::bigint
  ))
ORDER BY a.created_at DESC, a.artifact_hash
LIMIT sqlc.arg(batch_limit);

-- name: CountMediaIndexes :many
-- How many stored assets of each format are current, outdated, unknown and
-- being rebuilt. The arrays are those of ListOutdatedMediaIndexes.
WITH required AS (
    SELECT unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
           unnest(sqlc.arg(formats)::text[]) AS format,
           unnest(sqlc.arg(versions)::bigint[]) AS version
)
SELECT r.format::text AS format,
       COUNT(*) FILTER (WHERE a.dtsh_version >= r.version)::bigint AS current_count,
       COUNT(*) FILTER (WHERE a.dtsh_version < r.version)::bigint AS outdated_count,
       COUNT(*) FILTER (WHERE a.dtsh_version IS NULL)::bigint AS unknown_count,
       COUNT(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM foghorn.processing_jobs j
           WHERE j.artifact_hash = a.artifact_hash AND j.tenant_id = a.tenant_id AND j.job_type = 'index'
             AND j.status IN ('queued', 'dispatched', 'processing')
       ))::bigint AS rebuilding_count
FROM foghorn.artifacts a
JOIN required r ON r.cluster_id = a.origin_cluster_id AND r.format = LOWER(a.format)
WHERE a.artifact_type IN ('clip', 'vod')
  AND a.status = 'ready'
  AND a.sync_status = 'synced'
  AND a.federated_pointer = false
  AND a.durable_backend_local = true
  AND COALESCE(a.sync_object_key, '') <> ''
  AND COALESCE(a.internal_name, '') <> ''
GROUP BY r.format
ORDER BY r.format;
