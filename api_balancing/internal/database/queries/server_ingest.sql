-- name: ListRecentNodeLifecycles :many
SELECT node_id, lifecycle::text AS lifecycle FROM foghorn.node_lifecycle WHERE last_updated > NOW() - INTERVAL '2 minutes' ORDER BY last_updated DESC LIMIT 20;
-- name: LockIngestStream :exec
SELECT pg_advisory_xact_lock(hashtext($1)::bigint);
-- name: CountActiveTenantIngestSessions :one
SELECT ((SELECT COUNT(*) FROM foghorn.ingest_sessions WHERE tenant_id=sqlc.arg(tenant_id)::uuid AND ended_at IS NULL)
    + (SELECT COUNT(DISTINCT stream_internal_name) FROM foghorn.pull_ingest_sessions
       WHERE tenant_id=sqlc.arg(tenant_id)::uuid AND ended_at IS NULL))::integer AS count;
-- name: GetStopSessionsGeneration :one
SELECT COALESCE((SELECT id::text FROM foghorn.ingest_sessions
 WHERE tenant_id=sqlc.arg(tenant_id)::uuid AND node_id=sqlc.arg(node_id)
   AND stream_internal_name=sqlc.arg(internal_name) AND ended_at IS NULL
 LIMIT 1), '')::text AS generation;
-- name: LockIngestSessionByTrigger :one
SELECT id::text AS id, stream_internal_name, COALESCE(ended_at IS NOT NULL, false)::boolean AS ended, connector_pid FROM foghorn.ingest_sessions
WHERE tenant_id  =  sqlc.arg(tenant_id)::uuid AND node_id  =  sqlc.arg(node_id) AND start_trigger_uuid  =  sqlc.arg(start_trigger_uuid) FOR UPDATE;
-- name: LockActiveStreamIngestSession :one
SELECT id::text AS id, node_id, connector_pid, started_at_unix_millis, start_trigger_uuid FROM foghorn.ingest_sessions
WHERE tenant_id  =  sqlc.arg(tenant_id)::uuid AND stream_internal_name  =  sqlc.arg(stream_internal_name) AND ended_at IS NULL FOR UPDATE;
-- name: EndSupersededPIDIngestSession :exec
UPDATE foghorn.ingest_sessions SET ended_at  =  NOW(), ended_at_unix_millis  =  sqlc.narg(ended_at_unix_millis), ended_reason  =  'superseded_pid_reuse' WHERE id  =  sqlc.arg(session_id)::uuid AND ended_at IS NULL;
-- name: IngestCloseTombstoneExists :one
SELECT EXISTS (SELECT 1 FROM foghorn.ingest_close_tombstones WHERE tenant_id  =  sqlc.arg(tenant_id)::uuid AND node_id  =  sqlc.arg(node_id) AND connector_pid  =  sqlc.arg(connector_pid) AND stream_internal_name  =  sqlc.arg(stream_internal_name) AND close_unix_millis >= sqlc.arg(close_unix_millis));
-- name: IngestAdmissionAbandoned :one
SELECT EXISTS (SELECT 1 FROM foghorn.ingest_admission_abandonments WHERE node_id  =  sqlc.arg(node_id) AND start_trigger_uuid  =  sqlc.arg(start_trigger_uuid));
-- name: RecordIngestAdmissionAbandonment :exec
INSERT INTO foghorn.ingest_admission_abandonments (node_id, start_trigger_uuid, connector_pid)
VALUES (sqlc.arg(node_id), sqlc.arg(start_trigger_uuid), sqlc.arg(connector_pid))
ON CONFLICT (node_id, start_trigger_uuid) DO NOTHING;
-- name: ListOpenIngestSessionsByTrigger :many
-- Node-scoped: the node reports an abandoned execution before it can know the tenant. The trigger
-- UUID identifies one Mist execution on that node, which minted at most one session per tenant.
SELECT id::text AS session_id, tenant_id::text AS tenant_id, stream_internal_name FROM foghorn.ingest_sessions
WHERE node_id  =  sqlc.arg(node_id) AND start_trigger_uuid  =  sqlc.arg(start_trigger_uuid) AND ended_at IS NULL;
-- name: InsertIngestSession :one
INSERT INTO foghorn.ingest_sessions (tenant_id, node_id, stream_internal_name, connector_pid, start_trigger_uuid, started_at_unix_millis, dvr_intent, ingest_cluster_id, projection_state, stream_id, publisher_address)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(node_id), sqlc.arg(stream_internal_name), sqlc.arg(connector_pid), sqlc.arg(start_trigger_uuid), sqlc.arg(started_at_unix_millis), sqlc.narg(dvr_intent)::jsonb, NULLIF(sqlc.arg(ingest_cluster_id)::text, ''), 'pending', NULLIF(sqlc.arg(stream_id)::text, '')::uuid, NULLIF(sqlc.arg(publisher_address)::text, '')) RETURNING id::text;
-- name: InsertIngestSessionWithAuthority :one
INSERT INTO foghorn.ingest_sessions
    (tenant_id, node_id, stream_internal_name, connector_pid, start_trigger_uuid,
     started_at_unix_millis, dvr_intent, ingest_cluster_id, projection_state,
     media_authority_id, media_authority_version, tenant_authority_version, processes_json,
     capacity_max_streams, stream_id, publisher_address)
VALUES
    (sqlc.arg(tenant_id)::uuid, sqlc.arg(node_id), sqlc.arg(stream_internal_name),
     sqlc.arg(connector_pid), sqlc.arg(start_trigger_uuid), sqlc.arg(started_at_unix_millis),
     sqlc.narg(dvr_intent)::jsonb, NULLIF(sqlc.arg(ingest_cluster_id)::text, ''), 'pending',
     sqlc.arg(media_authority_id), sqlc.arg(media_authority_version),
     sqlc.arg(tenant_authority_version), sqlc.arg(processes_json), sqlc.arg(capacity_max_streams),
     NULLIF(sqlc.arg(stream_id)::text, '')::uuid, NULLIF(sqlc.arg(publisher_address)::text, ''))
RETURNING id::text;
-- name: MarkIngestSessionPlayable :one
-- First playable buffer of the active session, from the session's own node only.
-- The playable_at IS NULL guard makes a repeated or replayed buffer trigger match
-- nothing; the start fence keeps a delayed trigger of an earlier session on the
-- same node from marking a newer one. Sessions without a public stream ID are
-- marked too: the STREAM_END reaper orders against playable_at_unix_millis.
UPDATE foghorn.ingest_sessions
SET playable_at = NOW(),
    playable_at_unix_millis = NULLIF(GREATEST(sqlc.arg(event_unix_millis)::bigint, 0), 0)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND node_id = sqlc.arg(node_id)
  AND ended_at IS NULL
  AND playable_at IS NULL
  AND (sqlc.arg(event_unix_millis)::bigint <= 0 OR started_at_unix_millis <= sqlc.arg(event_unix_millis)::bigint)
RETURNING id::text AS session_id, COALESCE(stream_id::text, '')::text AS stream_id;
-- name: GetIngestSessionAuthoritySnapshot :one
SELECT COALESCE(media_authority_id, '')::text AS media_authority_id,
       COALESCE(media_authority_version, 0)::bigint AS media_authority_version,
       COALESCE(tenant_authority_version, 0)::bigint AS tenant_authority_version,
       processes_json
FROM foghorn.ingest_sessions
WHERE id = sqlc.arg(session_id)::uuid;
-- name: ClaimDVRStopsForGeneration :many
UPDATE foghorn.artifacts SET dvr_start_dispatch = jsonb_set(COALESCE(dvr_start_dispatch, '{}'::jsonb), '{state}', '"stop_pending"'::jsonb), status = 'stopping', updated_at = NOW()
WHERE artifact_type  =  'dvr' AND status IN ('requested', 'starting', 'recording') AND ingest_generation  =  sqlc.arg(ingest_generation)::uuid AND tenant_id::text  =  sqlc.arg(tenant_id)
RETURNING artifact_hash, COALESCE(dvr_start_dispatch->>'node_id', '')::text AS storage_node_id;
-- name: ClaimDVRStopByArtifact :many
UPDATE foghorn.artifacts
SET dvr_start_dispatch = jsonb_set(COALESCE(dvr_start_dispatch, '{}'::jsonb), '{state}', '"stop_pending"'::jsonb),
    status = 'stopping', updated_at = NOW()
WHERE artifact_type = 'dvr'
  AND status IN ('requested', 'starting', 'recording')
  AND artifact_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
RETURNING artifact_hash, COALESCE(dvr_start_dispatch->>'node_id', '')::text AS storage_node_id;
-- name: ClaimDVRStopsForEndedSource :many
UPDATE foghorn.artifacts
SET dvr_start_dispatch  =  jsonb_set(COALESCE(dvr_start_dispatch, '{}'::jsonb), '{state}', '"stop_pending"'::jsonb),
    status  =  'stopping', updated_at  =  NOW()
WHERE foghorn.artifacts.artifact_type  =  'dvr'
  AND foghorn.artifacts.status IN ('requested', 'starting', 'recording')
  AND foghorn.artifacts.stream_internal_name  =  $1
  AND foghorn.artifacts.dvr_start_dispatch->>'source_node_id'  =  $2
  AND foghorn.artifacts.tenant_id::text  =  $3
  AND (foghorn.artifacts.ingest_generation IS NULL OR NOT EXISTS (
      SELECT 1 FROM foghorn.ingest_sessions s
      WHERE s.id  =  foghorn.artifacts.ingest_generation AND s.ended_at IS NULL
  ))
  AND NOT EXISTS (SELECT 1 FROM foghorn.pull_ingest_sessions p
    WHERE p.tenant_id=foghorn.artifacts.tenant_id
      AND p.stream_internal_name=foghorn.artifacts.stream_internal_name AND p.node_id=$2
      AND p.ended_at IS NULL AND p.admission_state='active')
RETURNING artifact_hash, COALESCE(dvr_start_dispatch->>'node_id', '')::text AS storage_node_id;
-- name: GetOpenIngestSessionCluster :one
SELECT COALESCE(ingest_cluster_id, '')::text FROM foghorn.ingest_sessions WHERE tenant_id  =  sqlc.arg(tenant_id)::uuid AND node_id  =  sqlc.arg(node_id) AND start_trigger_uuid  =  sqlc.arg(start_trigger_uuid) AND ended_at IS NULL;
-- name: ReapStreamEndIngestSessions :many
-- Mist fires STREAM_END once its controller counts no session for the stream, which trails the
-- buffer's real end by the lingering sessions of that lifetime. A connector admitted in that
-- interval has not registered a session yet, so it can start before the end event and still be
-- live. Only a session whose buffer Mist reported playable strictly before the end event is
-- provably part of the ended lifetime; any other open session is left to its close or to runtime-
-- absence reconciliation.
UPDATE foghorn.ingest_sessions SET ended_at  =  NOW(), ended_at_unix_millis  =  sqlc.narg(ended_at_unix_millis), ended_reason  =  'stream_end_reaped'
WHERE tenant_id  =  sqlc.arg(tenant_id)::uuid AND node_id  =  sqlc.arg(node_id) AND stream_internal_name  =  sqlc.arg(stream_internal_name) AND ended_at IS NULL AND started_at_unix_millis <= sqlc.narg(ended_at_unix_millis)
  AND playable_at_unix_millis < sqlc.narg(ended_at_unix_millis)
  AND runtime_layout_version = 0
RETURNING id::text AS session_id, start_trigger_uuid, COALESCE(stream_id::text, '')::text AS stream_id;
-- name: ListStreamEndSparedIngestSessions :many
-- Open sessions of (tenant, node, stream) left by the STREAM_END reaper, so the refusal is logged.
SELECT id::text AS session_id, connector_pid, started_at_unix_millis, playable_at_unix_millis
FROM foghorn.ingest_sessions
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND node_id = sqlc.arg(node_id)
  AND stream_internal_name = sqlc.arg(stream_internal_name) AND ended_at IS NULL;
-- name: ReapExactMissingIngestSession :one
UPDATE foghorn.ingest_sessions
SET ended_at = NOW(),
    ended_at_unix_millis = sqlc.narg(ended_at_unix_millis),
    ended_reason = 'runtime_absent'
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND node_id = sqlc.arg(node_id)
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND id = sqlc.arg(generation)::uuid
  AND connector_pid = sqlc.arg(connector_pid)
  AND ended_at IS NULL
RETURNING id::text AS session_id, start_trigger_uuid, COALESCE(stream_id::text, '')::text AS stream_id;
-- name: HasActiveStreamIngestSession :one
SELECT EXISTS (SELECT 1 FROM foghorn.ingest_sessions s
 WHERE s.tenant_id=sqlc.arg(tenant_id)::text::uuid AND s.stream_internal_name=sqlc.arg(stream_internal_name) AND s.ended_at IS NULL
 UNION ALL SELECT 1 FROM foghorn.pull_ingest_sessions p
 WHERE p.tenant_id=sqlc.arg(tenant_id)::text::uuid AND p.stream_internal_name=sqlc.arg(stream_internal_name) AND p.ended_at IS NULL);
-- name: ProbeCurrentSourceProjection :one
SELECT EXISTS (SELECT 1 FROM foghorn.ingest_sessions s WHERE s.tenant_id  =  sqlc.arg(tenant_id)::uuid AND s.stream_internal_name  =  sqlc.arg(stream_internal_name) AND s.id  =  sqlc.arg(generation)::uuid AND s.ended_at IS NULL) AS is_current,
(SELECT s.source_revision FROM foghorn.ingest_sessions s WHERE s.id  =  sqlc.arg(generation)::uuid AND s.tenant_id  =  sqlc.arg(tenant_id)::uuid) AS source_revision,
COALESCE((SELECT s.projection_state FROM foghorn.ingest_sessions s WHERE s.id  =  sqlc.arg(generation)::uuid AND s.tenant_id  =  sqlc.arg(tenant_id)::uuid), '')::text AS projection_state;
-- name: PersistSourceProjectionRevision :exec
UPDATE foghorn.ingest_sessions SET source_revision  =  sqlc.narg(source_revision) WHERE id  =  sqlc.arg(generation)::uuid AND ended_at IS NULL AND projection_state  =  'pending';
-- name: AdvanceActiveSourceProjectionRevision :execrows
UPDATE foghorn.ingest_sessions
SET source_revision = sqlc.arg(new_revision)
WHERE id = sqlc.arg(generation)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND ended_at IS NULL
  AND projection_state = 'active'
  AND source_revision = sqlc.arg(previous_revision);
-- name: AdvanceAdmissionEffectSourceRevision :execrows
UPDATE foghorn.ingest_admission_effects
SET source_revision = sqlc.arg(new_revision), updated_at = NOW()
WHERE source_generation = sqlc.arg(generation)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND source_revision = sqlc.arg(previous_revision);
-- name: ConfirmSourceProjection :execrows
UPDATE foghorn.ingest_sessions SET projection_state  =  'active', projected_at  =  COALESCE(projected_at, NOW())
WHERE id  =  sqlc.arg(generation)::uuid AND tenant_id  =  sqlc.arg(tenant_id)::uuid AND stream_internal_name  =  sqlc.arg(stream_internal_name) AND ended_at IS NULL AND source_revision  =  sqlc.narg(source_revision) AND projection_state  =  'pending';
-- name: AbortPendingSourceProjection :one
-- Ends a pending generation. A non-NULL confirmed_revision also ends the generation when it is
-- active at exactly that revision: a confirmation whose commit outcome the admission never saw.
UPDATE foghorn.ingest_sessions SET ended_at  =  NOW(), ended_at_unix_millis  =  (EXTRACT(EPOCH FROM NOW()) * 1000)::bigint, ended_reason  =  'projection_failed'
WHERE id  =  sqlc.arg(generation)::uuid AND tenant_id  =  sqlc.arg(tenant_id)::uuid AND stream_internal_name  =  sqlc.arg(stream_internal_name) AND ended_at IS NULL
  AND (projection_state  =  'pending' OR (projection_state  =  'active' AND source_revision  =  sqlc.narg(confirmed_revision)))
RETURNING node_id, start_trigger_uuid, COALESCE(stream_id::text, '')::text AS stream_id, projection_state;
-- name: NextSourceProjectionRevision :one
-- The database counter includes tenant_id because that is the durable ownership domain.
-- Commodore guarantees stream_internal_name is globally unique, which is why the corresponding
-- Redis source projection can remain keyed by internal name alone.
INSERT INTO foghorn.source_projection_revision_counter (tenant_id, stream_internal_name, value)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(stream_internal_name), 4503599627370497)
ON CONFLICT (tenant_id, stream_internal_name) DO UPDATE
SET value = foghorn.source_projection_revision_counter.value + 1
RETURNING value AS revision;
-- name: CloseIngestSession :one
UPDATE foghorn.ingest_sessions SET ended_at  =  NOW(), ended_at_unix_millis  =  sqlc.narg(close_unix_millis), ended_reason  =  'push_input_close'
WHERE tenant_id  =  sqlc.arg(tenant_id)::uuid AND node_id  =  sqlc.arg(node_id) AND connector_pid  =  sqlc.arg(connector_pid) AND ended_at IS NULL AND stream_internal_name  =  sqlc.arg(stream_internal_name) AND started_at_unix_millis <= sqlc.narg(close_unix_millis)
RETURNING id::text AS id, start_trigger_uuid, COALESCE(ingest_cluster_id, '')::text AS cluster_id, COALESCE(stream_id::text, '')::text AS stream_id;
-- name: InsertIngestCloseTombstone :exec
INSERT INTO foghorn.ingest_close_tombstones (tenant_id, node_id, connector_pid, stream_internal_name, close_unix_millis) VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(node_id), sqlc.arg(connector_pid), sqlc.arg(stream_internal_name), sqlc.arg(close_unix_millis));
-- name: DetachEndedWriterFromLiveSession :one
-- A recording whose writer ended on its own (no stop was claimed, so it is still
-- active) while the session it is bound to is still live leaves that session
-- unrecorded, e.g. a reconnect adopted a recording whose push Mist had just ended.
-- Detaching it lets ClaimUnstartedDVRIntents start the session a fresh recording;
-- it returns the detached session.
WITH target AS (
    SELECT a.artifact_hash, a.ingest_generation AS session_id
    FROM foghorn.artifacts a
    WHERE a.artifact_hash = sqlc.arg(artifact_hash)
      AND a.artifact_type = 'dvr'
      AND a.status IN ('requested', 'starting', 'recording')
      AND EXISTS (SELECT 1 FROM foghorn.ingest_sessions s WHERE s.id = a.ingest_generation AND s.ended_at IS NULL)
    FOR UPDATE
)
UPDATE foghorn.artifacts a
SET ingest_generation = NULL, updated_at = NOW()
FROM target
WHERE a.artifact_hash = target.artifact_hash
RETURNING COALESCE(a.stream_internal_name, '')::text AS stream_internal_name, target.session_id::text AS session_id;
-- name: ClaimUnstartedDVRIntents :many
-- A session_id limits the claim to that one session.
WITH claimed AS (SELECT s.id FROM foghorn.ingest_sessions s WHERE s.dvr_intent IS NOT NULL AND s.ended_at IS NULL AND s.dvr_intent_error IS NULL
AND (sqlc.narg(session_id)::text IS NULL OR s.id = sqlc.narg(session_id)::text::uuid)
AND (s.dvr_intent_lease_until IS NULL OR s.dvr_intent_lease_until<NOW()) AND s.started_at<NOW()-(sqlc.arg(grace_seconds)::bigint*INTERVAL '1 second')
AND NOT EXISTS (SELECT 1 FROM foghorn.artifacts a WHERE a.ingest_generation = s.id AND a.artifact_type = 'dvr') ORDER BY s.started_at FOR UPDATE SKIP LOCKED LIMIT sqlc.arg(batch_limit))
UPDATE foghorn.ingest_sessions u SET dvr_intent_attempts = u.dvr_intent_attempts+1, dvr_intent_lease_until = NOW()+(sqlc.arg(lease_seconds)::bigint*INTERVAL '1 second') FROM claimed WHERE u.id = claimed.id
RETURNING u.id::text AS id, u.tenant_id::text AS tenant_id, u.stream_internal_name, u.node_id, u.dvr_intent::text AS dvr_intent, u.dvr_intent_attempts;
-- name: FailDVRIntent :exec
UPDATE foghorn.ingest_sessions SET dvr_intent_error  =  sqlc.narg(dvr_intent_error), dvr_intent_lease_until  =  NULL WHERE id  =  sqlc.arg(session_id)::uuid AND tenant_id  =  sqlc.arg(tenant_id)::uuid AND dvr_intent_error IS NULL;
-- name: MarkIngestSessionTranscodeDegraded :execrows
-- Records the first transcode degradation of the reporting node's active session;
-- isolated sessions require the exact runtime; legacy live/pull names remain valid.
-- Later reports for the same session keep the first time and reason.
UPDATE foghorn.ingest_sessions
SET transcode_degraded_at = COALESCE(transcode_degraded_at, NOW()),
    transcode_degraded_reason = COALESCE(transcode_degraded_reason, sqlc.arg(reason)::text)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND node_id = sqlc.arg(node_id)
  AND (runtime_name = sqlc.arg(runtime_name)::text
    OR (runtime_layout_version = 0 AND sqlc.arg(runtime_name)::text IN
      ('live+' || stream_internal_name, 'pull+' || stream_internal_name)))
  AND ended_at IS NULL;

-- name: IngestAdmissionExecutionPIDMismatch :one
-- Node-scoped execution identity is resolved before tenant discovery. A report
-- for another connector must not retire an execution that this node accepted.
SELECT EXISTS (
    SELECT 1 FROM foghorn.ingest_sessions session
    WHERE session.node_id = sqlc.arg(node_id) AND session.start_trigger_uuid = sqlc.arg(start_trigger_uuid)
      AND session.connector_pid <> sqlc.arg(connector_pid)
    UNION ALL
    SELECT 1 FROM foghorn.ingest_admission_abandonments marker
    WHERE marker.node_id = sqlc.arg(node_id) AND marker.start_trigger_uuid = sqlc.arg(start_trigger_uuid)
      AND marker.connector_pid <> sqlc.arg(connector_pid)
);

-- name: InsertIsolatedIngestSession :one
WITH request AS (SELECT sqlc.arg(request)::jsonb AS p)
INSERT INTO foghorn.ingest_sessions
 (id,tenant_id,node_id,stream_internal_name,connector_pid,start_trigger_uuid,started_at_unix_millis,
  dvr_intent,ingest_cluster_id,projection_state,stream_id,media_authority_id,media_authority_version,
  tenant_authority_version,processes_json,capacity_max_streams,publisher_lease_strict_owner,
  publisher_lease_epoch,runtime_layout_version,runtime_name,publisher_address)
SELECT (p->>'generation')::uuid,(p->>'tenant_id')::uuid,p->>'node_id',p->>'internal_name',
 (p->>'connector_pid')::bigint,p->>'trigger_uuid',(p->>'started_at_millis')::bigint,
 NULLIF(p->'dvr_intent','null'::jsonb),NULLIF(p->>'ingest_cluster_id',''),'pending',NULLIF(p->>'stream_id','')::uuid,
 NULLIF(p->'authority'->>'MediaAuthorityID',''),NULLIF((p->'authority'->>'MediaAuthorityVersion')::bigint,0),
 NULLIF((p->'authority'->>'TenantAuthorityVersion')::bigint,0),COALESCE(p->'authority'->>'ProcessesJSON',''),
 COALESCE((p->'authority'->>'CapacityMaxStreams')::integer,0),true,(p->>'publisher_lease_epoch')::bigint,1,p->>'runtime_name',
 NULLIF(p->>'publisher_address','')
FROM request RETURNING id::text;

-- name: MarkBoundIngestSessionPlayable :one
-- First playable buffer of the active session, from the session's own node only.
-- The playable_at IS NULL guard makes a repeated or replayed buffer trigger match
-- nothing; the start fence keeps a delayed trigger of an earlier session on the
-- same node from marking a newer one. Sessions without a public stream ID are
-- marked too: the STREAM_END reaper orders against playable_at_unix_millis.
UPDATE foghorn.ingest_sessions
SET playable_at = NOW(),
    playable_at_unix_millis = NULLIF(GREATEST(sqlc.arg(event_unix_millis)::bigint, 0), 0)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND node_id = sqlc.arg(node_id)
  AND id=sqlc.arg(generation)::uuid
  AND ended_at IS NULL
  AND playable_at IS NULL
  AND (sqlc.arg(event_unix_millis)::bigint <= 0 OR started_at_unix_millis <= sqlc.arg(event_unix_millis)::bigint)
RETURNING id::text AS session_id, COALESCE(stream_id::text, '')::text AS stream_id;
