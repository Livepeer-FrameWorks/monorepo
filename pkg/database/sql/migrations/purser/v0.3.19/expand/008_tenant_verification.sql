-- Tenant trust level. A tenant without a row is unverified: it may ingest and
-- preview its own streams, and the media plane refuses public playback,
-- restreaming and pull sources for it. A tenant becomes verified by a card
-- saved through Stripe card verification, by any successful payment (card,
-- wallet or crypto deposit, x402 top-up, a confirmed invoice payment), by a
-- paid tier, or by an operator. operator_hold is set when an operator
-- unverifies a tenant and stops payments and cards from verifying it again
-- until an operator verifies it.
CREATE TABLE IF NOT EXISTS purser.tenant_verifications (
    tenant_id UUID PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'unverified' CHECK (status IN ('unverified', 'verified')),
    method TEXT CHECK (method IS NULL OR method IN ('card', 'payment', 'paid_tier', 'operator')),
    verified_at TIMESTAMPTZ,
    -- Stripe's card fingerprint of the card that verified the tenant. It stays
    -- recorded after suspension, closure or an operator unverify, so the same
    -- card cannot verify another free account.
    card_fingerprint TEXT,
    card_brand TEXT,
    card_last4 TEXT,
    stripe_setup_intent_id TEXT,
    operator_hold BOOLEAN NOT NULL DEFAULT FALSE,
    -- The last card verification attempt that did not verify the tenant.
    last_refusal TEXT CHECK (last_refusal IS NULL OR last_refusal IN ('duplicate_card', 'operator_hold', 'card_unavailable')),
    last_refusal_at TIMESTAMPTZ,
    -- When the one reminder to verify was sent to an unverified tenant that
    -- had ingested by its first day.
    reminder_sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_tenant_verifications_card_fingerprint
    ON purser.tenant_verifications(card_fingerprint) WHERE card_fingerprint IS NOT NULL;

-- Append-only audit of every verification change and refused attempt.
CREATE TABLE IF NOT EXISTS purser.tenant_verification_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('verified', 'unverified', 'refused')),
    method TEXT,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('system', 'tenant', 'operator')),
    actor_id TEXT,
    reason TEXT,
    card_fingerprint TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_tenant_verification_events_tenant
    ON purser.tenant_verification_events(tenant_id, created_at DESC);

CREATE OR REPLACE FUNCTION purser.reject_tenant_verification_event_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'tenant verification events are append-only' USING ERRCODE = '23514';
END;
$$;
CREATE OR REPLACE TRIGGER tenant_verification_events_append_only
    BEFORE UPDATE OR DELETE ON purser.tenant_verification_events
    FOR EACH ROW EXECUTE FUNCTION purser.reject_tenant_verification_event_mutation();

-- Verifies a tenant from payment evidence in the transaction that records the
-- payment, so no payment path can miss it. A verified tenant and an operator
-- hold are left unchanged.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_payment(p_tenant_id UUID, p_method TEXT, p_reason TEXT)
RETURNS VOID LANGUAGE plpgsql AS $$
DECLARE
    changed INTEGER;
BEGIN
    IF p_tenant_id IS NULL THEN
        RETURN;
    END IF;
    INSERT INTO purser.tenant_verifications AS v (tenant_id, status, method, verified_at, updated_at)
    VALUES (p_tenant_id, 'verified', p_method, NOW(), NOW())
    ON CONFLICT (tenant_id) DO UPDATE
        SET status = 'verified', method = EXCLUDED.method, verified_at = NOW(), updated_at = NOW(),
            last_refusal = NULL, last_refusal_at = NULL
        WHERE v.status = 'unverified' AND NOT v.operator_hold;
    GET DIAGNOSTICS changed = ROW_COUNT;
    IF changed > 0 THEN
        INSERT INTO purser.tenant_verification_events (tenant_id, outcome, method, actor_kind, reason)
        VALUES (p_tenant_id, 'verified', p_method, 'system', p_reason);
        PERFORM purser.enqueue_media_authority_refresh(p_tenant_id, 'tenant_verification_changed');
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_balance_topup()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.transaction_type = 'topup' AND NEW.amount_cents > 0 THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'balance top-up');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_balance_topup_verifies_tenant
    AFTER INSERT ON purser.balance_transactions
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_balance_topup();

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_invoice_payment()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'confirmed' AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'confirmed') THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'payment', 'invoice payment');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_invoice_payment_verifies_tenant
    AFTER INSERT OR UPDATE OF status ON purser.billing_payments
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_invoice_payment();

CREATE OR REPLACE FUNCTION purser.verify_tenant_from_paid_tier()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'cancelled' AND EXISTS (
        SELECT 1 FROM purser.billing_tiers bt WHERE bt.id = NEW.tier_id AND bt.tier_name <> 'free'
    ) THEN
        PERFORM purser.verify_tenant_from_payment(NEW.tenant_id, 'paid_tier', 'paid tier');
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_paid_tier_verifies_tenant
    AFTER INSERT OR UPDATE OF tier_id, status ON purser.tenant_subscriptions
    FOR EACH ROW EXECUTE FUNCTION purser.verify_tenant_from_paid_tier();
