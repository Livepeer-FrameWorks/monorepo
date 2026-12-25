package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"
)

// The DVR origin cluster is resolved ONCE and reused for both the Commodore intent and
// Foghorn's artifact row. The requested cluster applies while the storage node's cluster is unknown.
func TestResolveDVROriginCluster_RequestedWithoutNodeCluster(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	srv := &FoghornGRPCServer{clusterID: "local-cell"}

	got, ok := srv.resolveDVROriginCluster("cluster-x", "node-a")
	if !ok || got != "cluster-x" {
		t.Fatalf("expected (cluster-x, true), got (%q, %v)", got, ok)
	}
}

// The recording's origin is the cluster of the node that records it, also when the
// request or the stream names another cluster: only nodes of the origin cluster may
// store the recording's chapters.
func TestResolveDVROriginCluster_StorageNodeClusterWins(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	nodeID := "node-a"
	sm.SetNodeInfo(nodeID, "", true, nil, nil, "", "", nil)
	sm.SetNodeConnectionInfo(context.Background(), nodeID, "", "tenant-a", "cluster-node", nil)

	srv := &FoghornGRPCServer{clusterID: "local-cell"}

	got, ok := srv.resolveDVROriginCluster("stream-cluster", nodeID)
	if !ok || got != "cluster-node" {
		t.Fatalf("expected (cluster-node, true), got (%q, %v)", got, ok)
	}
}

// With no requested cluster the resolver takes the storage node's cluster before this
// Foghorn's own cell.
func TestResolveDVROriginCluster_StorageNodeFallback(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	nodeID := "node-a"
	sm.SetNodeInfo(nodeID, "", true, nil, nil, "", "", nil)
	sm.SetNodeConnectionInfo(context.Background(), nodeID, "", "tenant-a", "cluster-node", nil)

	srv := &FoghornGRPCServer{clusterID: "local-cell"}

	got, ok := srv.resolveDVROriginCluster("", nodeID)
	if !ok || got != "cluster-node" {
		t.Fatalf("expected (cluster-node, true), got (%q, %v)", got, ok)
	}
}

// With no explicit cluster, no stream identity, and no node state, the resolver falls back to
// the configured Foghorn cell (s.clusterID) — the create still gets a non-empty origin.
func TestResolveDVROriginCluster_CellFallback(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	srv := &FoghornGRPCServer{clusterID: "local-cell"}

	got, ok := srv.resolveDVROriginCluster("", "unknown-node")
	if !ok || got != "local-cell" {
		t.Fatalf("expected (local-cell, true), got (%q, %v)", got, ok)
	}
}

// When every source is empty the resolver reports ok=false so startDVR fails the create
// instead of persisting an unconvergeable empty-cluster intent.
func TestResolveDVROriginCluster_AllEmptyFailsClosed(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	srv := &FoghornGRPCServer{clusterID: ""}

	got, ok := srv.resolveDVROriginCluster("", "unknown-node")
	if ok || got != "" {
		t.Fatalf("expected (\"\", false), got (%q, %v)", got, ok)
	}
}
