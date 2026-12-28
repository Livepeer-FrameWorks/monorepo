-- name: ListTenantErasureClusters :many
-- Clusters of the tenant that still run or that other tenants can use. A
-- platform-official cluster never goes away with its owner.
SELECT cluster_id, other_tenants
FROM (
  SELECT c.cluster_id::text AS cluster_id,
    (COALESCE(c.is_active, false) OR COALESCE(c.is_platform_official, false) OR COALESCE(c.is_default_cluster, false))::boolean AS in_use,
    (SELECT COUNT(*) FROM quartermaster.tenant_cluster_access a
     WHERE a.cluster_id = c.cluster_id AND a.tenant_id <> sqlc.arg(tenant_id)::uuid AND a.is_active = true
       AND (a.expires_at IS NULL OR a.expires_at > NOW()))::bigint AS other_tenants
  FROM quartermaster.infrastructure_clusters c
  WHERE c.owner_tenant_id = sqlc.arg(tenant_id)::uuid
) owned
WHERE in_use OR other_tenants > 0
ORDER BY cluster_id;

-- name: ListTenantErasureNodes :many
SELECT n.node_id::text AS node_id, n.cluster_id::text AS cluster_id
FROM quartermaster.infrastructure_nodes n
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
WHERE c.owner_tenant_id = sqlc.arg(tenant_id)::uuid
  AND COALESCE(n.status, '') NOT IN ('retired', 'evicted')
ORDER BY n.cluster_id, n.node_id;

-- name: ListClusterCertificateAddresses :many
-- Which of the addresses a certificate of a cluster of another owner was
-- requested with.
SELECT DISTINCT lower(btrim(bundle.email))::text AS address
FROM quartermaster.tls_bundles bundle
JOIN quartermaster.infrastructure_clusters cluster ON cluster.cluster_id = bundle.cluster_id
WHERE cluster.owner_tenant_id IS DISTINCT FROM sqlc.arg(tenant_id)::text::uuid AND lower(btrim(bundle.email)) = ANY(sqlc.arg(addresses)::text[])
ORDER BY address;
