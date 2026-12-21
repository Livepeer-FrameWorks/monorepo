-- name: ListHealthPollCandidates :many
SELECT si.instance_id,
       si.service_id,
       si.cluster_id,
       COALESCE(si.protocol, '')::text AS protocol,
       COALESCE(si.advertise_host, '')::text AS advertise_host,
       si.port,
       COALESCE(si.health_endpoint_override, s.health_check_path, '')::text AS path,
       si.last_health_check,
       COALESCE(s.protocol, '')::text AS default_protocol,
       COALESCE(assigned.cluster_id, '')::text AS assigned_cluster_id,
       COALESCE(assigned.base_url, '')::text AS assigned_base_url,
       COALESCE(si.health_status, '')::text AS health_status
FROM quartermaster.service_instances si
JOIN quartermaster.services s ON si.service_id = s.service_id
LEFT JOIN (
    SELECT DISTINCT ON (sca.service_instance_id)
           sca.service_instance_id, sca.cluster_id, c.base_url
    FROM quartermaster.service_cluster_assignments sca
    JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = sca.cluster_id
    WHERE sca.is_active = true
    ORDER BY sca.service_instance_id, sca.cluster_id
) assigned ON assigned.service_instance_id = si.id
WHERE si.status IN ('running', 'starting')
  AND s.type <> 'edge'
  AND s.type NOT LIKE 'edge-%'
ORDER BY COALESCE(si.last_health_check, si.created_at) ASC, si.instance_id ASC;

-- name: PersistServiceHealthStatus :one
-- Writes the verdict only when it differs from the stored one or the stored
-- check is at least refresh_after_seconds old, so an unchanged instance is
-- rewritten only as often as the DNS freshness gate needs. The prior status is
-- returned whether or not the row was written. A verdict that arrives after
-- the instance went offline is not written.
WITH previous AS (
    SELECT instance_id, health_status AS old_status, service_id
    FROM quartermaster.service_instances
    WHERE instance_id = sqlc.arg(instance_id)::text
), written AS (
    UPDATE quartermaster.service_instances si
    SET health_status = sqlc.arg(status)::text,
        last_health_check = NOW(),
        updated_at = NOW()
    FROM previous
    WHERE si.instance_id = previous.instance_id
      AND si.status IN ('running', 'starting')
      AND (si.health_status IS DISTINCT FROM sqlc.arg(status)::text
           OR si.last_health_check IS NULL
           OR si.last_health_check <= NOW() - (sqlc.arg(refresh_after_seconds)::int * INTERVAL '1 second'))
    RETURNING si.instance_id
)
SELECT COALESCE(previous.old_status, '')::text AS old_status,
       previous.service_id
FROM previous;

-- name: ListGRPCHealthWatchCandidates :many
SELECT si.instance_id,
       si.service_id,
       COALESCE(si.advertise_host, '')::text AS advertise_host,
       si.port,
       COALESCE(si.protocol, '')::text AS protocol,
       COALESCE(s.protocol, '')::text AS default_protocol,
       COALESCE(assigned.cluster_id, '')::text AS assigned_cluster_id,
       COALESCE(assigned.base_url, '')::text AS assigned_base_url
FROM quartermaster.service_instances si
JOIN quartermaster.services s ON si.service_id = s.service_id
LEFT JOIN (
    SELECT DISTINCT ON (sca.service_instance_id)
           sca.service_instance_id, sca.cluster_id, c.base_url
    FROM quartermaster.service_cluster_assignments sca
    JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = sca.cluster_id
    WHERE sca.is_active = true
    ORDER BY sca.service_instance_id, sca.cluster_id
) assigned ON assigned.service_instance_id = si.id
WHERE si.status IN ('running', 'starting');
