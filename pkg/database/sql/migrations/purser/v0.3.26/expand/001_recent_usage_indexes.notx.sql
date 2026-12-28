-- A document or settlement is rated without a lock; its writing transaction reads
-- only the usage, corrections and settlements that reached Purser recently.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_purser_usage_records_received
    ON purser.usage_records(tenant_id, created_at ASC);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_adjustments_received
    ON purser.usage_adjustments(tenant_id, created_at ASC);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_prepaid_usage_settlements_recent
    ON purser.prepaid_usage_settlements(tenant_id, created_at ASC);
