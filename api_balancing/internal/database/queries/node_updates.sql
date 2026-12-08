-- name: ListNodeComponents :many
SELECT component, COALESCE(current_version, '')::text AS current_version
FROM foghorn.node_components
WHERE node_id = $1;

-- name: GetNodeUpdatePhase :one
SELECT phase
FROM foghorn.node_update_state
WHERE node_id = $1;

-- The updates of a cluster that are open and so take a rollout slot: those
-- saved with the cluster, whatever node this Foghorn still tracks, and those an
-- older Foghorn saved without a cluster for the cluster's tracked nodes.
-- name: CountOpenNodeUpdatesInCluster :one
SELECT COUNT(*)::bigint AS open_updates
FROM foghorn.node_update_state
WHERE phase NOT IN ('idle', 'failed')
  AND (cluster_id = sqlc.arg(cluster_id)::text
       OR (cluster_id IS NULL AND node_id = ANY(sqlc.arg(node_ids)::text[])));

-- name: GetNodeUpdatePhaseForRelease :one
SELECT phase
FROM foghorn.node_update_state
WHERE node_id = sqlc.arg(node_id) AND target_release = sqlc.arg(target_release)::text;

-- name: GetNodeUpdateProgress :one
SELECT COALESCE(target_release, '')::text AS target_release,
       phase,
       deadline,
       updated_at,
       COALESCE(expected_components::text, '{}')::text AS expected_components,
       COALESCE(attempt_id, '')::text AS attempt_id,
       attempt_includes_mist,
       COALESCE(cluster_id, '')::text AS cluster_id,
       row_version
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
-- updated_at, the deadline and the row version are checked when they are given.
-- None of them identifies an update. The saved attempt stays.
-- name: UpdateNodeUpdateProgressIfUnchanged :execrows
UPDATE foghorn.node_update_state
SET target_release = NULLIF(sqlc.arg(target_release)::text, ''),
    phase = sqlc.arg(phase)::text,
    last_error = NULLIF(sqlc.arg(last_error)::text, ''),
    deadline = COALESCE(sqlc.narg(deadline)::timestamptz, deadline),
    expected_components = COALESCE(sqlc.narg(expected_components)::text::jsonb, expected_components),
    row_version = row_version + 1,
    updated_at = GREATEST(NOW(), updated_at + INTERVAL '1 microsecond')
WHERE node_id = sqlc.arg(node_id)
  AND COALESCE(target_release, '') = sqlc.arg(prev_target_release)::text
  AND phase = sqlc.arg(prev_phase)::text
  AND COALESCE(expected_components, '{}'::jsonb) = sqlc.arg(prev_expected_components)::text::jsonb
  AND (sqlc.narg(prev_updated_at)::timestamptz IS NULL OR updated_at = sqlc.narg(prev_updated_at)::timestamptz)
  AND (sqlc.narg(prev_deadline)::timestamptz IS NULL OR deadline = sqlc.narg(prev_deadline)::timestamptz)
  AND (sqlc.narg(prev_row_version)::bigint IS NULL OR row_version = sqlc.narg(prev_row_version)::bigint);

-- Saves the start of an update attempt over the state it was decided on, with
-- the same conditions as UpdateNodeUpdateProgressIfUnchanged. It replaces the
-- saved attempt; an empty attempt ID saves an attempt sent without one.
-- name: StartNodeUpdateAttemptIfUnchanged :execrows
UPDATE foghorn.node_update_state
SET target_release = NULLIF(sqlc.arg(target_release)::text, ''),
    phase = sqlc.arg(phase)::text,
    last_error = NULLIF(sqlc.arg(last_error)::text, ''),
    deadline = COALESCE(sqlc.narg(deadline)::timestamptz, deadline),
    expected_components = COALESCE(sqlc.narg(expected_components)::text::jsonb, expected_components),
    attempt_id = NULLIF(sqlc.arg(attempt_id)::text, ''),
    attempt_includes_mist = sqlc.narg(attempt_includes_mist)::boolean,
    cluster_id = NULLIF(sqlc.arg(cluster_id)::text, ''),
    row_version = row_version + 1,
    updated_at = GREATEST(NOW(), updated_at + INTERVAL '1 microsecond')
WHERE node_id = sqlc.arg(node_id)
  AND COALESCE(target_release, '') = sqlc.arg(prev_target_release)::text
  AND phase = sqlc.arg(prev_phase)::text
  AND COALESCE(expected_components, '{}'::jsonb) = sqlc.arg(prev_expected_components)::text::jsonb
  AND (sqlc.narg(prev_updated_at)::timestamptz IS NULL OR updated_at = sqlc.narg(prev_updated_at)::timestamptz)
  AND (sqlc.narg(prev_deadline)::timestamptz IS NULL OR deadline = sqlc.narg(prev_deadline)::timestamptz)
  AND (sqlc.narg(prev_row_version)::bigint IS NULL OR row_version = sqlc.narg(prev_row_version)::bigint);

-- Saves the state of a node that has none yet. An empty attempt ID with a
-- NULL attempt_includes_mist saves no attempt.
-- name: InsertNodeUpdateProgressIfMissing :execrows
INSERT INTO foghorn.node_update_state
    (node_id, target_release, phase, last_error, deadline, expected_components, started_at, updated_at,
     attempt_id, attempt_includes_mist, cluster_id)
VALUES (
    sqlc.arg(node_id),
    NULLIF(sqlc.arg(target_release)::text, ''),
    sqlc.arg(phase),
    NULLIF(sqlc.arg(last_error)::text, ''),
    sqlc.narg(deadline),
    COALESCE(sqlc.narg(expected_components)::text::jsonb, '{}'::jsonb),
    NOW(),
    NOW(),
    NULLIF(sqlc.arg(attempt_id)::text, ''),
    sqlc.narg(attempt_includes_mist)::boolean,
    NULLIF(sqlc.arg(cluster_id)::text, '')
)
ON CONFLICT (node_id) DO NOTHING;

-- Returns the named failed attempt to idle without a target, so the release
-- reconciler starts its update again, and saves the operator's note. Only that
-- attempt at that row version is changed.
-- name: RetryFailedNodeUpdate :execrows
UPDATE foghorn.node_update_state
SET phase = 'idle',
    target_release = NULL,
    last_error = NULL,
    operator_note = NULLIF(sqlc.arg(operator_note)::text, ''),
    row_version = row_version + 1,
    updated_at = GREATEST(NOW(), updated_at + INTERVAL '1 microsecond')
WHERE node_id = sqlc.arg(node_id)
  AND phase = 'failed'
  AND COALESCE(attempt_id, '') = sqlc.arg(attempt_id)::text
  AND row_version = sqlc.arg(row_version)::bigint;

-- Records a Mist package sent to a node. It runs in the transaction that saves
-- the start of the update, so a package is never sent without this row. A new
-- send has no proof yet that it changed nothing, so it has no retry time; the
-- count of such proofs carries over within one target and starts again at a
-- new one.
-- name: RecordNodeMistSend :exec
INSERT INTO foghorn.node_mist_sends (node_id, package, mist_version, target_release, attempt_id)
VALUES (
    sqlc.arg(node_id), sqlc.arg(package), sqlc.arg(mist_version), sqlc.arg(target_release),
    NULLIF(sqlc.arg(attempt_id)::text, '')
)
ON CONFLICT (node_id, package) DO UPDATE SET
    mist_version = EXCLUDED.mist_version,
    target_release = EXCLUDED.target_release,
    attempt_id = EXCLUDED.attempt_id,
    unchanged_count = CASE
        WHEN foghorn.node_mist_sends.target_release = EXCLUDED.target_release THEN foghorn.node_mist_sends.unchanged_count
        ELSE 0
    END,
    next_retry_at = NULL,
    last_sent_at = NOW();

-- Records that the named Mist attempt failed without changing anything on the
-- node, once per attempt: the attempt's send gets a retry time 1, 2, 4 or 8
-- minutes later for the first four such failures at its target, and none
-- after the fifth.
-- name: RecordNodeMistUnchanged :execrows
UPDATE foghorn.node_mist_sends
SET unchanged_count = unchanged_count + 1,
    next_retry_at = NOW() + make_interval(mins => CASE
        WHEN unchanged_count >= 4 THEN 0
        ELSE power(2, unchanged_count)::int
    END)
WHERE node_id = sqlc.arg(node_id)
  AND attempt_id = sqlc.arg(attempt_id)::text
  AND next_retry_at IS NULL;

-- Whether Foghorn may send Mist to the node again by itself after the named
-- failed attempt: it proved it changed nothing, it is one of the first four
-- such failures at its target, and its retry time has come.
-- name: NodeMistRetryDue :one
SELECT EXISTS (
    SELECT 1 FROM foghorn.node_mist_sends
    WHERE node_id = sqlc.arg(node_id)
      AND attempt_id = sqlc.arg(attempt_id)::text
      AND unchanged_count BETWEEN 1 AND 4
      AND next_retry_at <= NOW()
)::boolean AS due;

-- name: ListNodeMistSends :many
SELECT package, mist_version, target_release, COALESCE(attempt_id, '')::text AS attempt_id,
       first_sent_at, last_sent_at, unchanged_count, next_retry_at
FROM foghorn.node_mist_sends
WHERE node_id = sqlc.arg(node_id)
ORDER BY last_sent_at DESC;

-- Saves a delivered update result before it is acknowledged. A resend of the
-- same outbox row keeps the first save, whose outcome was decided before the
-- state it matched was changed. A saved result marks the older results of the
-- node's attempt superseded; a NULL attempt is one attempt per node.
-- name: RecordNodeUpdateResult :exec
WITH saved AS (
    INSERT INTO foghorn.node_update_results
        (node_id, delivery_id, attempt_id, target_release, components, outcome, replica_id)
    VALUES (
        sqlc.arg(node_id),
        NULLIF(sqlc.arg(delivery_id)::text, ''),
        NULLIF(sqlc.arg(attempt_id)::text, ''),
        sqlc.arg(target_release),
        sqlc.arg(components)::text::jsonb,
        sqlc.arg(outcome),
        sqlc.arg(replica_id)
    )
    ON CONFLICT (node_id, delivery_id) DO NOTHING
    RETURNING id, node_id, attempt_id, received_at
)
UPDATE foghorn.node_update_results older
SET superseded = true
FROM saved
WHERE older.node_id = saved.node_id
  AND older.attempt_id IS NOT DISTINCT FROM saved.attempt_id
  AND NOT older.superseded
  AND (older.received_at < saved.received_at OR (older.received_at = saved.received_at AND older.id < saved.id));

-- name: ListNodeUpdateResults :many
SELECT COALESCE(delivery_id, '')::text AS delivery_id,
       COALESCE(attempt_id, '')::text AS attempt_id,
       target_release,
       components::text AS components,
       outcome,
       replica_id,
       received_at
FROM foghorn.node_update_results
WHERE node_id = sqlc.arg(node_id)
ORDER BY received_at DESC
LIMIT sqlc.arg(row_limit);

-- Every update that was sent and has not ended, whatever its node or target.
-- name: ListOpenNodeUpdates :many
SELECT node_id,
       COALESCE(target_release, '')::text AS target_release,
       phase,
       deadline,
       updated_at,
       COALESCE(expected_components::text, '{}')::text AS expected_components,
       COALESCE(attempt_id, '')::text AS attempt_id,
       attempt_includes_mist,
       COALESCE(cluster_id, '')::text AS cluster_id,
       row_version
FROM foghorn.node_update_state
WHERE phase IN ('updating', 'updating_restore', 'warming', 'warming_restore')
ORDER BY node_id;

-- name: ListNodeUpdateStatuses :many
SELECT node_id,
       COALESCE(target_release, '')::text AS target_release,
       phase,
       COALESCE(last_error, '')::text AS last_error,
       deadline,
       updated_at,
       COALESCE(attempt_id, '')::text AS attempt_id,
       attempt_includes_mist,
       row_version
FROM foghorn.node_update_state
WHERE node_id = ANY(sqlc.arg(node_ids)::text[]);

-- The newest saved update result of each node.
-- name: ListLatestNodeUpdateResults :many
SELECT DISTINCT ON (node_id)
       node_id,
       COALESCE(attempt_id, '')::text AS attempt_id,
       outcome,
       received_at,
       components::text AS components
FROM foghorn.node_update_results
WHERE node_id = ANY(sqlc.arg(node_ids)::text[])
ORDER BY node_id, received_at DESC, id DESC;

-- The newest Mist package sent to each node.
-- name: ListLatestNodeMistSends :many
SELECT DISTINCT ON (node_id)
       node_id,
       package,
       mist_version,
       last_sent_at
FROM foghorn.node_mist_sends
WHERE node_id = ANY(sqlc.arg(node_ids)::text[])
ORDER BY node_id, last_sent_at DESC;

-- name: ListComponentVersionsForNodes :many
SELECT node_id, component, COALESCE(current_version, '')::text AS current_version
FROM foghorn.node_components
WHERE node_id = ANY(sqlc.arg(node_ids)::text[])
ORDER BY node_id, component;
