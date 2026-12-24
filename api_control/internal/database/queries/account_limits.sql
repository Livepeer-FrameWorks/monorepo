-- name: LockTenantResourceLimits :exec
-- Serializes every counted addition of one tenant, so a count read after it
-- includes each addition committed by another replica.
SELECT pg_advisory_xact_lock(hashtext('commodore_tenant_resource_limits'), hashtext(sqlc.arg(tenant_id)::text));

-- name: CountTenantStreams :one
SELECT COUNT(*) FROM commodore.streams
WHERE tenant_id = sqlc.arg(tenant_id) AND deleted_at IS NULL;

-- name: CountTenantPushTargets :one
SELECT COUNT(*) FROM commodore.push_targets pt
JOIN commodore.streams s ON s.id = pt.stream_id AND s.tenant_id = pt.tenant_id
WHERE pt.tenant_id = sqlc.arg(tenant_id) AND s.deleted_at IS NULL;

-- name: GetPushTargetEnablement :one
-- Whether the target is enabled, and how many others of its stream are.
SELECT COALESCE(selected.is_enabled, FALSE)::boolean AS is_enabled,
       (SELECT COUNT(*) FROM commodore.push_targets other
        WHERE other.stream_id = selected.stream_id AND other.tenant_id = selected.tenant_id
          AND other.id <> selected.id AND other.is_enabled) AS enabled_siblings
FROM commodore.push_targets selected
JOIN commodore.streams s ON s.id = selected.stream_id AND s.tenant_id = selected.tenant_id
WHERE selected.id = sqlc.arg(id) AND selected.tenant_id = sqlc.arg(tenant_id)
  AND (s.user_id = sqlc.arg(user_id) OR sqlc.arg(tenant_manager)::boolean)
  AND s.deleted_at IS NULL;

-- name: TakeWalletSignup :execrows
-- Spends one account creation of a network's budget. full_at is when the whole
-- budget is available again: each creation moves it one refill interval later,
-- and one that would move it more than the burst ahead changes no row.
INSERT INTO commodore.wallet_signup_budgets AS budget (network, full_at)
VALUES (sqlc.arg(network), NOW() + sqlc.arg(refill_seconds)::bigint * INTERVAL '1 second')
ON CONFLICT (network) DO UPDATE
SET full_at = GREATEST(budget.full_at, NOW()) + sqlc.arg(refill_seconds)::bigint * INTERVAL '1 second'
WHERE budget.full_at <= NOW() + (sqlc.arg(burst)::bigint - 1) * sqlc.arg(refill_seconds)::bigint * INTERVAL '1 second';

-- name: ReturnWalletSignup :exec
-- Gives back a creation that produced no account.
UPDATE commodore.wallet_signup_budgets
SET full_at = full_at - sqlc.arg(refill_seconds)::bigint * INTERVAL '1 second'
WHERE network = sqlc.arg(network);

-- name: GetWalletSignupFullIn :one
-- Seconds until the network's whole budget is available again.
SELECT COALESCE(CEIL(EXTRACT(EPOCH FROM (full_at - NOW()))), 0)::bigint AS full_in_seconds
FROM commodore.wallet_signup_budgets
WHERE network = sqlc.arg(network);

-- name: DeleteFullWalletSignupBudgets :execrows
-- A full budget is the same as no row.
DELETE FROM commodore.wallet_signup_budgets
WHERE network IN (
    SELECT expired.network FROM commodore.wallet_signup_budgets expired
    WHERE expired.full_at < NOW()
    ORDER BY expired.full_at LIMIT sqlc.arg(batch_size)
) AND full_at < NOW();

-- name: CountUsableTenantAPITokens :one
SELECT COUNT(*) FROM commodore.api_tokens
WHERE tenant_id = sqlc.arg(tenant_id) AND is_active AND (expires_at IS NULL OR expires_at > NOW());
