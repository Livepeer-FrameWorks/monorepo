ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS operator_retain_until TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS foghorn.operator_retention_audit (
    audit_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL,
    actor_user_id TEXT NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    root_artifact_hash VARCHAR(32) NOT NULL,
    requested_until TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
