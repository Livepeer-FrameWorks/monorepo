-- The storage provider chooses the multipart upload id's length, and Cloudflare
-- R2 issues 343 characters. YugabyteDB rebuilds an index on a column whose type
-- changes and can miss concurrent writes, so the index is dropped first and 002
-- builds it online.
DROP INDEX IF EXISTS foghorn.idx_foghorn_vod_metadata_s3_upload;
ALTER TABLE foghorn.vod_metadata
    ALTER COLUMN s3_upload_id TYPE TEXT;
