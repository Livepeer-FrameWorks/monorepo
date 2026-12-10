DO $$
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM pg_index state
  WHERE state.indexrelid=to_regclass('commodore.idx_commodore_users_canonical_email')
    AND state.indrelid='commodore.users'::regclass
    AND state.indisvalid AND state.indisready
 ) THEN RAISE EXCEPTION 'users canonical email index is absent, invalid, not ready, or belongs to another table'; END IF;
END;
$$;
