-- name: ListBootstrapTLSBundles :many
SELECT bundle_id,
       cluster_id,
       COALESCE(domains::text, '[]')::text AS domains,
       issuer,
       email
FROM quartermaster.tls_bundles
WHERE bundle_id = ANY(sqlc.arg(bundle_ids)::text[]);

-- name: InsertBootstrapTLSBundles :exec
INSERT INTO quartermaster.tls_bundles (
    bundle_id, cluster_id, domains, issuer, email, updated_at
)
SELECT input.bundle_id, input.cluster_id, input.domains::jsonb, input.issuer, input.email, NOW()
FROM (SELECT unnest(sqlc.arg(bundle_ids)::text[]) AS bundle_id,
             unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
             unnest(sqlc.arg(domains)::text[]) AS domains,
             unnest(sqlc.arg(issuers)::text[]) AS issuer,
             unnest(sqlc.arg(emails)::text[]) AS email) AS input;

-- name: UpdateBootstrapTLSBundles :exec
UPDATE quartermaster.tls_bundles AS bundles
SET domains = input.domains::jsonb,
    issuer = input.issuer,
    email = input.email,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(bundle_ids)::text[]) AS bundle_id,
             unnest(sqlc.arg(domains)::text[]) AS domains,
             unnest(sqlc.arg(issuers)::text[]) AS issuer,
             unnest(sqlc.arg(emails)::text[]) AS email) AS input
WHERE bundles.bundle_id = input.bundle_id;

-- name: ListBootstrapIngressSites :many
SELECT site_id,
       cluster_id,
       node_id,
       COALESCE(domains::text, '[]')::text AS domains,
       tls_bundle_id,
       kind,
       upstream
FROM quartermaster.ingress_sites
WHERE site_id = ANY(sqlc.arg(site_ids)::text[]);

-- name: InsertBootstrapIngressSites :exec
INSERT INTO quartermaster.ingress_sites (
    site_id, cluster_id, node_id, domains, tls_bundle_id, kind, upstream, updated_at
)
SELECT input.site_id, input.cluster_id, input.node_id, input.domains::jsonb,
       input.tls_bundle_id, input.kind, input.upstream, NOW()
FROM (SELECT unnest(sqlc.arg(site_ids)::text[]) AS site_id,
             unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(domains)::text[]) AS domains,
             unnest(sqlc.arg(tls_bundle_ids)::text[]) AS tls_bundle_id,
             unnest(sqlc.arg(kinds)::text[]) AS kind,
             unnest(sqlc.arg(upstreams)::text[]) AS upstream) AS input;

-- name: UpdateBootstrapIngressSites :exec
UPDATE quartermaster.ingress_sites AS sites
SET domains = input.domains::jsonb,
    tls_bundle_id = input.tls_bundle_id,
    kind = input.kind,
    upstream = input.upstream,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(site_ids)::text[]) AS site_id,
             unnest(sqlc.arg(domains)::text[]) AS domains,
             unnest(sqlc.arg(tls_bundle_ids)::text[]) AS tls_bundle_id,
             unnest(sqlc.arg(kinds)::text[]) AS kind,
             unnest(sqlc.arg(upstreams)::text[]) AS upstream) AS input
WHERE sites.site_id = input.site_id;

-- name: GetUndeclaredPrivateClusterBaseURL :one
SELECT COALESCE(c.base_url, '')::text AS base_url
FROM quartermaster.infrastructure_clusters c
WHERE c.cluster_id = sqlc.arg(cluster_id)::text
  AND c.is_active = true
  AND c.cluster_class IN ('tenant_private', 'third_party_marketplace')
  AND NOT EXISTS (
      SELECT 1 FROM quartermaster.tls_bundles b WHERE b.cluster_id = c.cluster_id
  );

-- name: DeclareClusterTLSBundle :exec
INSERT INTO quartermaster.tls_bundles (bundle_id, cluster_id, domains, issuer, email, updated_at)
VALUES (sqlc.arg(bundle_id)::text, sqlc.arg(cluster_id)::text, sqlc.arg(domains)::text::jsonb, 'navigator', '', NOW())
ON CONFLICT (bundle_id) DO NOTHING;
