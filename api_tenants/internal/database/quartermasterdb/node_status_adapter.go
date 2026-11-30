package quartermasterdb

import (
	"context"
	"fmt"
	"strings"
)

type NodeStatusScope uint8

const (
	NodeStatusScopeActiveClusters NodeStatusScope = iota
	NodeStatusScopeTenantOwner
)

type UpdateNodeStatusParams struct {
	NodeID            string
	Status            string
	ExpectedClusterID string
	Scope             NodeStatusScope
	TenantID          string
	// KeepTerminal leaves an evicted or retired node unchanged.
	KeepTerminal bool
}

type UpdateNodeStatusRow struct {
	NodeID    string
	ClusterID string
}

type UpdateNodeHardwareRecordParams struct {
	NodeID   string
	CpuCores *int32
	MemoryGB *int32
	DiskGB   *int32
}

func (q *Queries) UpdateNodeHardwareRecord(ctx context.Context, arg UpdateNodeHardwareRecordParams) (int64, error) {
	result, err := q.db.ExecContext(ctx, `
		UPDATE quartermaster.infrastructure_nodes
		SET cpu_cores = COALESCE($2, cpu_cores),
		    memory_gb = COALESCE($3, memory_gb),
		    disk_gb = COALESCE($4, disk_gb),
		    last_heartbeat = NOW(),
		    updated_at = NOW()
		WHERE node_id = $1`, arg.NodeID, arg.CpuCores, arg.MemoryGB, arg.DiskGB)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// nodeStatusWhere selects the node arg may change. args already holds the node
// ID as $1; the scope's own arguments are appended to it.
func nodeStatusWhere(arg UpdateNodeStatusParams, args []any) (string, []any) {
	where := []string{"(n.node_id = $1 OR n.id::text = $1)"}
	if arg.ExpectedClusterID != "" {
		args = append(args, arg.ExpectedClusterID)
		where = append(where, fmt.Sprintf("n.cluster_id = $%d", len(args)))
	}
	if arg.Scope == NodeStatusScopeTenantOwner {
		args = append(args, arg.TenantID)
		tenantArg := len(args)
		where = append(where, fmt.Sprintf(`n.cluster_id IN (
				SELECT c.cluster_id FROM quartermaster.infrastructure_clusters c
				WHERE c.owner_tenant_id = $%d AND c.is_active = true
				UNION
				SELECT tca.cluster_id FROM quartermaster.tenant_cluster_access tca
				JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = tca.cluster_id
				WHERE tca.tenant_id = $%d
				  AND tca.access_level = 'owner'
				  AND tca.subscription_status = 'active'
				  AND tca.is_active = true
				  AND c.is_active = true
			)`, tenantArg, tenantArg))
	} else {
		where = append(where, `n.cluster_id IN (
			SELECT c.cluster_id FROM quartermaster.infrastructure_clusters c
			WHERE c.is_active = true
		)`)
	}
	return strings.Join(where, " AND "), args
}

func (q *Queries) UpdateNodeStatus(ctx context.Context, arg UpdateNodeStatusParams) (UpdateNodeStatusRow, error) {
	where, args := nodeStatusWhere(arg, []any{arg.NodeID, arg.Status})
	if arg.KeepTerminal {
		where += " AND COALESCE(n.status, '') NOT IN ('retired', 'evicted')"
	}
	query := fmt.Sprintf(`
		UPDATE quartermaster.infrastructure_nodes n
		SET status = $2, updated_at = NOW()
		WHERE %s
		RETURNING n.node_id, n.cluster_id
	`, where)
	var row UpdateNodeStatusRow
	err := q.db.QueryRowContext(ctx, query, args...).Scan(&row.NodeID, &row.ClusterID)
	return row, err
}

// NodeStatusIsTerminal reports whether the node arg selects is evicted or
// retired. A node outside arg's scope reports false.
func (q *Queries) NodeStatusIsTerminal(ctx context.Context, arg UpdateNodeStatusParams) (bool, error) {
	where, args := nodeStatusWhere(arg, []any{arg.NodeID})
	var terminal bool
	err := q.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1 FROM quartermaster.infrastructure_nodes n
			WHERE %s AND n.status IN ('retired', 'evicted')
		)
	`, where), args...).Scan(&terminal)
	return terminal, err
}
