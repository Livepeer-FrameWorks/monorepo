DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('commodore.idx_commodore_artifact_tombstones_hash') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'commodore index idx_commodore_artifact_tombstones_hash is missing or not ready';
 END IF;
END $$;
