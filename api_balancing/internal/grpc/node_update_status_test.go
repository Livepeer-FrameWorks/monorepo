package grpc

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestListNodeUpdateStatusReportsPhaseErrorAndVersions(t *testing.T) {
	srv, mock := newLifecycleServer(t)
	sm := seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1")
	sm.SetNodeRuntimeInfo("node-1", "native", "linux", "amd64", "cpu")

	deadline := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WillReturnRows(sqlmock.NewRows(nodeUpdateStatusColumns).
			AddRow("node-1", "stable:v0.3.11", "failed", "helmsman did not reconnect after self-update", deadline, deadline, "", nil, 0))
	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}).
			AddRow("node-1", "helmsman", "v0.3.10").AddRow("node-1", "mist", "v0.3.10"))
	expectNoAttemptHistory(mock)

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("nodes = %d, want 1", len(resp.GetNodes()))
	}
	node := resp.GetNodes()[0]
	if node.GetPhase() != "failed" || node.GetLastError() != "helmsman did not reconnect after self-update" || node.GetTargetRelease() != "stable:v0.3.11" {
		t.Fatalf("update state not surfaced: %+v", node)
	}
	if node.GetPhaseDeadline() != "2026-10-08T12:00:00Z" || !node.GetConnected() || !node.GetAutomaticUpdates() || node.GetOperationalMode() != "normal" {
		t.Fatalf("node fields wrong: %+v", node)
	}
	if len(node.GetComponentVersions()) != 2 {
		t.Fatalf("component versions = %+v", node.GetComponentVersions())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A tenant caller sees only the nodes it owns, as node lifecycle reads do.
func TestListNodeUpdateStatusHidesOtherTenantsNodes(t *testing.T) {
	srv, _ := newLifecycleServer(t)
	seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1")

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-intruder")
	resp, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetNodes()) != 0 {
		t.Fatalf("foreign tenant saw nodes: %+v", resp.GetNodes())
	}

	if _, err := srv.ListNodeUpdateStatus(context.Background(), &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated call: %v", err)
	}
	if _, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing cluster_id: %v", err)
	}
}

// Foghorn forgets a node that stays disconnected. Its saved update is still
// reported, with its phase and deadline, for every node Quartermaster lists in
// the cluster; one without a saved update is left to the caller.
func TestListNodeUpdateStatusIncludesASavedUpdateOfANodeThatIsGone(t *testing.T) {
	srv, mock := newLifecycleServer(t)
	sm := seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1")
	sm.SetNodeRuntimeInfo("node-1", "native", "linux", "amd64", "cpu")
	stubRegisteredClusterEdges(t, control.RegisteredEdge{NodeID: "node-1", OwnerTenantID: "tenant-owner"},
		control.RegisteredEdge{NodeID: "node-gone", OwnerTenantID: "tenant-owner"},
		control.RegisteredEdge{NodeID: "node-never-updated", OwnerTenantID: "tenant-owner"})

	deadline := time.Date(2026, 12, 7, 12, 15, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows(nodeUpdateStatusColumns).
			AddRow("node-1", "stable:v2", "idle", "", nil, deadline, "", nil, 0).
			AddRow("node-gone", "stable:v2", "updating", "", deadline, deadline, "", nil, 0))
	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}).
			AddRow("node-gone", "mist", "v1"))
	expectNoAttemptHistory(mock)

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatal(err)
	}
	var gone *foghorncontrolpb.NodeUpdateStatus
	for _, node := range resp.GetNodes() {
		switch node.GetNodeId() {
		case "node-gone":
			gone = node
		case "node-never-updated":
			t.Errorf("a gone node without a saved update was reported: %+v", node)
		}
	}
	if gone == nil {
		t.Fatalf("the gone node with a saved update is missing: %+v", resp.GetNodes())
	}
	if gone.GetConnected() || gone.GetPhase() != "updating" || gone.GetPhaseDeadline() != "2026-12-07T12:15:00Z" ||
		gone.GetClusterId() != "cluster-1" || len(gone.GetComponentVersions()) != 1 {
		t.Errorf("gone node = %+v, want not connected with its phase, deadline and versions", gone)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An operator signed in as the tenant that owns a cluster sees the saved
// update of its edge that is gone, by the owner Quartermaster records for the
// cluster; another tenant's gone edge stays hidden.
func TestListNodeUpdateStatusShowsAnOperatorItsGoneEdge(t *testing.T) {
	srv, mock := newLifecycleServer(t)
	seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1")
	stubRegisteredClusterEdges(t, control.RegisteredEdge{NodeID: "node-1", OwnerTenantID: "tenant-owner"},
		control.RegisteredEdge{NodeID: "node-gone", OwnerTenantID: "tenant-owner"},
		control.RegisteredEdge{NodeID: "node-foreign", OwnerTenantID: "tenant-other"})

	deadline := time.Date(2026, 12, 7, 12, 15, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows(nodeUpdateStatusColumns).
			AddRow("node-1", "stable:v2", "idle", "", nil, deadline, "", nil, 0).
			AddRow("node-gone", "stable:v2", "failed", "warm-up timed out", nil, deadline, "", nil, 0))
	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}))
	expectNoAttemptHistory(mock)

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-owner")
	resp, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*foghorncontrolpb.NodeUpdateStatus{}
	for _, node := range resp.GetNodes() {
		got[node.GetNodeId()] = node
	}
	if gone := got["node-gone"]; gone == nil || gone.GetPhase() != "failed" || gone.GetConnected() {
		t.Fatalf("operator's gone edge = %+v, want its saved failed update, not connected (nodes %+v)", gone, resp.GetNodes())
	}
	if got["node-foreign"] != nil {
		t.Fatalf("another tenant's gone edge was shown: %+v", got["node-foreign"])
	}
	if len(got) != 2 {
		t.Fatalf("nodes = %+v, want node-1 and node-gone", resp.GetNodes())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// stubRegisteredClusterEdges makes Quartermaster's edge list of every cluster
// the given edges for the test.
func stubRegisteredClusterEdges(t *testing.T, edges ...control.RegisteredEdge) {
	t.Helper()
	previous := registeredClusterEdges
	registeredClusterEdges = func(context.Context, string) ([]control.RegisteredEdge, error) { return edges, nil }
	t.Cleanup(func() { registeredClusterEdges = previous })
}
