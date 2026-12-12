DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('commodore.idx_commodore_users_verified_verification_token') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'commodore.idx_commodore_users_verified_verification_token is missing or invalid'; END IF;
END $$;
