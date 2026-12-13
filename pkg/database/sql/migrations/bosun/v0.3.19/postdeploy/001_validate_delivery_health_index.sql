DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index state
        WHERE state.indexrelid = to_regclass('bosun.idx_webhook_deliveries_finished_event_range')
          AND state.indrelid = 'bosun.webhook_deliveries'::regclass
          AND state.indisvalid AND state.indisready
          AND pg_get_indexdef(state.indexrelid) !~ ' HASH([, )])'
    ) THEN
        RAISE EXCEPTION 'idx_webhook_deliveries_finished_event_range is absent, invalid, or hash-sharded';
    END IF;
END $$;
