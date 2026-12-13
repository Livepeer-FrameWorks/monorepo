-- Platform blocklist: identifiers an operator refuses across every tenant.
-- (entry_type, value) is unique; value is the canonical form pkg/blocklist
-- writes. expires_at NULL never expires.
CREATE TABLE IF NOT EXISTS commodore.platform_blocklist (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    entry_type TEXT NOT NULL CONSTRAINT ck_platform_blocklist_type CHECK (entry_type IN (
        'publisher_cidr', 'signup_cidr', 'email_domain', 'email', 'wallet_address',
        'card_fingerprint', 'target_host', 'referrer_host')),
    value TEXT NOT NULL CONSTRAINT ck_platform_blocklist_value CHECK (length(btrim(value)) BETWEEN 1 AND 320),
    reason TEXT NOT NULL CONSTRAINT ck_platform_blocklist_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    created_by TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ,
    source_tenant_id UUID,
    CONSTRAINT uq_platform_blocklist_entry UNIQUE (entry_type, value)
);

-- Every add, change and removal of a blocklist entry, append-only.
CREATE TABLE IF NOT EXISTS commodore.platform_blocklist_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    entry_id UUID NOT NULL,
    entry_type TEXT NOT NULL,
    value TEXT NOT NULL,
    action TEXT NOT NULL CONSTRAINT ck_platform_blocklist_audit_action CHECK (action IN ('added', 'updated', 'removed')),
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    expires_at TIMESTAMPTZ,
    source_tenant_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_platform_blocklist_audit_time
    ON commodore.platform_blocklist_audit(created_at ASC, id ASC);

CREATE OR REPLACE FUNCTION commodore.reject_platform_blocklist_audit_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'platform blocklist audit is append-only' USING ERRCODE = '23514';
END;
$$;
DROP TRIGGER IF EXISTS platform_blocklist_audit_append_only ON commodore.platform_blocklist_audit;
CREATE TRIGGER platform_blocklist_audit_append_only
    BEFORE UPDATE OR DELETE ON commodore.platform_blocklist_audit
    FOR EACH ROW EXECUTE FUNCTION commodore.reject_platform_blocklist_audit_mutation();

-- A stream an operator refused without suspending its tenant. The stream's
-- signed authority is compiled inactive while a row exists, so ingest and
-- playback are refused on every cell.
CREATE TABLE IF NOT EXISTS commodore.stream_operator_blocks (
    stream_id UUID PRIMARY KEY REFERENCES commodore.streams(id) ON DELETE CASCADE,
    tenant_id UUID NOT NULL,
    reason TEXT NOT NULL CONSTRAINT ck_stream_operator_blocks_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    blocked_by TEXT NOT NULL,
    blocked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Chandler's withheld-asset read starts from suspended tenants.
CREATE INDEX IF NOT EXISTS idx_tenant_account_states_suspended
    ON commodore.tenant_account_states(tenant_id)
    WHERE suspended_at IS NOT NULL;
