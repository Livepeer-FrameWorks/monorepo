DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('network_observer.idx_network_observer_receipts_received') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'network_observer index idx_network_observer_receipts_received is missing or not ready';
    END IF;
END $$;
