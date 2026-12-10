package control

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"frameworks/api_balancing/internal/database/foghorndb"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
)

// ErrTenantEntitlementUnavailable means the tenant's cluster entitlement could
// not be read. It is not a denial: a fact waiting on it is retried, never
// dropped and never attributed unchecked.
var ErrTenantEntitlementUnavailable = errors.New("tenant cluster entitlement unavailable")

// TenantClusterEntitlement returns the tenant's official cluster and active
// cluster grants through the same short-TTL Quartermaster cache that
// ClusterAccessibleForTenant reads. A tenant that owns a resolved stream always
// has a routing envelope, so a failed read is an outage, reported as
// ErrTenantEntitlementUnavailable.
func TenantClusterEntitlement(ctx context.Context, tenantID string) (string, []*clusterpeerpb.TenantClusterPeer, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return "", nil, ErrTenantEntitlementUnavailable
	}
	routing, ok := cachedClusterRoutingContext(ctx, tenantID)
	if !ok {
		return "", nil, ErrTenantEntitlementUnavailable
	}
	return routing.officialCluster, routing.peers, nil
}

// ClusterRunAccessibleForTenantEnvelope is ClusterAccessibleForTenant over an
// envelope the caller already holds: the cluster must be the tenant's official
// cluster or one of its granted clusters. Platform-shared serving cells get no
// exception; running media there needs a grant like any other cluster.
func ClusterRunAccessibleForTenantEnvelope(clusterID, tenantID, officialCluster string, peers []*clusterpeerpb.TenantClusterPeer) bool {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" || strings.TrimSpace(tenantID) == "" {
		return false
	}
	if clusterID == strings.TrimSpace(officialCluster) {
		return true
	}
	for _, peer := range peers {
		if peer != nil && strings.TrimSpace(peer.GetClusterId()) == clusterID {
			return true
		}
	}
	return false
}

// IngestSessionHeldOnNode reports whether the node held a push or pull ingest
// session of the tenant's stream that is open or ended within the last day.
// Such a session was admitted under the tenant's entitlement at the time, so
// the node's reports about that stream stay attributable to the tenant after
// its cluster loses access. A tenant that is not a UUID owns no session.
func IngestSessionHeldOnNode(ctx context.Context, tenantID, internalName, nodeID string) (bool, error) {
	internalName, nodeID = strings.TrimSpace(internalName), strings.TrimSpace(nodeID)
	tenantUUID, parseErr := uuid.Parse(strings.TrimSpace(tenantID))
	if parseErr != nil {
		return false, nil //nolint:nilerr // a tenant that is not a UUID owns no session
	}
	if internalName == "" || nodeID == "" {
		return false, nil
	}
	if db == nil {
		return false, errors.New("ingest session store unavailable")
	}
	return foghorndb.New(db).IngestSessionHeldOnNode(ctx, foghorndb.IngestSessionHeldOnNodeParams{
		TenantID: tenantUUID.String(), InternalName: internalName, NodeID: nodeID,
	})
}
