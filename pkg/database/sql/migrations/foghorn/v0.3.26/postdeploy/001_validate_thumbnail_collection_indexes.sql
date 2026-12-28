DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_foghorn_thumb_unprojected_current_range') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_foghorn_thumb_unprojected_current_range is missing or not ready';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_foghorn_thumb_reassert_current_range') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_foghorn_thumb_reassert_current_range is missing or not ready';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_foghorn_thumb_publish_token') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_foghorn_thumb_publish_token is missing or not ready';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_media_object_authority_mist_native') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_media_object_authority_mist_native is missing or not ready';
 END IF;
END $$;
