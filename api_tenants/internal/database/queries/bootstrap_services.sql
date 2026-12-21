-- name: GetBootstrapServiceCatalog :one
SELECT service_id
FROM quartermaster.services
WHERE service_id = $1
   OR name = $1;

-- name: UpdateBootstrapServiceCatalog :exec
WITH input AS (
    SELECT sqlc.arg(service_id)::text AS service_id,
           sqlc.arg(name)::text AS name,
           sqlc.arg(plane)::text AS plane,
           sqlc.arg(type)::text AS type,
           sqlc.arg(protocol)::text AS protocol
)
UPDATE quartermaster.services
SET name = input.name,
    plane = input.plane,
    type = input.type,
    protocol = input.protocol,
    updated_at = NOW()
FROM input
WHERE services.service_id = input.service_id
  AND (
      services.name <> input.name
      OR COALESCE(services.plane, '') <> input.plane
      OR COALESCE(services.type, '') <> input.type
      OR COALESCE(services.protocol, '') <> input.protocol
  );

-- A running service's BootstrapService may create the row between the probe
-- and this insert; the caller then converges that row with the update query.
-- name: InsertBootstrapServiceCatalog :exec
INSERT INTO quartermaster.services (
    service_id, name, plane, type, protocol, is_active, created_at, updated_at
) VALUES (
    sqlc.arg(service_id)::text,
    sqlc.arg(name)::text,
    sqlc.arg(plane)::text,
    sqlc.arg(type)::text,
    sqlc.arg(protocol)::text,
    true, NOW(), NOW()
)
ON CONFLICT (service_id) DO NOTHING;

-- The lock keeps the node's status until the reconcile's transaction has
-- written its instances.
-- name: GetBootstrapNodeAdvertiseHost :one
SELECT cluster_id,
       COALESCE(host(wireguard_ip), '')::text AS wireguard_ip,
       (COALESCE(status, '') IN ('retired', 'evicted'))::boolean AS terminal
FROM quartermaster.infrastructure_nodes
WHERE node_id = sqlc.arg(node_id)::text
FOR SHARE;

-- name: GetBootstrapServiceInstance :one
SELECT id::text AS id,
       COALESCE(advertise_host, '')::text AS advertise_host,
       COALESCE(health_endpoint_override, '')::text AS health_endpoint,
       COALESCE(metadata::text, '{}')::text AS metadata,
       registration_source, COALESCE(registry_owner, '')::text AS registry_owner, COALESCE(status, '')::text AS status
FROM quartermaster.service_instances
WHERE service_id = sqlc.arg(service_id)::text
  AND cluster_id = sqlc.arg(cluster_id)::text
  AND node_id = sqlc.arg(node_id)::text
  AND protocol = sqlc.arg(protocol)::text
  AND port = sqlc.arg(port)::integer
ORDER BY updated_at DESC NULLS LAST
LIMIT 1;

-- name: InsertBootstrapServiceInstance :exec
INSERT INTO quartermaster.service_instances (
    instance_id, cluster_id, node_id, service_id, protocol, advertise_host,
    health_endpoint_override, port, metadata, status, health_status,
    registration_source, registry_owner, created_at, updated_at
) VALUES (
    sqlc.arg(instance_id)::text,
    sqlc.arg(cluster_id)::text,
    sqlc.arg(node_id)::text,
    sqlc.arg(service_id)::text,
    sqlc.arg(protocol)::text,
    sqlc.arg(advertise_host)::text,
    sqlc.arg(health_endpoint)::text,
    sqlc.arg(port)::integer,
    sqlc.arg(metadata)::text::jsonb,
    'running', 'unknown', 'manifest', NULLIF(sqlc.arg(registry_owner)::text, ''), NOW(), NOW()
);

-- name: UpdateBootstrapServiceInstance :exec
WITH input AS (
    SELECT sqlc.arg(id)::uuid AS id,
           sqlc.arg(advertise_host)::text AS advertise_host,
           sqlc.arg(health_endpoint)::text AS health_endpoint,
           sqlc.arg(metadata)::text AS metadata
)
UPDATE quartermaster.service_instances
SET status = CASE WHEN registration_source = 'manifest' THEN 'running' ELSE status END,
    stopped_at = CASE WHEN registration_source = 'manifest' THEN NULL ELSE stopped_at END,
    advertise_host = input.advertise_host,
    health_endpoint_override = input.health_endpoint,
    metadata = input.metadata::jsonb,
    updated_at = NOW()
FROM input
WHERE service_instances.id = input.id;

-- name: LockManifestRegistryOwner :exec
SELECT pg_advisory_xact_lock(hashtextextended('manifest-registry:' || sqlc.arg(owner)::text, 0));

-- name: ClaimManifestRegistryInstance :execresult
UPDATE quartermaster.service_instances
SET registration_source='manifest', registry_owner=sqlc.arg(owner)::text, updated_at=NOW()
WHERE id=sqlc.arg(id)::text::uuid AND cluster_id=sqlc.arg(cluster_id)::text
 AND (registration_source='legacy' OR (registration_source='manifest' AND (registry_owner IS NULL OR registry_owner=sqlc.arg(owner)::text)));

-- name: AdoptLegacyManifestRegistryInstance :execresult
-- Explicit inventory evidence is required; an instance ID format proves no ownership.
UPDATE quartermaster.service_instances instance
SET registration_source='manifest', registry_owner=sqlc.arg(owner)::text, updated_at=NOW()
FROM quartermaster.services service
WHERE instance.instance_id=sqlc.arg(instance_id)::text AND instance.service_id=service.service_id
 AND service.name=sqlc.arg(service_name)::text AND instance.cluster_id=sqlc.arg(cluster_id)::text
 AND instance.node_id=sqlc.arg(node_id)::text AND instance.protocol=sqlc.arg(protocol)::text AND instance.port=sqlc.arg(port)::integer
 AND (instance.registration_source='legacy' OR (instance.registration_source='manifest' AND instance.registry_owner=sqlc.arg(owner)::text));

-- name: StopRemovedManifestRegistryInstances :many
-- Manifest inventory is cluster-scoped, not tenant resource data.
UPDATE quartermaster.service_instances
SET status='stopped', health_status='unknown', stopped_at=NOW(), updated_at=NOW()
WHERE registration_source='manifest' AND registry_owner=sqlc.arg(owner)::text
 AND cluster_id=ANY(sqlc.arg(cluster_ids)::text[]) AND status<>'stopped'
 AND NOT (id::text=ANY(sqlc.arg(desired_ids)::text[]))
RETURNING instance_id;
