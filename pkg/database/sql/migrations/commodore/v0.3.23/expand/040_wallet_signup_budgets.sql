-- How many wallet accounts a client network may still create. full_at is when
-- its whole budget is available again; a network without a row, or with
-- full_at in the past, has all of it. network is an IPv4 address, an IPv6 /64,
-- or 'unknown'. Signing in with an existing wallet never reads it.
CREATE TABLE IF NOT EXISTS commodore.wallet_signup_budgets (
    network TEXT PRIMARY KEY,
    full_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_wallet_signup_budgets_full_at ON commodore.wallet_signup_budgets (full_at ASC);
