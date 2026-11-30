package quartermasterdb

import (
	"context"
	"database/sql"
	"errors"
)

func (q *Queries) TenantIsProvider(ctx context.Context, tenantID string) (bool, error) {
	var isProvider bool
	err := q.db.QueryRowContext(ctx, `
		SELECT COALESCE(is_provider, false)
		FROM quartermaster.tenants
		WHERE id = $1
	`, tenantID).Scan(&isProvider)
	return isProvider, err
}

func (q *Queries) ActiveClusterExists(ctx context.Context, clusterID string) (bool, error) {
	var exists bool
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM quartermaster.infrastructure_clusters
			WHERE cluster_id = $1 AND is_active = true
		)
	`, clusterID).Scan(&exists)
	return exists, err
}

// TenantOwnsActiveCluster reports whether the cluster is active and the tenant
// owns it. An owner-level access row is not ownership.
func (q *Queries) TenantOwnsActiveCluster(ctx context.Context, clusterID, tenantID string) (bool, error) {
	var owns bool
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM quartermaster.infrastructure_clusters
			WHERE cluster_id = $1 AND owner_tenant_id = $2 AND is_active = true
		)
	`, clusterID, tenantID).Scan(&owns)
	return owns, err
}

// LockClusterOwnedBy reports whether the tenant owns the cluster and keeps its
// owner unchanged until the transaction ends.
func (q *Queries) LockClusterOwnedBy(ctx context.Context, clusterID, tenantID string) (bool, error) {
	return scanActiveRow(q.db.QueryRowContext(ctx, `
		SELECT COALESCE(owner_tenant_id = $2::uuid, FALSE)
		FROM quartermaster.infrastructure_clusters
		WHERE cluster_id = $1
		FOR SHARE
	`, clusterID, tenantID))
}

// LockOwnedNodeCluster keeps the owner of the node's cluster unchanged until
// the transaction ends, if the tenant owns that cluster. Check the owner again
// in a later statement.
func (q *Queries) LockOwnedNodeCluster(ctx context.Context, nodeID, tenantID string) error {
	var clusterID string
	err := q.db.QueryRowContext(ctx, `
		SELECT c.cluster_id
		FROM quartermaster.infrastructure_nodes n
		JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = n.cluster_id
		WHERE (n.node_id = $1 OR n.id::text = $1) AND c.owner_tenant_id = $2::uuid
		FOR SHARE OF c
	`, nodeID, tenantID).Scan(&clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
