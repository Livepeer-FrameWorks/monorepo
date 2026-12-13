package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
)

// The clip write stays on a storage-capable source node when the requesting
// tenant's cluster entitlement covers that node's cluster, whoever enrolled it.
func TestClipSourceStoresForTenantFollowsClusterEntitlement(t *testing.T) {
	t.Cleanup(control.SetupTestClusterEntitlements(map[string][]string{
		"customer": {"platform-cell"},
		"owner":    {"private-cell"},
	}))

	officialEdge := &state.NodeState{NodeID: "edge-official", TenantID: "platform-system", ClusterID: "platform-cell", CapStorage: true}
	if !clipSourceStoresForTenant(context.Background(), officialEdge, "customer") {
		t.Fatal("official edge enrolled by the platform tenant refused a clip for a customer entitled to its cluster")
	}

	privateEdge := &state.NodeState{NodeID: "edge-private", TenantID: "owner", ClusterID: "private-cell", CapStorage: true}
	if clipSourceStoresForTenant(context.Background(), privateEdge, "customer") {
		t.Fatal("edge in another tenant's private cluster accepted a clip for a tenant without access to that cluster")
	}
	if !clipSourceStoresForTenant(context.Background(), privateEdge, "owner") {
		t.Fatal("edge in the owner's private cluster refused the owner's clip")
	}

	unclusteredEdge := &state.NodeState{NodeID: "edge-unknown", CapStorage: true}
	if clipSourceStoresForTenant(context.Background(), unclusteredEdge, "customer") {
		t.Fatal("edge without a resolved cluster accepted a tenant clip")
	}
}
