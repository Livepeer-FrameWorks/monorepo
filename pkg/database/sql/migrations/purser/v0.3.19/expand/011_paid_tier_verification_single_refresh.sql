-- Verifies a tenant from payment evidence. A verified tenant and an operator
-- hold are left unchanged. p_queue_refresh queues the tenant_verification_changed media
-- authority refresh; a caller whose own change already queues a refresh that
-- invalidates the tenant cache and recompiles the tenant authority passes FALSE.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_evidence(
    p_tenant_id UUID, p_method TEXT, p_reason TEXT, p_queue_refresh BOOLEAN
)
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
        IF p_queue_refresh THEN
            PERFORM purser.enqueue_media_authority_refresh(p_tenant_id, 'tenant_verification_changed');
        END IF;
    END IF;
END;
$$;

-- Verifies a tenant from payment evidence in the transaction that records the
-- payment, so no payment path can miss it.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_payment(p_tenant_id UUID, p_method TEXT, p_reason TEXT)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    PERFORM purser.verify_tenant_from_evidence(p_tenant_id, p_method, p_reason, TRUE);
END;
$$;

-- A subscription inserted on, or moved to, a paid tier or status also fires
-- trg_tenant_subscription_media_authority, whose subscription_authority_changed
-- refresh invalidates the tenant cache and recompiles the tenant authority, so
-- the verification it causes queues no second refresh. An UPDATE that rewrites
-- tier_id and status with their own values can queue none there, so the
-- verification queues its own.
CREATE OR REPLACE FUNCTION purser.verify_tenant_from_paid_tier()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'cancelled' AND EXISTS (
        SELECT 1 FROM purser.billing_tiers bt WHERE bt.id = NEW.tier_id AND bt.tier_name <> 'free'
    ) THEN
        PERFORM purser.verify_tenant_from_evidence(NEW.tenant_id, 'paid_tier', 'paid tier',
            TG_OP = 'UPDATE' AND OLD.tier_id IS NOT DISTINCT FROM NEW.tier_id
                AND OLD.status IS NOT DISTINCT FROM NEW.status);
    END IF;
    RETURN NEW;
END;
$$;
