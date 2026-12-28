package quartermasterdb

import (
	"context"
	"time"

	"github.com/lib/pq"
)

type PriorNodeState struct {
	NodeID, ClusterID, ExternalIP string
}

func (q *Queries) ListPriorNodeStates(ctx context.Context, nodeIDs []string) ([]PriorNodeState, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT node_id, cluster_id, COALESCE(host(external_ip), '')
		FROM quartermaster.infrastructure_nodes
		WHERE node_id = ANY($1)
	`, pq.Array(nodeIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []PriorNodeState{}
	for rows.Next() {
		var row PriorNodeState
		if err := rows.Scan(&row.NodeID, &row.ClusterID, &row.ExternalIP); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

type PriorEdgeInstanceState struct {
	NodeID, ServiceType, ClusterID, HealthStatus string
}

func (q *Queries) ListPriorEdgeInstanceStates(ctx context.Context, nodeIDs []string) ([]PriorEdgeInstanceState, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT si.node_id, svc.type, si.cluster_id, COALESCE(si.health_status, '')
		FROM quartermaster.service_instances si
		JOIN quartermaster.services svc ON svc.service_id = si.service_id
		WHERE si.node_id = ANY($1)
		  AND (svc.type = 'edge' OR svc.type LIKE 'edge-%')
		  AND si.instance_id = 'edge-cap-' || si.node_id || '-' || svc.type
	`, pq.Array(nodeIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []PriorEdgeInstanceState{}
	for rows.Next() {
		var row PriorEdgeInstanceState
		if err := rows.Scan(&row.NodeID, &row.ServiceType, &row.ClusterID, &row.HealthStatus); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

type UpdateReportedNodesParams struct {
	NodeIDs, ExternalIPs []string
	RefreshHeartbeat     []bool
	// HeartbeatRefreshAfterSeconds is how old last_heartbeat may grow before
	// a healthy report of an otherwise unchanged node rewrites it.
	HeartbeatRefreshAfterSeconds int32
}

// UpdateReportedNodes records reported external IPs and refreshes the
// heartbeat of nodes reported healthy. A node row is rewritten only when its
// external IP changes or a healthy report finds its heartbeat
// HeartbeatRefreshAfterSeconds old, so repeated reports of an unchanged node
// leave the row alone.
func (q *Queries) UpdateReportedNodes(ctx context.Context, arg UpdateReportedNodesParams) error {
	_, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.infrastructure_nodes n
		SET last_heartbeat = CASE WHEN payload.refresh_hb THEN NOW() ELSE n.last_heartbeat END,
		    updated_at = NOW(),
		    external_ip = COALESCE(NULLIF(payload.ip, '')::inet, n.external_ip)
		FROM unnest($1::text[], $2::text[], $3::boolean[]) AS payload(node_id, ip, refresh_hb)
		WHERE n.node_id = payload.node_id
		  AND ((NULLIF(payload.ip, '')::inet IS NOT NULL AND n.external_ip IS DISTINCT FROM NULLIF(payload.ip, '')::inet)
		       OR (payload.refresh_hb
		           AND (n.last_heartbeat IS NULL
		                OR n.last_heartbeat <= NOW() - ($4::int * INTERVAL '1 second'))))
	`, pq.Array(arg.NodeIDs), pq.Array(arg.ExternalIPs), pq.Array(arg.RefreshHeartbeat), arg.HeartbeatRefreshAfterSeconds)
	return err
}

type UpsertHealthyEdgeInstancesParams struct {
	// NodeIDs and ServiceTypes are parallel: one entry per reported
	// capability. A (node, service type) pair may appear only once.
	NodeIDs, ServiceTypes []string
	// RefreshAfterSeconds is how old last_health_check may grow before an
	// otherwise unchanged healthy row is rewritten to keep it fresh.
	RefreshAfterSeconds int32
}

// UpsertHealthyEdgeInstances records the reported edge capabilities as
// healthy in one statement, so its duration does not depend on the number of
// nodes. An existing row is rewritten only when a reported field differs or
// its check is RefreshAfterSeconds old, so repeated reports of an unchanged
// node leave the row alone. A write locks the node first: a report that
// overlaps an eviction is ordered before it, or finds the node no longer
// active. A report with nothing to write takes no lock. Nodes are locked in
// node_id order, so overlapping reports queue instead of deadlocking.
func (q *Queries) UpsertHealthyEdgeInstances(ctx context.Context, arg UpsertHealthyEdgeInstancesParams) error {
	if len(arg.NodeIDs) == 0 {
		return nil
	}
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO quartermaster.service_instances AS si
			(instance_id, cluster_id, node_id, service_id, protocol,
			 advertise_host, port, status, health_status, started_at,
			 last_health_check, created_at, updated_at)
		SELECT 'edge-cap-' || payload.node_id || '-' || payload.service_type,
		       n.cluster_id, n.node_id, payload.service_type, 'http',
		       COALESCE(host(n.external_ip), ''), 18008, 'running', 'healthy',
		       COALESCE(cur.started_at, NOW()),
		       NOW(), NOW(), NOW()
		FROM unnest($1::text[], $2::text[]) AS payload(node_id, service_type)
		JOIN quartermaster.infrastructure_nodes n
		  ON n.node_id = payload.node_id
		 AND n.status = 'active'
		 AND n.node_type = 'edge'
		LEFT JOIN quartermaster.service_instances cur
		  ON cur.instance_id = 'edge-cap-' || payload.node_id || '-' || payload.service_type
		WHERE cur.instance_id IS NULL
		   OR cur.node_id IS DISTINCT FROM payload.node_id
		   OR cur.service_id IS DISTINCT FROM payload.service_type
		   OR cur.health_status IS DISTINCT FROM 'healthy'
		   OR cur.status IS DISTINCT FROM 'running'
		   OR cur.advertise_host IS DISTINCT FROM COALESCE(host(n.external_ip), '')
		   OR cur.last_health_check IS NULL
		   OR cur.last_health_check <= NOW() - ($3::int * INTERVAL '1 second')
		ORDER BY payload.node_id, payload.service_type
		FOR SHARE OF n
		ON CONFLICT (instance_id) DO UPDATE
		SET node_id = EXCLUDED.node_id,
		    service_id = EXCLUDED.service_id,
		    health_status = 'healthy',
		    status = 'running',
		    advertise_host = EXCLUDED.advertise_host,
		    last_health_check = NOW(),
		    updated_at = NOW()
		WHERE si.node_id IS DISTINCT FROM EXCLUDED.node_id
		   OR si.service_id IS DISTINCT FROM EXCLUDED.service_id
		   OR si.health_status IS DISTINCT FROM 'healthy'
		   OR si.status IS DISTINCT FROM 'running'
		   OR si.advertise_host IS DISTINCT FROM EXCLUDED.advertise_host
		   OR si.last_health_check IS NULL
		   OR si.last_health_check <= NOW() - ($3::int * INTERVAL '1 second')
	`, pq.Array(arg.NodeIDs), pq.Array(arg.ServiceTypes), arg.RefreshAfterSeconds)
	return err
}

// MarkEdgeInstancesUnhealthyParams holds parallel lists: one entry per
// capability row to mark.
type MarkEdgeInstancesUnhealthyParams struct{ NodeIDs, ServiceTypes []string }

// MarkEdgeInstancesUnhealthy marks edge capability rows unhealthy in one
// statement. A row that is already unhealthy is left alone: DNS publishes only
// fresh healthy rows, so an unhealthy row needs no freshness refresh.
func (q *Queries) MarkEdgeInstancesUnhealthy(ctx context.Context, arg MarkEdgeInstancesUnhealthyParams) error {
	if len(arg.NodeIDs) == 0 {
		return nil
	}
	_, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.service_instances si
		SET health_status = 'unhealthy',
		    last_health_check = NOW(),
		    updated_at = NOW()
		FROM unnest($1::text[], $2::text[]) AS payload(node_id, service_type),
		     quartermaster.services svc
		WHERE svc.type = payload.service_type
		  AND svc.service_id = si.service_id
		  AND si.node_id = payload.node_id
		  AND si.instance_id = 'edge-cap-' || payload.node_id || '-' || payload.service_type
		  AND si.health_status IS DISTINCT FROM 'unhealthy'
	`, pq.Array(arg.NodeIDs), pq.Array(arg.ServiceTypes))
	return err
}

// HealthRefreshAfterSeconds is how old an unchanged health row's
// last_health_check may grow before a report rewrites it. DNS publishes a
// healthy row only while its check is younger than staleSeconds, and an
// unchanged row is next reconsidered up to one report gap later, so the row is
// rewritten while two full gaps remain: one lost or late report still leaves
// it fresh. When the stale bound leaves no such room, every report writes.
func HealthRefreshAfterSeconds(staleSeconds int, reportGap time.Duration) int32 {
	refresh := time.Duration(staleSeconds)*time.Second - 2*reportGap
	if refresh <= 0 {
		return 0
	}
	return int32(refresh / time.Second)
}
