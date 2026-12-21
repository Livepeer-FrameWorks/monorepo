-- name: CountTenantLiveSessions :one
-- Legacy refresh timestamps store UTC without a time zone.
SELECT
  (SELECT COUNT(*) FROM commodore.auth_sessions session
   WHERE session.tenant_id = sqlc.arg(tenant_id)::uuid AND session.revoked_at IS NULL
     AND session.idle_expires_at > NOW() AND session.absolute_expires_at > NOW())::bigint AS sessions,
  (SELECT COUNT(*) FROM commodore.refresh_tokens token
   WHERE token.tenant_id = sqlc.arg(tenant_id)::uuid AND NOT COALESCE(token.revoked, false)
     AND token.expires_at > (NOW() AT TIME ZONE 'UTC'))::bigint AS refresh_tokens;

-- name: CountPendingKeyInvalidations :one
SELECT COUNT(*) FROM commodore.playback_policy_invalidation_outbox
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND status = 'pending' AND reason = 'key_revoked';

-- name: ListTenantEnabledPushTargetPage :many
-- Operator read; the encrypted URI is reduced to scheme and host by the caller.
-- A target of a deleted stream cannot push.
SELECT p.id::text AS id, p.stream_id::text AS stream_id, COALESCE(p.platform, '')::text AS platform,
  p.target_uri, COALESCE(p.status, '')::text AS status, p.created_at, p.last_pushed_at
FROM commodore.push_targets p
JOIN commodore.streams s ON s.id = p.stream_id AND s.tenant_id = p.tenant_id AND s.deleted_at IS NULL
WHERE p.tenant_id = sqlc.arg(tenant_id)::uuid AND p.is_enabled = true
  AND (sqlc.arg(after_id)::text = '' OR p.id > NULLIF(sqlc.arg(after_id)::text, '')::uuid)
ORDER BY p.id
LIMIT sqlc.arg(row_limit)::integer;

-- name: LockTenantPushTargetEnabled :one
SELECT COALESCE(p.is_enabled, false)::boolean AS is_enabled
FROM commodore.push_targets p
JOIN commodore.streams s ON s.id = p.stream_id AND s.tenant_id = p.tenant_id AND s.deleted_at IS NULL
WHERE p.id = sqlc.arg(id)::uuid AND p.tenant_id = sqlc.arg(tenant_id)::uuid
FOR UPDATE OF p;
