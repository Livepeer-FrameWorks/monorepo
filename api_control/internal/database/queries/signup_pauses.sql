-- name: SignupsPaused :one
SELECT EXISTS (
    SELECT 1 FROM commodore.signup_pauses
    WHERE method = sqlc.arg(method)::text AND expires_at > NOW()
)::boolean AS paused;

-- name: PauseSignups :one
INSERT INTO commodore.signup_pauses (method, reason, paused_by, expires_at)
VALUES (sqlc.arg(method)::text, sqlc.arg(reason)::text, sqlc.arg(paused_by)::text, sqlc.arg(expires_at)::timestamptz)
ON CONFLICT (method) DO UPDATE
SET reason = EXCLUDED.reason, paused_by = EXCLUDED.paused_by, paused_at = NOW(), expires_at = EXCLUDED.expires_at
RETURNING id::text AS id, method, reason, paused_by, paused_at, expires_at;

-- name: ListSignupPauses :many
SELECT id::text AS id, method, reason, paused_by, paused_at, expires_at
FROM commodore.signup_pauses
WHERE expires_at > NOW()
ORDER BY method;

-- name: ResumeSignups :one
DELETE FROM commodore.signup_pauses
WHERE method = sqlc.arg(method)::text AND expires_at > NOW()
RETURNING id::text AS id, method, reason, paused_by, paused_at, expires_at;
