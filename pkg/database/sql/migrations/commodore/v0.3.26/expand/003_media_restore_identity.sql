-- A catalog row that takes the place of one retention deleted names the deleted
-- row and records when it was restored.
ALTER TABLE commodore.clips
    ADD COLUMN IF NOT EXISTS supersedes_id UUID,
    ADD COLUMN IF NOT EXISTS restored_at TIMESTAMPTZ;
ALTER TABLE commodore.dvr_recordings
    ADD COLUMN IF NOT EXISTS supersedes_id UUID,
    ADD COLUMN IF NOT EXISTS restored_at TIMESTAMPTZ;
ALTER TABLE commodore.vod_assets
    ADD COLUMN IF NOT EXISTS supersedes_id UUID,
    ADD COLUMN IF NOT EXISTS restored_at TIMESTAMPTZ;
