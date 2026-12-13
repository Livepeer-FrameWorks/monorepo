DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_purser_cluster_subscriptions_billed_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'purser index idx_purser_cluster_subscriptions_billed_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_x402_nonces_settled_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'purser index idx_x402_nonces_settled_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_crypto_deposit_events_unallocated_counts') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'purser index idx_crypto_deposit_events_unallocated_counts is missing or not ready';
    END IF;
END $$;
