-- A named set of networks that may not create accounts, replaced as a whole by
-- an operator. Every list expires, so a list nobody refreshes stops refusing
-- sign-ups. Sign-in, API access and playback never read it.
CREATE TABLE IF NOT EXISTS commodore.signup_network_lists (
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    name TEXT PRIMARY KEY CONSTRAINT ck_signup_network_lists_name CHECK (name ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    networks TEXT[] NOT NULL CONSTRAINT ck_signup_network_lists_networks CHECK (cardinality(networks) BETWEEN 1 AND 20000),
    reason TEXT NOT NULL CONSTRAINT ck_signup_network_lists_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    updated_by TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);
