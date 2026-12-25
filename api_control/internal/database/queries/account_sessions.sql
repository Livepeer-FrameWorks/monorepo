-- name: GetWalletIdentityByAddress :one
SELECT tenant_id, user_id
FROM commodore.wallet_identities
WHERE chain_type = $1 AND wallet_address = $2;

-- name: GetAuthSessionWalletID :one
SELECT id FROM commodore.wallet_identities
WHERE tenant_id = $1 AND user_id = $2 AND chain_type = 'ethereum' AND wallet_address = $3;

-- name: HasUserWallet :one
SELECT EXISTS (SELECT 1 FROM commodore.wallet_identities
WHERE tenant_id = $1 AND user_id = $2 AND chain_type = 'ethereum' AND wallet_address = $3);

-- name: TouchWalletIdentityAuth :exec
UPDATE commodore.wallet_identities
SET last_auth_at = NOW()
WHERE chain_type = $1 AND wallet_address = $2;

-- name: InsertWalletUser :exec
INSERT INTO commodore.users (
    id, tenant_id, email, password_hash,
    role, is_active, verified,
    first_name, last_name,
    created_at, updated_at
)
VALUES ($1, $2, NULL, '', 'owner', true, true, $3, '', NOW(), NOW());

-- name: InsertWalletIdentity :exec
INSERT INTO commodore.wallet_identities (
    id, wallet_address, chain_type, tenant_id, user_id, created_at, last_auth_at
)
VALUES (gen_random_uuid(), $1, $2, $3, $4, NOW(), NOW());

-- name: GetLoginUserByEmail :one
-- is_active is false for every user of a suspended tenant.
-- A value is read by its key here, because NOT EXISTS can be planned as a scan
-- of every account state.
SELECT
    id,
    tenant_id,
    COALESCE(email::text, '')::text AS email,
    COALESCE(password_hash, '')::text AS password_hash,
    first_name,
    last_name,
    COALESCE(role, 'member')::text AS role,
    COALESCE(permissions, ARRAY[]::text[])::text[] AS permissions,
    (COALESCE(is_active, false) AND COALESCE((
        SELECT account.suspended_at IS NULL FROM commodore.tenant_account_states account
        WHERE account.tenant_id = users.tenant_id
    ), true))::boolean AS is_active,
    COALESCE(verified, false)::boolean AS verified,
    created_at,
    updated_at,
    platform_operator
FROM commodore.users
WHERE lower(email::text) = lower(sqlc.narg(email)::text)
  AND email IS NOT NULL;

-- name: TouchUserLastLogin :exec
UPDATE commodore.users
SET last_login_at = NOW()
WHERE id = $1 AND tenant_id = $2;

-- name: InsertRefreshToken :exec
-- Legacy refresh timestamps store UTC without a time zone.
INSERT INTO commodore.refresh_tokens (tenant_id, user_id, token_hash, expires_at, created_at)
VALUES ($1, $2, $3, sqlc.arg(expires_at)::timestamptz AT TIME ZONE 'UTC', NOW() AT TIME ZONE 'UTC');

-- name: FindUserIDByEmail :one
SELECT id
FROM commodore.users
WHERE lower(email::text) = lower(sqlc.narg(email)::text)
  AND email IS NOT NULL;

-- name: FindUserIDByCanonicalEmail :one
-- The user whose mailbox any of the given spellings of one address delivers to.
-- The order does not matter to the caller. Without it the planner expects LIMIT to
-- end a scan of the whole table early and does not use the index on canonical_email.
SELECT id, tenant_id::text AS tenant_id
FROM commodore.users
WHERE commodore.canonical_email(email::text)
      = ANY(ARRAY(SELECT commodore.canonical_email(spelling) FROM unnest(sqlc.arg(spellings)::text[]) AS spelling))
  AND email IS NOT NULL
ORDER BY commodore.canonical_email(email::text)
LIMIT 1;

-- name: CountUsersForTenant :one
SELECT COUNT(*)::integer
FROM commodore.users
WHERE tenant_id = $1;

-- name: InsertRegisteredUser :exec
INSERT INTO commodore.users (
    id, tenant_id, email, password_hash, first_name, last_name,
    role, permissions, is_active, verified, verification_token, token_expires_at,
    terms_version, terms_accepted_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, true, false, $9, $10, $11, $12);

-- name: GetUserProfile :one
-- is_active is false for every user of a suspended tenant.
SELECT
    id,
    tenant_id,
    COALESCE(email::text, '')::text AS email,
    first_name,
    last_name,
    COALESCE(role, 'member')::text AS role,
    COALESCE(permissions, ARRAY[]::text[])::text[] AS permissions,
    (COALESCE(is_active, false) AND NOT EXISTS (
        SELECT 1 FROM commodore.tenant_account_states account
        WHERE account.tenant_id = users.tenant_id AND account.suspended_at IS NOT NULL
    ))::boolean AS is_active,
    COALESCE(verified, false)::boolean AS verified,
    last_login_at,
    created_at,
    updated_at,
    platform_operator
FROM commodore.users
WHERE users.id = $1 AND users.tenant_id = $2;

-- name: ListUserWallets :many
SELECT id, wallet_address, created_at, last_auth_at
FROM commodore.wallet_identities
WHERE user_id = $1 AND tenant_id = $2
ORDER BY created_at DESC;

-- name: DeleteRefreshTokensForUser :exec
DELETE FROM commodore.refresh_tokens
WHERE user_id = $1 AND tenant_id = $2;

-- name: LockRefreshTokenByHash :one
SELECT
    id,
    user_id,
    tenant_id,
    COALESCE(revoked, false)::boolean AS revoked,
    rotated_at,
    replaced_by
FROM commodore.refresh_tokens
WHERE token_hash = $1 AND expires_at > (NOW() AT TIME ZONE 'UTC')
FOR UPDATE;

-- name: GetRefreshTokenSuccessorState :one
SELECT COALESCE(revoked, false)::boolean AS revoked
FROM commodore.refresh_tokens
WHERE id = $1;

-- name: RevokeUserSessions :one
UPDATE commodore.users
SET sessions_revoked_at = GREATEST(sessions_revoked_at, clock_timestamp())
WHERE id = $1 AND tenant_id = $2
RETURNING sessions_revoked_at;

-- name: ListSessionRevocationsSince :many
-- Platform-wide by design: Gateway replicas refuse every tenant's signed-out
-- session tokens, so this read spans tenants. is_active is false for every
-- user of a suspended tenant.
-- A value is read by its key here, because NOT EXISTS can be planned as a scan
-- of every account state.
SELECT id, tenant_id, sessions_revoked_at,
    (COALESCE(is_active, false) AND COALESCE((
        SELECT account.suspended_at IS NULL FROM commodore.tenant_account_states account
        WHERE account.tenant_id = users.tenant_id
    ), true))::boolean AS is_active
FROM commodore.users
WHERE sessions_revoked_at > $1
ORDER BY sessions_revoked_at;

-- name: GetUserSessionState :one
-- is_active is false for every user of a suspended tenant.
SELECT
    (COALESCE(is_active, false) AND NOT EXISTS (
        SELECT 1 FROM commodore.tenant_account_states account
        WHERE account.tenant_id = users.tenant_id AND account.suspended_at IS NOT NULL
    ))::boolean AS is_active,
    sessions_revoked_at
FROM commodore.users
WHERE users.id = $1 AND users.tenant_id = $2;

-- name: RevokeRefreshTokensForUser :exec
UPDATE commodore.refresh_tokens
SET revoked = true
WHERE user_id = $1 AND tenant_id = $2;

-- name: GetRefreshUser :one
-- is_active is false for every user of a suspended tenant.
SELECT
    COALESCE(email::text, '')::text AS email,
    COALESCE(role, 'member')::text AS role,
    COALESCE(permissions, ARRAY[]::text[])::text[] AS permissions,
    first_name,
    last_name,
    (COALESCE(is_active, false) AND NOT EXISTS (
        SELECT 1 FROM commodore.tenant_account_states account
        WHERE account.tenant_id = users.tenant_id AND account.suspended_at IS NOT NULL
    ))::boolean AS is_active,
    COALESCE(verified, false)::boolean AS verified,
    created_at,
    updated_at,
    platform_operator
FROM commodore.users
WHERE users.id = $1 AND users.tenant_id = $2;

-- name: InsertRotatedRefreshToken :one
INSERT INTO commodore.refresh_tokens (tenant_id, user_id, token_hash, expires_at, created_at)
VALUES ($1, $2, $3, sqlc.arg(expires_at)::timestamptz AT TIME ZONE 'UTC', NOW() AT TIME ZONE 'UTC')
RETURNING id;

-- name: RotateRefreshToken :exec
UPDATE commodore.refresh_tokens
SET revoked = true, rotated_at = NOW() AT TIME ZONE 'UTC', replaced_by = $2
WHERE id = $1;

-- name: RevokeRefreshTokenByID :exec
UPDATE commodore.refresh_tokens
SET revoked = true
WHERE id = $1;

-- name: RelinkRefreshToken :exec
UPDATE commodore.refresh_tokens
SET replaced_by = $2
WHERE id = $1;
