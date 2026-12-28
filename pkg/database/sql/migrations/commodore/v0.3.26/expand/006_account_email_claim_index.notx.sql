-- The order in which mail is claimed, so a claim reads the mail it takes and not all that is due.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_account_email_outbox_claim
    ON commodore.account_email_outbox ((purpose = 'password_reset') DESC, attempts ASC, next_attempt_at ASC) WHERE status IN ('pending', 'security_pending');
