ALTER TABLE purser.tenant_subscriptions
    ADD COLUMN IF NOT EXISTS plan_choice_version BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS plan_choice_request_id TEXT;
