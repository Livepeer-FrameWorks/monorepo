-- The retention a customer chose for an asset, whether it was unknown at creation,
-- and when the media cell was last brought in line with it. Existing assets start
-- unsettled, so the retention sweep checks each of them.
ALTER TABLE commodore.clips
    ADD COLUMN IF NOT EXISTS retention_choice_days INTEGER,
    ADD COLUMN IF NOT EXISTS retention_unresolved BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS retention_settled_at TIMESTAMPTZ;
ALTER TABLE commodore.dvr_recordings
    ADD COLUMN IF NOT EXISTS retention_choice_days INTEGER,
    ADD COLUMN IF NOT EXISTS retention_unresolved BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS retention_settled_at TIMESTAMPTZ;
ALTER TABLE commodore.vod_assets
    ADD COLUMN IF NOT EXISTS retention_choice_days INTEGER,
    ADD COLUMN IF NOT EXISTS retention_unresolved BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS retention_settled_at TIMESTAMPTZ;
