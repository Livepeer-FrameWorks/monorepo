-- An operator's pause of new accounts, one row per sign-up method. A pause
-- always expires. Sign-in, linking, API access and playback never read it.
CREATE TABLE IF NOT EXISTS commodore.signup_pauses (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    method TEXT PRIMARY KEY CONSTRAINT ck_signup_pauses_method CHECK (method IN ('wallet', 'email')),
    reason TEXT NOT NULL CONSTRAINT ck_signup_pauses_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    paused_by TEXT NOT NULL,
    paused_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

-- Tenants an operator observes. Nothing enforces or shows a watch to the
-- tenant; every change is audited in operator_account_audit.
CREATE TABLE IF NOT EXISTS commodore.tenant_watches (
    tenant_id UUID PRIMARY KEY,
    reason TEXT NOT NULL CONSTRAINT ck_tenant_watches_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    added_by TEXT NOT NULL,
    added_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);
