CREATE TABLE IF NOT EXISTS lookout.platform_issues (
    tenant_id UUID NOT NULL,
    id UUID NOT NULL,
    public_id UUID NOT NULL,
    version INTEGER NOT NULL,
    draft JSONB NOT NULL,
    linked_incident_ids TEXT[] NOT NULL,
    owner_id TEXT NOT NULL DEFAULT '',
    internal_reference TEXT NOT NULL DEFAULT '',
    published_revision INTEGER NOT NULL DEFAULT 0,
    published_status TEXT NOT NULL DEFAULT '',
    published_at TIMESTAMPTZ,
    withdrawn BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, public_id)
);

CREATE TABLE IF NOT EXISTS lookout.platform_issue_updates (
    tenant_id UUID NOT NULL,
    issue_id UUID NOT NULL,
    revision INTEGER NOT NULL,
    content JSONB NOT NULL,
    published_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    withdrawal BOOLEAN NOT NULL DEFAULT FALSE,
    webhook_id TEXT NOT NULL DEFAULT '',
    discord_message_id TEXT NOT NULL DEFAULT '',
    delivery_state TEXT NOT NULL CHECK (delivery_state IN ('queued', 'sending', 'published', 'failed', 'uncertain', 'disabled', 'manual')),
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    lease_token TEXT NOT NULL DEFAULT '',
    lease_until TIMESTAMPTZ,
    last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, issue_id, revision),
    FOREIGN KEY (tenant_id, issue_id) REFERENCES lookout.platform_issues (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_platform_issue_delivery
    ON lookout.platform_issue_updates (tenant_id, next_attempt_at)
    WHERE delivery_state IN ('queued', 'sending');

CREATE TABLE IF NOT EXISTS lookout.platform_issue_operations (
    tenant_id UUID NOT NULL,
    request_id UUID NOT NULL,
    issue_id UUID NOT NULL,
    actor_id UUID NOT NULL,
    action TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, request_id)
);
