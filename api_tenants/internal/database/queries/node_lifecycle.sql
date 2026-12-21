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

-- name: ListTerminalNodes :many
SELECT node_id
FROM quartermaster.infrastructure_nodes
WHERE node_id = ANY(sqlc.arg(node_ids)::text[])
  AND status IN ('retired', 'evicted')
ORDER BY node_id;
