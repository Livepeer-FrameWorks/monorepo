DO $$
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM pg_index state
  WHERE state.indexrelid=to_regclass('purser.idx_billing_invoices_collection_sweep')
    AND state.indrelid='purser.billing_invoices'::regclass
    AND state.indisvalid AND state.indisready
 ) THEN RAISE EXCEPTION 'invoice collection sweep index is absent, invalid, not ready, or belongs to another table'; END IF;
END;
$$;
