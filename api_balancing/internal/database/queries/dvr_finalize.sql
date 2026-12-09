-- name: LockDVRFinalizationPrior :one
-- Locks the recording and reads what the finalization claim replaces. Before
-- finalization the only lifecycle event that advances a recording's revision
-- is recording.started, so revision > 0 means capture was confirmed and
-- published. previous_source_runtime_name is present only while a handoff to
-- source_runtime_name has not been acknowledged by the writer's progress.
SELECT COALESCE(status, '')::text AS status, revision,
       COALESCE(stream_id::text, '')::text AS stream_id,
       COALESCE(dvr_start_dispatch->>'source_runtime_name', '')::text AS source_runtime_name,
       COALESCE(dvr_start_dispatch->>'previous_source_runtime_name', '')::text AS previous_source_runtime_name,
       COALESCE(dvr_start_dispatch->>'state', '')::text AS dispatch_state
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr'
FOR UPDATE;

-- name: ClaimDVRFinalization :one
UPDATE foghorn.artifacts
SET status = 'finalizing', updated_at = NOW(), ended_at = COALESCE(ended_at, NOW())
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr'
  AND (status IN ('requested', 'starting', 'recording', 'stopping')
       OR (status = 'finalizing' AND updated_at < NOW() - (sqlc.arg(stale_seconds)::double precision * INTERVAL '1 second')))
RETURNING status, tenant_id::text AS tenant_id,
          COALESCE(FLOOR(EXTRACT(EPOCH FROM ended_at) * 1000), 0)::bigint AS ended_at_ms;

-- name: ReclaimRepairableFailedDVR :one
-- Moves a recording that failed for having no uploaded segment back to
-- 'finalizing' once its ledger holds a stored segment again, so finalization
-- can settle it from the ledger. The status guard is the fence: concurrent
-- callers serialize on the row and only the first sees 'failed'. An
-- outstanding stop obligation stays with the row and is reported so the
-- finalizer keeps it.
UPDATE foghorn.artifacts AS rec
SET status = 'finalizing', error_message = NULL, updated_at = NOW()
WHERE rec.artifact_hash = sqlc.arg(artifact_hash) AND rec.artifact_type = 'dvr'
  AND rec.tenant_id = sqlc.arg(tenant_id)::uuid
  AND rec.status = 'failed' AND rec.error_message = sqlc.arg(failure_reason)::text
  AND rec.ended_at IS NOT NULL
  AND (EXISTS (SELECT 1 FROM foghorn.dvr_segments s
               WHERE s.artifact_hash = rec.artifact_hash AND s.status = 'uploaded')
       OR EXISTS (SELECT 1 FROM foghorn.dvr_segments s
               WHERE s.artifact_hash = rec.artifact_hash AND s.status = 'deleted_local'))
RETURNING rec.tenant_id::text AS tenant_id,
          COALESCE(FLOOR(EXTRACT(EPOCH FROM rec.ended_at) * 1000), 0)::bigint AS ended_at_ms,
          COALESCE(rec.dvr_start_dispatch ? 'state', false)::boolean AS retain_stop_obligation;

-- name: RearmRepairedDVRChapters :one
-- Moves the source-missing chapters of a repaired recording that now own a
-- stored segment back to 'closed' so the finalize queue saves them, and moves
-- their already allocated playback artifacts from 'failed' back to
-- 'finalizing'.
-- finalize_attempts is kept, so a late result of an earlier attempt still
-- fails the attempt fence.
WITH rearmed AS (
    UPDATE foghorn.dvr_chapters c
    SET state = 'closed', last_failure_reason = NULL, finalize_node_id = NULL
    WHERE c.artifact_hash = sqlc.arg(artifact_hash) AND c.state = 'failed_source_missing'
      AND EXISTS (
          SELECT 1 FROM foghorn.artifacts a
          WHERE a.artifact_hash = c.artifact_hash AND a.artifact_type = 'dvr'
            AND a.tenant_id = sqlc.arg(tenant_id)::uuid
      )
      AND EXISTS (
          SELECT 1 FROM foghorn.dvr_segments s
          WHERE s.artifact_hash = c.artifact_hash
            AND s.media_start_ms >= c.start_ms AND s.media_start_ms < c.end_ms
            AND s.status IN ('uploaded', 'deleted_local')
      )
    RETURNING c.playback_artifact_hash
), revived AS (
    UPDATE foghorn.artifacts pa
    SET status = 'finalizing', error_message = NULL, updated_at = NOW()
    WHERE pa.artifact_hash IN (SELECT rearmed.playback_artifact_hash FROM rearmed WHERE rearmed.playback_artifact_hash IS NOT NULL)
      AND pa.origin_type = 'dvr_chapter' AND pa.status = 'failed'
      AND pa.tenant_id = sqlc.arg(tenant_id)::uuid
    RETURNING pa.artifact_hash
)
SELECT (SELECT COUNT(*) FROM rearmed)::bigint AS rearmed_chapters,
       (SELECT COUNT(*) FROM revived)::bigint AS revived_artifacts;

-- name: RecordDVRSourceHandoffInterrupted :exec
UPDATE foghorn.artifacts
SET error_message = 'recording_source_handoff_interrupted'
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND artifact_type = 'dvr' AND status IN ('requested','starting','recording','stopping');

-- name: CompleteDVRFinalization :execrows
-- Settles the parent's durable state from the segment counts: any uploaded
-- segment makes the recording 'synced' in this cell's S3 under the DVR prefix
-- (s3_url); none leaves it 'lost_local'.
UPDATE foghorn.artifacts
SET status = sqlc.arg(final_status)::text,
    sync_status = CASE WHEN sqlc.arg(uploaded_segments)::int > 0 THEN 'synced' ELSE 'lost_local' END,
    storage_location = CASE WHEN sqlc.arg(uploaded_segments)::int > 0 THEN 's3' ELSE storage_location END,
    s3_url = CASE WHEN sqlc.arg(uploaded_segments)::int > 0 THEN COALESCE(NULLIF(sqlc.arg(s3_url)::text, ''), s3_url) ELSE s3_url END,
    storage_cluster_id = CASE WHEN sqlc.arg(uploaded_segments)::int > 0
        THEN COALESCE(storage_cluster_id, NULLIF(sqlc.arg(storage_cluster_id)::text, '')) ELSE storage_cluster_id END,
    backend_id = CASE WHEN sqlc.arg(uploaded_segments)::int > 0
        THEN COALESCE(backend_id, NULLIF(sqlc.arg(backend_id)::text, '')) ELSE backend_id END,
    durable_backend_local = durable_backend_local OR sqlc.arg(uploaded_segments)::int > 0,
    size_bytes = COALESCE(NULLIF(sqlc.arg(size_bytes)::bigint, 0), size_bytes),
    -- The recorded media span, not the writer's lifetime: the recording push outlives the
    -- publisher for Mist's resume window, so the reported wall-clock duration runs long.
    duration_seconds = COALESCE(
        (SELECT round((max(s.media_end_ms) - min(s.media_start_ms)) / 1000.0)::int
           FROM foghorn.dvr_segments s WHERE s.artifact_hash = sqlc.arg(artifact_hash)),
        NULLIF(sqlc.arg(duration_seconds)::bigint, 0)::int, duration_seconds),
    retention_until = sqlc.narg(retention_until), updated_at = NOW(),
    ended_at = COALESCE(ended_at, sqlc.arg(ended_at)),
    dvr_start_dispatch = CASE
        WHEN sqlc.arg(retain_stop_obligation)::boolean THEN dvr_start_dispatch
        WHEN COALESCE(dvr_start_dispatch->>'node_id', '') <> ''
            THEN jsonb_build_object('node_id', dvr_start_dispatch->>'node_id', 'source_runtime_name', dvr_start_dispatch->>'source_runtime_name')
        ELSE NULL END
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr'
  AND status = 'finalizing' AND tenant_id::text = sqlc.arg(tenant_id);

-- name: GetDVRLifecycleContext :one
SELECT COALESCE(tenant_id::text, '')::text AS tenant_id,
       COALESCE(user_id::text, '')::text AS user_id,
       COALESCE(stream_id::text, '')::text AS stream_id,
       stream_internal_name, retention_until, started_at
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: CountDVRFinalSegments :one
SELECT COUNT(*) FILTER (WHERE status IN ('uploaded', 'deleted_local'))::integer AS uploaded_count,
       COUNT(*) FILTER (WHERE status = 'lost_local')::integer AS lost_count
FROM foghorn.dvr_segments
WHERE artifact_hash = $1;

-- name: GetDVRRetentionDays :one
SELECT dvr_retention_days FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: FailDVRFinalization :execrows
UPDATE foghorn.artifacts
SET status = 'failed', error_message = sqlc.arg(error_message)::text,
    retention_until = sqlc.narg(retention_until), updated_at = NOW(),
    ended_at = COALESCE(ended_at, sqlc.arg(ended_at)),
    dvr_start_dispatch = CASE
        WHEN sqlc.arg(retain_stop_obligation)::boolean THEN dvr_start_dispatch
        WHEN COALESCE(dvr_start_dispatch->>'node_id', '') <> ''
            THEN jsonb_build_object('node_id', dvr_start_dispatch->>'node_id', 'source_runtime_name', dvr_start_dispatch->>'source_runtime_name')
        ELSE NULL END
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr'
  AND status = 'finalizing' AND tenant_id::text = sqlc.arg(tenant_id);

-- name: GetDVRRetentionUntil :one
SELECT retention_until FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: ClearDVRStopObligation :exec
UPDATE foghorn.artifacts
SET dvr_start_dispatch = CASE
        WHEN COALESCE(dvr_start_dispatch->>'node_id', '') <> ''
            THEN jsonb_build_object('node_id', dvr_start_dispatch->>'node_id', 'source_runtime_name', dvr_start_dispatch->>'source_runtime_name')
        ELSE NULL END,
    updated_at = NOW()
WHERE artifact_hash = $1 AND tenant_id::text = $2 AND artifact_type = 'dvr'
  AND dvr_start_dispatch ? 'state'
  AND status NOT IN ('requested', 'starting', 'recording', 'stopping', 'finalizing');

-- name: GetDVROwnerTenant :one
SELECT tenant_id::text FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: GetDVRReportAuthorization :one
SELECT status, COALESCE(dvr_start_dispatch->>'node_id', '')::text AS dispatch_node
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr' AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: LockDVRDispatchOwner :one
SELECT COALESCE(dvr_start_dispatch->>'node_id', '')::text AS dispatch_node
FROM foghorn.artifacts
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr' AND tenant_id = sqlc.arg(tenant_id)::uuid
FOR UPDATE;

-- name: GetUniqueDVRRecordingOrigin :one
SELECT CASE WHEN COUNT(*) = 1 THEN MAX(an.node_id) ELSE '' END::text
FROM foghorn.artifact_nodes an
WHERE an.artifact_hash = $1 AND an.role = 'origin' AND an.is_orphaned = false AND an.node_id <> ''
  AND EXISTS (
      SELECT 1 FROM foghorn.artifacts a
      WHERE a.artifact_hash = an.artifact_hash AND a.tenant_id::text = $2
  );

-- name: BindDVRDispatchOwner :execrows
UPDATE foghorn.artifacts
SET dvr_start_dispatch = jsonb_set(COALESCE(dvr_start_dispatch, '{}'::jsonb), '{node_id}', to_jsonb(sqlc.arg(dispatch_node)::text), true),
    updated_at = NOW()
WHERE artifact_hash = sqlc.arg(artifact_hash) AND artifact_type = 'dvr'
  AND tenant_id = sqlc.arg(tenant_id) AND COALESCE(dvr_start_dispatch->>'node_id', '') = '';

-- name: GetDVRDispatchOwner :one
SELECT COALESCE(dvr_start_dispatch->>'node_id', '')::text
FROM foghorn.artifacts
WHERE artifact_hash = $1 AND artifact_type = 'dvr' AND tenant_id::text = $2;

-- name: GetDVRArtifactStatus :one
SELECT status FROM foghorn.artifacts WHERE artifact_hash = $1 AND artifact_type = 'dvr';

-- name: GetArtifactTenantText :one
SELECT COALESCE(tenant_id::text, '')::text FROM foghorn.artifacts WHERE artifact_hash = $1;
