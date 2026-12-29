-- name: GetIndexJobArtifact :one
-- The published asset of a node's own completed index job, with the size and
-- catalog duration (0 when unknown) of its stored media, the media key the job
-- was queued for ("" for a job queued without one) and the current media key.
SELECT a.artifact_hash, a.artifact_type::text AS artifact_type, COALESCE(a.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(a.duration_ms, 0)::bigint AS duration_ms,
       COALESCE(j.source_params->>'index_media_key', '')::text AS job_media_key,
       COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '')::text AS media_key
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
-- the stored media is a previous version of it; a copy of unknown size is
-- neither, and its index is stored only through an index job.
SELECT a.tenant_id::text AS tenant_id, a.artifact_type::text AS artifact_type,
       COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '')::text AS media_key,
       COALESCE(a.size_bytes, 0)::bigint AS size_bytes,
       LOWER(COALESCE(a.format, ''))::text AS format,
       COALESCE(a.origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(a.dtsh_synced, false)::boolean AS dtsh_synced, a.dtsh_version,
       EXISTS (
           SELECT 1 FROM foghorn.artifact_nodes n
           WHERE n.artifact_hash = a.artifact_hash AND n.node_id = sqlc.arg(node_id)
             AND n.is_complete = true AND n.is_orphaned = false
             AND n.size_bytes = a.size_bytes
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
           COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '') AS media_key,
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
       c.media_key::text AS media_key,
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
-- Stored media with an index in this cell's storage, in hash order after a
-- cursor, across tenants. With only_unverified it lists only indexes not yet
-- read against their current index key, media key and catalog duration
-- (verified_for, the stamp RecordStoredIndexVerification stores).
SELECT artifact_hash, tenant_id::text AS tenant_id, artifact_type::text AS artifact_type, active_dtsh_key,
       COALESCE(duration_ms, 0)::bigint AS duration_ms, COALESCE(size_bytes, 0)::bigint AS size_bytes,
       LOWER(COALESCE(format, ''))::text AS format, COALESCE(dtsh_version, 0)::bigint AS dtsh_version,
       COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')::text AS media_key,
       COALESCE(dtsh_media_key, '')::text AS index_media_key,
       dtsh_repair_attempts, dtsh_repair_after,
       CONCAT_WS('|', active_dtsh_key, COALESCE(NULLIF(active_object_key, ''), sync_object_key, ''), COALESCE(duration_ms, 0)::text)::text AS verified_for
FROM foghorn.artifacts
WHERE artifact_type IN ('vod', 'clip') AND status = 'ready' AND sync_status = 'synced'
  AND COALESCE(dtsh_synced, false) AND COALESCE(active_dtsh_key, '') <> ''
  AND durable_backend_local = true AND artifact_hash > sqlc.arg(after_hash)::text
  AND (NOT sqlc.arg(only_unverified)::boolean
       OR dtsh_verified_for IS DISTINCT FROM CONCAT_WS('|', active_dtsh_key, COALESCE(NULLIF(active_object_key, ''), sync_object_key, ''), COALESCE(duration_ms, 0)::text))
ORDER BY artifact_hash
LIMIT sqlc.arg(batch_limit)::int;

-- name: RecordStoredIndexVerification :execrows
-- Stores what reading the stored index found, for the index, media and
-- duration it was read against (verified_for). An index that describes its
-- media clears the problem and the repair attempts.
UPDATE foghorn.artifacts
SET dtsh_verified_for = sqlc.arg(verified_for)::text,
    dtsh_problem_kind = NULLIF(sqlc.arg(problem_kind)::text, ''),
    dtsh_problem = NULLIF(sqlc.arg(problem)::text, ''),
    dtsh_repair_attempts = CASE WHEN sqlc.arg(problem_kind)::text = '' THEN 0 ELSE dtsh_repair_attempts END,
    dtsh_repair_after = CASE WHEN sqlc.arg(problem_kind)::text = '' THEN NULL ELSE dtsh_repair_after END
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id::text = sqlc.arg(tenant_id)
  AND active_dtsh_key = sqlc.arg(index_key)::text;

-- name: ClaimStoredIndexRepair :execrows
-- Retires a stored index found not to describe its media and counts the
-- rebuild queued for it: the index stops being served and counts as missing,
-- so the rebuild's upload is stored whatever its version. Only the index that
-- was read is retired, only below the attempt limit, and only once the
-- previous rebuild's backoff has passed.
UPDATE foghorn.artifacts
SET dtsh_synced = false, dtsh_version = NULL,
    dtsh_repair_attempts = dtsh_repair_attempts + 1,
    dtsh_repair_after = NOW() + sqlc.arg(backoff_seconds)::bigint * INTERVAL '1 second',
    updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND tenant_id::text = sqlc.arg(tenant_id)
  AND artifact_type IN ('clip', 'vod') AND status = 'ready' AND sync_status = 'synced'
  AND COALESCE(dtsh_synced, false) AND active_dtsh_key = sqlc.arg(index_key)::text
  AND COALESCE(NULLIF(active_object_key, ''), sync_object_key, '') = sqlc.arg(media_key)::text
  AND dtsh_repair_attempts < sqlc.arg(max_attempts)::int
  AND (dtsh_repair_after IS NULL OR dtsh_repair_after <= NOW());

-- name: CountStoredIndexProblems :one
-- Stored indexes found not to describe their media: those whose rebuild is
-- still allowed, and those past the attempt limit, which stay reported.
SELECT COUNT(*) FILTER (WHERE dtsh_repair_attempts < sqlc.arg(max_attempts)::int)::bigint AS repairable,
       COUNT(*) FILTER (WHERE dtsh_repair_attempts >= sqlc.arg(max_attempts)::int)::bigint AS unrepairable
FROM foghorn.artifacts
WHERE artifact_type IN ('vod', 'clip') AND status = 'ready' AND dtsh_problem_kind IS NOT NULL;

-- name: ListStoredIndexProblems :many
-- The stored indexes of one tenant, or of every tenant, that do not describe
-- their media: found by the verifier, or bound to another media key than the
-- current one. A retired index whose rebuild has not been stored yet is
-- listed with its last finding.
SELECT artifact_hash, tenant_id::text AS tenant_id, artifact_type::text AS artifact_type,
       COALESCE(dtsh_problem_kind, 'identity')::text AS problem_kind,
       COALESCE(dtsh_problem, 'stored index describes media ' || dtsh_media_key || ', the current media is ' ||
                COALESCE(NULLIF(active_object_key, ''), sync_object_key, ''))::text AS problem,
       COALESCE(active_dtsh_key, '')::text AS index_key,
       COALESCE(dtsh_media_key, '')::text AS index_media_key,
       COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')::text AS media_key,
       COALESCE(dtsh_synced, false)::boolean AS index_served,
       dtsh_repair_attempts, dtsh_repair_after
FROM foghorn.artifacts
WHERE artifact_type IN ('vod', 'clip') AND status = 'ready' AND durable_backend_local = true
  AND (sqlc.arg(tenant_id)::text = '' OR tenant_id::text = sqlc.arg(tenant_id)::text)
  AND (dtsh_problem_kind IS NOT NULL
       OR (COALESCE(dtsh_synced, false) AND COALESCE(dtsh_media_key, '') <> ''
           AND dtsh_media_key <> COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')))
ORDER BY artifact_hash
LIMIT sqlc.arg(batch_limit)::int;

-- name: CountUnverifiedStoredIndexes :one
-- Served stored indexes not yet read against their current index key, media
-- key and catalog duration, and those stored without a media identity.
SELECT COUNT(*) FILTER (WHERE dtsh_verified_for IS DISTINCT FROM CONCAT_WS('|', active_dtsh_key, COALESCE(NULLIF(active_object_key, ''), sync_object_key, ''), COALESCE(duration_ms, 0)::text))::bigint AS unverified,
       COUNT(*) FILTER (WHERE dtsh_media_key IS NULL)::bigint AS unbound
FROM foghorn.artifacts
WHERE artifact_type IN ('vod', 'clip') AND status = 'ready' AND sync_status = 'synced'
  AND COALESCE(dtsh_synced, false) AND COALESCE(active_dtsh_key, '') <> '' AND durable_backend_local = true
  AND (sqlc.arg(tenant_id)::text = '' OR tenant_id::text = sqlc.arg(tenant_id)::text);

-- name: ListStoredIndexRepairsDue :many
-- Served stored indexes the verifier found not to describe their media, for
-- the index, media and duration they still have, whose rebuild may be queued
-- now: below the attempt limit and past the previous rebuild's backoff.
SELECT artifact_hash, tenant_id::text AS tenant_id, artifact_type::text AS artifact_type,
       LOWER(COALESCE(format, ''))::text AS format, COALESCE(origin_cluster_id, '')::text AS origin_cluster_id,
       COALESCE(active_dtsh_key, '')::text AS index_key,
       COALESCE(NULLIF(active_object_key, ''), sync_object_key, '')::text AS media_key,
       COALESCE(size_bytes, 0)::bigint AS size_bytes,
       COALESCE(dtsh_problem_kind, '')::text AS problem_kind, COALESCE(dtsh_problem, '')::text AS problem,
       dtsh_repair_attempts
FROM foghorn.artifacts
WHERE artifact_type IN ('vod', 'clip') AND status = 'ready' AND sync_status = 'synced'
  AND COALESCE(dtsh_synced, false) AND durable_backend_local = true AND dtsh_problem_kind IS NOT NULL
  AND dtsh_verified_for = CONCAT_WS('|', active_dtsh_key, COALESCE(NULLIF(active_object_key, ''), sync_object_key, ''), COALESCE(duration_ms, 0)::text)
  AND dtsh_repair_attempts < sqlc.arg(max_attempts)::int
  AND (dtsh_repair_after IS NULL OR dtsh_repair_after <= NOW())
ORDER BY dtsh_repair_after NULLS FIRST, artifact_hash
LIMIT sqlc.arg(batch_limit)::int;
