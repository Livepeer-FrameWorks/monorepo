-- The media duration a repair published and the catalog duration of the media
-- it replaced. A probe holds stored media to the published duration while the
-- restore is in effect, so a deliberately shorter repair is not a truncation.
ALTER TABLE foghorn.operator_asset_restores ADD COLUMN IF NOT EXISTS restored_duration_ms BIGINT;
ALTER TABLE foghorn.operator_asset_restores ADD COLUMN IF NOT EXISTS replaced_duration_ms BIGINT;
