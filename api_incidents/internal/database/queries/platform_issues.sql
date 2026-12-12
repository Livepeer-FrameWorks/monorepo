-- name: GetPlatformIssue :one
SELECT * FROM lookout.platform_issues
WHERE tenant_id = $1 AND id = $2;

-- name: LockPlatformIssue :one
SELECT * FROM lookout.platform_issues
WHERE tenant_id = $1 AND id = $2 FOR UPDATE;

-- name: ListPlatformIssues :many
SELECT * FROM lookout.platform_issues
WHERE tenant_id = $1 AND (sqlc.narg(before_id)::uuid IS NULL OR id < sqlc.narg(before_id)::uuid)
ORDER BY id DESC LIMIT 51;

-- name: CreatePlatformIssue :one
INSERT INTO lookout.platform_issues (
    tenant_id, id, public_id, version, draft, linked_incident_ids, owner_id, internal_reference
) VALUES ($1, $2, $3, 1, $4, $5, $6, $7)
RETURNING *;

-- name: UpdatePlatformIssue :one
UPDATE lookout.platform_issues
SET version = version + 1, draft = $3, linked_incident_ids = $4, owner_id = $5, internal_reference = $6
WHERE tenant_id = $1 AND id = $2 RETURNING *;

-- name: SetPlatformIssuePublication :one
UPDATE lookout.platform_issues
SET published_revision = published_revision + 1, published_status = $3, published_at = clock_timestamp(), withdrawn = $4
WHERE tenant_id = $1 AND id = $2 RETURNING *;

-- name: BumpPlatformIssueVersion :one
UPDATE lookout.platform_issues
SET version = version + 1
WHERE tenant_id = $1 AND id = $2 RETURNING *;

-- name: ReservePlatformIssueOperation :execrows
INSERT INTO lookout.platform_issue_operations (tenant_id, request_id, issue_id, actor_id, action, fingerprint)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, request_id) DO NOTHING;

-- name: GetPlatformIssueOperation :one
SELECT * FROM lookout.platform_issue_operations
WHERE tenant_id = $1 AND request_id = $2;

-- name: IsVerifiedPlatformIssueEvidence :one
SELECT EXISTS (
    SELECT 1 FROM lookout.incidents i
    LEFT JOIN lookout.cluster_scopes c ON c.cluster_id = i.cluster_id
    WHERE i.id = $1 AND i.tenant_id IS NULL AND i.scope = 'platform'
      AND (i.cluster_id = '' OR (c.verified AND c.tenant_id IS NULL AND c.scope = 'platform'))
)::boolean;

-- name: CreatePlatformIssueUpdate :exec
INSERT INTO lookout.platform_issue_updates (
    tenant_id, issue_id, revision, content, published_at, withdrawal, webhook_id, delivery_state
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListPlatformIssueDeliveries :many
SELECT p.issue_id, p.revision, p.delivery_state, p.last_error
FROM lookout.platform_issue_updates p
JOIN lookout.platform_issues i ON i.tenant_id = p.tenant_id AND i.id = p.issue_id
WHERE p.tenant_id = $1 AND p.issue_id = ANY(sqlc.arg(issue_ids)::uuid[])
  AND (p.delivery_state IN ('queued', 'sending', 'failed', 'uncertain') OR p.revision = i.published_revision)
ORDER BY p.issue_id, p.revision;

-- name: ListPublishedPlatformIssueUpdates :many
WITH selected AS (
    SELECT i.id, i.public_id, i.published_revision, i.published_at
    FROM lookout.platform_issues i
    WHERE i.tenant_id = sqlc.arg(tenant_id) AND NOT i.withdrawn AND i.published_revision > 0 AND i.published_status <> 'resolved'
    UNION ALL
    (SELECT i.id, i.public_id, i.published_revision, i.published_at
     FROM lookout.platform_issues i
     WHERE i.tenant_id = sqlc.arg(tenant_id) AND NOT i.withdrawn AND i.published_status = 'resolved'
       AND i.published_at >= clock_timestamp() - interval '90 days'
     ORDER BY i.published_at DESC, i.id LIMIT 30)
)
SELECT selected.public_id, p.revision, p.content, p.published_at
FROM selected
JOIN lookout.platform_issue_updates p ON p.tenant_id = sqlc.arg(tenant_id) AND p.issue_id = selected.id
WHERE NOT p.withdrawal AND (p.revision = 1 OR p.revision > selected.published_revision - 50)
ORDER BY selected.published_at DESC, selected.id, p.revision;

-- name: LockNextPlatformIssueDelivery :one
SELECT p.* FROM lookout.platform_issue_updates p
WHERE p.tenant_id = $1
  AND ((p.delivery_state = 'queued' AND p.next_attempt_at <= clock_timestamp())
       OR (p.delivery_state = 'sending' AND p.lease_until <= clock_timestamp()))
  AND NOT EXISTS (
      SELECT 1 FROM lookout.platform_issue_updates earlier
      WHERE earlier.tenant_id = p.tenant_id AND earlier.issue_id = p.issue_id AND earlier.revision < p.revision
        AND earlier.delivery_state IN ('queued', 'sending', 'failed', 'uncertain')
  )
ORDER BY p.next_attempt_at, p.issue_id, p.revision
LIMIT 1 FOR UPDATE OF p SKIP LOCKED;

-- name: FindPlatformIssueDiscordMessage :one
SELECT discord_message_id FROM lookout.platform_issue_updates
WHERE tenant_id = $1 AND issue_id = $2 AND revision < $3 AND webhook_id = $4
  AND delivery_state = 'published' AND discord_message_id <> ''
ORDER BY revision DESC LIMIT 1;

-- name: ClaimPlatformIssueDelivery :one
UPDATE lookout.platform_issue_updates
SET delivery_state = 'sending', attempts = attempts + 1, lease_token = $4,
    lease_until = clock_timestamp() + interval '30 seconds', discord_message_id = $5
WHERE tenant_id = $1 AND issue_id = $2 AND revision = $3 RETURNING *;

-- name: SettlePlatformIssueDelivery :execrows
UPDATE lookout.platform_issue_updates
SET delivery_state = $5, discord_message_id = $6, last_error = $7, next_attempt_at = $8,
    lease_token = '', lease_until = NULL
WHERE tenant_id = $1 AND issue_id = $2 AND revision = $3
  AND lease_token = $4 AND delivery_state = 'sending';

-- name: LockPlatformIssueDelivery :one
SELECT * FROM lookout.platform_issue_updates
WHERE tenant_id = $1 AND issue_id = $2 AND revision = $3 FOR UPDATE;

-- name: ReconcilePlatformIssueDelivery :exec
UPDATE lookout.platform_issue_updates
SET delivery_state = $4, discord_message_id = $5, webhook_id = $6,
    last_error = '', attempts = 0, next_attempt_at = clock_timestamp(), lease_token = '', lease_until = NULL
WHERE tenant_id = $1 AND issue_id = $2 AND revision = $3;

-- name: CancelUnsentPlatformIssueDeliveries :exec
UPDATE lookout.platform_issue_updates
SET delivery_state = 'disabled', last_error = ''
WHERE tenant_id = $1 AND issue_id = $2 AND delivery_state IN ('queued', 'failed');
