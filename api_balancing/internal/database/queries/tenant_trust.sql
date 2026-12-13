-- name: RememberTenantTrust :exec
-- Records the trust level a billing read returned for the tenant. The row is
-- rewritten only when the level changes.
INSERT INTO foghorn.tenant_trust_levels (tenant_id, account_unverified, observed_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(account_unverified)::boolean, NOW())
ON CONFLICT (tenant_id) DO UPDATE
SET account_unverified = EXCLUDED.account_unverified, observed_at = EXCLUDED.observed_at
WHERE foghorn.tenant_trust_levels.account_unverified IS DISTINCT FROM EXCLUDED.account_unverified;

-- name: RecallTenantTrust :one
SELECT account_unverified FROM foghorn.tenant_trust_levels
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;
