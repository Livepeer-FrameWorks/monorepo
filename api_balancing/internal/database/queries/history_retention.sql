-- name: PurgeEndedIngestSessions :execrows
-- An ended generation stays while a recording still references it (the artifacts FK) or its
-- admission obligation is still pending; every trigger path that resolves a generation by id
-- runs within seconds of its end, far inside the retention horizon.
WITH old_ended AS (
    SELECT s.id
    FROM foghorn.ingest_sessions s
    WHERE s.ended_at IS NOT NULL
      AND s.ended_at < NOW() - sqlc.arg(retention_seconds)::bigint * INTERVAL '1 second'
      AND NOT EXISTS (
          SELECT 1 FROM foghorn.artifacts a
          WHERE a.ingest_generation = s.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM foghorn.ingest_admission_effects e
          WHERE e.source_generation = s.id
            AND e.state IN ('pending', 'pending_v2')
      )
    ORDER BY s.ended_at
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE OF s SKIP LOCKED
)
DELETE FROM foghorn.ingest_sessions s
USING old_ended o
WHERE s.id = o.id;

-- name: PurgeTerminalProcessingJobs :execrows
-- A terminal job stays while another job names it as parent, and a clip's job stays while the
-- clip's creation outcome is unconsumed: the Commodore convergence sweep reads the fulfilled range
-- from its source params until then. A job also stays while its clip or VOD is still in a state only
-- a job can end: the orphaned-processing reconcile fails that artifact first.
WITH old_terminal AS (
    SELECT j.job_id, j.tenant_id
    FROM foghorn.processing_jobs j
    WHERE j.status IN ('completed', 'failed')
      AND j.updated_at < NOW() - sqlc.arg(retention_seconds)::bigint * INTERVAL '1 second'
      AND NOT EXISTS (
          SELECT 1 FROM foghorn.processing_jobs child
          WHERE child.parent_job_id = j.job_id
      )
      AND NOT EXISTS (
          SELECT 1 FROM foghorn.artifact_creation_commands c
          WHERE c.artifact_hash = j.artifact_hash
            AND c.consumed_at IS NULL
      )
      AND NOT EXISTS (
          SELECT 1 FROM foghorn.artifacts live
          WHERE live.artifact_hash = j.artifact_hash
            AND live.tenant_id = j.tenant_id
            AND live.artifact_type IN ('clip', 'vod')
            AND live.status IN ('queued', 'requested', 'processing')
      )
    ORDER BY j.updated_at
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE OF j SKIP LOCKED
), cleared_reservations AS (
    UPDATE foghorn.processing_node_reservations r
    SET job_id = NULL, tenant_id = NULL, required_memory_bytes = 0,
        revision = nextval('foghorn.processing_reservation_revision')
    FROM old_terminal o
    WHERE r.job_id = o.job_id AND r.tenant_id = o.tenant_id
)
DELETE FROM foghorn.processing_jobs j
USING old_terminal o
WHERE j.job_id = o.job_id
  -- A page-level owner filter keeps the primary-key join batchable in Yugabyte.
  AND j.tenant_id IN (SELECT tenant_id FROM old_terminal);

-- name: PurgeCompletedArtifactEvents :execrows
WITH old_completed AS (
    SELECT e.id
    FROM foghorn.artifact_event_outbox e
    WHERE e.completed_at IS NOT NULL
      AND e.completed_at < NOW() - sqlc.arg(retention_seconds)::bigint * INTERVAL '1 second'
    ORDER BY e.completed_at
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE OF e SKIP LOCKED
)
DELETE FROM foghorn.artifact_event_outbox e
USING old_completed o
WHERE e.id = o.id;

-- name: PurgeOldNodeUpdateResults :execrows
-- The newest result of each node's attempt stays however old it is: it is what rollout status shows
-- for that attempt. Only results a newer one of their attempt superseded are deleted.
WITH old_results AS (
    SELECT r.id
    FROM foghorn.node_update_results r
    WHERE r.superseded
      AND r.received_at < NOW() - sqlc.arg(retention_seconds)::bigint * INTERVAL '1 second'
    ORDER BY r.received_at
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE OF r SKIP LOCKED
)
DELETE FROM foghorn.node_update_results r
USING old_results o
WHERE r.id = o.id;
