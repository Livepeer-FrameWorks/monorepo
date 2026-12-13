DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_dvr_segments_unuploaded_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_dvr_segments_unuploaded_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_dvr_segments_uploaded_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_dvr_segments_uploaded_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_dvr_segments_lost_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_dvr_segments_lost_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_dvr_chapters_failed_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_dvr_chapters_failed_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_processing_jobs_completed_range') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_processing_jobs_completed_range is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_thumb_task_tenant_asset') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_thumb_task_tenant_asset is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_thumbnail_active_pointer_tenant_asset') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_thumbnail_active_pointer_tenant_asset is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_stream_cleanup_tenant_pending') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_stream_cleanup_tenant_pending is missing or not ready';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('foghorn.idx_foghorn_artifacts_tenant_thumbnails') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'foghorn index idx_foghorn_artifacts_tenant_thumbnails is missing or not ready';
    END IF;
END $$;
