DO $$
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM pg_index state
  WHERE state.indexrelid=to_regclass('purser.idx_crypto_sweep_items_native_source')
    AND state.indrelid='purser.crypto_sweep_items'::regclass
    AND state.indisvalid AND state.indisready
 ) THEN RAISE EXCEPTION 'crypto sweep item native source index is absent, invalid, not ready, or belongs to another table'; END IF;
END;
$$;
