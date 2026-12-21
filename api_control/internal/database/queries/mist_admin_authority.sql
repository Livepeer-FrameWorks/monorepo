-- name: GetMistAdminPrincipal :one
-- The current authority of the user that minted a Mist admin session, and
-- whether the login session, API token or wallet it was minted with still
-- holds. An empty credential argument is one the session was not minted with.
SELECT COALESCE(u.role, '')::text AS role,
    u.platform_operator,
    (COALESCE(u.is_active, false)
        AND NOT EXISTS (
            SELECT 1 FROM commodore.tenant_account_states account
            WHERE account.tenant_id = u.tenant_id
              AND (account.suspended_at IS NOT NULL OR account.closed_at IS NOT NULL))
        AND NOT EXISTS (
            SELECT 1 FROM commodore.wallet_identities w
            JOIN commodore.platform_blocklist b
              ON b.entry_type = 'wallet_address' AND b.value = w.wallet_address
             AND (b.expires_at IS NULL OR b.expires_at > NOW())
            WHERE w.user_id = u.id AND w.tenant_id = u.tenant_id)
    )::boolean AS account_active,
    u.sessions_revoked_at,
    ((sqlc.arg(session_id)::text = '' OR EXISTS (
            SELECT 1 FROM commodore.auth_sessions s
            WHERE s.tenant_id = u.tenant_id AND s.user_id = u.id
              AND s.id = NULLIF(sqlc.arg(session_id)::text, '')::uuid
              AND s.revoked_at IS NULL
              AND s.idle_expires_at > NOW() AND s.absolute_expires_at > NOW()))
        AND (sqlc.arg(api_token_id)::text = '' OR EXISTS (
            SELECT 1 FROM commodore.api_tokens t
            WHERE t.tenant_id = u.tenant_id AND t.user_id = u.id
              AND t.id = NULLIF(sqlc.arg(api_token_id)::text, '')::uuid
              AND t.is_active = true
              AND (t.expires_at IS NULL OR t.expires_at > NOW())))
        AND (sqlc.arg(wallet_address)::text = '' OR EXISTS (
            SELECT 1 FROM commodore.wallet_identities w
            WHERE w.tenant_id = u.tenant_id AND w.user_id = u.id
              AND w.chain_type = 'ethereum' AND w.wallet_address = sqlc.arg(wallet_address)::text))
    )::boolean AS credential_active
FROM commodore.users u
WHERE u.id = sqlc.arg(user_id)::uuid AND u.tenant_id = sqlc.arg(tenant_id)::uuid;
