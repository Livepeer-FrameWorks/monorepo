-- Why a deleted artifact was deleted, and whether the bytes of one deleted by
-- retention may be freed. The purge job classifies existing deleted artifacts.
ALTER TABLE foghorn.artifacts
    ADD COLUMN IF NOT EXISTS deletion_cause VARCHAR(16),
    ADD COLUMN IF NOT EXISTS purge_verdict VARCHAR(8);
