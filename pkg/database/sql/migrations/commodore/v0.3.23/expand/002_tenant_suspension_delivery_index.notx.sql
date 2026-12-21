-- Holds the suspension changes Quartermaster has not confirmed.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_tenant_account_states_suspension_pending
    ON commodore.tenant_account_states(suspension_sync_attempted_at ASC NULLS FIRST, tenant_id ASC)
    WHERE quartermaster_suspension_revision < suspension_revision AND (suspended_at IS NOT NULL OR suspension_revision > 1);
