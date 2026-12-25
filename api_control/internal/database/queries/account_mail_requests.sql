-- name: RequestAccountEmail :execrows
-- One row per user_id and purpose: a request inside the cooldown of the last
-- one changes nothing, a later one starts delivery again.
INSERT INTO commodore.account_email_outbox (user_id, tenant_id, purpose, status, payload)
VALUES (sqlc.arg(user_id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(purpose)::text, 'security_pending', sqlc.arg(payload)::jsonb)
ON CONFLICT (user_id, purpose) DO UPDATE SET
    tenant_id = EXCLUDED.tenant_id,
    status = 'security_pending',
    payload = EXCLUDED.payload,
    attempts = 0,
    next_attempt_at = NOW(),
    last_error = NULL,
    lease_token = NULL,
    created_at = NOW(),
    updated_at = NOW(),
    completed_at = NULL
WHERE commodore.account_email_outbox.created_at <= NOW() - (sqlc.arg(cooldown_ms)::bigint * INTERVAL '1 millisecond');

-- name: SaveEmailLinkRequest :execrows
-- The newest request of an account replaces its previous one, whose link stops
-- working. Nothing changes once the account used up its requests of the day.
INSERT INTO commodore.email_link_requests (user_id, tenant_id, session_id, email, password_hash, expires_at)
VALUES (sqlc.arg(user_id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(session_id)::uuid,
        sqlc.arg(email)::text, sqlc.arg(password_hash)::text, NOW() + INTERVAL '24 hours')
ON CONFLICT (user_id) DO UPDATE SET
    tenant_id = EXCLUDED.tenant_id,
    session_id = EXCLUDED.session_id,
    email = EXCLUDED.email,
    password_hash = EXCLUDED.password_hash,
    token_hash = NULL,
    expires_at = EXCLUDED.expires_at,
    request_count = CASE WHEN commodore.email_link_requests.window_started_at <= NOW() - INTERVAL '24 hours'
        THEN 1 ELSE commodore.email_link_requests.request_count + 1 END,
    window_started_at = CASE WHEN commodore.email_link_requests.window_started_at <= NOW() - INTERVAL '24 hours'
        THEN NOW() ELSE commodore.email_link_requests.window_started_at END
WHERE commodore.email_link_requests.window_started_at <= NOW() - INTERVAL '24 hours'
   OR commodore.email_link_requests.request_count < sqlc.arg(daily_limit)::int;

-- name: GetEmailLinkRequestAddress :one
SELECT email
FROM commodore.email_link_requests
WHERE user_id = sqlc.arg(user_id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND expires_at > NOW();

-- name: SetEmailLinkRequestToken :execrows
-- The address is compared again so a request replaced since it was read never
-- gets the token that is mailed to the previous address.
UPDATE commodore.email_link_requests
SET token_hash = sqlc.arg(token_hash)::text,
    expires_at = NOW() + INTERVAL '24 hours'
WHERE user_id = sqlc.arg(user_id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND email = sqlc.arg(email)::text;

-- name: FindEmailLinkRequest :one
SELECT user_id, tenant_id
FROM commodore.email_link_requests
WHERE token_hash = sqlc.arg(token_hash)::text
  AND expires_at > NOW();

-- name: TakeEmailLinkRequest :one
DELETE FROM commodore.email_link_requests
WHERE user_id = sqlc.arg(user_id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND token_hash = sqlc.arg(token_hash)::text
  AND expires_at > NOW()
RETURNING session_id, email, password_hash;

-- name: DeleteExpiredEmailLinkRequests :execrows
-- Platform-wide: an expired request can no longer be confirmed by anyone.
DELETE FROM commodore.email_link_requests
WHERE expires_at < NOW();

-- name: ConfirmUserEmail :execrows
-- Sets the address, its password and the hash of the link that proved the
-- address. The hash stays so a repeated click reports the account as verified.
UPDATE commodore.users
SET email = sqlc.arg(email)::text,
    password_hash = sqlc.arg(password_hash)::text,
    verified = true,
    verification_token = sqlc.arg(verification_token)::text,
    token_expires_at = NULL,
    reset_token = NULL,
    reset_token_expires = NULL,
    updated_at = NOW()
WHERE id = sqlc.arg(id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND (email IS NULL OR email = '');
