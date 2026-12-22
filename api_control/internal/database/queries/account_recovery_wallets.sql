-- name: GetVerificationUser :one
SELECT id, tenant_id
FROM commodore.users
WHERE verification_token = $1
  AND verified = false
  AND token_expires_at > NOW();

-- name: VerifyUserEmail :execrows
-- The used token hash stays on the verified row so a repeated click on the
-- same link can be told apart from an invalid token (see
-- IsVerificationTokenOfVerifiedUser). GetVerificationUser only matches
-- unverified rows, so the kept hash never verifies anything again.
UPDATE commodore.users
SET verified = true,
    token_expires_at = NULL,
    updated_at = NOW()
WHERE id = sqlc.arg(id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND verification_token = sqlc.arg(verification_token)
  AND verified = FALSE
  AND token_expires_at > NOW();

-- name: IsVerificationTokenOfVerifiedUser :one
SELECT EXISTS (
    SELECT 1
    FROM commodore.users
    WHERE verification_token = sqlc.arg(verification_token)::text
      AND verified = true
)::boolean AS verified;

-- name: GetVerificationResendUser :one
SELECT id, tenant_id::text AS tenant_id, COALESCE(verified, false)::boolean AS verified, token_expires_at
FROM commodore.users
WHERE lower(email::text) = lower(sqlc.narg(email)::text)
  AND email IS NOT NULL;

-- name: UpdateVerificationTokenIfAllowed :execrows
UPDATE commodore.users
SET verification_token = sqlc.arg(verification_token),
    token_expires_at = sqlc.arg(token_expires_at),
    updated_at = NOW()
WHERE id = sqlc.arg(id)
  AND verified = FALSE
  AND (
    token_expires_at IS NULL
    OR token_expires_at <= sqlc.arg(cooldown_cutoff)
  );

-- name: SetPasswordResetToken :exec
UPDATE commodore.users
SET reset_token = $1, reset_token_expires = $2, updated_at = NOW()
WHERE id = $3;

-- name: SetPasswordResetTokenIfAllowed :execrows
UPDATE commodore.users
SET reset_token = sqlc.arg(reset_token),
    reset_token_expires = sqlc.arg(reset_token_expires),
    updated_at = NOW()
WHERE id = sqlc.arg(id)
  AND (
    reset_token_expires IS NULL
    OR reset_token_expires <= sqlc.arg(cooldown_cutoff)
  );

-- name: FindUserByResetToken :one
SELECT id
FROM commodore.users
WHERE reset_token = $1 AND reset_token_expires > NOW();

-- name: ResetUserPassword :one
UPDATE commodore.users
SET password_hash = sqlc.arg(password_hash),
    reset_token = NULL,
    reset_token_expires = NULL,
    updated_at = NOW()
WHERE id = sqlc.arg(id)
  AND reset_token = sqlc.arg(reset_token)
  AND reset_token_expires > NOW()
RETURNING tenant_id;

-- name: UpdateUserFirstName :exec
UPDATE commodore.users
SET first_name = $1, updated_at = NOW()
WHERE id = $2 AND tenant_id = $3;

-- name: UpdateUserLastName :exec
UPDATE commodore.users
SET last_name = $1, updated_at = NOW()
WHERE id = $2 AND tenant_id = $3;

-- name: UpdateUserName :exec
UPDATE commodore.users
SET first_name = $1, last_name = $2, updated_at = NOW()
WHERE id = $3 AND tenant_id = $4;

-- name: GetNewsletterUser :one
SELECT email, first_name, last_name
FROM commodore.users
WHERE id = $1 AND tenant_id = $2;

-- name: GetUserEmail :one
SELECT email
FROM commodore.users
WHERE id = $1 AND tenant_id = $2;

-- name: InsertWalletChallenge :exec
INSERT INTO commodore.wallet_auth_challenges (
    wallet_address, chain_id, message_hash, expires_at
)
VALUES ($1, $2, $3, $4);

-- name: ConsumeWalletChallenge :one
UPDATE commodore.wallet_auth_challenges
SET consumed_at = NOW()
WHERE wallet_address = $1
  AND message_hash = $2
  AND consumed_at IS NULL
  AND expires_at > NOW()
RETURNING id;

-- name: ListExpiredWalletChallengeKeys :many
-- Challenges are issued before sign-in and carry no tenant; discovery is platform-wide.
SELECT id FROM commodore.wallet_auth_challenges
WHERE consumed_at IS NULL
  AND expires_at < ((NOW() AT TIME ZONE 'UTC') - INTERVAL '24 hours')
ORDER BY expires_at LIMIT sqlc.arg(batch_size);

-- name: ListConsumedWalletChallengeKeys :many
SELECT id FROM commodore.wallet_auth_challenges
WHERE consumed_at < ((NOW() AT TIME ZONE 'UTC') - INTERVAL '24 hours')
ORDER BY consumed_at LIMIT sqlc.arg(batch_size);

-- name: DeleteRetainedWalletChallenge :execrows
DELETE FROM commodore.wallet_auth_challenges
WHERE id = sqlc.arg(id)::uuid
  AND (expires_at < ((NOW() AT TIME ZONE 'UTC') - INTERVAL '24 hours')
       OR consumed_at < ((NOW() AT TIME ZONE 'UTC') - INTERVAL '24 hours'));

-- name: InsertLinkedWallet :one
INSERT INTO commodore.wallet_identities (tenant_id, user_id, chain_type, wallet_address)
VALUES ($1, $2, 'ethereum', $3)
RETURNING id, created_at;

-- name: LockUserAuthenticationMethods :one
SELECT COALESCE(password_hash, '') <> ''
       AND email IS NOT NULL
       AND verified = TRUE AS has_password_signin
FROM commodore.users
WHERE id = $1 AND tenant_id = $2
FOR UPDATE;

-- name: UserOwnsWallet :one
SELECT EXISTS (
    SELECT 1
    FROM commodore.wallet_identities
    WHERE id = $1 AND user_id = $2 AND tenant_id = $3
) AS owned;

-- name: CountUserWallets :one
SELECT COUNT(*)::integer
FROM commodore.wallet_identities
WHERE user_id = $1 AND tenant_id = $2;

-- name: DeleteUserWallet :one
DELETE FROM commodore.wallet_identities
WHERE id = $1 AND user_id = $2 AND tenant_id = $3
RETURNING id;

-- name: FindOtherUserIDByEmail :one
SELECT id
FROM commodore.users
WHERE LOWER(email::text) = ANY(sqlc.arg(spellings)::text[]) AND id != sqlc.arg(id)
LIMIT 1;

-- name: LinkUserEmail :exec
UPDATE commodore.users
SET email = $1,
    password_hash = $2,
    verification_token = $3,
    token_expires_at = $4,
    verified = false,
    updated_at = NOW()
WHERE id = $5 AND tenant_id = $6;
