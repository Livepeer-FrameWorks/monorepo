-- When the claim of an invoice email or provider webhook runs out. A claim
-- sets it one lease ahead of claimed_at and each renewal moves both on, so
-- leased_until > claimed_at marks a claim whose worker renews it. A worker
-- that does not renew records only claimed_at, and the claim queries hold its
-- row for that worker's longer lease from claimed_at instead.
ALTER TABLE purser.invoice_email_outbox
    ADD COLUMN IF NOT EXISTS leased_until TIMESTAMPTZ;
ALTER TABLE purser.provider_webhook_inbox
    ADD COLUMN IF NOT EXISTS leased_until TIMESTAMPTZ;
