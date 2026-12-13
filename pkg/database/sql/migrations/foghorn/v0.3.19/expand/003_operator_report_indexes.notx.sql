-- Operator health and tenant thumbnail export read these ranges instead of
-- scanning the segment, chapter, job and thumbnail tables.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_dvr_segments_unuploaded_range
    ON foghorn.dvr_segments(created_at ASC) INCLUDE (size_bytes)
    WHERE status IN ('pending', 'failed_upload');
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_dvr_segments_uploaded_range
    ON foghorn.dvr_segments(uploaded_at ASC) INCLUDE (size_bytes)
    WHERE uploaded_at IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_dvr_segments_lost_range
    ON foghorn.dvr_segments(dropped_at ASC)
    WHERE status = 'lost_local';
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_dvr_chapters_failed_range
    ON foghorn.dvr_chapters(last_finalize_ended_at ASC) INCLUDE (state)
    WHERE state IN ('failed_source_missing', 'failed_permanent');
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_processing_jobs_completed_range
    ON foghorn.processing_jobs(completed_at ASC) INCLUDE (job_type, status)
    WHERE status IN ('completed', 'failed');
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_thumb_task_tenant_asset
    ON foghorn.thumbnail_task_assignment(tenant_id, asset_key ASC);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_thumbnail_active_pointer_tenant_asset
    ON foghorn.thumbnail_active_pointer(tenant_id, asset_key ASC);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_stream_cleanup_tenant_pending
    ON foghorn.stream_cleanup_obligation(tenant_id, asset_key ASC) WHERE status = 'pending';
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_artifacts_tenant_thumbnails
    ON foghorn.artifacts(tenant_id, artifact_hash ASC) WHERE has_thumbnails = true;
