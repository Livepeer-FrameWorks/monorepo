-- suspension_revision numbers the changes of suspended_at. Quartermaster has
-- the current state once quartermaster_suspension_revision equals it, so a
-- suspension recorded without a delivery is pending.
ALTER TABLE commodore.tenant_account_states
    ADD COLUMN IF NOT EXISTS suspension_revision BIGINT NOT NULL DEFAULT 1;
ALTER TABLE commodore.tenant_account_states
    ADD COLUMN IF NOT EXISTS quartermaster_suspension_revision BIGINT NOT NULL DEFAULT 0;
ALTER TABLE commodore.tenant_account_states
    ADD COLUMN IF NOT EXISTS suspension_sync_attempted_at TIMESTAMPTZ;
ALTER TABLE commodore.tenant_account_states
    ADD COLUMN IF NOT EXISTS suspension_sync_retry_after TIMESTAMPTZ;
ALTER TABLE commodore.tenant_account_states
    ADD COLUMN IF NOT EXISTS suspension_sync_failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE commodore.tenant_account_states
    ADD COLUMN IF NOT EXISTS suspension_sync_error TEXT;
