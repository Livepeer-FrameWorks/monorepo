-- A freeze too large for one PUT uploads its candidate object in parts. The
-- ledger row keeps the store's upload id and the size its parts must add up to,
-- and cleanup carries the id so an abandoned upload is aborted.
ALTER TABLE foghorn.freeze_publication_ledger
    ADD COLUMN IF NOT EXISTS upload_id TEXT,
    ADD COLUMN IF NOT EXISTS expected_size_bytes BIGINT;
ALTER TABLE foghorn.staging_cleanup_queue
    ADD COLUMN IF NOT EXISTS upload_id TEXT;
