-- Assets the retention sweep still has to settle, paged by id.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_clips_retention_unsettled
    ON commodore.clips(id ASC) WHERE retention_settled_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_dvr_retention_unsettled
    ON commodore.dvr_recordings(id ASC) WHERE retention_settled_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_vods_retention_unsettled
    ON commodore.vod_assets(id ASC) WHERE retention_settled_at IS NULL AND COALESCE(origin_type, '') <> 'dvr_chapter';
