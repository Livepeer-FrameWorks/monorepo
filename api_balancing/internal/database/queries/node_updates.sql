-- name: ListNodeComponents :many
SELECT component, COALESCE(current_version, '')::text AS current_version
FROM foghorn.node_components
WHERE node_id = $1;

-- name: GetNodeUpdatePhase :one
SELECT phase
FROM foghorn.node_update_state
WHERE node_id = $1;

-- name: GetNodeUpdatePhaseForRelease :one
SELECT phase
FROM foghorn.node_update_state
WHERE node_id = sqlc.arg(node_id) AND target_release = sqlc.arg(target_release)::text;

-- name: GetNodeUpdateProgress :one
SELECT COALESCE(target_release, '')::text AS target_release,
       phase,
       deadline,
       updated_at,
       COALESCE(expected_components::text, '{}')::text AS expected_components
FROM foghorn.node_update_state
WHERE node_id = $1;

-- name: UpsertNodeUpdateProgress :exec
INSERT INTO foghorn.node_update_state
    (node_id, target_release, phase, last_error, deadline, expected_components, started_at, updated_at)
VALUES (
    sqlc.arg(node_id),
    NULLIF(sqlc.arg(target_release)::text, ''),
    sqlc.arg(phase),
    NULLIF(sqlc.arg(last_error)::text, ''),
    sqlc.narg(deadline),
    COALESCE(NULLIF(sqlc.narg(expected_components)::text, '')::jsonb, '{}'::jsonb),
    NOW(),
    NOW()
)
ON CONFLICT (node_id) DO UPDATE SET
    target_release = EXCLUDED.target_release,
    phase = EXCLUDED.phase,
    started_at = COALESCE(foghorn.node_update_state.started_at, EXCLUDED.started_at),
    deadline = COALESCE(EXCLUDED.deadline, foghorn.node_update_state.deadline),
    expected_components = CASE
        WHEN sqlc.narg(expected_components)::text IS NULL THEN foghorn.node_update_state.expected_components
        ELSE EXCLUDED.expected_components
    END,
    last_error = EXCLUDED.last_error,
    updated_at = NOW();

-- Saves an update's state only if it is still the one that was read or started.
-- updated_at and the deadline are checked when they are given. Neither of them
-- identifies an update.
-- name: UpdateNodeUpdateProgressIfUnchanged :execrows
UPDATE foghorn.node_update_state
SET target_release = NULLIF(sqlc.arg(target_release)::text, ''),
    phase = sqlc.arg(phase)::text,
    last_error = NULLIF(sqlc.arg(last_error)::text, ''),
    deadline = COALESCE(sqlc.narg(deadline)::timestamptz, deadline),
    expected_components = COALESCE(sqlc.narg(expected_components)::text::jsonb, expected_components),
    updated_at = GREATEST(NOW(), updated_at + INTERVAL '1 microsecond')
WHERE node_id = sqlc.arg(node_id)
  AND COALESCE(target_release, '') = sqlc.arg(prev_target_release)::text
  AND phase = sqlc.arg(prev_phase)::text
  AND COALESCE(expected_components, '{}'::jsonb) = sqlc.arg(prev_expected_components)::text::jsonb
  AND (sqlc.narg(prev_updated_at)::timestamptz IS NULL OR updated_at = sqlc.narg(prev_updated_at)::timestamptz)
  AND (sqlc.narg(prev_deadline)::timestamptz IS NULL OR deadline = sqlc.narg(prev_deadline)::timestamptz);

-- Saves the state of a node that has none yet.
-- name: InsertNodeUpdateProgressIfMissing :execrows
INSERT INTO foghorn.node_update_state
    (node_id, target_release, phase, last_error, deadline, expected_components, started_at, updated_at)
VALUES (
    sqlc.arg(node_id),
    NULLIF(sqlc.arg(target_release)::text, ''),
    sqlc.arg(phase),
    NULLIF(sqlc.arg(last_error)::text, ''),
    sqlc.narg(deadline),
    COALESCE(sqlc.narg(expected_components)::text::jsonb, '{}'::jsonb),
    NOW(),
    NOW()
)
ON CONFLICT (node_id) DO NOTHING;

-- Every update that was sent and has not ended, whatever its node or target.
-- name: ListOpenNodeUpdates :many
SELECT node_id,
       COALESCE(target_release, '')::text AS target_release,
       phase,
       deadline,
       updated_at,
       COALESCE(expected_components::text, '{}')::text AS expected_components
FROM foghorn.node_update_state
WHERE phase IN ('updating', 'updating_restore', 'warming', 'warming_restore')
ORDER BY node_id;

-- name: ListNodeUpdateStatuses :many
SELECT node_id,
       COALESCE(target_release, '')::text AS target_release,
       phase,
       COALESCE(last_error, '')::text AS last_error,
       deadline,
       updated_at
FROM foghorn.node_update_state
WHERE node_id = ANY(sqlc.arg(node_ids)::text[]);

-- name: ListComponentVersionsForNodes :many
SELECT node_id, component, COALESCE(current_version, '')::text AS current_version
FROM foghorn.node_components
WHERE node_id = ANY(sqlc.arg(node_ids)::text[])
ORDER BY node_id, component;
