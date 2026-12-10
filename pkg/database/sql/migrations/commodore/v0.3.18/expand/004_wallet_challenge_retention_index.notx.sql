-- Serves the wallet challenge retention sweep: it reads consumed challenges
-- oldest consumption first and stops at its batch.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_wallet_auth_challenges_consumed_range
    ON commodore.wallet_auth_challenges (consumed_at ASC) WHERE consumed_at IS NOT NULL;
