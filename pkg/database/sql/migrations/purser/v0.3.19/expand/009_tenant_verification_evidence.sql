-- The payment evidence that verifies a tenant: 'paid_tier' for a subscription
-- on a tier other than Free that is not cancelled, 'payment' for a settled
-- top-up or a confirmed invoice payment, and '' for none. The classification
-- data migration verifies existing tenants by it, and every trust-level read
-- answers it for a tenant without a verification row, so a paying tenant reads
-- verified before its row is written. A row, once written, always wins.
CREATE OR REPLACE FUNCTION purser.tenant_verification_evidence(p_tenant_id UUID)
RETURNS TEXT LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN EXISTS (
            SELECT 1 FROM purser.tenant_subscriptions ts
            JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
            WHERE ts.tenant_id = p_tenant_id AND ts.status <> 'cancelled' AND bt.tier_name <> 'free'
        ) THEN 'paid_tier'
        WHEN EXISTS (
            SELECT 1 FROM purser.balance_transactions tx
            WHERE tx.tenant_id = p_tenant_id AND tx.transaction_type = 'topup' AND tx.amount_cents > 0
        ) OR EXISTS (
            SELECT 1 FROM purser.billing_payments bp
            WHERE bp.tenant_id = p_tenant_id AND bp.status = 'confirmed'
        ) THEN 'payment'
        ELSE ''
    END
$$;
