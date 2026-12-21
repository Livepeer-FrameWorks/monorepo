DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('commodore.idx_tenant_account_states_suspension_pending') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'commodore.idx_tenant_account_states_suspension_pending is missing or invalid'; END IF;
END $$;
