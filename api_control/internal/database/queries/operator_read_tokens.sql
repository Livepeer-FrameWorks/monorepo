-- name: CreateOperatorReadToken :one
INSERT INTO commodore.operator_read_tokens (token_hash, token_prefix, name, scope, created_by, expires_at)
VALUES (sqlc.arg(token_hash)::text, sqlc.arg(token_prefix)::text, sqlc.arg(name)::text, sqlc.arg(scope)::text,
        sqlc.arg(created_by)::uuid, sqlc.arg(expires_at)::timestamptz)
RETURNING id::text AS id, created_at;

-- name: ListOperatorReadTokens :many
SELECT id::text AS id, token_prefix, name, scope, created_by::text AS created_by, created_at, expires_at, revoked_at, last_used_at
FROM commodore.operator_read_tokens
ORDER BY created_at DESC, id
LIMIT sqlc.arg(max_rows)::integer;

-- name: RevokeOperatorReadToken :one
-- A token that is already revoked keeps its first revocation.
UPDATE commodore.operator_read_tokens
SET revoked_at = NOW(), revoked_by = sqlc.arg(revoked_by)::text
WHERE id = sqlc.arg(id)::uuid AND revoked_at IS NULL
RETURNING id::text AS id;

-- name: FindUsableOperatorReadToken :one
-- A token also stops working when its creator is no longer an active platform operator.
SELECT token.id::text AS id,
       (token.last_used_at IS NULL OR token.last_used_at < NOW() - INTERVAL '5 minutes')::boolean AS touch_due
FROM commodore.operator_read_tokens token
JOIN commodore.users creator ON creator.id = token.created_by AND creator.is_active AND creator.platform_operator
WHERE token.token_hash = sqlc.arg(token_hash)::text AND token.scope = sqlc.arg(scope)::text
  AND token.revoked_at IS NULL AND token.expires_at > NOW();

-- name: TouchOperatorReadToken :exec
UPDATE commodore.operator_read_tokens SET last_used_at = NOW() WHERE id = sqlc.arg(id)::uuid;
