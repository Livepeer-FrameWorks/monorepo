-- Media identity and verification state of stored media indexes; see the
-- column comments in the foghorn baseline.
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_media_key TEXT;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_sync_media_key TEXT;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_verified_for TEXT;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_problem_kind VARCHAR(16);
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_problem TEXT;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_repair_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE foghorn.artifacts ADD COLUMN IF NOT EXISTS dtsh_repair_after TIMESTAMPTZ;
