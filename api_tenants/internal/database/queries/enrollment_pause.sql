-- name: EnrollmentPausedFor :one
-- Whether the pause refuses a new cluster or machine of these accounts and of
-- the owner of this cluster. Only Enterprise accounts are exempt: every account
-- involved must be one, and a new cluster or machine of nobody is refused.
SELECT (EXISTS (
    SELECT 1 FROM quartermaster.enrollment_pause
    WHERE expires_at IS NULL OR expires_at > NOW()
) AND NOT COALESCE((
    SELECT bool_and(COALESCE(t.deployment_tier = 'enterprise', FALSE))
    FROM (
        SELECT NULLIF(account, '')::uuid AS id FROM unnest(sqlc.arg(tenant_ids)::text[]) AS account
        UNION
        SELECT owner_tenant_id FROM quartermaster.infrastructure_clusters WHERE cluster_id = sqlc.arg(cluster_id)::text
    ) involved
    LEFT JOIN quartermaster.tenants t ON t.id = involved.id
    WHERE involved.id IS NOT NULL
), FALSE))::boolean AS paused;

-- name: GetEnrollmentPause :one
SELECT reason, paused_by, paused_at, expires_at
FROM quartermaster.enrollment_pause
WHERE expires_at IS NULL OR expires_at > NOW();

-- name: PauseEnrollment :one
-- Pausing again replaces the reason and expiry; a pause still in force keeps
-- its start.
INSERT INTO quartermaster.enrollment_pause AS pause (reason, paused_by, expires_at)
VALUES (sqlc.arg(reason)::text, sqlc.arg(paused_by)::text, sqlc.narg(expires_at)::timestamptz)
ON CONFLICT (singleton) DO UPDATE
SET reason = EXCLUDED.reason, paused_by = EXCLUDED.paused_by, expires_at = EXCLUDED.expires_at,
    paused_at = CASE WHEN pause.expires_at <= NOW() THEN NOW() ELSE pause.paused_at END
RETURNING reason, paused_by, paused_at, expires_at;

-- name: ResumeEnrollment :one
-- Removes the pause and reports whether it was still in force.
DELETE FROM quartermaster.enrollment_pause
RETURNING (expires_at IS NULL OR expires_at > NOW())::boolean AS was_paused;

-- name: RecordEnrollmentPauseAudit :exec
INSERT INTO quartermaster.enrollment_pause_audit (action, actor_user_id, reason, expires_at)
VALUES (sqlc.arg(action)::text, sqlc.arg(actor_user_id)::text, sqlc.arg(reason)::text, sqlc.narg(expires_at)::timestamptz);
