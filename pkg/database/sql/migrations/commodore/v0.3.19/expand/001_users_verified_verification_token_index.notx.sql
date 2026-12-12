-- Serves the already-verified check of a repeated email verification click: a
-- verified row keeps the hash of the link that verified it.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_users_verified_verification_token
    ON commodore.users(verification_token) WHERE verification_token IS NOT NULL AND verified = true;
