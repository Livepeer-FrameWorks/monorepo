-- name: MarkNodeEdgeInstancesOffline :exec
UPDATE quartermaster.service_instances si
SET health_status = 'unhealthy', status = 'offline',
    stopped_at = COALESCE(si.stopped_at, NOW()),
    last_health_check = NOW(), updated_at = NOW()
FROM quartermaster.services svc
WHERE svc.service_id = si.service_id
  AND (svc.type = 'edge' OR svc.type LIKE 'edge-%')
  AND si.node_id = sqlc.arg(node_id);

-- Stopped instances were stopped deliberately and stay stopped.
-- name: MarkNodeInstancesOffline :exec
UPDATE quartermaster.service_instances si
SET health_status = 'unhealthy', status = 'offline',
    stopped_at = COALESCE(si.stopped_at, NOW()),
    last_health_check = NOW(), updated_at = NOW()
WHERE si.node_id = sqlc.arg(node_id)
  AND si.status IS DISTINCT FROM 'stopped';

-- Of the given nodes, the evicted and retired ones, and the ones no cell can
-- have seen under another control cell.
-- name: ListNodeDepartures :many
SELECT n.node_id,
       (COALESCE(n.status, '') IN ('retired', 'evicted'))::boolean AS terminal,
       n.terminal_at,
       (COALESCE(n.control_cell_id, '') = '' AND COALESCE(c.previous_control_cell_id, '') = '')::boolean AS unreported
FROM quartermaster.infrastructure_nodes n
JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
WHERE n.node_id = ANY(sqlc.arg(node_ids)::text[])
ORDER BY n.node_id;
