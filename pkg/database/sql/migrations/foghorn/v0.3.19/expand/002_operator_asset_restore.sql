CREATE TABLE IF NOT EXISTS foghorn.operator_asset_restores (
    tenant_id UUID NOT NULL,
    artifact_hash VARCHAR(32) NOT NULL,
    sha256 TEXT NOT NULL,
    attempt_id UUID NOT NULL UNIQUE,
    source_size_bytes BIGINT NOT NULL CHECK (source_size_bytes > 0),
    backend_id TEXT NOT NULL,
    previous_object_key TEXT NOT NULL,
    candidate_key TEXT NOT NULL,
    actor_user_id TEXT NOT NULL,
    committed_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    committed_at TIMESTAMPTZ,
    upload_id TEXT,
    PRIMARY KEY (tenant_id, artifact_hash, sha256)
);
