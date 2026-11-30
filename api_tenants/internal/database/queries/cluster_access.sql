-- name: GetClusterOfficialState :one
SELECT is_platform_official, is_active
FROM quartermaster.infrastructure_clusters
WHERE cluster_id = sqlc.arg(cluster_id);

-- name: BootstrapTenantClusterAccess :exec
INSERT INTO quartermaster.tenant_cluster_access
    (tenant_id, cluster_id, access_level, access_source, subscription_status, resource_limits,
     is_active, granted_at, created_at, updated_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(cluster_id), 'shared', 'platform_tier', 'active',
        COALESCE(sqlc.narg(resource_limits)::text::jsonb, '{}'::jsonb), true, NOW(), NOW(), NOW())
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    subscription_status = 'active',
    is_active = true,
    access_source = 'platform_tier',
    resource_limits = COALESCE(NULLIF(quartermaster.tenant_cluster_access.resource_limits, '{}'::jsonb), EXCLUDED.resource_limits),
    updated_at = NOW();

-- name: LockTenantClusterAccessKey :exec
-- Serializes the writers that grant a tenant access to a cluster, so each one
-- reads the access state the previous one committed, including when no row
-- exists yet for FOR UPDATE to lock.
SELECT pg_advisory_xact_lock(hashtextextended('tenant_cluster_access:' || sqlc.arg(tenant_id)::text || ':' || sqlc.arg(cluster_id)::text, 0));

-- name: LockTenantClusterAccessActive :one
-- Locks the tenant's access row for the cluster and reports whether it grants
-- access: active, subscribed, and unexpired.
SELECT COALESCE(is_active AND subscription_status = 'active'
                AND (expires_at IS NULL OR expires_at > NOW()), false)::boolean AS active
FROM quartermaster.tenant_cluster_access
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND cluster_id = sqlc.arg(cluster_id)::text
FOR UPDATE;

-- name: DeactivateTenantClusterAccess :execrows
UPDATE quartermaster.tenant_cluster_access
SET is_active = false, subscription_status = 'suspended', updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND cluster_id = sqlc.arg(cluster_id)
  AND is_active = true;

-- name: GetClusterAccessMaterializationPolicy :one
SELECT COALESCE(owner_tenant_id::text, '')::text AS owner_tenant_id,
       COALESCE(cluster_class, '')::text AS cluster_class,
       is_platform_official,
       is_active
FROM quartermaster.infrastructure_clusters
WHERE cluster_id = sqlc.arg(cluster_id)::text;

-- name: MaterializeTenantClusterAccess :many
-- Returns the access row's ID when the insert or update applied, and no row
-- when the conflict guard kept the existing access.
INSERT INTO quartermaster.tenant_cluster_access (
    tenant_id, cluster_id, access_level, access_source, subscription_status,
    is_active, granted_at, requested_at, created_at, updated_at
) VALUES (
    sqlc.arg(tenant_id)::uuid, sqlc.arg(cluster_id)::text, 'subscriber',
    sqlc.arg(access_source)::text, sqlc.arg(subscription_status)::text,
    sqlc.arg(subscription_status)::text = 'active',
    CASE WHEN sqlc.arg(subscription_status)::text = 'active' THEN NOW() ELSE NULL END,
    CASE WHEN sqlc.arg(subscription_status)::text = 'pending_approval' THEN NOW() ELSE NULL END,
    NOW(), NOW()
)
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    access_level = 'subscriber',
    access_source = EXCLUDED.access_source,
    subscription_status = EXCLUDED.subscription_status,
    is_active = EXCLUDED.is_active,
    granted_at = CASE WHEN EXCLUDED.is_active THEN NOW() ELSE quartermaster.tenant_cluster_access.granted_at END,
    requested_at = CASE
        WHEN EXCLUDED.subscription_status = 'pending_approval'
             AND quartermaster.tenant_cluster_access.subscription_status = 'pending_approval'
            THEN COALESCE(quartermaster.tenant_cluster_access.requested_at, NOW())
        WHEN EXCLUDED.subscription_status = 'pending_approval' THEN NOW()
        ELSE quartermaster.tenant_cluster_access.requested_at
    END,
    approved_at = NULL,
    approved_by = NULL,
    rejection_reason = NULL,
    expires_at = CASE WHEN EXCLUDED.is_active THEN NULL ELSE quartermaster.tenant_cluster_access.expires_at END,
    updated_at = NOW()
WHERE EXCLUDED.access_source = 'owner'
   OR (
       NOT (EXCLUDED.subscription_status = 'pending_approval'
            AND quartermaster.tenant_cluster_access.is_active = true
            AND quartermaster.tenant_cluster_access.subscription_status = 'active'
            AND (quartermaster.tenant_cluster_access.expires_at IS NULL
                 OR quartermaster.tenant_cluster_access.expires_at > NOW()))
       AND (
           quartermaster.tenant_cluster_access.access_source NOT IN ('operator_override', 'private_invite', 'owner')
           OR quartermaster.tenant_cluster_access.is_active = false
           OR quartermaster.tenant_cluster_access.subscription_status <> 'active'
           OR (quartermaster.tenant_cluster_access.expires_at IS NOT NULL
               AND quartermaster.tenant_cluster_access.expires_at <= NOW())
       )
   )
RETURNING id::text;

-- name: RevokeMaterializedTenantClusterAccess :execrows
UPDATE quartermaster.tenant_cluster_access
SET is_active = false,
    subscription_status = 'suspended',
    updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND cluster_id = sqlc.arg(cluster_id)::text
  AND access_source = sqlc.arg(access_source)::text
  AND (is_active = true OR subscription_status = 'active');

-- name: ListTenantClusterAccessRows :many
SELECT tca.cluster_id, tca.is_active, tca.subscription_status,
       COALESCE(ic.is_platform_official, false)::boolean AS is_platform_official
FROM quartermaster.tenant_cluster_access tca
LEFT JOIN quartermaster.infrastructure_clusters ic ON ic.cluster_id = tca.cluster_id
WHERE tca.tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListTenantEntitledClusterIDs :many
SELECT cluster_id
FROM quartermaster.tenant_cluster_access
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND is_active = TRUE
  AND subscription_status = 'active'
  AND access_source <> 'unknown'
  AND (expires_at IS NULL OR expires_at > NOW())
ORDER BY cluster_id;

-- name: ListTenantEffectiveAccess :many
SELECT ic.cluster_id,
       ic.cluster_name,
       ic.cluster_type,
       ic.base_url,
       COALESCE(ic.deployment_model, '')::text AS deployment_model,
       COALESCE(ic.owner_tenant_id::text, '')::text AS owner_tenant_id,
       COALESCE(ic.cluster_class, '')::text AS cluster_class,
       COALESCE(ic.health_status, '')::text AS health_status,
	   COALESCE(NULLIF(ic.control_cell_id, ''), NULLIF(ic.cell_id, ''), ic.cluster_id)::text AS control_cell_id,
	   ic.eligible_serving_cell_ids,
       COALESCE(tca.access_level, '')::text AS access_level,
       COALESCE(tca.access_source, 'unknown')::text AS access_source,
       tca.is_active AS access_active,
       tca.subscription_status,
       tca.expires_at AS access_expires_at,
       tca.resource_limits::text AS resource_limits,
       -- A platform-official cluster with a customer class contradicts itself, and
       -- signed grants do not carry is_platform_official, so it allows none here.
       (ic.allow_private_pull_sources AND NOT (COALESCE(ic.is_platform_official, false)
           AND COALESCE(ic.cluster_class, '') NOT IN ('', 'platform_official')))::boolean AS allow_private_pull_sources,
       ic.media_consent_revision, ic.media_allow_ingest, ic.media_allow_serve, ic.media_allow_external_source,
       COALESCE(ic.region_id, '')::text AS region_id
FROM quartermaster.tenant_cluster_access tca
JOIN quartermaster.infrastructure_clusters ic ON ic.cluster_id = tca.cluster_id
WHERE tca.tenant_id = sqlc.arg(tenant_id)::uuid
  AND tca.is_active = true
  AND tca.subscription_status = 'active'
  AND tca.access_source <> 'unknown'
  AND (tca.expires_at IS NULL OR tca.expires_at > NOW())
  AND ic.is_active = true
ORDER BY ic.cluster_id;

-- name: GetTenantPrimaryClusterClass :one
SELECT c.cluster_class
FROM quartermaster.tenants t
LEFT JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = t.primary_cluster_id
WHERE t.id = sqlc.arg(tenant_id)::uuid;

-- name: ListRunningServiceClusterAssignments :many
SELECT DISTINCT sca.cluster_id
FROM quartermaster.service_cluster_assignments sca
JOIN quartermaster.service_instances si ON si.id = sca.service_instance_id
JOIN quartermaster.services svc ON svc.service_id = si.service_id
WHERE si.instance_id = sqlc.arg(instance_id)
  AND svc.type = sqlc.arg(service_type)
  AND si.status = 'running'
  AND sca.is_active = true;

-- name: GetClusterDeploymentModel :one
SELECT deployment_model
FROM quartermaster.infrastructure_clusters
WHERE cluster_id = sqlc.arg(cluster_id);

-- name: SubscribeTenantToCluster :exec
INSERT INTO quartermaster.tenant_cluster_access
    (tenant_id, cluster_id, access_level, is_active, created_at, updated_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(cluster_id), 'subscriber', true, NOW(), NOW())
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    is_active = true,
    updated_at = NOW();

-- name: UnsubscribeTenantFromCluster :execrows
UPDATE quartermaster.tenant_cluster_access
SET is_active = false, updated_at = NOW()
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND cluster_id = sqlc.arg(cluster_id)
  AND is_active = true;

-- name: GrantTenantClusterAccess :exec
INSERT INTO quartermaster.tenant_cluster_access
    (tenant_id, cluster_id, access_level, access_source, resource_limits,
     subscription_status, is_active, expires_at, created_at, updated_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(cluster_id), sqlc.arg(access_level),
        'operator_override', COALESCE(sqlc.narg(resource_limits)::text::jsonb, '{}'::jsonb),
        'active', true, sqlc.narg(expires_at)::timestamptz, NOW(), NOW())
ON CONFLICT (tenant_id, cluster_id) DO UPDATE SET
    access_level = EXCLUDED.access_level,
    access_source = 'operator_override',
    resource_limits = EXCLUDED.resource_limits,
    subscription_status = 'active',
    is_active = true,
    expires_at = EXCLUDED.expires_at,
    updated_at = NOW();

-- name: GetVisibleClusterGatewayPresence :one
-- Returns the cluster's owner and whether it runs a Livepeer gateway when the
-- cluster is visible to the caller: any_tenant is set, or tenant_id owns the
-- cluster or holds active, subscribed, unexpired access of known provenance
-- to it. No row
-- otherwise, so a missing cluster and an invisible one answer alike.
-- A gateway counts when it is registered in the cluster or actively assigned
-- to it: gateways usually run on regional hosts and serve media clusters only
-- through service_cluster_assignments. Each branch starts from the cluster's
-- own index, so neither scans every service instance.
SELECT c.owner_tenant_id,
       (
           EXISTS (
               SELECT 1
               FROM quartermaster.service_instances si
               WHERE si.cluster_id = c.cluster_id
                 AND (si.service_id = 'livepeer-gateway' OR si.service_id LIKE 'livepeer-gateway-%')
           )
           OR EXISTS (
               SELECT 1
               FROM quartermaster.service_cluster_assignments sca
               JOIN quartermaster.service_instances si ON si.id = sca.service_instance_id
               WHERE sca.cluster_id = c.cluster_id
                 AND sca.is_active = TRUE
                 AND (si.service_id = 'livepeer-gateway' OR si.service_id LIKE 'livepeer-gateway-%')
           )
       )::boolean AS has_livepeer_gateway
FROM quartermaster.infrastructure_clusters c
WHERE c.cluster_id = sqlc.arg(cluster_id)::text
  AND (
      sqlc.arg(any_tenant)::boolean
      OR c.owner_tenant_id = sqlc.narg(tenant_id)::uuid
      OR EXISTS (
          SELECT 1
          FROM quartermaster.tenant_cluster_access tca
          WHERE tca.tenant_id = sqlc.narg(tenant_id)::uuid
            AND tca.cluster_id = c.cluster_id
            AND tca.is_active = TRUE
            AND tca.subscription_status = 'active'
            AND tca.access_source <> 'unknown'
            AND (tca.expires_at IS NULL OR tca.expires_at > NOW())
      )
  );

-- name: GetTenantClusterAccessState :one
SELECT jsonb_build_object(
    'access_level', access_level,
    'access_source', access_source,
    'subscription_status', subscription_status,
    'is_active', is_active,
    'expires_at', expires_at,
    'resource_limits', resource_limits
)::text AS state
FROM quartermaster.tenant_cluster_access
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND cluster_id = sqlc.arg(cluster_id)::text;
