-- name: ListPaidTenants :many
-- The given tenants that ever completed a payment: a credited top-up or a
-- confirmed invoice payment. A refund does not undo it, and neither a tier nor
-- a verification counts.
SELECT asked.tenant_id::text AS tenant_id
FROM unnest(sqlc.arg(tenant_ids)::uuid[]) AS asked(tenant_id)
WHERE EXISTS (
        SELECT 1 FROM purser.balance_transactions tx
        WHERE tx.tenant_id = asked.tenant_id AND tx.transaction_type = 'topup' AND tx.amount_cents > 0)
   OR EXISTS (
        SELECT 1 FROM purser.billing_payments bp
        WHERE bp.tenant_id = asked.tenant_id AND bp.status = 'confirmed')
ORDER BY asked.tenant_id;
