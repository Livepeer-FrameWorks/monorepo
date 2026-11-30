DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_foghorn_vod_metadata_s3_upload') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_foghorn_vod_metadata_s3_upload is missing or not ready';
 END IF;
END $$;
