-- The process that is asking the provider about an upgrade, and until when its
-- request can still take effect.
ALTER TABLE purser.subscription_tier_upgrades ADD COLUMN IF NOT EXISTS provider_call_id UUID;
ALTER TABLE purser.subscription_tier_upgrades ADD COLUMN IF NOT EXISTS provider_call_until TIMESTAMPTZ;
