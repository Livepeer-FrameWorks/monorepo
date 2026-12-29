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
-- The stop boundary is set once, from the node's report of when its writer
-- ended or else the claim time. A running writer's newest segment reaches the
-- ledger within its own duration plus 30 s (Mist closing the segment,
-- Helmsman's 10 s sync, delivery), and the claim refuses later segments, so a
-- boundary further past the last segment than that is time without media: a
-- held recording whose publisher paused, a node that restarted during the
-- hold or a control-plane stop. The recording then ends with its last
-- segment. The node's clock may be off: a report ahead of Foghorn's clock
-- counts as the claim time, and the result is kept between the recording's
-- start, its last segment's end and Foghorn's clock.
UPDATE foghorn.artifacts AS rec
SET status = 'finalizing', updated_at = NOW(), ended_at = COALESCE(rec.ended_at, (
        SELECT LEAST(NOW(), GREATEST(rec.started_at::timestamptz, l.last_end,
                   CASE WHEN l.last_end IS NOT NULL
                             AND c.candidate > l.last_end + (l.last_duration_ms + 30000) * INTERVAL '1 millisecond'
                        THEN l.last_end ELSE c.candidate END))
          FROM (SELECT CASE WHEN sqlc.arg(reported_ended_at_unix)::bigint > 0
                            THEN LEAST(NOW(), to_timestamp(sqlc.arg(reported_ended_at_unix)::bigint))
                            ELSE NOW() END AS candidate) AS c
          LEFT JOIN LATERAL (
              SELECT CASE WHEN s.media_start_ms >= 1000000000000
                          THEN to_timestamp(s.media_end_ms / 1000.0)
                          ELSE s.created_at END AS last_end,
                     s.duration_ms AS last_duration_ms
                FROM foghorn.dvr_segments s
               WHERE s.artifact_hash = rec.artifact_hash
               ORDER BY s.media_start_ms DESC, s.sequence DESC
               LIMIT 1) AS l ON true))
WHERE rec.artifact_hash = sqlc.arg(artifact_hash) AND rec.artifact_type = 'dvr'
  AND (rec.status IN ('requested', 'starting', 'recording', 'stopping')
       OR (rec.status = 'finalizing' AND rec.updated_at < NOW() - (sqlc.arg(stale_seconds)::double precision * INTERVAL '1 second')))
RETURNING rec.status, rec.tenant_id::text AS tenant_id,
          COALESCE(FLOOR(EXTRACT(EPOCH FROM rec.ended_at) * 1000), 0)::bigint AS ended_at_ms;

-- name: ReclaimRepairableFailedDVR :one
-- Moves a recording that failed for having no uploaded segment back to
-- 'finalizing' once its ledger holds a stored segment again, so finalization
-- can settle it from the ledger. A stored segment is one in S3 (uploaded,
-- deleted_local) or one reclaimed after the finalized chapter that owns it
-- took its media. The status guard is the fence: concurrent callers
-- serialize on the row and only the first sees 'failed'. An outstanding stop
-- obligation stays with the row and is reported so the finalizer keeps it.
UPDATE foghorn.artifacts AS rec
SET status = 'finalizing', error_message = NULL, updated_at = NOW()
WHERE rec.artifact_hash = sqlc.arg(artifact_hash) AND rec.artifact_type = 'dvr'
  AND rec.tenant_id = sqlc.arg(tenant_id)::uuid
  AND rec.status = 'failed' AND rec.error_message = sqlc.arg(failure_reason)::text
  AND rec.ended_at IS NOT NULL
  AND (EXISTS (SELECT 1 FROM foghorn.dvr_segments s
               WHERE s.artifact_hash = rec.artifact_hash AND s.status = 'uploaded')
       OR EXISTS (SELECT 1 FROM foghorn.dvr_segments s
               WHERE s.artifact_hash = rec.artifact_hash AND s.status = 'deleted_local')
       OR EXISTS (SELECT 1 FROM foghorn.dvr_segments s
               WHERE s.artifact_hash = rec.artifact_hash AND s.status = 'reclaimed'))
RETURNING rec.tenant_id::text AS tenant_id,
          COALESCE(FLOOR(EXTRACT(EPOCH FROM rec.ended_at) * 1000), 0)::bigint AS ended_at_ms,
          COALESCE(rec.dvr_start_dispatch ? 'state', false)::boolean AS retain_stop_obligation;

-- name: CompleteRepairedPartialDVR :one
-- Upgrades a completed_partial recording to completed once its ledger holds
-- no segment that is lost or still waiting for upload: the segments it lost
-- were stored after it settled. A recording left partial because its writer's
-- outcome is unknown stays partial; its loss is not in the ledger. The status
-- guard is the fence: concurrent callers serialize on the row and only the
-- first sees 'completed_partial'.
UPDATE foghorn.artifacts AS rec
SET status = 'completed', updated_at = NOW()
WHERE rec.artifact_hash = sqlc.arg(artifact_hash) AND rec.artifact_type = 'dvr'
  AND rec.tenant_id = sqlc.arg(tenant_id)::uuid
  AND rec.status = 'completed_partial'
  AND COALESCE(rec.error_message, '') <> 'recording_source_handoff_interrupted'
  AND NOT EXISTS (SELECT 1 FROM foghorn.dvr_segments s
                  WHERE s.artifact_hash = rec.artifact_hash
                    AND s.status IN ('lost_local', 'pending', 'failed_upload'))
RETURNING COALESCE(rec.stream_id::text, '')::text AS stream_id;

-- name: ListRepairableSettledDVRs :many
-- Lists settled recordings whose media is in storage although their status
-- says otherwise: a recording that failed with no playable segments and now
-- holds a stored segment (uploaded, deleted_local, or reclaimed into its
-- finalized chapter), and a partial recording that no longer misses any.
-- They are the recordings ReclaimRepairableFailedDVR and
-- CompleteRepairedPartialDVR accept. The oldest change comes first.
SELECT rec.artifact_hash, rec.tenant_id::text AS tenant_id, rec.status,
       COALESCE(rec.dvr_start_dispatch->>'node_id', '')::text AS dispatch_node
FROM foghorn.artifacts AS rec
WHERE rec.artifact_type = 'dvr' AND rec.tenant_id IS NOT NULL AND rec.federated_pointer = false
  AND ((rec.status = 'failed' AND rec.error_message = sqlc.arg(failure_reason)::text
        AND rec.ended_at IS NOT NULL
        AND EXISTS (SELECT 1 FROM foghorn.dvr_segments s
                    WHERE s.artifact_hash = rec.artifact_hash AND s.status IN ('uploaded', 'deleted_local', 'reclaimed')))
    OR (rec.status = 'completed_partial'
        AND COALESCE(rec.error_message, '') <> 'recording_source_handoff_interrupted'
        AND NOT EXISTS (SELECT 1 FROM foghorn.dvr_segments s
                        WHERE s.artifact_hash = rec.artifact_hash
                          AND s.status IN ('lost_local', 'pending', 'failed_upload'))))
ORDER BY rec.updated_at, rec.artifact_hash
LIMIT sqlc.arg(batch_size);

-- name: ListStaleFinalizingDVRs :many
-- Lists recordings left 'finalizing' longer than a finalizer runs: the
-- finalizer that claimed them stopped before writing a terminal status, such as
-- a Foghorn restart during its upload wait or a repair whose deadline passed.
-- ClaimDVRFinalization takes such a row over. retain_stop_obligation reports a
-- stop the node has not acknowledged yet, which the takeover keeps.
SELECT rec.artifact_hash, rec.tenant_id::text AS tenant_id,
       COALESCE(rec.dvr_start_dispatch->>'node_id', '')::text AS dispatch_node,
       COALESCE(rec.dvr_start_dispatch ? 'state', false)::boolean AS retain_stop_obligation
FROM foghorn.artifacts AS rec
WHERE rec.artifact_type = 'dvr' AND rec.tenant_id IS NOT NULL AND rec.federated_pointer = false
  AND rec.status = 'finalizing'
  AND rec.updated_at < NOW() - (sqlc.arg(stale_seconds)::double precision * INTERVAL '1 second')
ORDER BY rec.updated_at, rec.artifact_hash
LIMIT sqlc.arg(batch_size);

-- name: RecordDVRSourceHandoffInterrupted :exec
UPDATE foghorn.artifacts
SET error_message = 'recording_source_handoff_interrupted'
WHERE artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND artifact_type = 'dvr' AND status IN ('requested','starting','recording','stopping');

-- name: CompleteDVRFinalization :execrows
-- Settles the parent's durable state from the segment counts: any stored
-- segment (uploaded_segments counts the reclaimed ones too) makes the
-- recording 'synced' in this cell's S3 under the DVR prefix (s3_url), as a
-- completed recording stays once its segments are reclaimed; none leaves it
-- 'lost_local'.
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
-- uploaded_count is the segments whose objects are in S3. reclaimed_count is
-- the segments freed after the finalized chapter that owns them took their
-- media: stored, though no longer as segment objects.
SELECT COUNT(*) FILTER (WHERE status IN ('uploaded', 'deleted_local'))::integer AS uploaded_count,
       COUNT(*) FILTER (WHERE status = 'reclaimed')::integer AS reclaimed_count,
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
