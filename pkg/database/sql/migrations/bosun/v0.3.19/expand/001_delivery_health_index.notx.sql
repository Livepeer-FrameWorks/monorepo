-- Serves the operator webhook health count of deliveries finished in a window.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_webhook_deliveries_finished_event_range
    ON bosun.webhook_deliveries (finished_at ASC) INCLUDE (status)
    WHERE kind = 'event' AND status IN ('failed', 'succeeded');
