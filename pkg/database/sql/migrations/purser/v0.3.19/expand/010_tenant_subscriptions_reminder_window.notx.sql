-- The verification reminder sweep reads recent sign-ups in sign-up order
-- instead of scanning every subscription.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_tenant_subscriptions_reminder_window
    ON purser.tenant_subscriptions(created_at ASC, tenant_id ASC) INCLUDE (tier_id)
    WHERE status <> 'cancelled';
