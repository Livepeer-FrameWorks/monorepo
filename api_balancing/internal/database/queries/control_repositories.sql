-- name: ListActiveClips :many
SELECT a.artifact_hash, ''::text AS tenant_id, COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(n.node_id, '')::text AS node_id, a.status, COALESCE(n.file_path, '')::text AS file_path,
       COALESCE(a.size_bytes, 0)::bigint AS size_bytes, COALESCE(a.storage_location, 'pending')::text AS storage_location
FROM foghorn.artifacts a
LEFT JOIN foghorn.artifact_nodes n ON a.artifact_hash = n.artifact_hash AND n.is_orphaned = false
WHERE a.artifact_type = 'clip' AND a.status != 'deleted';

-- name: ResolveClipInternalNameByRequestID :one
SELECT COALESCE(stream_internal_name, '')::text
FROM foghorn.artifacts
WHERE request_id = $1 AND artifact_type = 'clip';

-- name: ClipNeedsDtshSync :one
-- Only a ready clip this cell froze under a persisted sync_object_key can take an incremental
-- .dtsh sync; the sidecar key derives from that descriptor. A federated pointer has none.
SELECT EXISTS (
    SELECT 1 FROM foghorn.artifacts
    WHERE artifact_hash = $1
      AND artifact_type = 'clip'
      AND status = 'ready'
      AND sync_status = 'synced'
      AND COALESCE(sync_object_key, '') <> ''
      AND COALESCE(dtsh_synced, false) = false
);

-- name: ListAllDVR :many
SELECT a.artifact_hash, ''::text AS tenant_id, COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(n.node_id, '')::text AS node_id, COALESCE(n.base_url, '')::text AS base_url, a.status,
       COALESCE(a.duration_seconds, 0)::bigint AS duration_seconds, COALESCE(a.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(a.manifest_path, '')::text AS manifest_path
FROM foghorn.artifacts a
LEFT JOIN foghorn.artifact_nodes n ON a.artifact_hash = n.artifact_hash AND n.is_orphaned = false
WHERE a.artifact_type = 'dvr';

-- name: ResolveDVRInternalNameByHash :one
SELECT COALESCE(stream_internal_name, '')::text
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: LockDVRProgressArtifact :one
SELECT status,
       tenant_id::text AS tenant_id,
       COALESCE(stream_id::text, '')::text AS stream_id,
       COALESCE(stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(dvr_start_dispatch->>'node_id', '')::text AS dispatch_node,
       COALESCE(dvr_start_dispatch->>'source_runtime_name', '')::text AS source_runtime_name,
       COALESCE(dvr_start_dispatch->>'state', '')::text AS dispatch_state
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr'
FOR UPDATE;

-- name: RecordDVRProgress :exec
UPDATE foghorn.artifacts
SET status = CASE WHEN status IN ('requested', 'starting') THEN 'recording' ELSE status END,
    dvr_start_dispatch = CASE WHEN dvr_start_dispatch->>'state' = 'source_handoff_pending'
      THEN jsonb_set(dvr_start_dispatch - 'previous_source_runtime_name', '{state}', '"pending"'::jsonb)
      ELSE dvr_start_dispatch END,
    size_bytes = GREATEST(COALESCE(size_bytes, 0), sqlc.arg(size_bytes)::bigint),
    updated_at = NOW()
WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: RecordDVRStartTime :exec
UPDATE foghorn.artifacts
SET started_at = to_timestamp(sqlc.arg(started_at_unix)::bigint), updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND artifact_type = 'dvr'
  AND dvr_start_dispatch->>'node_id' = sqlc.arg(node_id)::text
  AND started_at IS NULL
  AND status IN ('requested', 'starting', 'recording', 'stopping', 'finalizing', 'completed', 'completed_partial');

-- name: RecordDVRCompletion :exec
UPDATE foghorn.artifacts
SET status = sqlc.arg(status)::text,
    ended_at = NOW(),
    duration_seconds = sqlc.arg(duration_seconds)::bigint,
    size_bytes = sqlc.arg(size_bytes)::bigint,
    manifest_path = sqlc.arg(manifest_path)::text,
    error_message = NULLIF(sqlc.arg(error_message)::text, ''),
    updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND artifact_type = 'dvr'
  AND status IN ('requested', 'starting', 'recording', 'finalizing');

-- name: ListAllNodes :many
SELECT node_id, COALESCE(base_url, '')::text AS base_url,
       COALESCE(outputs, '{}'::jsonb) AS outputs,
       COALESCE(last_updated, 'epoch'::timestamp) AS last_updated
FROM foghorn.node_outputs;

-- name: DeleteNodeOutputs :exec
DELETE FROM foghorn.node_outputs WHERE node_id = sqlc.arg(node_id);

-- name: ListNodeMaintenance :many
SELECT node_id, mode, set_at, COALESCE(set_by, '')::text AS set_by
FROM foghorn.node_maintenance;

-- name: UpsertNodeOutputs :exec
INSERT INTO foghorn.node_outputs (node_id, base_url, outputs, last_updated)
VALUES (sqlc.arg(node_id), NULLIF(sqlc.arg(base_url)::text, ''), COALESCE(sqlc.arg(outputs)::jsonb, '{}'::jsonb), NOW())
ON CONFLICT (node_id) DO UPDATE SET
    base_url = NULLIF(EXCLUDED.base_url, ''),
    outputs = COALESCE(EXCLUDED.outputs, '{}'::jsonb),
    last_updated = NOW();

-- name: UpsertNodeLifecycles :exec
INSERT INTO foghorn.node_lifecycle (node_id, lifecycle, last_updated)
SELECT (sqlc.arg(node_ids)::text[])[i], (sqlc.arg(lifecycles)::text[])[i]::jsonb, NOW()
FROM generate_subscripts(sqlc.arg(node_ids)::text[], 1) AS g(i)
ON CONFLICT (node_id) DO UPDATE SET
    lifecycle = EXCLUDED.lifecycle,
    last_updated = NOW();

-- name: UpsertNodeComponents :exec
INSERT INTO foghorn.node_components (node_id, component, current_version, last_reported_at)
SELECT (sqlc.arg(node_ids)::text[])[i], (sqlc.arg(components)::text[])[i],
       NULLIF((sqlc.arg(versions)::text[])[i], ''), NOW()
FROM generate_subscripts(sqlc.arg(node_ids)::text[], 1) AS g(i)
ON CONFLICT (node_id, component) DO UPDATE SET
    current_version = EXCLUDED.current_version,
    last_reported_at = NOW();

-- name: UpsertNodeMaintenance :exec
INSERT INTO foghorn.node_maintenance (node_id, mode, set_at, set_by)
VALUES (sqlc.arg(node_id), sqlc.arg(mode), NOW(), NULLIF(sqlc.arg(set_by)::text, ''))
ON CONFLICT (node_id) DO UPDATE SET
    mode = EXCLUDED.mode,
    set_at = NOW(),
    set_by = EXCLUDED.set_by;

-- name: AdvanceNodeArtifactReportWatermark :one
INSERT INTO foghorn.node_artifact_report_watermark AS w (node_id, connection_fence, seq)
VALUES ($1, $2, $3)
ON CONFLICT (node_id) DO UPDATE SET connection_fence = EXCLUDED.connection_fence, seq = EXCLUDED.seq
WHERE (w.connection_fence, w.seq) < (EXCLUDED.connection_fence, EXCLUDED.seq)
RETURNING connection_fence;

-- name: AdvanceNodeArtifactReportWatermarkForRefresh :one
-- A presence refresh re-asserts the latest written snapshot, so it may carry the
-- stored (fence, seq) itself; only an older pair is stale.
INSERT INTO foghorn.node_artifact_report_watermark AS w (node_id, connection_fence, seq)
VALUES ($1, $2, $3)
ON CONFLICT (node_id) DO UPDATE SET connection_fence = EXCLUDED.connection_fence, seq = EXCLUDED.seq
WHERE (w.connection_fence, w.seq) <= (EXCLUDED.connection_fence, EXCLUDED.seq)
RETURNING connection_fence;

-- name: AllocateNodeControlFence :one
INSERT INTO foghorn.node_control_fence_counter (node_id, value)
VALUES (sqlc.arg(node_id), 4503599627370497)
ON CONFLICT (node_id) DO UPDATE
SET value = foghorn.node_control_fence_counter.value + 1
RETURNING value;

-- name: UpdateArtifactReportMetadata :exec
UPDATE foghorn.artifacts SET
    stream_internal_name = COALESCE(stream_internal_name, sqlc.arg(stream_internal_name)::text),
    access_count = GREATEST(COALESCE(access_count, 0), sqlc.arg(access_count)::bigint),
    last_accessed_at = CASE
        WHEN sqlc.arg(last_accessed)::bigint = 0 THEN last_accessed_at
        WHEN last_accessed_at IS NULL THEN to_timestamp(sqlc.arg(last_accessed)::bigint)
        ELSE GREATEST(last_accessed_at, to_timestamp(sqlc.arg(last_accessed)::bigint))
    END,
    updated_at = NOW()
WHERE artifact_hash = $1
  -- A node still holding a deleted artifact keeps reporting it until its
  -- delete completes. The orphan cleanup re-drives that delete once updated_at
  -- is old enough, so a report must not keep it fresh.
  AND status <> 'deleted';

-- name: LockArtifactPlacementParent :one
SELECT artifact_hash FROM foghorn.artifacts WHERE artifact_hash = $1 FOR UPDATE;

-- name: LockArtifactPlacementParentForReport :one
-- KEY SHARE conflicts with the FOR UPDATE that node-copy deletion, origin
-- registration and cache-fill take, so a report cannot insert a copy those
-- writers are removing or emitting; reports from different nodes holding the
-- same artifact do not block each other or plain artifact updates.
SELECT artifact_hash FROM foghorn.artifacts WHERE artifact_hash = $1 FOR KEY SHARE;

-- name: RaiseArtifactReportStats :exec
-- Raises report-carried access statistics in one statement, touching only
-- rows whose values grow, and locks them in artifact_hash order so two nodes
-- raising the same artifacts cannot deadlock. It runs outside the placement
-- transaction and does not bump updated_at.
WITH r AS (
    SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
           unnest(sqlc.arg(stream_internal_names)::text[]) AS stream_internal_name,
           unnest(sqlc.arg(access_counts)::bigint[]) AS access_count,
           unnest(sqlc.arg(last_accessed)::bigint[]) AS last_accessed
), grow AS (
    SELECT cur.artifact_hash
    FROM foghorn.artifacts AS cur
    JOIN r ON r.artifact_hash = cur.artifact_hash
    WHERE cur.status <> 'deleted'
      AND (
        cur.stream_internal_name IS NULL
        OR COALESCE(cur.access_count, 0) < r.access_count
        OR (r.last_accessed > 0 AND (cur.last_accessed_at IS NULL OR cur.last_accessed_at < to_timestamp(r.last_accessed)))
      )
), locked AS (
    SELECT l.artifact_hash
    FROM foghorn.artifacts AS l
    WHERE l.artifact_hash IN (SELECT grow.artifact_hash FROM grow)
    ORDER BY l.artifact_hash
    FOR NO KEY UPDATE
)
UPDATE foghorn.artifacts AS a SET
    stream_internal_name = COALESCE(a.stream_internal_name, r.stream_internal_name),
    access_count = GREATEST(COALESCE(a.access_count, 0), r.access_count),
    last_accessed_at = CASE
        WHEN r.last_accessed = 0 THEN a.last_accessed_at
        WHEN a.last_accessed_at IS NULL THEN to_timestamp(r.last_accessed)
        ELSE GREATEST(a.last_accessed_at, to_timestamp(r.last_accessed))
    END
FROM r, locked
WHERE a.artifact_hash = locked.artifact_hash
  AND r.artifact_hash = locked.artifact_hash
  AND a.status <> 'deleted';

-- name: TouchReportedInProgressArtifacts :exec
-- A node still reporting an artifact that is not yet ready keeps its
-- updated_at fresh, as the DVR start, DVR finalization and VOD completion
-- recovery sweeps expect; ready and deleted artifacts are never touched.
-- Rows are locked in artifact_hash order so concurrent nodes cannot deadlock.
WITH locked AS (
    SELECT l.artifact_hash
    FROM foghorn.artifacts AS l
    WHERE l.artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
      AND l.status NOT IN ('ready', 'deleted')
    ORDER BY l.artifact_hash
    FOR NO KEY UPDATE
)
UPDATE foghorn.artifacts AS a SET updated_at = NOW()
FROM locked
WHERE a.artifact_hash = locked.artifact_hash;

-- name: ListArtifactsNeedingDtshSync :many
-- The batched form of ClipNeedsDtshSync and VODNeedsDtshSync for one node's
-- reported .dtsh-bearing artifacts.
SELECT artifact_hash, artifact_type::text AS artifact_type
FROM foghorn.artifacts
WHERE artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
  AND artifact_type IN ('clip', 'vod')
  AND status = 'ready'
  AND sync_status = 'synced'
  AND COALESCE(sync_object_key, '') <> ''
  AND COALESCE(dtsh_synced, false) = false;

-- name: RefreshUnchangedReportedArtifactNodes :many
-- The set-based part of a whole inventory write: refreshes, in one statement,
-- every reported copy that already exists and that the per-copy upsert would
-- only refresh. It matches a present copy with the reported path and size
-- whose role and completeness the report would not change (origin wins,
-- completeness is sticky) and that no newer node-clock deletion fences. The
-- caller writes every other reported copy through the per-copy transition
-- path, which emits GAINED/UPDATED and applies the deletion guard.
UPDATE foghorn.artifact_nodes AS an SET
    last_seen_at = NOW(),
    inventory_reported_at_ms = GREATEST(an.inventory_reported_at_ms, sqlc.arg(reported_at_ms)::bigint),
    access_count = GREATEST(COALESCE(an.access_count, 0), r.access_count),
    last_accessed = CASE
        WHEN r.last_accessed = 0 THEN an.last_accessed
        WHEN an.last_accessed IS NULL THEN to_timestamp(r.last_accessed)
        ELSE GREATEST(an.last_accessed, to_timestamp(r.last_accessed))
    END
FROM (SELECT unnest(sqlc.arg(artifact_hashes)::text[]) AS artifact_hash,
             unnest(sqlc.arg(file_paths)::text[]) AS file_path,
             unnest(sqlc.arg(size_bytes)::bigint[]) AS size_bytes,
             unnest(sqlc.arg(roles)::text[]) AS role,
             unnest(sqlc.arg(completes)::boolean[]) AS is_complete,
             unnest(sqlc.arg(access_counts)::bigint[]) AS access_count,
             unnest(sqlc.arg(last_accessed)::bigint[]) AS last_accessed) AS r
WHERE an.node_id = sqlc.arg(node_id)
  AND an.artifact_hash = r.artifact_hash
  AND an.is_orphaned = false
  AND an.file_path = r.file_path
  AND an.size_bytes = r.size_bytes
  AND (an.role = 'origin' OR an.role = r.role)
  AND (an.role = 'origin' OR an.is_complete OR NOT r.is_complete)
  AND (
    sqlc.arg(reported_at_ms)::bigint <= 0
    OR NOT EXISTS (
      SELECT 1
      FROM foghorn.artifact_node_deletion_watermark deletion
      WHERE deletion.artifact_hash = an.artifact_hash
        AND deletion.node_id = an.node_id
        AND deletion.deleted_at_ms >= sqlc.arg(reported_at_ms)::bigint
    )
  )
RETURNING an.artifact_hash;

-- name: RefreshReportedArtifactNodePresence :execrows
-- Refreshes presence for copies an unchanged inventory snapshot still
-- asserts. It never inserts or restores a row and honors the node-clock
-- deletion watermark, so a copy deleted or orphaned since the last full write
-- is absent from the count and the caller falls back to the full write.
UPDATE foghorn.artifact_nodes AS an SET
    last_seen_at = NOW(),
    inventory_reported_at_ms = GREATEST(an.inventory_reported_at_ms, sqlc.arg(reported_at_ms)::bigint)
WHERE an.node_id = sqlc.arg(node_id)
  AND an.artifact_hash = ANY(sqlc.arg(artifact_hashes)::text[])
  AND an.is_orphaned = false
  AND (
    sqlc.arg(reported_at_ms)::bigint <= 0
    OR NOT EXISTS (
      SELECT 1
      FROM foghorn.artifact_node_deletion_watermark deletion
      WHERE deletion.artifact_hash = an.artifact_hash
        AND deletion.node_id = an.node_id
        AND deletion.deleted_at_ms >= sqlc.arg(reported_at_ms)::bigint
    )
  );

-- name: LockArtifactNodeState :one
SELECT role, is_orphaned, is_complete
FROM foghorn.artifact_nodes
WHERE artifact_hash = $1 AND node_id = $2
FOR UPDATE;

-- name: GetArtifactNodeDeletionWatermark :one
SELECT deleted_at_ms
FROM foghorn.artifact_node_deletion_watermark
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND node_id = sqlc.arg(node_id);

-- name: UpsertReportedArtifactNode :one
INSERT INTO foghorn.artifact_nodes
    (artifact_hash, node_id, file_path, size_bytes, segment_count, segment_bytes, access_count, last_accessed, last_seen_at, inventory_reported_at_ms, is_orphaned, cached_at, role, is_complete)
SELECT sqlc.arg(artifact_hash), sqlc.arg(node_id), sqlc.arg(file_path)::text, sqlc.arg(size_bytes)::bigint,
       sqlc.arg(segment_count)::bigint, sqlc.arg(segment_bytes)::bigint, sqlc.arg(access_count)::bigint,
       CASE WHEN sqlc.arg(last_accessed)::bigint > 0 THEN to_timestamp(sqlc.arg(last_accessed)::bigint) ELSE NULL END,
       NOW(), sqlc.arg(reported_at_ms)::bigint, false,
       COALESCE((SELECT cached_at FROM foghorn.artifact_nodes WHERE artifact_hash = sqlc.arg(artifact_hash)::varchar AND node_id = sqlc.arg(node_id)::varchar), NOW()),
       sqlc.arg(role), sqlc.arg(is_complete)
WHERE EXISTS (SELECT 1 FROM foghorn.artifacts WHERE artifact_hash = sqlc.arg(artifact_hash))
  AND (
    sqlc.arg(reported_at_ms)::bigint <= 0
    OR NOT EXISTS (
      SELECT 1
      FROM foghorn.artifact_node_deletion_watermark deletion
      WHERE deletion.artifact_hash = sqlc.arg(artifact_hash)
        AND deletion.node_id = sqlc.arg(node_id)
        AND deletion.deleted_at_ms >= sqlc.arg(reported_at_ms)::bigint
    )
  )
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    file_path = EXCLUDED.file_path,
    size_bytes = EXCLUDED.size_bytes,
    -- segment_count/segment_bytes stay as stored: inventory reports carry no DVR
    -- segment progress, which RefreshDVRArtifactNodeProgress owns.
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
RETURNING role, is_complete;

-- name: OrphanStaleReportedArtifactNodes :many
UPDATE foghorn.artifact_nodes
SET is_orphaned = true
WHERE node_id = $1
  AND last_seen_at < NOW() - INTERVAL '10 minutes'
  AND is_orphaned = false
RETURNING artifact_hash, role;

-- name: GetArtifactPlacementTenant :one
SELECT tenant_id::text FROM foghorn.artifacts WHERE artifact_hash = $1;

-- name: AllocateArtifactNodeCopyVersion :one
INSERT INTO foghorn.artifact_node_copy_version_counter (artifact_hash, node_id, value)
VALUES (sqlc.arg(artifact_hash), sqlc.arg(node_id), 4503599627370497)
ON CONFLICT (artifact_hash, node_id) DO UPDATE
SET value = foghorn.artifact_node_copy_version_counter.value + 1
RETURNING value;

-- name: SetArtifactNodeLastEmittedVersion :exec
UPDATE foghorn.artifact_nodes
SET last_emitted_version = $1
WHERE artifact_hash = $2 AND node_id = $3;

-- name: GetArtifactSyncInfo :one
SELECT artifact_hash, artifact_type, COALESCE(status, 'requested')::text AS status,
       COALESCE(sync_status, 'pending')::text AS sync_status, s3_url, last_sync_attempt, sync_error
FROM foghorn.artifacts
WHERE artifact_hash = $1;

-- name: ListArtifactCachedNodes :many
SELECT node_id, cached_at
FROM foghorn.artifact_nodes
WHERE artifact_hash = $1 AND is_orphaned = false;

-- name: MarkArtifactSynced :exec
UPDATE foghorn.artifacts
SET sync_status = 'synced',
    s3_url = COALESCE(NULLIF(sqlc.arg(s3_url)::text, ''), s3_url),
    last_sync_attempt = NOW(),
    sync_error = NULL
WHERE artifact_hash = $1;

-- name: SetArtifactSyncStatus :exec
UPDATE foghorn.artifacts
SET sync_status = sqlc.arg(sync_status)::text,
    s3_url = COALESCE(NULLIF(sqlc.arg(s3_url)::text, ''), s3_url),
    last_sync_attempt = NOW(),
    sync_error = NULL
WHERE artifact_hash = $1;

-- name: UpsertCachedArtifactNode :one
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, last_seen_at, inventory_reported_at_ms, is_orphaned, cached_at, role, is_complete)
VALUES (sqlc.arg(artifact_hash), sqlc.arg(node_id), NULLIF(sqlc.arg(file_path)::text, ''),
        NULLIF(sqlc.arg(size_bytes)::bigint, 0), NOW(), sqlc.arg(reported_at_ms)::bigint, false, NOW(), 'cache', true)
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    file_path = COALESCE(NULLIF(EXCLUDED.file_path, ''), foghorn.artifact_nodes.file_path),
    size_bytes = COALESCE(EXCLUDED.size_bytes, foghorn.artifact_nodes.size_bytes),
    last_seen_at = NOW(),
    inventory_reported_at_ms = GREATEST(
        foghorn.artifact_nodes.inventory_reported_at_ms,
        EXCLUDED.inventory_reported_at_ms
    ),
    is_orphaned = false,
    is_complete = CASE WHEN foghorn.artifact_nodes.role = 'origin' THEN foghorn.artifact_nodes.is_complete ELSE true END,
    cached_at = COALESCE(foghorn.artifact_nodes.cached_at, NOW())
RETURNING size_bytes;

-- name: LockDVRRecordingOrigin :one
SELECT role, is_complete, is_orphaned
FROM foghorn.artifact_nodes
WHERE artifact_hash = $1 AND node_id = $2
FOR UPDATE;

-- name: UpsertDVRRecordingOrigin :one
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, base_url, cached_at, last_seen_at, is_orphaned, role, is_complete)
VALUES (sqlc.arg(artifact_hash), sqlc.arg(node_id), sqlc.arg(base_url)::text, NOW(), NOW(), false, 'origin', false)
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    base_url = EXCLUDED.base_url,
    last_seen_at = NOW(),
    is_orphaned = false,
    cached_at = COALESCE(foghorn.artifact_nodes.cached_at, NOW()),
    role = 'origin'
RETURNING is_complete;

-- name: UpsertOriginArtifactNode :one
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, last_seen_at, is_orphaned, cached_at, role, is_complete)
VALUES (sqlc.arg(artifact_hash), sqlc.arg(node_id), NULLIF(sqlc.arg(file_path)::text, ''),
        NULLIF(sqlc.arg(size_bytes)::bigint, 0), NOW(), false, NOW(), 'origin', sqlc.arg(is_complete))
ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
    file_path = COALESCE(NULLIF(EXCLUDED.file_path, ''), foghorn.artifact_nodes.file_path),
    size_bytes = COALESCE(EXCLUDED.size_bytes, foghorn.artifact_nodes.size_bytes),
    last_seen_at = NOW(),
    is_orphaned = false,
    role = 'origin',
    is_complete = CASE WHEN EXCLUDED.is_complete THEN true ELSE foghorn.artifact_nodes.is_complete END
RETURNING is_complete;

-- name: ListOriginNodes :many
SELECT node_id FROM foghorn.artifact_nodes
WHERE artifact_hash = $1
  AND role = 'origin'
  AND is_complete = true
  AND is_orphaned = false
ORDER BY last_seen_at DESC;

-- name: GetArtifactCachedAt :one
SELECT COALESCE(MIN(cached_at), to_timestamp(0))::timestamptz AS cached_at FROM foghorn.artifact_nodes
WHERE artifact_hash = $1 AND is_orphaned = false;

-- name: IsArtifactSynced :one
SELECT EXISTS (
    SELECT 1 FROM foghorn.artifacts
    WHERE artifact_hash = $1 AND sync_status = 'synced'
);

-- name: ListAllNodeArtifacts :many
SELECT an.node_id, an.artifact_hash, COALESCE(a.artifact_type, 'clip')::text AS artifact_type,
       COALESCE(a.stream_internal_name, '')::text AS stream_internal_name,
       COALESCE(an.file_path, '')::text AS file_path, COALESCE(an.size_bytes, 0)::bigint AS size_bytes,
       COALESCE(EXTRACT(EPOCH FROM a.created_at)::bigint, 0)::bigint AS created_at,
       COALESCE(an.access_count, 0)::bigint AS access_count,
       COALESCE(EXTRACT(EPOCH FROM an.last_accessed), 0)::bigint AS last_accessed
FROM foghorn.artifact_nodes an
JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash
WHERE an.is_orphaned = false
  AND a.status != 'deleted'
ORDER BY an.node_id;

-- name: ListUnemittedArtifactNodeKeys :many
SELECT artifact_hash, node_id FROM foghorn.artifact_nodes
WHERE is_orphaned = false AND last_emitted_version = 0
ORDER BY artifact_hash, node_id
LIMIT $1;

-- name: OrphanGloballyStaleArtifactNodes :many
WITH stale AS (
    SELECT artifact_hash, node_id FROM foghorn.artifact_nodes
    WHERE is_orphaned = false AND last_seen_at < NOW() - INTERVAL '15 minutes'
    ORDER BY last_seen_at
    LIMIT 500
    FOR UPDATE SKIP LOCKED
)
UPDATE foghorn.artifact_nodes an SET is_orphaned = true
FROM stale
WHERE an.artifact_hash = stale.artifact_hash AND an.node_id = stale.node_id
  AND an.is_orphaned = false
  AND an.last_seen_at < NOW() - INTERVAL '15 minutes'
RETURNING an.artifact_hash, an.node_id, an.role;

-- name: LockUnemittedArtifactNode :one
SELECT an.role, an.is_complete, COALESCE(an.size_bytes, 0)::bigint AS size_bytes,
       an.last_emitted_version, a.tenant_id::text AS tenant_id
FROM foghorn.artifact_nodes an
JOIN foghorn.artifacts a ON a.artifact_hash = an.artifact_hash
WHERE an.artifact_hash = $1 AND an.node_id = $2 AND an.is_orphaned = false
FOR UPDATE OF an SKIP LOCKED;

-- name: LockArtifactNodeRole :one
SELECT role FROM foghorn.artifact_nodes
WHERE artifact_hash = $1 AND node_id = $2
FOR UPDATE;

-- name: DeleteArtifactNode :exec
DELETE FROM foghorn.artifact_nodes WHERE artifact_hash = $1 AND node_id = $2;

-- name: DeleteArtifactNodeIfNotNewer :one
WITH deletion_watermark AS (
  INSERT INTO foghorn.artifact_node_deletion_watermark AS watermark
      (artifact_hash, node_id, deleted_at_ms, updated_at)
  SELECT sqlc.arg(artifact_hash)::varchar, sqlc.arg(node_id)::varchar, GREATEST(sqlc.arg(deleted_at_ms)::bigint, 0), NOW()
  WHERE EXISTS (
    SELECT 1 FROM foghorn.artifacts WHERE artifact_hash = sqlc.arg(artifact_hash)::varchar
  )
  ON CONFLICT (artifact_hash, node_id) DO UPDATE SET
      deleted_at_ms = GREATEST(watermark.deleted_at_ms, EXCLUDED.deleted_at_ms),
      updated_at = CASE
        WHEN EXCLUDED.deleted_at_ms > watermark.deleted_at_ms THEN NOW()
        ELSE watermark.updated_at
      END
  RETURNING deleted_at_ms
)
DELETE FROM foghorn.artifact_nodes placement
USING deletion_watermark
WHERE placement.artifact_hash = sqlc.arg(artifact_hash)::varchar
  AND placement.node_id = sqlc.arg(node_id)::varchar
  AND (
    sqlc.arg(deleted_at_ms)::bigint <= 0
    OR placement.inventory_reported_at_ms <= 0
    OR placement.inventory_reported_at_ms <= sqlc.arg(deleted_at_ms)::bigint
  )
RETURNING placement.role;

-- name: OrphanNodeArtifacts :many
UPDATE foghorn.artifact_nodes
SET is_orphaned = true, last_seen_at = NOW()
WHERE node_id = $1 AND is_orphaned = false
  AND NOT (role = 'origin' AND is_complete = false)
RETURNING artifact_hash, role;

-- name: VODNeedsDtshSync :one
-- An uploaded VOD reads sync_status='synced' from its source upload while the edge still
-- processes it, and that output's .dtsh is uploaded by the freeze that follows readiness. Only
-- a ready VOD this cell froze under a persisted sync_object_key can take an incremental .dtsh
-- sync; a federated pointer has no descriptor.
SELECT EXISTS (
    SELECT 1 FROM foghorn.artifacts
    WHERE artifact_hash = $1
      AND artifact_type = 'vod'
      AND status = 'ready'
      AND sync_status = 'synced'
      AND COALESCE(sync_object_key, '') <> ''
      AND COALESCE(dtsh_synced, false) = false
);
-- name: IsDVRRecordingSource :one
SELECT EXISTS (
    SELECT 1 FROM foghorn.artifacts a
    JOIN foghorn.artifact_nodes n ON n.artifact_hash = a.artifact_hash
    WHERE a.tenant_id = sqlc.arg(tenant_id) AND a.internal_name = sqlc.arg(internal_name)
    AND a.artifact_type = 'dvr' AND a.status = 'recording'
    AND n.node_id = sqlc.arg(node_id) AND NOT n.is_orphaned
    AND NOT EXISTS (
        SELECT 1 FROM foghorn.artifact_nodes other
        WHERE other.artifact_hash = a.artifact_hash
        AND other.node_id <> n.node_id AND NOT other.is_orphaned
    )
);
