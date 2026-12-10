-- One row per deposit address, written when the address is issued. The baseline columns hold the last finalized native
-- balance the deposit scanner reconciled; they are all NULL until the first check. The next check explains the change
-- since that block with recorded transfers and the address's own sweeps; anything left is recorded for review.
CREATE TABLE IF NOT EXISTS purser.crypto_native_balance_checks (
    network VARCHAR(20) NOT NULL,
    address VARCHAR(42) NOT NULL,
    wallet_id UUID NOT NULL,
    block_number BIGINT,
    block_hash VARCHAR(66),
    balance_base_units NUMERIC(78, 0) CHECK (balance_base_units >= 0),
    nonce BIGINT CHECK (nonce >= 0),
    checked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (network, address),
    CONSTRAINT chk_crypto_native_balance_checks_baseline CHECK (
        (block_number IS NULL AND block_hash IS NULL AND balance_base_units IS NULL AND nonce IS NULL AND checked_at IS NULL)
        OR (block_number IS NOT NULL AND block_hash IS NOT NULL AND balance_base_units IS NOT NULL AND nonce IS NOT NULL AND checked_at IS NOT NULL)
    )
);

-- Serves the scanner's bounded pick of due addresses: never-checked first, then the longest unchecked.
CREATE INDEX IF NOT EXISTS idx_crypto_native_balance_checks_due
    ON purser.crypto_native_balance_checks(network ASC, checked_at ASC NULLS FIRST);
