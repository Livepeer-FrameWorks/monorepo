DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_foghorn_artifacts_unconfirmed_purge_range') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_foghorn_artifacts_unconfirmed_purge_range is missing or not ready';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('foghorn.idx_foghorn_artifacts_failed_without_horizon_range') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'foghorn index idx_foghorn_artifacts_failed_without_horizon_range is missing or not ready';
 END IF;
END $$;
