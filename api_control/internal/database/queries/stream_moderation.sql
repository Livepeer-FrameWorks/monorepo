-- name: GetOperatorStreamByID :one
-- Operator read of any tenant's stream; platform-operator callers only.
SELECT s.id::text AS id, s.tenant_id::text AS tenant_id, s.user_id::text AS user_id, s.title,
       s.internal_name, s.playback_id::text AS playback_id, s.ingest_mode,
       COALESCE(s.active_ingest_cluster_id, '')::text AS active_ingest_cluster_id,
       COALESCE(s.last_ingest_cluster_id, '')::text AS last_ingest_cluster_id,
       s.active_ingest_cluster_updated_at, s.created_at,
       EXISTS (SELECT 1 FROM commodore.tenant_account_states account
               WHERE account.tenant_id = s.tenant_id AND account.suspended_at IS NOT NULL)::boolean AS tenant_suspended,
       COALESCE(b.reason, '')::text AS block_reason, COALESCE(b.blocked_by, '')::text AS blocked_by, b.blocked_at
FROM commodore.streams s
LEFT JOIN commodore.stream_operator_blocks b ON b.stream_id = s.id
WHERE s.id = sqlc.arg(stream_id)::uuid AND s.deleted_at IS NULL;

-- name: GetOperatorStreamIDByPlaybackID :one
SELECT id::text
FROM commodore.streams
WHERE lower(playback_id::text) = lower(sqlc.arg(playback_id)::text) AND deleted_at IS NULL;

-- name: InsertStreamOperatorBlock :execrows
-- Zero rows when the stream is already blocked; the first block's reason stays.
INSERT INTO commodore.stream_operator_blocks (stream_id, tenant_id, reason, blocked_by)
VALUES (sqlc.arg(stream_id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(reason)::text, sqlc.arg(blocked_by)::text)
ON CONFLICT (stream_id) DO NOTHING;

-- name: DeleteStreamOperatorBlock :execrows
DELETE FROM commodore.stream_operator_blocks
WHERE stream_id = sqlc.arg(stream_id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: EnqueueLiveStreamAuthorityRefresh :exec
SELECT commodore.enqueue_live_stream_media_authority_refresh(
    sqlc.arg(stream_id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(reason)::text);

-- name: LockOperatorIngestStopTarget :one
-- LockIngestStopTarget without the owner predicate, for an operator stop.
SELECT id::text, internal_name, ingest_mode, active_ingest_claim_id,
       COALESCE(NULLIF(active_ingest_control_cell_id, ''), active_ingest_cluster_id, '')::text AS control_cell_id,
       -- A released claim keeps its release time. A node may hold the publisher
       -- of a session that ended this recently.
       COALESCE(active_ingest_claim_id IS NULL AND active_ingest_cluster_updated_at > NOW() - INTERVAL '15 minutes', FALSE)::boolean AS claim_recently_released
FROM commodore.streams
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND id = sqlc.arg(stream_id)::uuid AND deleted_at IS NULL
FOR UPDATE;

-- name: ListWithheldAssetKeys :many
-- Thumbnail asset keys Chandler must not serve publicly: every stream an
-- operator blocked with the clips, DVR recordings, DVR chapters and VOD assets
-- made from it, and the streams and every asset of every suspended tenant.
SELECT b.stream_id::text AS asset_key
FROM commodore.stream_operator_blocks b
UNION
SELECT c.clip_hash::text
FROM commodore.stream_operator_blocks b
JOIN commodore.clips c ON c.tenant_id = b.tenant_id AND c.stream_id = b.stream_id
UNION
SELECT d.dvr_hash::text
FROM commodore.stream_operator_blocks b
JOIN commodore.dvr_recordings d ON d.tenant_id = b.tenant_id AND d.stream_id = b.stream_id
UNION
SELECT ch.artifact_hash::text
FROM commodore.stream_operator_blocks b
JOIN commodore.dvr_recordings d ON d.tenant_id = b.tenant_id AND d.stream_id = b.stream_id
JOIN commodore.dvr_chapter_playback ch ON ch.tenant_id = d.tenant_id AND ch.dvr_hash = d.dvr_hash
UNION
SELECT v.vod_hash::text
FROM commodore.stream_operator_blocks b
JOIN commodore.vod_assets v ON v.tenant_id = b.tenant_id AND v.stream_id = b.stream_id
UNION
SELECT s.id::text
FROM commodore.tenant_account_states t
JOIN commodore.streams s ON s.tenant_id = t.tenant_id
WHERE t.suspended_at IS NOT NULL
UNION
SELECT c.clip_hash::text
FROM commodore.tenant_account_states t
JOIN commodore.clips c ON c.tenant_id = t.tenant_id
WHERE t.suspended_at IS NOT NULL
UNION
SELECT d.dvr_hash::text
FROM commodore.tenant_account_states t
JOIN commodore.dvr_recordings d ON d.tenant_id = t.tenant_id
WHERE t.suspended_at IS NOT NULL
UNION
SELECT v.vod_hash::text
FROM commodore.tenant_account_states t
JOIN commodore.vod_assets v ON v.tenant_id = t.tenant_id
WHERE t.suspended_at IS NOT NULL
UNION
SELECT ch.artifact_hash::text
FROM commodore.tenant_account_states t
JOIN commodore.dvr_chapter_playback ch ON ch.tenant_id = t.tenant_id
WHERE t.suspended_at IS NOT NULL;

-- name: IsStreamOperatorBlocked :one
SELECT EXISTS(SELECT 1 FROM commodore.stream_operator_blocks
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND stream_id = sqlc.arg(stream_id)::uuid)::boolean;
