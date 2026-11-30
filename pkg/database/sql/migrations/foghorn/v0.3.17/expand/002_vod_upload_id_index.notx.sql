-- Serves upload lookups by multipart upload id.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_vod_metadata_s3_upload
    ON foghorn.vod_metadata(s3_upload_id)
    WHERE s3_upload_id IS NOT NULL;
