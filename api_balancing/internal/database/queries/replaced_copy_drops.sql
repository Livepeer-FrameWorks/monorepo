-- name: RecordReplacedCopyDropTold :exec
-- A request to drop a previous version of an artifact went to the node. A
-- request for the same current version counts one more telling; a request
-- for another current version starts over.
INSERT INTO foghorn.replaced_copy_drops (
    artifact_hash, node_id, tenant_id, current_size_bytes, request_id, outcome, tell_count, told_at
)
SELECT a.artifact_hash, sqlc.arg(node_id)::text, a.tenant_id, sqlc.arg(current_size_bytes)::bigint,
       sqlc.arg(request_id)::text, 'told', 1, NOW()
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash)::text
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    request_id = EXCLUDED.request_id,
    outcome = 'told',
    reason = '',
    tell_count = CASE WHEN foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
                      THEN foghorn.replaced_copy_drops.tell_count + 1 ELSE 1 END,
    held_size_bytes = CASE WHEN foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
                           THEN foghorn.replaced_copy_drops.held_size_bytes ELSE 0 END,
    relay_cache_bytes = CASE WHEN foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
                             THEN foghorn.replaced_copy_drops.relay_cache_bytes ELSE 0 END,
    current_size_bytes = EXCLUDED.current_size_bytes,
    told_at = NOW(),
    answered_at = NULL;

-- name: RecordReplacedCopyDropAnswer :execrows
-- The node's answer to a drop request, or its report of a previous version it
-- found and dropped itself. An answer about another current version than the
-- recorded one is out of date and changes nothing.
INSERT INTO foghorn.replaced_copy_drops (
    artifact_hash, node_id, tenant_id, current_size_bytes, request_id, outcome, reason,
    held_size_bytes, relay_cache_bytes, tell_count, told_at, answered_at
)
SELECT a.artifact_hash, sqlc.arg(node_id)::text, a.tenant_id, sqlc.arg(current_size_bytes)::bigint,
       sqlc.arg(request_id)::text, sqlc.arg(outcome)::text, sqlc.arg(reason)::text,
       sqlc.arg(held_size_bytes)::bigint, sqlc.arg(relay_cache_bytes)::bigint, 0, NOW(), NOW()
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash)::text
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    outcome = EXCLUDED.outcome,
    reason = EXCLUDED.reason,
    held_size_bytes = EXCLUDED.held_size_bytes,
    relay_cache_bytes = EXCLUDED.relay_cache_bytes,
    answered_at = NOW()
WHERE foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes;

-- name: ListReplacedCopyDropsToRetell :many
-- The drop requests of the given nodes that were refused or not answered and
-- whose version is still the artifact's current one, once their backoff (one
-- minute per telling, at most ten) has passed.
SELECT d.artifact_hash::text AS artifact_hash, d.node_id::text AS node_id,
       d.current_size_bytes::bigint AS current_size_bytes, d.outcome::text AS outcome, d.tell_count::int AS tell_count
FROM foghorn.replaced_copy_drops d
JOIN foghorn.artifacts a ON a.artifact_hash = d.artifact_hash
WHERE d.node_id = ANY(sqlc.arg(node_ids)::text[])
  AND d.outcome IN ('told', 'refused')
  AND a.status = 'ready'
  AND a.size_bytes = d.current_size_bytes
  AND d.told_at < NOW() - make_interval(secs => sqlc.arg(base_backoff_seconds)::int * LEAST(GREATEST(d.tell_count, 1), 10))
ORDER BY d.told_at
LIMIT sqlc.arg(row_limit)::int;

-- name: ListInspectedReplacedCopyDrops :many
SELECT d.node_id::text AS node_id, d.current_size_bytes::bigint AS current_size_bytes, d.outcome::text AS outcome,
       d.reason::text AS reason, d.tell_count::int AS tell_count, d.told_at, d.answered_at,
       d.held_size_bytes::bigint AS held_size_bytes, d.relay_cache_bytes::bigint AS relay_cache_bytes
FROM foghorn.replaced_copy_drops d
WHERE d.tenant_id = sqlc.arg(tenant_id)::uuid
  AND d.artifact_hash = sqlc.arg(artifact_hash)::text
ORDER BY d.node_id;

-- name: DeleteNodeRelayCaches :exec
DELETE FROM foghorn.node_relay_caches WHERE node_id = sqlc.arg(node_id)::text;

-- name: InsertNodeRelayCaches :exec
INSERT INTO foghorn.node_relay_caches (node_id, artifact_hash, asset_type, total_size_bytes, cached_bytes, reported_at)
SELECT sqlc.arg(node_id)::text, r.artifact_hash, r.asset_type, r.total_size_bytes, r.cached_bytes, NOW()
FROM (
    SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
           unnest(sqlc.arg(asset_types)::text[]) AS asset_type,
           unnest(sqlc.arg(total_sizes)::bigint[]) AS total_size_bytes,
           unnest(sqlc.arg(cached_sizes)::bigint[]) AS cached_bytes
) AS r
ON CONFLICT (node_id, artifact_hash, asset_type) DO UPDATE SET
    total_size_bytes = EXCLUDED.total_size_bytes,
    cached_bytes = EXCLUDED.cached_bytes,
    reported_at = EXCLUDED.reported_at;

-- name: ListRelayCacheHolderNodes :many
-- The nodes whose last report names a relay block cache of the VOD.
SELECT DISTINCT node_id::text AS node_id
FROM foghorn.node_relay_caches
WHERE artifact_hash = sqlc.arg(artifact_hash)::text AND asset_type = 'vod';

-- name: ListSupersededRelayCaches :many
-- The VOD block caches a node reports whose object is not of the size of the
-- artifact's current version. A chapter that is being finalized again still
-- serves its current version and names no cache.
SELECT r.artifact_hash::text AS artifact_hash, a.size_bytes::bigint AS current_size_bytes
FROM (
    SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
           unnest(sqlc.arg(total_sizes)::bigint[]) AS total_size_bytes
) AS r
JOIN foghorn.artifacts a ON a.artifact_hash = r.artifact_hash
LEFT JOIN foghorn.dvr_chapters c ON c.playback_artifact_hash = a.artifact_hash
WHERE a.artifact_type = 'vod'
  AND a.status = 'ready'
  AND a.federated_pointer = false
  AND a.size_bytes > 0
  AND r.total_size_bytes > 0
  AND r.total_size_bytes <> a.size_bytes
  AND (c.chapter_id IS NULL OR c.state IN ('finalized', 'frozen', 'reclaimed'));

-- name: ListInspectedRelayCaches :many
SELECT r.node_id::text AS node_id, r.total_size_bytes::bigint AS total_size_bytes,
       r.cached_bytes::bigint AS cached_bytes, r.reported_at
FROM foghorn.node_relay_caches r
JOIN foghorn.artifacts a ON a.artifact_hash = r.artifact_hash
WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid
  AND r.artifact_hash = sqlc.arg(artifact_hash)::text
  AND r.asset_type = 'vod'
ORDER BY r.node_id;
