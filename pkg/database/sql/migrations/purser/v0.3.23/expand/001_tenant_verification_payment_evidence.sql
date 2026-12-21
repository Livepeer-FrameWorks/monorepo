-- The evidence that verifies a tenant: somebody paid, or an operator arranged
-- the account. '' means there is none. A subscription on a zero-priced tier is
-- not evidence, whatever the tier is called, because a tenant can hold one
-- without paying.
--
-- 'paid_tier', for a subscription that is not cancelled:
--   * on a tier with a base price or an enterprise contract, which only a
--     provider activation, an upgrade with a payment method on file or an
--     operator assigns. A trial counts once a payment method is bound;
--   * with an operator grant on a tier other than Free, in force or ended.
-- 'payment', for money that was settled and not fully returned:
--   * a balance top-up. Operator and promotional credit is no top-up;
--   * a confirmed invoice payment above zero;
--   * a paid Stripe invoice above zero, which is how a cluster subscription
--     billed by Stripe is paid. The cluster's own price is no evidence: its
--     owner sets it.
--
-- The classification data migration verifies existing tenants by this, and
-- every trust-level read answers it for a tenant without a verification row. A
-- row, once written, always wins, so evidence that is later returned leaves a
-- verified tenant verified until an operator decides otherwise.
CREATE OR REPLACE FUNCTION purser.tenant_verification_evidence(p_tenant_id UUID)
RETURNS TEXT LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN EXISTS (
            SELECT 1 FROM purser.tenant_subscriptions ts
            JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
            WHERE ts.tenant_id = p_tenant_id AND ts.status <> 'cancelled'
              AND (
                  ((bt.base_price > 0 OR bt.is_enterprise)
                      AND (ts.trial_ends_at IS NULL OR COALESCE(ts.payment_method, '') <> ''))
                  OR (bt.tier_name <> 'free' AND EXISTS (
                      SELECT 1 FROM purser.subscription_operator_grants og WHERE og.subscription_id = ts.id
                  ))
                  OR EXISTS (
                      SELECT 1 FROM purser.subscription_operator_grant_history gh
                      JOIN purser.billing_tiers granted ON granted.id = gh.tier_id
                      WHERE gh.tenant_id = p_tenant_id AND gh.subscription_id = ts.id AND granted.tier_name <> 'free'
                  )
              )
        ) THEN 'paid_tier'
        WHEN EXISTS (
            SELECT 1 FROM purser.balance_transactions tx
            WHERE tx.tenant_id = p_tenant_id AND tx.transaction_type = 'topup' AND tx.amount_cents > 0
              AND NOT EXISTS (
                  SELECT 1 FROM purser.balance_transactions reversal
                  WHERE reversal.reverses_transaction_id = tx.id AND reversal.tenant_id = p_tenant_id
                    AND reversal.transaction_type = 'reversal'
              )
              AND NOT (tx.reference_type = 'x402_payment' AND EXISTS (
                  SELECT 1 FROM purser.balance_transactions failed
                  WHERE failed.tenant_id = p_tenant_id AND failed.reference_type = 'x402_failed'
                    AND failed.reference_id = tx.reference_id
              ))
              AND NOT (tx.reference_type = 'topup' AND EXISTS (
                  SELECT 1 FROM purser.pending_topups returned
                  WHERE returned.tenant_id = p_tenant_id AND returned.id = tx.reference_id
                    AND returned.refunded_amount_cents >= returned.amount_cents
              ))
        ) OR EXISTS (
            SELECT 1 FROM purser.billing_payments bp
            WHERE bp.tenant_id = p_tenant_id AND bp.status = 'confirmed'
              AND bp.amount * 100 > COALESCE(bp.reversed_amount_cents, 0)
        ) OR EXISTS (
            SELECT 1 FROM purser.provider_billing_documents paid
            WHERE paid.tenant_id = p_tenant_id AND paid.document_kind = 'provider_invoice'
              AND paid.status = 'paid'
              AND paid.gross_minor > COALESCE((
                  SELECT SUM(note.gross_minor) FROM purser.provider_billing_documents note
                  WHERE note.tenant_id = p_tenant_id AND note.document_kind = 'provider_credit_note'
                    AND note.source_invoice_id = paid.provider_document_id
              ), 0)
        ) THEN 'payment'
        ELSE ''
    END
$$;

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_invoice_payment()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'confirmed' AND NEW.amount > 0
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'confirmed') THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'invoice payment');
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_provider_invoice()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.document_kind = 'provider_invoice' AND NEW.status = 'paid' AND NEW.gross_minor > 0
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'paid') THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'provider invoice payment');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_provider_invoice_verifies_tenant
    AFTER INSERT OR UPDATE OF status ON purser.provider_billing_documents
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_provider_invoice();

-- A subscription inserted, or moved to another tier, status or payment method,
-- also fires trg_tenant_subscription_media_authority, whose
-- subscription_authority_changed refresh invalidates the tenant cache and
-- recompiles the tenant authority, so the verification it causes queues no
-- second refresh. Any other UPDATE that reaches this trigger can queue none
-- there, so the verification queues its own.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_paid_tier()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'cancelled' AND purser.tenant_verification_evidence(NEW.tenant_id) = 'paid_tier' THEN
        PERFORM purser.verify_tenant_from_evidence(NEW.tenant_id, 'paid_tier', 'paid tier',
            TG_OP = 'UPDATE' AND OLD.tier_id IS NOT DISTINCT FROM NEW.tier_id
                AND OLD.status IS NOT DISTINCT FROM NEW.status
                AND OLD.payment_method IS NOT DISTINCT FROM NEW.payment_method);
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_paid_tier_verifies_tenant
    AFTER INSERT OR UPDATE OF tier_id, status, payment_method, trial_ends_at ON purser.tenant_subscriptions
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_paid_tier();

-- trg_operator_grant_authority queues the authority refresh of every grant
-- change, so the verification it causes queues no second one.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_operator_grant()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    granted_tenant UUID;
BEGIN
    SELECT ts.tenant_id INTO granted_tenant FROM purser.tenant_subscriptions ts
    WHERE ts.id = NEW.subscription_id AND ts.status <> 'cancelled';
    IF granted_tenant IS NOT NULL AND purser.tenant_verification_evidence(granted_tenant) = 'paid_tier' THEN
        PERFORM purser.verify_tenant_from_evidence(granted_tenant, 'paid_tier', 'operator grant', FALSE);
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_operator_grant_verifies_tenant
    AFTER INSERT ON purser.subscription_operator_grants
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_operator_grant();
