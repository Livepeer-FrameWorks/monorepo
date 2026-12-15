DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('commodore.idx_media_placement_changes_activation') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'commodore.idx_media_placement_changes_activation is missing or invalid'; END IF;
END $$;
