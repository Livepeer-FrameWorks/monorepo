-- A won dispute ends its reversal as reinstated once the money movement is undone.
ALTER TABLE purser.payment_reversals DROP CONSTRAINT IF EXISTS chk_payment_reversal_status;
ALTER TABLE purser.payment_reversals ADD CONSTRAINT chk_payment_reversal_status
    CHECK (status IN ('pending', 'succeeded', 'failed', 'needs_review', 'reinstated')) NOT VALID;
