-- Commodore owns the operator suspension and numbers its changes. is_active
-- records closure and is independent of it.
ALTER TABLE quartermaster.tenants
    ADD COLUMN IF NOT EXISTS operator_suspended_at TIMESTAMPTZ;
ALTER TABLE quartermaster.tenants
    ADD COLUMN IF NOT EXISTS operator_suspension_revision BIGINT NOT NULL DEFAULT 0;
