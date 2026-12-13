-- name: ListTenantPullSourcesForInventory :many
-- Operator inventory read; the encrypted URI is reduced to scheme and host by the caller.
SELECT p.stream_id::text AS stream_id, p.source_uri_enc, p.enabled, p.created_at
FROM commodore.streams s
JOIN commodore.stream_pull_sources p ON p.stream_id = s.id
WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid
  AND s.deleted_at IS NULL
ORDER BY p.stream_id
LIMIT sqlc.arg(row_limit)::integer;

-- name: ListTenantMistSourcesForInventory :many
-- Operator inventory read; the literal source is reduced to its scheme by the caller.
SELECT m.stream_id::text AS stream_id, m.source_spec, m.source_kind, m.created_at
FROM commodore.streams s
JOIN commodore.stream_mist_sources m ON m.stream_id = s.id
WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid
  AND s.deleted_at IS NULL
ORDER BY m.stream_id
LIMIT sqlc.arg(row_limit)::integer;

-- name: ListTenantPushTargetsForInventory :many
-- Operator inventory read; the encrypted URI is reduced to scheme and host by the caller.
SELECT p.id::text AS id, p.stream_id::text AS stream_id, COALESCE(p.platform, '')::text AS platform,
  p.target_uri, COALESCE(p.is_enabled, false)::boolean AS is_enabled,
  COALESCE(p.status, '')::text AS status, p.created_at, p.last_pushed_at
FROM commodore.push_targets p
WHERE p.tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY p.stream_id, p.id
LIMIT sqlc.arg(row_limit)::integer;

-- name: GetTenantArtifactTotals :one
-- Counts include artifacts still being processed or deleted on the edge.
SELECT
  (SELECT count(*) FROM commodore.clips c WHERE c.tenant_id = sqlc.arg(tenant_id)::uuid)::bigint AS clip_count,
  (SELECT COALESCE(sum(c.size_bytes), 0) FROM commodore.clips c WHERE c.tenant_id = sqlc.arg(tenant_id)::uuid)::bigint AS clip_bytes,
  (SELECT count(*) FROM commodore.clips c WHERE c.tenant_id = sqlc.arg(tenant_id)::uuid AND c.created_at >= sqlc.arg(since)::timestamp)::bigint AS clip_created,
  (SELECT count(*) FROM commodore.dvr_recordings d WHERE d.tenant_id = sqlc.arg(tenant_id)::uuid)::bigint AS dvr_count,
  (SELECT COALESCE(sum(d.size_bytes), 0) FROM commodore.dvr_recordings d WHERE d.tenant_id = sqlc.arg(tenant_id)::uuid)::bigint AS dvr_bytes,
  (SELECT count(*) FROM commodore.dvr_recordings d WHERE d.tenant_id = sqlc.arg(tenant_id)::uuid AND d.created_at >= sqlc.arg(since)::timestamp)::bigint AS dvr_created,
  (SELECT count(*) FROM commodore.vod_assets v WHERE v.tenant_id = sqlc.arg(tenant_id)::uuid)::bigint AS vod_count,
  (SELECT COALESCE(sum(v.size_bytes), 0) FROM commodore.vod_assets v WHERE v.tenant_id = sqlc.arg(tenant_id)::uuid)::bigint AS vod_bytes,
  (SELECT count(*) FROM commodore.vod_assets v WHERE v.tenant_id = sqlc.arg(tenant_id)::uuid AND v.created_at >= sqlc.arg(since)::timestamp)::bigint AS vod_created;

-- name: ListStreamAbuseContexts :many
-- Foghorn's abuse evaluator reads the streams of one tenant at a time; a stream
-- of another tenant matches nothing.
SELECT s.id::text AS stream_id, s.title, s.playback_id::text AS playback_id
FROM commodore.streams s
WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid
  AND s.id = ANY(sqlc.arg(stream_ids)::uuid[])
  AND s.deleted_at IS NULL;

-- name: ListStreamPullSourcesForAbuse :many
-- The encrypted URI is reduced to scheme and host by the caller.
SELECT p.stream_id::text AS stream_id, p.source_uri_enc, p.enabled
FROM commodore.streams s
JOIN commodore.stream_pull_sources p ON p.stream_id = s.id
WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid
  AND s.id = ANY(sqlc.arg(stream_ids)::uuid[])
  AND s.deleted_at IS NULL;

-- name: ListStreamMistSourcesForAbuse :many
-- The literal source is reduced to its scheme by the caller.
SELECT m.stream_id::text AS stream_id, m.source_spec, m.source_kind
FROM commodore.streams s
JOIN commodore.stream_mist_sources m ON m.stream_id = s.id
WHERE s.tenant_id = sqlc.arg(tenant_id)::uuid
  AND s.id = ANY(sqlc.arg(stream_ids)::uuid[])
  AND s.deleted_at IS NULL;

-- name: ListStreamPushTargetsForAbuse :many
-- The encrypted URI is reduced to scheme and host by the caller.
SELECT p.id::text AS id, p.stream_id::text AS stream_id, COALESCE(p.platform, '')::text AS platform,
  p.target_uri, COALESCE(p.is_enabled, false)::boolean AS is_enabled, COALESCE(p.status, '')::text AS status
FROM commodore.push_targets p
WHERE p.tenant_id = sqlc.arg(tenant_id)::uuid
  AND p.stream_id = ANY(sqlc.arg(stream_ids)::uuid[])
ORDER BY p.stream_id, p.id;
