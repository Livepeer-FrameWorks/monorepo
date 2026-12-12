-- Each staff resolution of an automatic top-up held for review is its own
-- append-only record: who resolved it, why, and what Stripe's answer made of it.
CREATE TABLE IF NOT EXISTS purser.automatic_topup_resolutions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    attempt_id UUID NOT NULL REFERENCES purser.automatic_topup_attempts(id),
    actor_id UUID,
    reason TEXT NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    outcome TEXT NOT NULL CHECK (outcome IN ('settled', 'failed', 'held')),
    provider_payment_id TEXT,
    detail TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_automatic_topup_resolutions_attempt
    ON purser.automatic_topup_resolutions(tenant_id, attempt_id, created_at);

CREATE OR REPLACE FUNCTION purser.reject_automatic_topup_resolution_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'automatic top-up resolutions are append-only' USING ERRCODE = '23514';
END;
$$;
DROP TRIGGER IF EXISTS automatic_topup_resolutions_append_only ON purser.automatic_topup_resolutions;
CREATE TRIGGER automatic_topup_resolutions_append_only
    BEFORE UPDATE OR DELETE ON purser.automatic_topup_resolutions
    FOR EACH ROW EXECUTE FUNCTION purser.reject_automatic_topup_resolution_mutation();
