DO $$
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM pg_index state
  WHERE state.indexrelid=to_regclass('purser.idx_billing_payment_attempts_pending_range')
    AND state.indrelid='purser.billing_payment_attempts'::regclass
    AND state.indisvalid AND state.indisready
 ) THEN RAISE EXCEPTION 'payment attempt pending range index is absent, invalid, not ready, or belongs to another table'; END IF;
END;
$$;
