-- Every bootstrap statement takes the whole section's rows as parallel arrays:
-- the transaction's length, and with it the time its row locks are held, does
-- not grow with the number of nodes or services.
-- name: ListBootstrapNodes :many
SELECT node_id,
       node_name,
       node_type,
       cluster_id,
       COALESCE(host(external_ip), '')::text AS external_ip,
       COALESCE(host(wireguard_ip), '')::text AS wireguard_ip,
       COALESCE(wireguard_public_key, '')::text AS wireguard_public_key,
       COALESCE(wireguard_listen_port, 0)::integer AS wireguard_listen_port,
       enrollment_origin,
       latitude,
       longitude
FROM quartermaster.infrastructure_nodes
WHERE node_id = ANY(sqlc.arg(node_ids)::text[]);

-- Coordinates are text so that an unknown one can be passed as an empty string.
-- name: InsertBootstrapNodes :exec
INSERT INTO quartermaster.infrastructure_nodes (
    node_id, cluster_id, node_name, node_type,
    external_ip, wireguard_ip, wireguard_public_key, wireguard_listen_port,
    latitude, longitude,
    enrollment_origin, status,
    created_at, updated_at
)
SELECT input.node_id, input.cluster_id, input.node_name, input.node_type,
       NULLIF(input.external_ip, '')::inet, NULLIF(input.wireguard_ip, '')::inet,
       input.wireguard_public_key, NULLIF(input.wireguard_listen_port, 0),
       NULLIF(input.latitude, '')::double precision, NULLIF(input.longitude, '')::double precision,
       'gitops_seed', 'offline', NOW(), NOW()
FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(cluster_ids)::text[]) AS cluster_id,
             unnest(sqlc.arg(node_names)::text[]) AS node_name,
             unnest(sqlc.arg(node_types)::text[]) AS node_type,
             unnest(sqlc.arg(external_ips)::text[]) AS external_ip,
             unnest(sqlc.arg(wireguard_ips)::text[]) AS wireguard_ip,
             unnest(sqlc.arg(wireguard_public_keys)::text[]) AS wireguard_public_key,
             unnest(sqlc.arg(wireguard_listen_ports)::integer[]) AS wireguard_listen_port,
             unnest(sqlc.arg(latitudes)::text[]) AS latitude,
             unnest(sqlc.arg(longitudes)::text[]) AS longitude) AS input;

-- name: UpdateBootstrapNodesMutableFields :exec
UPDATE quartermaster.infrastructure_nodes AS nodes
SET node_name = input.node_name,
    node_type = input.node_type,
    wireguard_listen_port = NULLIF(input.wireguard_listen_port, 0),
    latitude = COALESCE(nodes.latitude, NULLIF(input.latitude, '')::double precision),
    longitude = COALESCE(nodes.longitude, NULLIF(input.longitude, '')::double precision),
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(node_names)::text[]) AS node_name,
             unnest(sqlc.arg(node_types)::text[]) AS node_type,
             unnest(sqlc.arg(wireguard_listen_ports)::integer[]) AS wireguard_listen_port,
             unnest(sqlc.arg(latitudes)::text[]) AS latitude,
             unnest(sqlc.arg(longitudes)::text[]) AS longitude) AS input
WHERE nodes.node_id = input.node_id;

-- name: MoveBootstrapNodesServiceInstances :exec
UPDATE quartermaster.service_instances AS instances
SET cluster_id = input.to_cluster_id,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(to_cluster_ids)::text[]) AS to_cluster_id,
             unnest(sqlc.arg(from_cluster_ids)::text[]) AS from_cluster_id) AS input
WHERE instances.node_id = input.node_id
  AND instances.cluster_id = input.from_cluster_id;

-- name: MoveBootstrapNodesIngressSites :exec
UPDATE quartermaster.ingress_sites AS sites
SET cluster_id = input.to_cluster_id,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(to_cluster_ids)::text[]) AS to_cluster_id,
             unnest(sqlc.arg(from_cluster_ids)::text[]) AS from_cluster_id) AS input
WHERE sites.node_id = input.node_id
  AND sites.cluster_id = input.from_cluster_id;

-- name: MoveBootstrapNodesTLSBundles :exec
UPDATE quartermaster.tls_bundles AS bundles
SET cluster_id = input.to_cluster_id,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(to_cluster_ids)::text[]) AS to_cluster_id,
             unnest(sqlc.arg(from_cluster_ids)::text[]) AS from_cluster_id) AS input
JOIN quartermaster.ingress_sites AS sites
  ON sites.node_id = input.node_id
 AND sites.kind = 'physical'
WHERE bundles.bundle_id = sites.tls_bundle_id
  AND bundles.cluster_id = input.from_cluster_id;

-- name: MoveBootstrapNodes :exec
UPDATE quartermaster.infrastructure_nodes AS nodes
SET cluster_id = input.to_cluster_id,
    updated_at = NOW()
FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
             unnest(sqlc.arg(to_cluster_ids)::text[]) AS to_cluster_id,
             unnest(sqlc.arg(from_cluster_ids)::text[]) AS from_cluster_id) AS input
WHERE nodes.node_id = input.node_id
  AND nodes.cluster_id = input.from_cluster_id;

-- Each list arrives as the JSON text of a string array.
-- name: SetNodesPlatformServices :many
UPDATE quartermaster.infrastructure_nodes AS nodes
SET platform_services = input.services,
    updated_at = NOW()
FROM (SELECT lists.node_id,
             ARRAY(SELECT jsonb_array_elements_text(lists.services::jsonb))::text[] AS services
      FROM (SELECT unnest(sqlc.arg(node_ids)::text[]) AS node_id,
                   unnest(sqlc.arg(services)::text[]) AS services) AS lists) AS input
WHERE nodes.node_id = input.node_id
  AND nodes.platform_services IS DISTINCT FROM input.services
RETURNING nodes.node_id;
