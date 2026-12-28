-- name: GetTenantErasureBlockers :one
-- The billing work that still needs the tenant's billing data. An account
-- without a subscription has no closure to wait for.
SELECT
  (SELECT COUNT(*) FROM purser.billing_invoices i
   WHERE i.tenant_id = sqlc.arg(tenant_id)::text::uuid
     AND i.status IN ('draft', 'pending', 'overdue', 'failed', 'manual_review'))::bigint AS open_invoices,
  (SELECT COUNT(*) FROM purser.tenant_subscriptions s
   WHERE s.tenant_id = sqlc.arg(tenant_id)::text::uuid AND s.status <> 'cancelled')::bigint
  + (SELECT COUNT(*) FROM purser.cluster_subscriptions c
     WHERE c.tenant_id = sqlc.arg(tenant_id)::text::uuid AND c.status <> 'cancelled')::bigint AS open_subscriptions,
  (SELECT COUNT(*) FROM purser.pending_topups t
   WHERE t.tenant_id = sqlc.arg(tenant_id)::text::uuid AND t.status = 'pending')::bigint
  + (SELECT COUNT(*) FROM purser.crypto_wallets w
     WHERE w.tenant_id = sqlc.arg(tenant_id)::text::uuid
       AND w.status IN ('pending', 'confirming', 'review_required', 'completed'))::bigint AS open_payments,
  (EXISTS (SELECT 1 FROM purser.tenant_subscriptions s WHERE s.tenant_id = sqlc.arg(tenant_id)::text::uuid)
   AND NOT EXISTS (
     SELECT 1 FROM purser.tenant_billing_closures c
     WHERE c.tenant_id = sqlc.arg(tenant_id)::text::uuid
       AND c.finalized_at IS NOT NULL AND c.providers_cancelled_at IS NOT NULL
   ))::boolean AS closure_unfinished;

-- name: ListTenantNonZeroBalances :many
SELECT currency::text AS currency, balance_cents
FROM purser.prepaid_balances
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND balance_cents <> 0
ORDER BY currency;
