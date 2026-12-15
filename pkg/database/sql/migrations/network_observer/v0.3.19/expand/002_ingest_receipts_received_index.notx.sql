-- Serves the bounded age-ordered receipt prune, which otherwise scans every
-- receipt of the tenant.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_network_observer_receipts_received
    ON network_observer.ingest_receipts(tenant_id, received_at ASC);
