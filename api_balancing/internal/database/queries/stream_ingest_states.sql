-- name: GetStreamIngestStates :many
SELECT DISTINCT ON (stream_id) stream_id, id, started_at, playable_at, ended_at, is_pull
FROM (
  SELECT stream_id, id, started_at, playable_at, ended_at, false::boolean AS is_pull
  FROM foghorn.ingest_sessions
  WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    AND stream_id = ANY(sqlc.arg(stream_ids)::uuid[]) AND projection_state = 'active'
  UNION ALL
  SELECT stream_id, cell_session_id AS id, MIN(started_at)::timestamptz AS started_at,
         MIN(playable_at)::timestamptz AS playable_at,
         CASE WHEN bool_or(ended_at IS NULL) THEN NULL ELSE MAX(ended_at) END::timestamptz AS ended_at,
         true::boolean AS is_pull
  FROM foghorn.pull_ingest_sessions
  WHERE tenant_id = sqlc.arg(tenant_id)::uuid
    AND stream_id = ANY(sqlc.arg(stream_ids)::uuid[]) AND admission_state = 'active'
  GROUP BY stream_id, cell_session_id
) sessions
ORDER BY stream_id,
  CASE WHEN ended_at IS NULL AND playable_at IS NOT NULL THEN 3
       WHEN ended_at IS NULL THEN 2 ELSE 1 END DESC,
  started_at DESC, id DESC;

-- name: MarkPushBufferEnded :one
WITH candidate AS (
  SELECT s.id,s.started_at FROM foghorn.ingest_sessions s
  WHERE s.tenant_id=sqlc.arg(tenant_id)::uuid AND s.stream_internal_name=sqlc.arg(internal_name)
    AND s.node_id=sqlc.arg(node_id) AND s.playable_at_unix_millis<sqlc.arg(event_millis)::bigint
  ORDER BY s.started_at DESC,s.id DESC LIMIT 1
)
UPDATE foghorn.ingest_sessions target SET buffer_ended_at=NOW()
FROM candidate c
WHERE target.tenant_id=sqlc.arg(tenant_id)::uuid AND target.id=c.id
  AND target.ended_at IS NOT NULL AND target.buffer_ended_at IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM foghorn.ingest_sessions newer
    WHERE newer.tenant_id=target.tenant_id AND newer.stream_internal_name=target.stream_internal_name
      AND newer.started_at>=c.started_at AND (newer.started_at>c.started_at OR newer.id>c.id)
  )
RETURNING target.id::text AS session_id,COALESCE(target.stream_id::text,'')::text AS stream_id,COALESCE(target.ended_reason,'')::text AS ended_reason;

-- name: MarkBoundPushBufferEnded :one
UPDATE foghorn.ingest_sessions
SET buffer_ended_at=NOW()
WHERE tenant_id=sqlc.arg(tenant_id)::uuid AND id=sqlc.arg(generation)::uuid
  AND node_id=sqlc.arg(node_id) AND stream_internal_name=sqlc.arg(internal_name)
  AND runtime_name=sqlc.arg(runtime_name) AND runtime_layout_version=1
  AND ended_at IS NOT NULL AND buffer_ended_at IS NULL
  AND playable_at_unix_millis<sqlc.arg(event_millis)::bigint
RETURNING id::text AS session_id,COALESCE(stream_id::text,'')::text AS stream_id,COALESCE(ended_reason,'')::text AS ended_reason;

-- name: MarkPullBufferEnded :one
WITH candidate AS (
  SELECT s.id,s.cell_session_id,s.started_at FROM foghorn.pull_ingest_sessions s
  WHERE s.tenant_id=sqlc.arg(tenant_id)::uuid AND s.stream_internal_name=sqlc.arg(internal_name)
    AND s.node_id=sqlc.arg(node_id) AND s.playable_at_unix_millis<sqlc.arg(event_millis)::bigint
  ORDER BY s.started_at DESC,s.id DESC LIMIT 1
)
UPDATE foghorn.pull_ingest_sessions target SET buffer_ended_at=NOW()
FROM candidate c
WHERE target.tenant_id=sqlc.arg(tenant_id)::uuid AND target.cell_session_id=c.cell_session_id
  AND target.id=(SELECT first_row.id FROM foghorn.pull_ingest_sessions first_row
    WHERE first_row.tenant_id=target.tenant_id AND first_row.cell_session_id=c.cell_session_id
    ORDER BY first_row.started_at,first_row.id LIMIT 1)
  AND target.buffer_ended_at IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM foghorn.pull_ingest_sessions active
    WHERE active.tenant_id=target.tenant_id AND active.stream_internal_name=target.stream_internal_name
      AND active.ended_at IS NULL AND active.admission_state='active'
  )
  AND NOT EXISTS (
    SELECT 1 FROM foghorn.pull_ingest_sessions newer
    WHERE newer.tenant_id=target.tenant_id AND newer.stream_internal_name=target.stream_internal_name
      AND newer.admission_state='active' AND newer.cell_session_id<>c.cell_session_id
      AND newer.started_at>=c.started_at AND (newer.started_at>c.started_at OR newer.id>c.id)
  )
RETURNING target.cell_session_id::text AS session_id,target.stream_id::text AS stream_id,COALESCE(target.ended_reason,'')::text AS ended_reason;

-- name: IngestSessionHeldOnNode :one
SELECT (EXISTS (
  SELECT 1 FROM foghorn.ingest_sessions s
  WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid AND s.stream_internal_name = sqlc.arg(internal_name)::text
    AND s.node_id = sqlc.arg(node_id)::text
    AND (s.ended_at IS NULL OR s.ended_at > NOW() - INTERVAL '24 hours')
) OR EXISTS (
  SELECT 1 FROM foghorn.pull_ingest_sessions p
  WHERE p.tenant_id = sqlc.arg(tenant_id)::uuid AND p.stream_internal_name = sqlc.arg(internal_name)::text
    AND p.node_id = sqlc.arg(node_id)::text
    AND (p.ended_at IS NULL OR p.ended_at > NOW() - INTERVAL '24 hours')
))::boolean AS held;

-- name: ProcessingJobHeldOnNode :one
-- A processing+<hash> stream runs a processing job or a DVR chapter
-- finalization. The job keeps its node after it completes or fails; a chapter
-- moves its finalize node to last_finalize_node_id when the attempt ends.
SELECT (EXISTS (
  SELECT 1 FROM foghorn.processing_jobs j
  WHERE j.tenant_id = sqlc.arg(tenant_id)::uuid AND j.artifact_hash = sqlc.arg(artifact_hash)::text
    AND j.processing_node_id = sqlc.arg(node_id)::text
    AND (j.status IN ('dispatched', 'processing')
      OR (j.status IN ('completed', 'failed') AND j.completed_at > NOW() - INTERVAL '24 hours'))
) OR EXISTS (
  SELECT 1 FROM foghorn.dvr_chapters c
  JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash
  WHERE c.playback_artifact_hash = sqlc.arg(artifact_hash)::text AND a.tenant_id = sqlc.arg(tenant_id)::uuid
    AND ((c.finalize_node_id = sqlc.arg(node_id)::text AND c.state = 'finalizing')
      OR (c.last_finalize_node_id = sqlc.arg(node_id)::text AND c.last_finalize_ended_at > NOW() - INTERVAL '24 hours'))
))::boolean AS held;

-- name: DVRRecordingHeldOnNode :one
-- dvr_start_dispatch.node_id is the storage node Foghorn dispatched the
-- recording to; it is kept after the recording ends.
SELECT EXISTS (
  SELECT 1 FROM foghorn.artifacts a
  WHERE a.tenant_id = sqlc.arg(tenant_id)::uuid AND a.internal_name = sqlc.arg(internal_name)::text
    AND a.artifact_type = 'dvr' AND a.dvr_start_dispatch->>'node_id' = sqlc.arg(node_id)::text
    AND (a.status IN ('starting', 'recording', 'stopping') OR a.ended_at > NOW() - INTERVAL '24 hours')
)::boolean AS held;
