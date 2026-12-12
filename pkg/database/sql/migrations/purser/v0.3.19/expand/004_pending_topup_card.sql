-- The card a top-up was paid with, as the provider's charge reports it: brand,
-- last four digits and expiry. Empty for top-ups paid otherwise or settled
-- before the card was recorded.
ALTER TABLE purser.pending_topups
    ADD COLUMN IF NOT EXISTS card_brand TEXT,
    ADD COLUMN IF NOT EXISTS card_last4 TEXT,
    ADD COLUMN IF NOT EXISTS card_exp_month SMALLINT,
    ADD COLUMN IF NOT EXISTS card_exp_year SMALLINT;
