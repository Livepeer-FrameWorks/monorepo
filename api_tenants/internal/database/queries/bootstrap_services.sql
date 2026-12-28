-- name: ListBootstrapServiceCatalog :many
SELECT service_id, name
FROM quartermaster.services
WHERE service_id = ANY(sqlc.arg(names)::text[])
   OR name = ANY(sqlc.arg(names)::text[]);

-- name: UpdateBootstrapServiceCatalog :exec
UPDATE quartermaster.services AS services
SET name = input.name,
    plane = input.plane,
    type = input.type,
    protocol = input.protocol,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(service_ids)::text[]) AS service_id,
             unnest(sqlc.arg(names)::text[]) AS name,
             unnest(sqlc.arg(planes)::text[]) AS plane,
             unnest(sqlc.arg(types)::text[]) AS type,
             unnest(sqlc.arg(protocols)::text[]) AS protocol) AS input
WHERE services.service_id = input.service_id
  AND (
      services.name <> input.name
      OR COALESCE(services.plane, '') <> input.plane
      OR COALESCE(services.type, '') <> input.type
      OR COALESCE(services.protocol, '') <> input.protocol
  );

-- A running service's BootstrapService may create a row between the probe and
-- this insert; the caller then converges that row with the update query.
-- name: InsertBootstrapServiceCatalog :exec
INSERT INTO quartermaster.services (
    service_id, name, plane, type, protocol, is_active, created_at, updated_at
)
SELECT input.service_id, input.name, input.plane, input.type, input.protocol, true, NOW(), NOW()
FROM (SELECT unnest(sqlc.arg(service_ids)::text[]) AS service_id,
             unnest(sqlc.arg(names)::text[]) AS name,
             unnest(sqlc.arg(planes)::text[]) AS plane,
             unnest(sqlc.arg(types)::text[]) AS type,
             unnest(sqlc.arg(protocols)::text[]) AS protocol) AS input
ORDER BY input.service_id
ON CONFLICT (service_id) DO NOTHING;

-- The lock keeps each node's status until the reconcile's transaction has
-- written its instances.
-- name: ListBootstrapNodeAdvertiseHosts :many
SELECT node_id,
       cluster_id,
       COALESCE(host(wireguard_ip), '')::text AS wireguard_ip,
       (COALESCE(status, '') IN ('retired', 'evicted'))::boolean AS terminal
FROM quartermaster.infrastructure_nodes
WHERE node_id = ANY(sqlc.arg(node_ids)::text[])
ORDER BY node_id
FOR SHARE;

-- The newest row comes first for each (service, cluster, node, protocol, port).
-- name: ListBootstrapServiceInstances :many
SELECT instances.id::text AS id,
       COALESCE(instances.service_id, '')::text AS service_id,
       instances.cluster_id,
       COALESCE(instances.node_id, '')::text AS node_id,
       COALESCE(instances.protocol, '')::text AS protocol,
       COALESCE(instances.port, 0)::integer AS port,
       COALESCE(instances.advertise_host, '')::text AS advertise_host,
       COALESCE(instances.health_endpoint_override, '')::text AS health_endpoint,
       COALESCE(instances.metadata::text, '{}')::text AS metadata,
       COALESCE(instances.registry_owner, '')::text AS registry_owner,
       COALESCE(instances.status, '')::text AS status
FROM quartermaster.service_instances AS instances
WHERE instances.node_id = ANY(sqlc.arg(node_ids)::text[])
  AND instances.service_id = ANY(sqlc.arg(service_ids)::text[])
ORDER BY instances.updated_at DESC NULLS LAST;

-- name: InsertBootstrapServiceInstances :many
INSERT INTO quartermaster.service_instances (
    instance_id, cluster_id, node_id, service_id, protocol, advertise_host,
    health_endpoint_override, port, metadata, status, health_status,
    registration_source, registry_owner, created_at, updated_at
)
SELECT input.instance_id, input.cluster_id, input.node_id, input.service_id, input.protocol,
       input.advertise_host, input.health_endpoint, input.port, input.metadata::jsonb,
       'running', 'unknown', 'manifest', NULLIF(input.registry_owner, ''), NOW(), NOW()
FROM (SELECT unnest(sqlc.arg(instance_ids)::text[]) AS instance_id,
             unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(service_ids)::text[]) AS service_id,
             unnest(sqlc.arg(protocols)::text[]) AS protocol,
             unnest(sqlc.arg(advertise_hosts)::text[]) AS advertise_host,
             unnest(sqlc.arg(health_endpoints)::text[]) AS health_endpoint,
             unnest(sqlc.arg(ports)::integer[]) AS port,
             unnest(sqlc.arg(metadata)::text[]) AS metadata,
             unnest(sqlc.arg(registry_owners)::text[]) AS registry_owner) AS input
RETURNING id::text AS id, instance_id;

-- name: UpdateBootstrapServiceInstances :exec
UPDATE quartermaster.service_instances AS instances
SET status = CASE WHEN instances.registration_source = 'manifest' THEN 'running' ELSE instances.status END,
    stopped_at = CASE WHEN instances.registration_source = 'manifest' THEN NULL ELSE instances.stopped_at END,
    advertise_host = input.advertise_host,
    health_endpoint_override = input.health_endpoint,
    metadata = input.metadata::jsonb,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(ids)::text[])::uuid AS id,
             unnest(sqlc.arg(advertise_hosts)::text[]) AS advertise_host,
             unnest(sqlc.arg(health_endpoints)::text[]) AS health_endpoint,
             unnest(sqlc.arg(metadata)::text[]) AS metadata) AS input
WHERE instances.id = input.id;

-- name: LockManifestRegistryOwner :exec
SELECT pg_advisory_xact_lock(hashtextextended('manifest-registry:' || sqlc.arg(owner)::text, 0));

-- name: ClaimManifestRegistryInstances :many
UPDATE quartermaster.service_instances AS instances
SET registration_source='manifest', registry_owner=sqlc.arg(owner)::text, updated_at=NOW()
FROM (SELECT unnest(sqlc.arg(ids)::text[])::uuid AS id,
             unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id) AS input
WHERE instances.id=input.id AND instances.cluster_id=input.cluster_id
 AND (instances.registration_source='legacy' OR (instances.registration_source='manifest' AND (instances.registry_owner IS NULL OR instances.registry_owner=sqlc.arg(owner)::text)))
RETURNING instances.id::text AS id;

-- name: AdoptLegacyManifestRegistryInstances :many
-- Explicit inventory evidence is required; an instance ID format proves no ownership.
-- The list of instance IDs is a condition of its own, so they are read through their unique index.
UPDATE quartermaster.service_instances AS instance
SET registration_source='manifest', registry_owner=sqlc.arg(owner)::text, updated_at=NOW()
FROM (SELECT unnest(sqlc.arg(instance_ids)::text[]) AS instance_id,
             unnest(sqlc.arg(service_names)::text[]) AS service_name,
             unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
             unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(protocols)::text[]) AS protocol,
             unnest(sqlc.arg(ports)::integer[]) AS port) AS input
JOIN quartermaster.services AS service ON service.name=input.service_name
WHERE instance.instance_id=ANY(sqlc.arg(instance_ids)::text[])
 AND instance.instance_id=input.instance_id AND instance.service_id=service.service_id
 AND instance.cluster_id=input.cluster_id
 AND instance.node_id=input.node_id AND instance.protocol=input.protocol AND instance.port=input.port
 AND (instance.registration_source='legacy' OR (instance.registration_source='manifest' AND instance.registry_owner=sqlc.arg(owner)::text))
RETURNING instance.instance_id;

-- Topology writes of a transaction that called DeferMeshTopologyBump only
-- record that the topology changed; BumpDeferredMeshTopology then moves the
-- revision once. Called last, it holds the revision row, which every node
-- enrollment and service registration also writes, just until the commit.
-- name: DeferMeshTopologyBump :exec
SELECT set_config('quartermaster.mesh_topology_bump', 'deferred', true);

-- name: BumpDeferredMeshTopology :exec
INSERT INTO quartermaster.mesh_topology_state (id, revision, updated_at)
SELECT TRUE, 1, NOW()
WHERE current_setting('quartermaster.mesh_topology_bump', true) = 'changed'
ON CONFLICT (id)
DO UPDATE SET revision = quartermaster.mesh_topology_state.revision + 1,
              updated_at = NOW();

-- name: StopRemovedManifestRegistryInstances :many
-- Manifest inventory is cluster-scoped, not tenant resource data.
UPDATE quartermaster.service_instances
SET status='stopped', health_status='unknown', stopped_at=NOW(), updated_at=NOW()
WHERE registration_source='manifest' AND registry_owner=sqlc.arg(owner)::text
 AND cluster_id=ANY(sqlc.arg(cluster_ids)::text[]) AND status<>'stopped'
 AND NOT (id::text=ANY(sqlc.arg(desired_ids)::text[]))
RETURNING instance_id;
