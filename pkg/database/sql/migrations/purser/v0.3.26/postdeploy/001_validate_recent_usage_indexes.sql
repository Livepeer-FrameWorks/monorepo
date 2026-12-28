DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_purser_usage_records_received') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'purser.idx_purser_usage_records_received is missing or invalid'; END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_usage_adjustments_received') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'purser.idx_usage_adjustments_received is missing or invalid'; END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_prepaid_usage_settlements_recent') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'purser.idx_prepaid_usage_settlements_recent is missing or invalid'; END IF;
END $$;
