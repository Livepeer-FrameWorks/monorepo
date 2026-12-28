DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('commodore.idx_commodore_clips_retention_unsettled') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'commodore index idx_commodore_clips_retention_unsettled is missing or not ready';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('commodore.idx_commodore_dvr_retention_unsettled') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'commodore index idx_commodore_dvr_retention_unsettled is missing or not ready';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('commodore.idx_commodore_vods_retention_unsettled') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'commodore index idx_commodore_vods_retention_unsettled is missing or not ready';
 END IF;
END $$;
