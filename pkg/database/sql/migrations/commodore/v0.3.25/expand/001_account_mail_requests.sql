-- Every purpose besides verification carries its details in payload and waits as
-- security_pending. password_reset and verification_resend rows are keyed by the
-- requested address instead of a user.
ALTER TABLE commodore.account_email_outbox DROP CONSTRAINT IF EXISTS chk_commodore_account_email_outbox_purpose;
ALTER TABLE commodore.account_email_outbox ADD CONSTRAINT chk_commodore_account_email_outbox_purpose
    CHECK (purpose IN ('verification', 'password_reset', 'verification_resend', 'address_in_use', 'email_link')
        OR purpose ~ '^security_(sign_in|reuse):[0-9a-f-]{36}$') NOT VALID;

-- An address and password a wallet account asked to sign in with. Neither
-- belongs to the account until the link mailed to that address is opened, so a
-- row reserves nothing and the address stays free for its owner. request_count
-- limits how many addresses one account may name per day.
CREATE TABLE IF NOT EXISTS commodore.email_link_requests (
    user_id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    session_id UUID NOT NULL,
    email TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    token_hash TEXT CONSTRAINT uq_email_link_requests_token UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    request_count INT NOT NULL DEFAULT 1,
    window_started_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_email_link_requests_expires_at ON commodore.email_link_requests (expires_at ASC);
