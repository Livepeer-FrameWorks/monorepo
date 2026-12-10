-- Serves the native balance check's sum of the ETH an address sent in its own sweeps over a nonce range.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_crypto_sweep_items_native_source
    ON purser.crypto_sweep_items(network ASC, source_address ASC, source_nonce ASC)
    WHERE asset = 'ETH';
