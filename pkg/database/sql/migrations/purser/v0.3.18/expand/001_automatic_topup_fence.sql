-- Automatic top-up writer fence. Purser code that re-checks consent before every charge marks its transaction with
-- purser.automatic_topup_writer; a transaction without the marker cannot start an attempt, move a reserved attempt
-- to submitted, or enable automatic top-ups. Disabling, pausing, cancelling and settling stay open to every writer,
-- so a capture is always recorded and a customer can always turn top-ups off.
CREATE OR REPLACE FUNCTION purser.fence_automatic_topup_attempt_writes()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF COALESCE(current_setting('purser.automatic_topup_writer', true), '') = 'fenced' THEN RETURN NEW; END IF;
 IF TG_OP = 'INSERT' OR (OLD.status = 'reserved' AND NEW.status = 'submitted') THEN
  RAISE EXCEPTION 'automatic top-up fence: this Purser cannot start or submit automatic top-ups';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER automatic_topup_attempt_writer_fence BEFORE INSERT OR UPDATE ON purser.automatic_topup_attempts FOR EACH ROW EXECUTE FUNCTION purser.fence_automatic_topup_attempt_writes();

CREATE OR REPLACE FUNCTION purser.fence_automatic_topup_settings_writes()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF COALESCE(current_setting('purser.automatic_topup_writer', true), '') = 'fenced' THEN RETURN NEW; END IF;
 IF NEW.enabled AND (TG_OP = 'INSERT' OR NOT OLD.enabled OR NEW.revision IS DISTINCT FROM OLD.revision) THEN
  RAISE EXCEPTION 'automatic top-up fence: this Purser cannot enable automatic top-ups';
 END IF;
 RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER automatic_topup_settings_writer_fence BEFORE INSERT OR UPDATE ON purser.automatic_topup_settings FOR EACH ROW EXECUTE FUNCTION purser.fence_automatic_topup_settings_writes();
