DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid=to_regclass('commodore.idx_account_email_outbox_claim') AND indisvalid AND indisready) THEN
  RAISE EXCEPTION 'commodore index idx_account_email_outbox_claim is missing or not ready';
 END IF;
END $$;
