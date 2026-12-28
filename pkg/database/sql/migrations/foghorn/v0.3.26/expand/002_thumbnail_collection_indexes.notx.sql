-- Projection recovery reads only attempts nothing has displaced, a version segment's owner is found by its publish
-- token, and the managed streams of a cell are read apart from every other authority.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_thumb_unprojected_current_range
    ON foghorn.thumbnail_task_assignment(updated_at ASC)
    WHERE status = 'published' AND deterministic_projected_at IS NULL AND superseded_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_thumb_reassert_current_range
    ON foghorn.thumbnail_task_assignment(deterministic_reassert_at ASC)
    WHERE deterministic_reassert_at IS NOT NULL AND superseded_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_thumb_publish_token
    ON foghorn.thumbnail_task_assignment(publish_lease_token)
    WHERE publish_lease_token IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_media_object_authority_mist_native
    ON foghorn.media_object_authority_projection(authority_id ASC)
    WHERE object_kind = 'live_stream' AND ingest_mode = 'mist_native';
