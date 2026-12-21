-- Private operator explanations for changes made to a tenant. They are never part
-- of the tenant-visible events. detail keeps the metadata of an enrollment
-- token, whose row a revocation deletes; it never holds the token hash.
CREATE TABLE IF NOT EXISTS quartermaster.operator_tenant_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    actor_user_id TEXT NOT NULL,
    target_id TEXT NOT NULL,
    action TEXT NOT NULL,
    reason TEXT NOT NULL,
    detail JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_qm_operator_tenant_audit_tenant_time
    ON quartermaster.operator_tenant_audit (tenant_id, created_at ASC, id ASC);
