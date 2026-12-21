-- Counts a tenant's test deliveries over all its endpoints. Rows are never
-- deleted with the endpoints, so recreating an endpoint does not reset it.
ALTER TABLE bosun.webhook_tenants
    ADD COLUMN IF NOT EXISTS test_window_started_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS test_window_count INTEGER NOT NULL DEFAULT 0;
