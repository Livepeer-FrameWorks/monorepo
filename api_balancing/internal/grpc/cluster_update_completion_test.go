package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var updateStatusColumns = []string{
	"node_id", "target_release", "phase", "last_error", "deadline", "updated_at", "attempt_id", "attempt_includes_mist", "row_version",
}

// The done proof reads only saved rows, for every edge the caller names: an
// edge this Foghorn no longer tracks that still has an open update keeps the
// cluster from being done, and so does an edge with nothing saved.
func TestClusterDoneCountsEvictedEdgeWithOpenAttempt(t *testing.T) {
	service := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	request := &foghorncontrolpb.GetClusterUpdateCompletionRequest{
		ClusterId: "cluster-1", TargetRelease: "stable:v2",
		NodeIds:    []string{"done-node", "gone-node", "failed-node", "behind-node", "silent-node"},
		Components: []*foghorncontrolpb.NodeComponentVersion{{Component: "mist", Version: "v2"}, {Component: "helmsman", Version: "h2"}},
	}
	srv, mock := newLifecycleServer(t)
	now := time.Now()
	mock.ExpectQuery(`name: ListNodeUpdateStatuses`).WillReturnRows(sqlmock.NewRows(updateStatusColumns).
		AddRow("done-node", "stable:v2", "idle", "", nil, now, "a1", true, int64(3)).
		AddRow("gone-node", "stable:v2", "warming", "", now, now, "a2", true, int64(2)).
		AddRow("failed-node", "stable:v2", "failed", "mist: reload", now, now, "a3", true, int64(2)).
		AddRow("behind-node", "stable:v1", "idle", "", nil, now, "a4", false, int64(1)))
	mock.ExpectQuery(`name: ListComponentVersionsForNodes`).WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}).
		AddRow("done-node", "helmsman", "h2").AddRow("done-node", "mist", "v2").
		AddRow("gone-node", "helmsman", "h2").AddRow("gone-node", "mist", "v2").
		AddRow("failed-node", "helmsman", "h2").AddRow("failed-node", "mist", "v1").
		AddRow("behind-node", "helmsman", "h2").AddRow("behind-node", "mist", "v1"))

	resp, err := srv.GetClusterUpdateCompletion(service, request)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"done-node": "done", "gone-node": "open", "failed-node": "failed", "behind-node": "behind", "silent-node": "unknown"}
	if resp.GetDone() || len(resp.GetNodes()) != len(want) {
		t.Fatalf("response %v, want not done with every named edge", resp)
	}
	for _, node := range resp.GetNodes() {
		if node.GetState() != want[node.GetNodeId()] {
			t.Errorf("%s: state %q, want %q (%v)", node.GetNodeId(), node.GetState(), want[node.GetNodeId()], node)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Every named edge done makes the cluster done; naming none never does.
func TestClusterDoneOnlyWhenEveryNamedEdgeIsDone(t *testing.T) {
	service := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	srv, mock := newLifecycleServer(t)
	mock.ExpectQuery(`name: ListNodeUpdateStatuses`).WillReturnRows(sqlmock.NewRows(updateStatusColumns).
		AddRow("done-node", "stable:v2", "idle", "", nil, time.Now(), "a1", true, int64(3)))
	mock.ExpectQuery(`name: ListComponentVersionsForNodes`).WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}).
		AddRow("done-node", "mist", "v2"))
	resp, err := srv.GetClusterUpdateCompletion(service, &foghorncontrolpb.GetClusterUpdateCompletionRequest{
		ClusterId: "cluster-1", TargetRelease: "stable:v2", NodeIds: []string{"done-node"},
		Components: []*foghorncontrolpb.NodeComponentVersion{{Component: "mist", Version: "v2"}},
	})
	if err != nil || !resp.GetDone() {
		t.Fatalf("response %v, err %v; want done", resp, err)
	}

	srv, _ = newLifecycleServer(t)
	if resp, err := srv.GetClusterUpdateCompletion(service, &foghorncontrolpb.GetClusterUpdateCompletionRequest{ClusterId: "cluster-1", TargetRelease: "stable:v2"}); err != nil || resp.GetDone() {
		t.Fatalf("no edges named: response %v, err %v; want not done", resp, err)
	}
	if _, err := srv.GetClusterUpdateCompletion(context.Background(), &foghorncontrolpb.GetClusterUpdateCompletionRequest{ClusterId: "cluster-1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a non-service caller: err %v, want PermissionDenied", err)
	}
}
