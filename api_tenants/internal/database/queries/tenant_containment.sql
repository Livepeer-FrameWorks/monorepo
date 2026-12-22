-- name: GetContainmentTenant :one
SELECT t.name::text AS name,
  EXISTS (SELECT 1 FROM quartermaster.bootstrap_tenant_aliases a
          WHERE a.alias = 'frameworks' AND a.tenant_id = t.id)::boolean AS is_system
FROM quartermaster.tenants t
WHERE t.id = sqlc.arg(tenant_id)::uuid;

-- name: ListContainmentClusters :many
SELECT c.cluster_id::text AS cluster_id, c.cluster_name::text AS cluster_name,
  COALESCE(c.cluster_class, '')::text AS cluster_class, COALESCE(c.deployment_model, '')::text AS deployment_model,
  COALESCE(c.is_active, false)::boolean AS is_active,
  (SELECT COUNT(*) FROM quartermaster.tenant_cluster_access a
   WHERE a.cluster_id = c.cluster_id AND a.tenant_id <> sqlc.arg(tenant_id)::uuid AND a.is_active = true
     AND (a.expires_at IS NULL OR a.expires_at > NOW()))::bigint AS other_tenants
FROM quartermaster.infrastructure_clusters c
WHERE c.owner_tenant_id = sqlc.arg(tenant_id)::uuid
  AND NOT COALESCE(c.is_platform_official, false) AND NOT COALESCE(c.is_default_cluster, false)
  AND COALESCE(c.cluster_class, '') <> 'platform_official'
ORDER BY c.cluster_id;

-- name: ListContainmentNodes :many
-- Only nodes the tenant runs itself: the platform runs those of a hosted cluster.
SELECT n.node_id::text AS node_id, n.node_name::text AS node_name, n.cluster_id::text AS cluster_id,
  n.node_type::text AS node_type, COALESCE(n.status, '')::text AS status, n.last_heartbeat,
  COALESCE(c.is_active, false)::boolean AS cluster_active
FROM quartermaster.infrastructure_nodes n
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
WHERE c.owner_tenant_id = sqlc.arg(tenant_id)::uuid AND c.deployment_model = 'self-hosted'
  AND NOT COALESCE(c.is_platform_official, false) AND NOT COALESCE(c.is_default_cluster, false)
  AND COALESCE(c.cluster_class, '') <> 'platform_official'
ORDER BY n.cluster_id, n.node_id;

-- name: ListContainmentEnrollmentTokens :many
-- Tokens that can still enroll, issued to the tenant or for a cluster it owns.
-- Each side of the union reads through its own index; an OR across the join
-- would read every token.
SELECT t.id::text AS id, t.name::text AS name, t.token_prefix::text AS token_prefix, t.kind::text AS kind,
  COALESCE(t.cluster_id, '')::text AS cluster_id, t.usage_limit, t.usage_count, t.expires_at
FROM (
    SELECT issued.id, issued.name, issued.token_prefix, issued.kind, issued.cluster_id,
      issued.usage_limit, issued.usage_count, issued.used_at, issued.expires_at
    FROM quartermaster.bootstrap_tokens issued
    WHERE issued.tenant_id = sqlc.arg(tenant_id)::uuid
    UNION
    SELECT hosted.id, hosted.name, hosted.token_prefix, hosted.kind, hosted.cluster_id,
      hosted.usage_limit, hosted.usage_count, hosted.used_at, hosted.expires_at
    FROM quartermaster.infrastructure_clusters c
    JOIN quartermaster.bootstrap_tokens hosted ON hosted.cluster_id = c.cluster_id
    WHERE c.owner_tenant_id = sqlc.arg(tenant_id)::uuid AND NOT COALESCE(c.is_platform_official, false)
      AND NOT COALESCE(c.is_default_cluster, false) AND COALESCE(c.cluster_class, '') <> 'platform_official'
) t
WHERE t.expires_at > NOW()
  AND ((t.usage_limit IS NULL AND t.used_at IS NULL) OR t.usage_count < t.usage_limit)
ORDER BY t.id;

-- name: ListContainmentInvites :many
SELECT i.id::text AS id, i.cluster_id::text AS cluster_id, COALESCE(c.owner_tenant_id::text, '')::text AS owner_tenant_id,
  i.invited_tenant_id::text AS invited_tenant_id, i.expires_at
FROM (
    SELECT received.id, received.cluster_id, received.invited_tenant_id, received.status, received.expires_at
    FROM quartermaster.cluster_invites received
    WHERE received.invited_tenant_id = sqlc.arg(tenant_id)::uuid
    UNION
    SELECT issued.id, issued.cluster_id, issued.invited_tenant_id, issued.status, issued.expires_at
    FROM quartermaster.infrastructure_clusters owned
    JOIN quartermaster.cluster_invites issued ON issued.cluster_id = owned.cluster_id
    WHERE owned.owner_tenant_id = sqlc.arg(tenant_id)::uuid
) i
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = i.cluster_id
WHERE i.status = 'pending' AND (i.expires_at IS NULL OR i.expires_at > NOW())
ORDER BY i.id;

-- name: ListContainmentAccess :many
SELECT a.cluster_id::text AS cluster_id, a.tenant_id::text AS tenant_id, a.access_source::text AS access_source,
  COALESCE(a.subscription_status, '')::text AS subscription_status, COALESCE(a.is_active, false)::boolean AS is_active,
  (COALESCE(c.is_platform_official, false) OR COALESCE(c.is_default_cluster, false)
   OR COALESCE(c.cluster_class, '') = 'platform_official')::boolean AS platform_owned
FROM (
    SELECT held.cluster_id, held.tenant_id, held.access_source, held.subscription_status, held.is_active
    FROM quartermaster.tenant_cluster_access held
    WHERE held.tenant_id = sqlc.arg(tenant_id)::uuid
    UNION
    SELECT granted.cluster_id, granted.tenant_id, granted.access_source, granted.subscription_status, granted.is_active
    FROM quartermaster.infrastructure_clusters owned
    JOIN quartermaster.tenant_cluster_access granted ON granted.cluster_id = owned.cluster_id
    WHERE owned.owner_tenant_id = sqlc.arg(tenant_id)::uuid
) a
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = a.cluster_id
WHERE (a.is_active = true OR a.subscription_status = 'pending_approval')
ORDER BY a.cluster_id, a.tenant_id
LIMIT sqlc.arg(row_limit)::integer;

-- name: LockContainmentCluster :one
SELECT COALESCE(c.is_active, false)::boolean AS is_active,
  (COALESCE(c.is_platform_official, false) OR COALESCE(c.is_default_cluster, false)
   OR COALESCE(c.cluster_class, '') = 'platform_official')::boolean AS platform_owned
FROM quartermaster.infrastructure_clusters c
WHERE c.cluster_id = sqlc.arg(cluster_id)::text AND c.owner_tenant_id = sqlc.arg(tenant_id)::uuid
FOR UPDATE;

-- name: LockContainmentNode :one
SELECT n.node_id::text AS node_id, n.cluster_id::text AS cluster_id, COALESCE(n.status, '')::text AS status,
  (COALESCE(c.deployment_model, '') <> 'self-hosted' OR COALESCE(c.is_platform_official, false)
   OR COALESCE(c.is_default_cluster, false) OR COALESCE(c.cluster_class, '') = 'platform_official')::boolean AS platform_run
FROM quartermaster.infrastructure_nodes n
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
WHERE n.node_id = sqlc.arg(node_id)::text AND c.owner_tenant_id = sqlc.arg(tenant_id)::uuid
FOR SHARE OF c;

-- name: LockContainmentEnrollmentToken :one
-- The metadata outlives the token row in the audit entry, without its hash.
SELECT (to_jsonb(t) - 'token_hash')::text AS metadata
FROM quartermaster.bootstrap_tokens t
LEFT JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = t.cluster_id
WHERE t.id = sqlc.arg(token_id)::uuid
  AND (t.tenant_id = sqlc.arg(tenant_id)::uuid
       OR (c.owner_tenant_id = sqlc.arg(tenant_id)::uuid AND NOT COALESCE(c.is_platform_official, false)
           AND NOT COALESCE(c.is_default_cluster, false) AND COALESCE(c.cluster_class, '') <> 'platform_official'))
FOR UPDATE OF t;

-- name: LockContainmentInvite :one
SELECT i.cluster_id::text AS cluster_id, COALESCE(c.owner_tenant_id::text, '')::text AS owner_tenant_id,
  COALESCE(i.status, '')::text AS status
FROM quartermaster.cluster_invites i
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = i.cluster_id
WHERE i.id = sqlc.arg(invite_id)::uuid
  AND (i.invited_tenant_id = sqlc.arg(tenant_id)::uuid OR c.owner_tenant_id = sqlc.arg(tenant_id)::uuid)
FOR UPDATE OF i;

-- name: RecordOperatorTenantAudit :exec
INSERT INTO quartermaster.operator_tenant_audit (tenant_id, actor_user_id, target_id, action, reason, detail)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(actor_user_id)::text, sqlc.arg(target_id)::text,
        sqlc.arg(action)::text, sqlc.arg(reason)::text, sqlc.arg(detail)::text::jsonb);

-- name: OperatorTenantAuditExists :one
SELECT EXISTS (
  SELECT 1 FROM quartermaster.operator_tenant_audit
  WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND target_id = sqlc.arg(target_id)::text AND action = sqlc.arg(action)::text
)::boolean;

-- name: ListOperatorTenantAudit :many
SELECT id::text AS id, actor_user_id, target_id, action, reason, created_at
FROM quartermaster.operator_tenant_audit
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY created_at DESC, id DESC
LIMIT 100;
