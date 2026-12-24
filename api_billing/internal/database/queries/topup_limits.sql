-- name: LockTenantOpenTopups :exec
-- Serializes the opening of one tenant's top-ups, so a count read after it
-- includes each one committed by another replica.
SELECT pg_advisory_xact_lock(hashtext('purser_tenant_open_topups'), hashtext(sqlc.arg(tenant_id)::text));

-- name: CountOpenCryptoTopups :one
SELECT COUNT(*) FROM purser.crypto_wallets
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND purpose = 'prepaid'
  AND status = 'pending' AND expires_at > NOW();

-- name: CountOpenCardTopups :one
SELECT COUNT(*) FROM purser.pending_topups
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid
  AND status = 'pending' AND expires_at > NOW();
