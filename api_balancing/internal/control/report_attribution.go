package control

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"frameworks/api_balancing/internal/database/foghorndb"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
)

// ErrTenantEntitlementUnavailable means the tenant's cluster entitlement could
// not be read. It is not a denial: a fact waiting on it is retried, never
// dropped and never attributed unchecked.
var ErrTenantEntitlementUnavailable = errors.New("tenant cluster entitlement unavailable")

// TenantClusterEntitlement returns the tenant's official cluster and active
// cluster grants from the same source ClusterAccessibleForTenant reads: ready
// local signed authority, else the short-TTL Quartermaster cache. A tenant that owns a resolved stream always
// has a routing envelope, so a failed read is an outage, reported as
// ErrTenantEntitlementUnavailable.
func TenantClusterEntitlement(ctx context.Context, tenantID string) (string, []*clusterpeerpb.TenantClusterPeer, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return "", nil, ErrTenantEntitlementUnavailable
	}
	routing, ok := cachedClusterRoutingContext(ctx, tenantID, "")
	if !ok {
		return "", nil, ErrTenantEntitlementUnavailable
	}
	return routing.officialCluster, routing.peers, nil
}

// ClusterBarredFromTenant reports whether the cluster is known not to be
// allowed to serve the tenant. A cluster or entitlement that cannot be read is
// not barred: callers use this to discard false claims, not to grant access.
func ClusterBarredFromTenant(ctx context.Context, clusterID, tenantID string) bool {
	if strings.TrimSpace(clusterID) == "" || IsPlatformSharedCluster(clusterID) {
		return false
	}
	official, peers, err := TenantClusterEntitlement(ctx, tenantID)
	return err == nil && !ClusterServeAccessibleForTenantEnvelope(clusterID, tenantID, official, peers)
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

// ArtifactJobHeldOnNode reports whether Foghorn assigned the node the
// tenant's job behind a processing+ or dvr+ runtime stream: a processing job
// or chapter finalization of the artifact hash, or the rolling DVR recording
// of the internal name, running now or ended within the last day. Foghorn
// assigned it under the tenant's entitlement at the time, so the node's process
// reports about that stream stay attributable to the tenant after its cluster
// loses access. Any other runtime name, and a tenant that is not a UUID, holds
// no job.
func ArtifactJobHeldOnNode(ctx context.Context, tenantID, runtimeName, nodeID string) (bool, error) {
	parsed := streamident.Parse(strings.TrimSpace(runtimeName))
	nodeID = strings.TrimSpace(nodeID)
	tenantUUID, parseErr := uuid.Parse(strings.TrimSpace(tenantID))
	if parseErr != nil {
		return false, nil //nolint:nilerr // a tenant that is not a UUID owns no job
	}
	if parsed.Concrete == "" || nodeID == "" {
		return false, nil
	}
	if parsed.Kind != streamident.KindArtifactProcessing && parsed.Kind != streamident.KindArtifactDVR {
		return false, nil
	}
	if db == nil {
		return false, errors.New("artifact job store unavailable")
	}
	if parsed.Kind == streamident.KindArtifactProcessing {
		return foghorndb.New(db).ProcessingJobHeldOnNode(ctx, foghorndb.ProcessingJobHeldOnNodeParams{
			TenantID: tenantUUID.String(), ArtifactHash: parsed.Concrete, NodeID: nodeID,
		})
	}
	return foghorndb.New(db).DVRRecordingHeldOnNode(ctx, foghorndb.DVRRecordingHeldOnNodeParams{
		TenantID: tenantUUID.String(), InternalName: parsed.Concrete, NodeID: nodeID,
	})
}
