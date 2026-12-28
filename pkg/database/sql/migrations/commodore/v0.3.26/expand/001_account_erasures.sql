-- One request to erase a closed account. The row stays after the erasure as its
-- record: it names the tenant only by ID, and the reference must identify the
-- request without naming the person.
CREATE TABLE IF NOT EXISTS commodore.account_erasures (
    tenant_id UUID PRIMARY KEY,
    state TEXT NOT NULL DEFAULT 'requested'
        CONSTRAINT ck_account_erasures_state CHECK (state IN ('requested', 'erasing', 'completed')),
    reference TEXT NOT NULL
        CONSTRAINT ck_account_erasures_reference CHECK (length(btrim(reference)) BETWEEN 1 AND 128 AND position('@' in reference) = 0),
    verification_method TEXT NOT NULL
        CONSTRAINT ck_account_erasures_verification CHECK (length(btrim(verification_method)) BETWEEN 1 AND 128),
    requested_by TEXT NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    CONSTRAINT ck_account_erasures_progress CHECK (
        (state = 'requested' AND started_at IS NULL AND completed_at IS NULL)
        OR (state = 'erasing' AND started_at IS NOT NULL AND completed_at IS NULL)
        OR (state = 'completed' AND started_at IS NOT NULL AND completed_at IS NOT NULL)
    )
);

-- The result of one erasure in one service. A service that runs once per cell
-- has one row per cell; cell_id is empty for the others.
CREATE TABLE IF NOT EXISTS commodore.account_erasure_services (
    tenant_id UUID NOT NULL REFERENCES commodore.account_erasures(tenant_id),
    service TEXT NOT NULL CONSTRAINT ck_account_erasure_services_service CHECK (btrim(service) <> ''),
    cell_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'pending'
        CONSTRAINT ck_account_erasure_services_state CHECK (state IN ('pending', 'waiting', 'completed')),
    rows_deleted BIGINT NOT NULL DEFAULT 0,
    rows_anonymised BIGINT NOT NULL DEFAULT 0,
    rows_kept BIGINT NOT NULL DEFAULT 0,
    kept_until TIMESTAMPTZ,
    attempted_at TIMESTAMPTZ,
    retry_after TIMESTAMPTZ,
    failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    completed_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, service, cell_id),
    CONSTRAINT ck_account_erasure_services_counts CHECK (
        rows_deleted >= 0 AND rows_anonymised >= 0 AND rows_kept >= 0 AND failures >= 0
        AND (rows_kept = 0) = (kept_until IS NULL)
    ),
    CONSTRAINT ck_account_erasure_services_completed CHECK ((state = 'completed') = (completed_at IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_pending
    ON commodore.account_erasure_services(attempted_at ASC NULLS FIRST, tenant_id ASC, service ASC, cell_id ASC)
    WHERE state <> 'completed';
