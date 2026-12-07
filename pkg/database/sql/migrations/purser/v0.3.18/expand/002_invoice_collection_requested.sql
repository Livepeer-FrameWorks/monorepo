-- An invoice Purser collects off session records, in the transaction that saves it, that its charge was requested
-- and through which provider. The payment retry job charges a marked invoice that still has no payment, so a charge
-- that never started after the commit is not lost. Invoices saved before this column existed stay unmarked.
ALTER TABLE purser.billing_invoices
    ADD COLUMN IF NOT EXISTS collection_requested_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS collection_provider VARCHAR(20);
