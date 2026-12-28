-- name: IngestRegistrationCutoff :one
SELECT NOW()::timestamptz AS cutoff;

-- name: ListNodeProjectedIngestSessionsBefore :many
SELECT id::text AS session_id, tenant_id::text AS tenant_id, stream_internal_name
FROM foghorn.ingest_sessions
WHERE node_id = sqlc.arg(node_id) AND ended_at IS NULL AND projection_state = 'active'
  AND started_at < sqlc.arg(started_before)::timestamptz;

-- name: ListOpenProjectedIngestSessions :many
SELECT id::text AS session_id,tenant_id::text AS tenant_id,node_id,stream_internal_name,FALSE AS is_pull
FROM foghorn.ingest_sessions WHERE ended_at IS NULL AND projection_state='active'
UNION ALL
SELECT id::text AS session_id,tenant_id::text AS tenant_id,node_id,stream_internal_name,TRUE AS is_pull
FROM foghorn.pull_ingest_sessions WHERE ended_at IS NULL AND admission_state='active';

-- name: ListNodeIngestGenerations :many
SELECT s.id::text AS session_id, s.tenant_id::text AS tenant_id, s.stream_internal_name,
       (s.ended_at IS NOT NULL)::boolean AS ended, COALESCE(s.ended_reason, '')::text AS ended_reason,
       COALESCE(s.ended_at <= NOW() - make_interval(secs => sqlc.arg(settle_seconds)::float8), FALSE)::boolean AS settle_elapsed,
       COALESCE(a.id::text, '')::text AS active_generation, COALESCE(a.node_id, '')::text AS active_node_id,
       s.runtime_layout_version, COALESCE(NULLIF(s.runtime_name,''),'live+'||s.stream_internal_name)::text AS runtime_name
FROM foghorn.ingest_sessions s
LEFT JOIN foghorn.ingest_sessions a
  ON a.tenant_id = s.tenant_id AND a.stream_internal_name = s.stream_internal_name AND a.ended_at IS NULL
WHERE s.node_id = sqlc.arg(node_id) AND s.id = ANY(sqlc.arg(session_ids)::uuid[]);

-- name: ListRecentlyEndedPublishers :many
-- The tenant's sessions, optionally limited to stream names, that ended within
-- the window in which a node may still hold their publisher.
SELECT s.id::text AS session_id, s.node_id, s.stream_internal_name, COALESCE(s.ended_reason, '')::text AS ended_reason,
       COALESCE(NULLIF(s.runtime_name,''),'live+'||s.stream_internal_name)::text AS runtime_name
FROM foghorn.ingest_sessions s
WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid
  AND s.ended_at > NOW() - make_interval(secs => sqlc.arg(window_seconds)::float8)
  AND (cardinality(sqlc.arg(stream_names)::text[]) = 0 OR s.stream_internal_name = ANY(sqlc.arg(stream_names)::text[]))
ORDER BY s.ended_at DESC, s.id;

-- name: EndSupersededNodeIngestSession :one
UPDATE foghorn.ingest_sessions
SET ended_at = NOW(), ended_at_unix_millis = (EXTRACT(EPOCH FROM NOW()) * 1000)::bigint,
    ended_reason = 'superseded_by_new_node'
WHERE id = sqlc.arg(session_id)::text::uuid AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND node_id = sqlc.arg(node_id) AND ended_at IS NULL
RETURNING id::text AS session_id, COALESCE(stream_id::text, '')::text AS stream_id, projection_state,
          COALESCE(ingest_cluster_id, '')::text AS cluster_id, ended_at_unix_millis::bigint AS ended_at_unix_millis;

-- name: RetireIngestSession :one
UPDATE foghorn.ingest_sessions
SET ended_at = NOW(), ended_at_unix_millis = (EXTRACT(EPOCH FROM NOW()) * 1000)::bigint,
    ended_reason = sqlc.arg(ended_reason)::text
WHERE id = sqlc.arg(session_id)::text::uuid AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name) AND ended_at IS NULL
RETURNING node_id, start_trigger_uuid, COALESCE(stream_id::text, '')::text AS stream_id,
          projection_state, COALESCE(ingest_cluster_id, '')::text AS cluster_id, ended_at_unix_millis::bigint AS ended_at_unix_millis;

-- name: RetireIngestSessionByClaim :one
UPDATE foghorn.ingest_sessions
SET ended_at = NOW(), ended_at_unix_millis = (EXTRACT(EPOCH FROM NOW()) * 1000)::bigint,
    ended_reason = 'placement_claim_lost'
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND start_trigger_uuid = sqlc.arg(claim_token) AND ended_at IS NULL
RETURNING id::text AS session_id, node_id, COALESCE(stream_id::text, '')::text AS stream_id,
          COALESCE(NULLIF(runtime_name,''),'live+'||stream_internal_name)::text AS runtime_name,
          projection_state, COALESCE(ingest_cluster_id, '')::text AS cluster_id, ended_at_unix_millis::bigint AS ended_at_unix_millis;

-- name: IngestClaimOwnerEnded :one
SELECT COALESCE(
         bool_or(ingest_cluster_id = sqlc.arg(ingest_cluster_id)::text AND ended_at IS NOT NULL)
           AND NOT bool_or(ended_at IS NULL),
         false
       )::boolean AS ended
FROM foghorn.ingest_sessions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND start_trigger_uuid = sqlc.arg(claim_token);

-- name: IngestClaimOwnerState :one
SELECT COALESCE(bool_or(ingest_cluster_id = sqlc.arg(ingest_cluster_id)::text AND ended_at IS NOT NULL)
         AND NOT bool_or(ended_at IS NULL), false)::boolean AS ended,
       COALESCE(bool_or(ended_at IS NULL AND projection_state = 'active'), false)::boolean AS active,
       COALESCE(bool_or(ended_at IS NULL)
         AND bool_and(ended_at IS NOT NULL OR (
           ingest_cluster_id = sqlc.arg(ingest_cluster_id)::text AND node_id = sqlc.arg(node_id)::text
           AND projection_state = 'pending'
           AND started_at < NOW() - (sqlc.arg(admission_window_ms)::bigint * INTERVAL '1 millisecond')
         )), false)::boolean AS lapsed
FROM foghorn.ingest_sessions
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND start_trigger_uuid = sqlc.arg(claim_token);

-- name: EndLapsedPendingIngestSession :one
UPDATE foghorn.ingest_sessions
SET ended_at = NOW(), ended_at_unix_millis = (EXTRACT(EPOCH FROM NOW()) * 1000)::bigint,
    ended_reason = 'admission_lapsed'
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND stream_internal_name = sqlc.arg(stream_internal_name)
  AND node_id = sqlc.arg(node_id)
  AND start_trigger_uuid = sqlc.arg(claim_token)
  AND ended_at IS NULL AND projection_state = 'pending'
  AND started_at < NOW() - (sqlc.arg(admission_window_ms)::bigint * INTERVAL '1 millisecond')
RETURNING id::text AS session_id, COALESCE(stream_id::text, '')::text AS stream_id;

-- name: ListNeverProjectedIngestSessions :many
SELECT id::text AS session_id, tenant_id::text AS tenant_id, stream_internal_name,
       start_trigger_uuid
FROM foghorn.ingest_sessions
WHERE ended_at IS NULL AND projection_state = 'pending'
  AND started_at < NOW() - (sqlc.arg(older_than_ms)::bigint * INTERVAL '1 millisecond')
ORDER BY started_at
LIMIT 500;

-- name: RetireNeverProjectedIngestSession :one
UPDATE foghorn.ingest_sessions
SET ended_at = NOW(), ended_at_unix_millis = (EXTRACT(EPOCH FROM NOW()) * 1000)::bigint,
    ended_reason = 'projection_timeout'
WHERE id = sqlc.arg(session_id)::text::uuid AND tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND ended_at IS NULL AND projection_state = 'pending'
  AND started_at < NOW() - (sqlc.arg(older_than_ms)::bigint * INTERVAL '1 millisecond')
RETURNING node_id, COALESCE(stream_id::text, '')::text AS stream_id;

-- name: PurgeExpiredCloseTombstones :execrows
DELETE FROM foghorn.ingest_close_tombstones
WHERE created_at < NOW() - make_interval(secs => sqlc.arg(older_than_seconds)::double precision);

-- name: PurgeExpiredIngestAdmissionAbandonments :execrows
DELETE FROM foghorn.ingest_admission_abandonments
WHERE created_at < NOW() - make_interval(secs => sqlc.arg(older_than_seconds)::double precision)
  AND ((publisher_lease_settled_at IS NOT NULL AND publisher_sessions_settled_at IS NOT NULL) OR created_at < NOW() - INTERVAL '2 days');
