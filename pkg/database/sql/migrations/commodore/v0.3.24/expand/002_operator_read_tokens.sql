-- Read-only credentials an operator hands to an external watcher. A row names
-- one scope, always expires, and is kept after revocation as the record of who
-- created and revoked it. Only the SHA-256 hash of a token is stored.
CREATE TABLE IF NOT EXISTS commodore.operator_read_tokens (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash TEXT NOT NULL CONSTRAINT uq_operator_read_tokens_hash UNIQUE,
    token_prefix TEXT NOT NULL,
    name TEXT NOT NULL,
    scope TEXT NOT NULL CONSTRAINT ck_operator_read_tokens_scope CHECK (scope IN ('activity:read')),
    created_by UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    revoked_by TEXT,
    last_used_at TIMESTAMPTZ
);
