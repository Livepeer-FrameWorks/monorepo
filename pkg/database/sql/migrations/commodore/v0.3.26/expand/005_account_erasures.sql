-- One request to erase a closed account. The row stays after the erasure as its
-- record: it names the tenant only by ID, and the reference must identify the
-- request without naming the person.
CREATE TABLE IF NOT EXISTS commodore.account_erasures (
    tenant_id UUID PRIMARY KEY,
    id UUID NOT NULL DEFAULT gen_random_uuid(),
    state TEXT NOT NULL DEFAULT 'requested'
        CONSTRAINT ck_account_erasures_state CHECK (state IN ('requested', 'erasing', 'completed')),
    reference TEXT NOT NULL
        CONSTRAINT ck_account_erasures_reference CHECK (length(btrim(reference)) BETWEEN 1 AND 128)
        CONSTRAINT ck_account_erasures_reference_address CHECK (position('@' in reference) = 0),
    verification_method TEXT NOT NULL
        CONSTRAINT ck_account_erasures_verification CHECK (length(btrim(verification_method)) BETWEEN 1 AND 128),
    requested_by TEXT NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Every media cell that can hold something of the account, read before the
    -- erasure deletes the rows that name them.
    media_cells TEXT[] NOT NULL DEFAULT '{}',
    -- Decisions about abuse that an operator settled for this erasure, and what an
    -- operator confirmed by the name of a service below: one object with blocker,
    -- reason, settled_by and settled_at for each. superseded_at ends a
    -- confirmation when the account is erased again.
    settled_blockers JSONB NOT NULL DEFAULT '[]'
        CONSTRAINT ck_account_erasures_settled CHECK (jsonb_typeof(settled_blockers) = 'array'),
    started_at TIMESTAMPTZ,
    -- When a service last erased rows of the account or finished.
    progressed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    -- From when consumers refuse events of the account. Set when every service
    -- has erased it; the recount waits until each consumer had time to read it.
    fenced_at TIMESTAMPTZ,
    -- When and by whom the account was last erased again.
    repeated_at TIMESTAMPTZ,
    repeated_by TEXT,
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
    -- A service starts when every service of a lower stage has completed.
    stage SMALLINT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending'
        CONSTRAINT ck_account_erasure_services_state CHECK (state IN ('pending', 'waiting', 'completed')),
    rows_deleted BIGINT NOT NULL DEFAULT 0,
    rows_anonymised BIGINT NOT NULL DEFAULT 0,
    -- What the last recount still found to erase; NULL before the first one.
    rows_remaining BIGINT,
    rows_kept BIGINT NOT NULL DEFAULT 0,
    -- The latest end date of the kept rows; NULL when all of them are kept
    -- without an end.
    kept_until TIMESTAMPTZ,
    attempted_at TIMESTAMPTZ,
    retry_after TIMESTAMPTZ,
    failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    -- What the service waits for, while its state is waiting.
    waiting_for TEXT,
    -- What was written off, because nobody can confirm any more that it is
    -- deleted. Stays after the service completed.
    unconfirmed TEXT,
    -- What an outside system must keep or gives no way to delete.
    kept_outside TEXT,
    -- The outside system is not in use here, so it holds nothing of the account.
    not_applicable BOOLEAN NOT NULL DEFAULT false,
    -- Only a person can confirm that nothing is left. The request then stays open
    -- until settled_blockers names the service.
    needs_confirmation BOOLEAN NOT NULL DEFAULT false,
    -- Where the service continues; empty for its first table.
    resume_at TEXT NOT NULL DEFAULT '',
    -- When the first of the kept rows can be deleted, also after the request
    -- was completed.
    kept_next TIMESTAMPTZ,
    -- When a completed request asks the service once more, because a consumer with
    -- an old list of erased accounts, or one that reads old events again, can
    -- store something of the account later.
    recheck_at TIMESTAMPTZ,
    -- Set from the recheck that found something until one that finds nothing.
    found_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, service, cell_id),
    CONSTRAINT ck_account_erasure_services_counts CHECK (
        rows_deleted >= 0 AND rows_anonymised >= 0 AND rows_kept >= 0 AND failures >= 0
        AND (rows_kept > 0 OR kept_until IS NULL)
        AND (kept_until IS NOT NULL OR kept_next IS NULL)
        AND (state <> 'completed' OR COALESCE(rows_remaining = 0, false))
    ),
    CONSTRAINT ck_account_erasure_services_completed CHECK ((state = 'completed') = (completed_at IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_pending
    ON commodore.account_erasure_services(attempted_at ASC NULLS FIRST, tenant_id ASC, service ASC, cell_id ASC)
    WHERE state <> 'completed';
-- Kept rows are deleted when their date passes, also in a completed request.
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_kept
    ON commodore.account_erasure_services(kept_next ASC, tenant_id ASC, service ASC, cell_id ASC)
    WHERE state = 'completed' AND kept_next IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_account_erasure_services_recheck
    ON commodore.account_erasure_services(recheck_at ASC, tenant_id ASC, service ASC, cell_id ASC)
    WHERE recheck_at IS NOT NULL;

-- Reports whether this transaction erases the tenant: the eraser names it in a
-- transaction-local setting, and the account has an erasure request.
CREATE OR REPLACE FUNCTION commodore.erasing_tenant(p_tenant_id UUID)
RETURNS BOOLEAN LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF COALESCE(current_setting('frameworks.erasing_tenant', true), '') <> p_tenant_id::text THEN
        RETURN false;
    END IF;
    RETURN EXISTS (SELECT 1 FROM commodore.account_erasures WHERE tenant_id = p_tenant_id);
END;
$$;

-- abuse: an operator decided the block. closure: closing the account placed it.
ALTER TABLE commodore.platform_blocklist ADD COLUMN IF NOT EXISTS cause TEXT;
ALTER TABLE commodore.platform_blocklist DROP CONSTRAINT IF EXISTS ck_platform_blocklist_cause;
ALTER TABLE commodore.platform_blocklist
    ADD CONSTRAINT ck_platform_blocklist_cause CHECK (cause IN ('abuse', 'closure')) NOT VALID;
ALTER TABLE commodore.platform_blocklist_audit ADD COLUMN IF NOT EXISTS cause TEXT;
ALTER TABLE commodore.platform_blocklist_audit DROP CONSTRAINT IF EXISTS ck_platform_blocklist_audit_cause;
ALTER TABLE commodore.platform_blocklist_audit
    ADD CONSTRAINT ck_platform_blocklist_audit_cause CHECK (cause IN ('abuse', 'closure')) NOT VALID;

-- Why an identifier is blocked. An entry without a recorded cause comes from a
-- release that did not write one; closing an account then marked its reason.
CREATE OR REPLACE FUNCTION commodore.blocklist_cause(p_cause TEXT, p_entry_type TEXT, p_reason TEXT)
RETURNS TEXT LANGUAGE sql IMMUTABLE AS $$
    SELECT COALESCE(p_cause, CASE WHEN p_entry_type = 'wallet_address' AND p_reason LIKE 'account closed: %' THEN 'closure' ELSE 'abuse' END);
$$;

CREATE OR REPLACE FUNCTION commodore.reject_platform_blocklist_audit_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    -- The history of a block that ended goes with the account it came from, and so
    -- does the history of a block that closing the account placed.
    IF TG_OP = 'DELETE' AND (OLD.expires_at <= NOW() OR commodore.blocklist_cause(OLD.cause, OLD.entry_type, OLD.reason) = 'closure') AND commodore.erasing_tenant(OLD.source_tenant_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'platform blocklist audit is append-only' USING ERRCODE = '23514';
END;
$$;
