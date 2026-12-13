-- Operator billing and x402 diagnostics read these ranges instead of scanning
-- subscriptions, x402 payments and deposit events.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_purser_cluster_subscriptions_billed_range
    ON purser.cluster_subscriptions(tenant_id ASC, cluster_id ASC)
    INCLUDE (status, stripe_subscription_id, activated_at, created_at, updated_at)
    WHERE status IN ('active', 'past_due');
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_x402_nonces_settled_range
    ON purser.x402_nonces(settled_at ASC) INCLUDE (network, status, amount_cents);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_crypto_deposit_events_unallocated_counts
    ON purser.crypto_deposit_events(asset, network, status)
    WHERE canonical AND status IN ('observed', 'confirmed', 'review_required');
