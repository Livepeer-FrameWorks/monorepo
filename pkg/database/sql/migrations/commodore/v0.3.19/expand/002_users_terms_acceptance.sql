-- The Terms of Service and Acceptable Use Policy version a user accepted at
-- email sign-up, and when. NULL for users who signed up before acceptance was
-- recorded and for wallet sign-ups, which have no acceptance step.
ALTER TABLE commodore.users
    ADD COLUMN IF NOT EXISTS terms_version TEXT;
ALTER TABLE commodore.users
    ADD COLUMN IF NOT EXISTS terms_accepted_at TIMESTAMPTZ;
