-- The operator's pause of new clusters and first-time machines; no row means no
-- pause. Only the transactions that create one of the two read it.
CREATE TABLE IF NOT EXISTS quartermaster.enrollment_pause (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CONSTRAINT ck_enrollment_pause_singleton CHECK (singleton),
    reason TEXT NOT NULL CONSTRAINT ck_enrollment_pause_reason CHECK (length(btrim(reason)) BETWEEN 1 AND 1024),
    paused_by TEXT NOT NULL,
    paused_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ
);

-- Every pause, change and end of the enrollment pause an operator made.
CREATE TABLE IF NOT EXISTS quartermaster.enrollment_pause_audit (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    action TEXT NOT NULL CONSTRAINT ck_enrollment_pause_audit_action CHECK (action IN ('paused', 'resumed')),
    actor_user_id TEXT NOT NULL,
    reason TEXT NOT NULL,
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
