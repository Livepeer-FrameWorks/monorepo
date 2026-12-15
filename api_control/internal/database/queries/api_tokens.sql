-- name: ValidateAPITokenContext :one
-- Resolves a token and its owner in one read. The owner must belong to the
-- token's tenant. user_active, tenant_suspended and wallet_blocked are returned
-- rather than filtered so a deactivated owner's, suspended tenant's or blocked
-- wallet holder's token is refused as a deactivated account. touch_due says whether last_used_at is old enough for
-- TouchAPITokenLastUsed to write it.
SELECT t.id::text AS id,
       t.user_id::text AS user_id,
       t.tenant_id::text AS tenant_id,
       t.permissions,
       COALESCE(u.email::text, ''::text)::text AS email,
       COALESCE(u.role, ''::varchar)::varchar AS role,
       u.platform_operator,
       EXISTS (
           SELECT 1 FROM commodore.tenant_account_states account
           WHERE account.tenant_id = t.tenant_id AND account.suspended_at IS NOT NULL
       )::boolean AS tenant_suspended,
       COALESCE(u.is_active, false)::boolean AS user_active,
       EXISTS (
           SELECT 1 FROM commodore.wallet_identities w
           JOIN commodore.platform_blocklist b
             ON b.entry_type = 'wallet_address' AND b.value = w.wallet_address
            AND (b.expires_at IS NULL OR b.expires_at > NOW())
           WHERE w.user_id = t.user_id AND w.tenant_id = t.tenant_id
       )::boolean AS wallet_blocked,
       (t.last_used_at IS NULL OR t.last_used_at < NOW() - INTERVAL '1 minute')::boolean AS touch_due
FROM commodore.api_tokens t
JOIN commodore.users u ON u.id = t.user_id AND u.tenant_id = t.tenant_id
WHERE t.token_value = sqlc.arg(token_hash)
  AND t.is_active = true
  AND (t.expires_at IS NULL OR t.expires_at > NOW());

-- name: TouchAPITokenLastUsed :exec
-- last_used_at has one-minute resolution, so a token polled many times a
-- minute writes its row at most once a minute.
UPDATE commodore.api_tokens
SET last_used_at = NOW()
WHERE id = sqlc.arg(token_id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '1 minute');

-- name: InsertAPIToken :exec
INSERT INTO commodore.api_tokens
    (id, tenant_id, user_id, token_value, token_name, permissions, is_active, expires_at)
VALUES
    (sqlc.arg(token_id)::uuid,
     sqlc.arg(tenant_id)::uuid,
     sqlc.arg(user_id)::uuid,
     sqlc.arg(token_hash),
     sqlc.arg(token_name),
     sqlc.arg(permissions)::text[],
     true,
     sqlc.narg(expires_at)::timestamp);

-- name: CountAPITokensForUser :one
SELECT COUNT(*)::integer
FROM commodore.api_tokens
WHERE (user_id = sqlc.arg(user_id)::uuid OR sqlc.arg(tenant_manager)::boolean)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListAPITokensForward :many
SELECT id::text, token_name, permissions,
       CASE WHEN is_active AND (expires_at IS NULL OR expires_at > NOW()) THEN 'active' ELSE 'inactive' END::text AS status,
       last_used_at, expires_at, created_at
FROM commodore.api_tokens
WHERE (user_id = sqlc.arg(user_id)::uuid OR sqlc.arg(tenant_manager)::boolean)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit);

-- name: ListAPITokensForwardAfter :many
SELECT id::text, token_name, permissions,
       CASE WHEN is_active AND (expires_at IS NULL OR expires_at > NOW()) THEN 'active' ELSE 'inactive' END::text AS status,
       last_used_at, expires_at, created_at
FROM commodore.api_tokens
WHERE (user_id = sqlc.arg(user_id)::uuid OR sqlc.arg(tenant_manager)::boolean)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND created_at <= sqlc.arg(cursor_time)::timestamp
  AND (created_at < sqlc.arg(cursor_time)::timestamp OR id < sqlc.arg(cursor_id)::uuid)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit);

-- name: ListAPITokensBackward :many
SELECT id::text, token_name, permissions,
       CASE WHEN is_active AND (expires_at IS NULL OR expires_at > NOW()) THEN 'active' ELSE 'inactive' END::text AS status,
       last_used_at, expires_at, created_at
FROM commodore.api_tokens
WHERE (user_id = sqlc.arg(user_id)::uuid OR sqlc.arg(tenant_manager)::boolean)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(row_limit);

-- name: ListAPITokensBackwardBefore :many
SELECT id::text, token_name, permissions,
       CASE WHEN is_active AND (expires_at IS NULL OR expires_at > NOW()) THEN 'active' ELSE 'inactive' END::text AS status,
       last_used_at, expires_at, created_at
FROM commodore.api_tokens
WHERE (user_id = sqlc.arg(user_id)::uuid OR sqlc.arg(tenant_manager)::boolean)
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND created_at >= sqlc.arg(cursor_time)::timestamp
  AND (created_at > sqlc.arg(cursor_time)::timestamp OR id > sqlc.arg(cursor_id)::uuid)
ORDER BY created_at ASC, id ASC
LIMIT sqlc.arg(row_limit);

-- name: RevokeAPIToken :one
-- was_active is the state before this update, so a repeated revoke is
-- recognisable as no change.
WITH target AS (
    SELECT id, is_active
    FROM commodore.api_tokens
    WHERE id = sqlc.arg(token_id)::uuid
      AND (user_id = sqlc.arg(user_id)::uuid OR sqlc.arg(tenant_manager)::boolean)
      AND tenant_id = sqlc.arg(tenant_id)::uuid
    FOR UPDATE
)
UPDATE commodore.api_tokens AS t
SET is_active = false, updated_at = NOW()
FROM target
WHERE t.id = target.id
RETURNING t.token_name, target.is_active AS was_active;
