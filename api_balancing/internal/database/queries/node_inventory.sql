-- Set-based statements of a node inventory write. Each takes every copy of the
-- write at once, so the write's round trips do not grow with the inventory.

-- name: LockArtifactPlacementParentsForReport :many
-- KEY SHARE conflicts with the FOR UPDATE that node-copy deletion, origin
-- registration and cache-fill take, so a report cannot insert a copy those
-- writers are removing or emitting; reports from different nodes holding the
-- same artifact do not block each other or plain artifact updates.
SELECT artifact_hash, tenant_id::text AS tenant_id
FROM foghorn.artifacts
WHERE artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
ORDER BY artifact_hash
FOR KEY SHARE;

-- name: ListArtifactNodeDeletionsSince :many
-- The node's copies whose newest node-clock deletion is not older than the
-- report. Read after the parent locks, which a deletion needs to commit.
SELECT artifact_hash
FROM foghorn.artifact_node_deletion_watermark
WHERE node_id = sqlc.arg(node_id)
  AND artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
  AND deleted_at_ms >= sqlc.arg(reported_at_ms)::bigint;

-- name: LockArtifactNodeStates :many
SELECT artifact_hash, role, COALESCE(is_orphaned, false)::boolean AS is_orphaned, is_complete
FROM foghorn.artifact_nodes
WHERE node_id = sqlc.arg(node_id)
  AND artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
ORDER BY artifact_hash
FOR UPDATE;

-- name: UpsertReportedArtifactNodes :many
-- Each artifact may appear once. A copy without an artifact row, or with a
-- node-clock deletion not older than the report, is not written or returned.
INSERT INTO foghorn.artifact_nodes
    (artifact_hash, node_id, file_path, size_bytes, segment_count, segment_bytes, access_count, last_accessed, last_seen_at, inventory_reported_at_ms, is_orphaned, cached_at, role, is_complete)
SELECT r.artifact_hash, sqlc.arg(node_id)::text, r.file_path, r.size_bytes, 0, 0, r.access_count,
       CASE WHEN r.last_accessed > 0 THEN to_timestamp(r.last_accessed) ELSE NULL END,
       NOW(), sqlc.arg(reported_at_ms)::bigint, false, NOW(), r.role, r.is_complete
FROM (SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
             unnest(sqlc.arg(file_paths)::text[]) AS file_path,
             unnest(sqlc.arg(size_bytes)::bigint[]) AS size_bytes,
             unnest(sqlc.arg(roles)::text[]) AS role,
             unnest(sqlc.arg(completes)::boolean[]) AS is_complete,
             unnest(sqlc.arg(access_counts)::bigint[]) AS access_count,
             unnest(sqlc.arg(last_accessed)::bigint[]) AS last_accessed) AS r
WHERE EXISTS (SELECT 1 FROM foghorn.artifacts a WHERE a.artifact_hash = r.artifact_hash)
  AND (
    sqlc.arg(reported_at_ms)::bigint <= 0
    OR NOT EXISTS (
      SELECT 1
      FROM foghorn.artifact_node_deletion_watermark deletion
      WHERE deletion.artifact_hash = r.artifact_hash
        AND deletion.node_id = sqlc.arg(node_id)::text
        AND deletion.deleted_at_ms >= sqlc.arg(reported_at_ms)::bigint
    )
  )
ORDER BY r.artifact_hash
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    file_path = EXCLUDED.file_path,
    size_bytes = EXCLUDED.size_bytes,
    -- segment_count/segment_bytes stay as stored: inventory reports carry no DVR
    -- segment progress, which RefreshDVRArtifactNodeProgress owns. cached_at also
    -- stays as stored, the copy's first arrival.
    access_count = GREATEST(COALESCE(foghorn.artifact_nodes.access_count, 0), EXCLUDED.access_count),
    last_accessed = CASE
        WHEN EXCLUDED.last_accessed IS NULL THEN foghorn.artifact_nodes.last_accessed
        WHEN foghorn.artifact_nodes.last_accessed IS NULL THEN EXCLUDED.last_accessed
        ELSE GREATEST(foghorn.artifact_nodes.last_accessed, EXCLUDED.last_accessed)
    END,
    last_seen_at = NOW(),
    inventory_reported_at_ms = GREATEST(
        foghorn.artifact_nodes.inventory_reported_at_ms,
        EXCLUDED.inventory_reported_at_ms
    ),
    is_orphaned = false,
    role = CASE WHEN foghorn.artifact_nodes.role = 'origin' THEN 'origin' ELSE EXCLUDED.role END,
    is_complete = CASE WHEN foghorn.artifact_nodes.role = 'origin' THEN foghorn.artifact_nodes.is_complete
        ELSE (foghorn.artifact_nodes.is_complete OR EXCLUDED.is_complete) END
RETURNING artifact_hash, role, is_complete;

-- name: ListArtifactPlacementTenants :many
SELECT artifact_hash, tenant_id::text AS tenant_id
FROM foghorn.artifacts
WHERE artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[]);

-- name: AllocateArtifactNodeCopyVersions :many
-- Each (artifact, node) pair may appear once.
INSERT INTO foghorn.artifact_node_copy_version_counter (artifact_hash, node_id, value)
SELECT p.artifact_hash, p.node_id, 4503599627370497
FROM (SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id) AS p
ORDER BY p.artifact_hash, p.node_id
ON CONFLICT (artifact_hash, node_id) DO UPDATE
SET value = foghorn.artifact_node_copy_version_counter.value + 1
RETURNING artifact_hash, node_id, value AS version;

-- name: SetArtifactNodeLastEmittedVersions :exec
UPDATE foghorn.artifact_nodes AS an
SET last_emitted_version = v.version
FROM (SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(versions)::bigint[]) AS version) AS v
WHERE an.artifact_hash = v.artifact_hash AND an.node_id = v.node_id;

-- name: EnqueueArtifactEventsWithIDs :exec
-- The legacy rows of transitions that also publish domain events, each under
-- its domain event's ID.
INSERT INTO foghorn.artifact_event_outbox
    (id, event_kind, tenant_id, stream_id, artifact_id, payload)
SELECT e.id::uuid, sqlc.arg(event_kind)::text, e.tenant_id::uuid, '', e.artifact_id, e.payload::jsonb
FROM (SELECT unnest(sqlc.arg(ids)::text[]) AS id,
             unnest(sqlc.arg(tenant_ids)::text[]) AS tenant_id,
             unnest(sqlc.arg(artifact_ids)::text[]) AS artifact_id,
             unnest(sqlc.arg(payloads)::text[]) AS payload) AS e;

-- name: LockUnemittedArtifactNodes :many
-- Present copies no event has announced yet, in key order. Rows another
-- transaction holds are skipped; the next pass picks them up.
SELECT an.artifact_hash, an.node_id, an.role, an.is_complete,
       COALESCE(an.size_bytes, 0)::bigint AS size_bytes, a.tenant_id::text AS tenant_id
FROM foghorn.artifact_nodes an
JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash
WHERE an.is_orphaned = false AND an.last_emitted_version = 0
ORDER BY an.artifact_hash, an.node_id
LIMIT sqlc.arg(row_limit)::int
FOR UPDATE OF an SKIP LOCKED;
