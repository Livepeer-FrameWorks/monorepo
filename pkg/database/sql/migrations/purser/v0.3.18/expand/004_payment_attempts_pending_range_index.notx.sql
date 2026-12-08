-- Serves the stuck provider call sweep: it reads only attempts still pending past the cutoff, not every attempt.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_billing_payment_attempts_pending_range
    ON purser.billing_payment_attempts(updated_at ASC)
    WHERE status = 'pending';
