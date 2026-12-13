-- The last trust level a billing read returned for each tenant. When billing
-- cannot be read, viewer admission holds a tenant to this level, and a tenant
-- without a row to owner preview only.
CREATE TABLE IF NOT EXISTS foghorn.tenant_trust_levels (
    tenant_id UUID PRIMARY KEY,
    account_unverified BOOLEAN NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
