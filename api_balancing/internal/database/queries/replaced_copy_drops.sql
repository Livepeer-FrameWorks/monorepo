-- name: RecordReplacedCopyDropTold :exec
-- A request to drop a previous version of an artifact went to the node, or
-- could not reach it and is sent again once the node is connected. A request
-- for the same current version counts one more telling; a request for another
-- current version starts over.
INSERT INTO foghorn.replaced_copy_drops (
    artifact_hash, node_id, tenant_id, current_size_bytes, current_object_version, request_id, outcome, tell_count, told_at
)
SELECT a.artifact_hash, sqlc.arg(node_id)::text, a.tenant_id, sqlc.arg(current_size_bytes)::bigint,
       sqlc.arg(current_object_version)::text, sqlc.arg(request_id)::text, 'told', 1, NOW()
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash)::text
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    request_id = EXCLUDED.request_id,
    outcome = 'told',
    reason = '',
    tell_count = CASE WHEN foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
                       AND foghorn.replaced_copy_drops.current_object_version = EXCLUDED.current_object_version
                      THEN foghorn.replaced_copy_drops.tell_count + 1 ELSE 1 END,
    held_size_bytes = CASE WHEN foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
                            AND foghorn.replaced_copy_drops.current_object_version = EXCLUDED.current_object_version
                           THEN foghorn.replaced_copy_drops.held_size_bytes ELSE 0 END,
    relay_cache_bytes = CASE WHEN foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
                              AND foghorn.replaced_copy_drops.current_object_version = EXCLUDED.current_object_version
                             THEN foghorn.replaced_copy_drops.relay_cache_bytes ELSE 0 END,
    current_size_bytes = EXCLUDED.current_size_bytes,
    current_object_version = EXCLUDED.current_object_version,
    told_at = NOW(),
    answered_at = NULL
-- A telling that names no stored object does not replace an open one of the
-- same size that names it: that drop also removes same-size copies.
WHERE NOT (EXCLUDED.current_object_version = ''
           AND foghorn.replaced_copy_drops.current_object_version <> ''
           AND foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
           AND foghorn.replaced_copy_drops.outcome IN ('told', 'refused'));

-- name: RetellReplacedCopyDrop :execrows
-- A retell of an open drop counts one more telling, only while the row still
-- names the version the retell listed: a newer replace recorded since is left
-- alone, and the retell sends nothing.
UPDATE foghorn.replaced_copy_drops
SET request_id = sqlc.arg(request_id)::text, outcome = 'told', reason = '',
    tell_count = tell_count + 1, told_at = NOW(), answered_at = NULL
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND node_id = sqlc.arg(node_id)::text
  AND current_size_bytes = sqlc.arg(current_size_bytes)::bigint
  AND current_object_version = sqlc.arg(current_object_version)::text
  AND outcome IN ('told', 'refused');

-- name: RecordReplacedCopyDropAnswer :execrows
-- The node's answer to a drop request, or its report of a previous version it
-- found and dropped itself. An answer about another current version than the
-- recorded one is out of date and changes nothing.
INSERT INTO foghorn.replaced_copy_drops (
    artifact_hash, node_id, tenant_id, current_size_bytes, current_object_version, request_id, outcome, reason,
    held_size_bytes, relay_cache_bytes, tell_count, told_at, answered_at
)
SELECT a.artifact_hash, sqlc.arg(node_id)::text, a.tenant_id, sqlc.arg(current_size_bytes)::bigint,
       sqlc.arg(current_object_version)::text, sqlc.arg(request_id)::text, sqlc.arg(outcome)::text, sqlc.arg(reason)::text,
       sqlc.arg(held_size_bytes)::bigint, sqlc.arg(relay_cache_bytes)::bigint, 0, NOW(), NOW()
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash)::text
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    outcome = EXCLUDED.outcome,
    reason = EXCLUDED.reason,
    held_size_bytes = EXCLUDED.held_size_bytes,
    relay_cache_bytes = EXCLUDED.relay_cache_bytes,
    answered_at = NOW()
WHERE foghorn.replaced_copy_drops.current_size_bytes = EXCLUDED.current_size_bytes
  AND foghorn.replaced_copy_drops.current_object_version = EXCLUDED.current_object_version;

-- name: ListReplacedCopyDropsToRetell :many
-- The drop requests of the given nodes that were refused or not answered and
-- whose size is still the artifact's current one, once their backoff (one
-- minute per telling, at most ten) has passed. A later replace of the same
-- size overwrites the row with its own object version, so a row always names
-- the newest version told.
SELECT d.artifact_hash::text AS artifact_hash, d.node_id::text AS node_id,
       d.current_size_bytes::bigint AS current_size_bytes, d.current_object_version::text AS current_object_version,
       d.outcome::text AS outcome, d.tell_count::int AS tell_count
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
-- serves its current version and names no cache. open_object_version is the
-- stored object an unanswered drop to this node names for the current
-- version, which the drop told for the cache keeps.
SELECT r.artifact_hash::text AS artifact_hash, a.size_bytes::bigint AS current_size_bytes,
       COALESCE(d.current_object_version, '')::text AS open_object_version
FROM (
    SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
           unnest(sqlc.arg(total_sizes)::bigint[]) AS total_size_bytes
) AS r
JOIN foghorn.artifacts a ON a.artifact_hash = r.artifact_hash
LEFT JOIN foghorn.dvr_chapters c ON c.playback_artifact_hash = a.artifact_hash
LEFT JOIN foghorn.replaced_copy_drops d
       ON d.artifact_hash = a.artifact_hash AND d.node_id = sqlc.arg(node_id)::text
      AND d.outcome IN ('told', 'refused') AND d.current_size_bytes = a.size_bytes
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

-- name: RecordReplacedVersionPeerNotice :execrows
-- This origin cell is about to tell a peer cell of a replaced version. A
-- notice of the same version counts one more telling; a newer version starts
-- over and an answer to an older one no longer settles the row.
INSERT INTO foghorn.replaced_version_peer_notices (
    artifact_hash, peer_cluster_id, tenant_id, current_size_bytes, current_object_version, outcome, tell_count, told_at
)
SELECT a.artifact_hash, sqlc.arg(peer_cluster_id)::text, a.tenant_id, sqlc.arg(current_size_bytes)::bigint,
       sqlc.arg(current_object_version)::text, 'pending', 1, NOW()
FROM foghorn.artifacts a
WHERE a.artifact_hash = sqlc.arg(artifact_hash)::text
  AND a.tenant_id = sqlc.arg(tenant_id)::uuid
ON CONFLICT (artifact_hash, peer_cluster_id) DO UPDATE SET
    outcome = 'pending',
    last_error = '',
    tell_count = CASE WHEN foghorn.replaced_version_peer_notices.current_size_bytes = EXCLUDED.current_size_bytes
                       AND foghorn.replaced_version_peer_notices.current_object_version = EXCLUDED.current_object_version
                      THEN foghorn.replaced_version_peer_notices.tell_count + 1 ELSE 1 END,
    current_size_bytes = EXCLUDED.current_size_bytes,
    current_object_version = EXCLUDED.current_object_version,
    told_at = NOW(),
    answered_at = NULL
-- A notice that names no stored object (a chapter finalized again, before
-- its new object is stored) does not replace one of the same size that names
-- it; nothing is then sent.
WHERE NOT (EXCLUDED.current_object_version = ''
           AND foghorn.replaced_version_peer_notices.current_object_version <> ''
           AND foghorn.replaced_version_peer_notices.current_size_bytes = EXCLUDED.current_size_bytes);

-- name: RetellReplacedVersionPeerNotice :execrows
-- A retell of a pending notice counts one more telling, only while the row
-- still names the version the retell listed: a newer notice recorded since is
-- left alone, and the retell sends nothing.
UPDATE foghorn.replaced_version_peer_notices
SET tell_count = tell_count + 1, told_at = NOW(), last_error = '', answered_at = NULL
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND peer_cluster_id = sqlc.arg(peer_cluster_id)::text
  AND current_size_bytes = sqlc.arg(current_size_bytes)::bigint
  AND current_object_version = sqlc.arg(current_object_version)::text
  AND outcome = 'pending';

-- name: RecordReplacedVersionPeerAnswer :execrows
-- The peer answered the notice of this version, or failed to (last_error set,
-- still pending). An answer about another version than the recorded one
-- changes nothing.
UPDATE foghorn.replaced_version_peer_notices
SET outcome = CASE WHEN sqlc.arg(last_error)::text = '' THEN 'answered' ELSE 'pending' END,
    last_error = sqlc.arg(last_error)::text,
    answered_at = CASE WHEN sqlc.arg(last_error)::text = '' THEN NOW() ELSE NULL END
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND peer_cluster_id = sqlc.arg(peer_cluster_id)::text
  AND current_size_bytes = sqlc.arg(current_size_bytes)::bigint
  AND current_object_version = sqlc.arg(current_object_version)::text;

-- name: ListReplacedVersionPeerNoticesToRetell :many
-- The pending notices whose version is still the artifact's current one, once
-- their backoff (one minute per telling, at most ten) has passed.
SELECT n.artifact_hash::text AS artifact_hash, n.peer_cluster_id::text AS peer_cluster_id,
       n.tenant_id::text AS tenant_id, n.current_size_bytes::bigint AS current_size_bytes,
       n.current_object_version::text AS current_object_version, n.tell_count::int AS tell_count
FROM foghorn.replaced_version_peer_notices n
JOIN foghorn.artifacts a ON a.artifact_hash = n.artifact_hash
WHERE n.outcome = 'pending'
  AND a.status = 'ready'
  AND a.size_bytes = n.current_size_bytes
  AND n.told_at < NOW() - make_interval(secs => sqlc.arg(base_backoff_seconds)::int * LEAST(GREATEST(n.tell_count, 1), 10))
ORDER BY n.told_at
LIMIT sqlc.arg(row_limit)::int;

-- name: SetFederatedPointerCurrentSize :exec
-- A peer cell's pointer takes the size its origin cell answers after a
-- replace there, so this cell's drop ledger retells at the current size.
UPDATE foghorn.artifacts
SET size_bytes = sqlc.arg(size_bytes)::bigint
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND federated_pointer = true
  AND status <> 'deleted';

-- name: RecordReplacedVersionFanout :exec
-- A version of the artifact's media became current and replaced the previous
-- one: this cell's nodes (except keep_node_id, whose copy is the new version)
-- and the peer cells are still to be told. A newer replace takes the row over.
INSERT INTO foghorn.replaced_version_fanouts (
    artifact_hash, tenant_id, keep_node_id, current_size_bytes, current_object_version, state, nodes_told, last_error, updated_at
)
VALUES (sqlc.arg(artifact_hash)::text, sqlc.arg(tenant_id)::uuid, sqlc.arg(keep_node_id)::text,
        sqlc.arg(current_size_bytes)::bigint, sqlc.arg(current_object_version)::text, sqlc.arg(state)::text, false, '', NOW())
ON CONFLICT (artifact_hash) DO UPDATE SET
    tenant_id = EXCLUDED.tenant_id,
    keep_node_id = EXCLUDED.keep_node_id,
    current_size_bytes = EXCLUDED.current_size_bytes,
    current_object_version = EXCLUDED.current_object_version,
    state = EXCLUDED.state,
    nodes_told = false,
    last_error = '',
    updated_at = NOW();

-- name: ResolveReplacedVersionKey :execrows
-- The new object of a chapter finalized again is stored: its version is known
-- now, and the fan-out of it can run with the stored size.
UPDATE foghorn.replaced_version_fanouts
SET state = 'pending', current_object_version = sqlc.arg(current_object_version)::text,
    current_size_bytes = sqlc.arg(current_size_bytes)::bigint, nodes_told = false, last_error = '', updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND state = 'awaiting_key';

-- name: ListReplacedVersionKeysStored :many
-- The chapters finalized again whose new object is stored since: re-finalizing
-- set the artifact's sync back to pending in the transaction that recorded the
-- fan-out, so a synced artifact holds the new object, at the size storage
-- reported for it.
SELECT f.artifact_hash::text AS artifact_hash, a.size_bytes::bigint AS current_size_bytes,
       COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '')::text AS media_key
FROM foghorn.replaced_version_fanouts f
JOIN foghorn.artifacts a ON a.artifact_hash = f.artifact_hash
WHERE f.state = 'awaiting_key'
  AND a.status = 'ready'
  AND a.sync_status = 'synced'
  AND a.size_bytes > 0
  AND COALESCE(NULLIF(a.active_object_key, ''), a.sync_object_key, '') <> ''
ORDER BY f.updated_at
LIMIT sqlc.arg(row_limit)::int;

-- name: ListReplacedVersionFanouts :many
-- The fan-outs still to run: new ones at once, one that could not finish
-- after the backoff.
SELECT artifact_hash::text AS artifact_hash, tenant_id::text AS tenant_id, keep_node_id::text AS keep_node_id,
       current_size_bytes::bigint AS current_size_bytes, current_object_version::text AS current_object_version,
       nodes_told
FROM foghorn.replaced_version_fanouts
WHERE state = 'pending'
  AND (last_error = '' OR updated_at < NOW() - make_interval(secs => sqlc.arg(backoff_seconds)::int))
ORDER BY updated_at
LIMIT sqlc.arg(row_limit)::int;

-- name: SettleReplacedVersionFanout :exec
-- Records how far the fan-out of this version got: done, or still pending with
-- the reason. A newer replace that took the row over is left alone.
UPDATE foghorn.replaced_version_fanouts
SET state = CASE WHEN sqlc.arg(last_error)::text = '' THEN 'done' ELSE 'pending' END,
    nodes_told = sqlc.arg(nodes_told)::boolean,
    last_error = sqlc.arg(last_error)::text,
    updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND state = 'pending'
  AND current_size_bytes = sqlc.arg(current_size_bytes)::bigint
  AND current_object_version = sqlc.arg(current_object_version)::text;

-- name: ListReplacedCopyDropNodesForVersion :many
-- The nodes already told to drop the previous version for this current
-- version, whatever they answered: a pass that tells the cell again leaves
-- them to the ledger, so a node that dropped and fetched the current media is
-- not told to drop it again.
SELECT node_id::text AS node_id
FROM foghorn.replaced_copy_drops
WHERE artifact_hash = sqlc.arg(artifact_hash)::text
  AND current_size_bytes = sqlc.arg(current_size_bytes)::bigint
  AND current_object_version = sqlc.arg(current_object_version)::text;
