-- name: GetStreamAdmissionByKey :one
-- is_active is false for every user of a suspended tenant.
SELECT s.id, s.user_id, s.tenant_id, s.internal_name,
       (COALESCE(u.is_active, false) AND NOT EXISTS (
           SELECT 1 FROM commodore.tenant_account_states account
           WHERE account.tenant_id = s.tenant_id AND account.suspended_at IS NOT NULL
       ))::boolean AS is_active, s.is_recording_enabled, s.playback_id, s.ingest_mode,
       s.dvr_chapter_mode, s.dvr_chapter_interval_seconds,
       COALESCE(s.last_ingest_cluster_id, '')::text AS last_ingest_cluster_id,
       EXISTS (SELECT 1 FROM commodore.stream_operator_blocks b WHERE b.stream_id = s.id)::boolean AS operator_blocked
FROM commodore.streams s
JOIN commodore.users u ON s.user_id = u.id
WHERE s.stream_key = $1 AND s.deleted_at IS NULL;

-- name: AcquireIngestClaim :one
WITH held AS (
    SELECT current_stream.id,
           current_stream.active_ingest_cluster_id AS prev_cluster,
           current_stream.active_ingest_claim_id AS prev_token,
           current_stream.active_ingest_node_id AS prev_node, current_stream.active_ingest_control_cell_id AS prev_cell,
           COALESCE(
               current_stream.active_ingest_cluster_id IS NOT NULL
               AND current_stream.active_ingest_cluster_id <> ''
               AND current_stream.active_ingest_cluster_updated_at IS NOT NULL
               AND current_stream.active_ingest_cluster_updated_at >= NOW() - (sqlc.arg(lease_seconds)::bigint * INTERVAL '1 second'),
               false
           )::boolean AS prev_fresh
    FROM commodore.streams current_stream
    WHERE current_stream.stream_key = sqlc.arg(lookup_stream_key)
      AND current_stream.deleted_at IS NULL
    FOR UPDATE
)
UPDATE commodore.streams s
SET active_ingest_cluster_id = sqlc.arg(cluster_id),
    active_ingest_cluster_updated_at = NOW(),
    active_ingest_claim_id = sqlc.arg(claim_token),
    active_ingest_node_id = CASE WHEN sqlc.narg(node_id)::text IS NOT NULL THEN sqlc.narg(node_id)::text WHEN active_ingest_cluster_id=sqlc.arg(cluster_id) AND active_ingest_claim_id=sqlc.arg(claim_token) THEN active_ingest_node_id ELSE NULL END,
    active_ingest_control_cell_id = CASE WHEN sqlc.narg(control_cell_id)::text IS NOT NULL THEN sqlc.narg(control_cell_id)::text WHEN active_ingest_cluster_id=sqlc.arg(cluster_id) AND active_ingest_claim_id=sqlc.arg(claim_token) THEN active_ingest_control_cell_id ELSE NULL END,
    updated_at = NOW()
FROM held
WHERE s.id = held.id
  AND (
      NOT held.prev_fresh
      OR (held.prev_cluster = sqlc.arg(cluster_id) AND held.prev_token = sqlc.arg(claim_token)
          AND (sqlc.narg(node_id)::text IS NULL OR (held.prev_node IS NULL AND held.prev_cell IS NULL)
            OR (held.prev_node=sqlc.narg(node_id)::text AND held.prev_cell=sqlc.narg(control_cell_id)::text)))
  )
RETURNING held.prev_cluster, held.prev_token, held.prev_fresh, s.publisher_lease_epoch;

-- name: GetActiveIngestClaim :one
SELECT active_ingest_cluster_id, active_ingest_claim_id
FROM commodore.streams
WHERE stream_key = $1
  AND deleted_at IS NULL;

-- name: ResolveStreamContextByIdentifier :one
SELECT s.id, s.user_id, s.tenant_id, s.internal_name,
       u.is_active, s.is_recording_enabled, s.playback_id, s.ingest_mode,
       s.requires_auth, s.active_ingest_cluster_id,
       COALESCE(
           s.active_ingest_cluster_updated_at > NOW() - (sqlc.arg(lease_seconds)::bigint * INTERVAL '1 second'),
           false
       )::boolean AS lease_fresh,
       s.dvr_chapter_mode, s.dvr_chapter_interval_seconds,
       COALESCE(s.last_ingest_cluster_id, '')::text AS last_ingest_cluster_id,
       EXISTS (
           SELECT 1 FROM commodore.tenant_account_states suspension
           WHERE suspension.tenant_id = s.tenant_id AND suspension.suspended_at IS NOT NULL
       )::boolean AS tenant_suspended,
       EXISTS (SELECT 1 FROM commodore.stream_operator_blocks b WHERE b.stream_id = s.id)::boolean AS operator_blocked
FROM commodore.streams s
JOIN commodore.users u ON s.user_id = u.id
WHERE CASE sqlc.arg(identifier_kind)::text
    WHEN 'stream_id' THEN s.id::text = sqlc.arg(identifier_value)::text
    WHEN 'playback_id' THEN lower(s.playback_id::text) = lower(sqlc.arg(identifier_value)::text)
    WHEN 'internal_name' THEN s.internal_name = sqlc.arg(identifier_value)::text
    WHEN 'stream_key' THEN s.stream_key = sqlc.arg(identifier_value)::text
    ELSE false
END
AND NOT EXISTS (SELECT 1 FROM commodore.tenant_account_states account WHERE account.tenant_id=s.tenant_id AND account.closed_at IS NOT NULL)
AND (sqlc.arg(identifier_kind)::text <> 'stream_key' OR s.deleted_at IS NULL);
