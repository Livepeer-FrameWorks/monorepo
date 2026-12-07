package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/protobuf/proto"
)

// Each node's status carries its saved attempt, its newest saved result and
// the newest Mist package sent to it, also a node this Foghorn no longer
// tracks; the attempt is set for every node, so the caller can tell a node
// without any from a Foghorn that reports none.
func TestListNodeUpdateStatusReportsTheAttemptItsLastResultAndTheLastMistPackage(t *testing.T) {
	srv, mock := newLifecycleServer(t)
	seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1").SetNodeRuntimeInfo("node-1", "native", "linux", "amd64", "cpu")
	previous := registeredEdgeNodes
	registeredEdgeNodes = func(context.Context, string) ([]string, error) { return []string{"node-1", "node-2"}, nil }
	t.Cleanup(func() { registeredEdgeNodes = previous })

	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WillReturnRows(sqlmock.NewRows(nodeUpdateStatusColumns).
			AddRow("node-1", "stable:v2", "warming", "", nil, at, "a1", true, 7).
			AddRow("node-2", "stable:v1", "idle", "", nil, at, "", nil, 0))
	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}))
	mock.ExpectQuery(`name: ListLatestNodeUpdateResults`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "attempt_id", "outcome", "received_at", "components"}).
			AddRow("node-1", "a1", "matched", at, `[{"component":"mist","version":"v2","success":true},{"component":"caddy","version":"v3","success":false}]`))
	mock.ExpectQuery(`name: ListLatestNodeMistSends`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "package", "mist_version", "last_sent_at"}).
			AddRow("node-1", "sha256:abc", "v2", at.Add(-time.Minute)))

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]*foghorncontrolpb.NodeUpdateAttemptStatus{
		"node-1": {
			AttemptId: "a1", IncludesMist: "included", RowVersion: 7,
			LastResultAttemptId: "a1", LastResultOutcome: "matched", LastResultReceivedAt: "2026-12-07T12:00:00Z",
			LastResultComponents: "mist v2 ok, caddy v3 failed",
			LastMistPackage:      "sha256:abc", LastMistVersion: "v2", LastMistSentAt: "2026-12-07T11:59:00Z",
		},
		// Its update was started by a Foghorn before v0.3.18.
		"node-2": {IncludesMist: "unknown"},
	}
	for _, node := range resp.GetNodes() {
		if !proto.Equal(node.GetAttempt(), want[node.GetNodeId()]) || node.GetAttempt() == nil {
			t.Errorf("%s attempt = %+v, want %+v", node.GetNodeId(), node.GetAttempt(), want[node.GetNodeId()])
		}
	}
	if len(resp.GetNodes()) != 2 {
		t.Fatalf("nodes = %+v", resp.GetNodes())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// expectNoAttemptHistory answers the result and Mist send reads with no rows.
func expectNoAttemptHistory(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`name: ListLatestNodeUpdateResults`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "attempt_id", "outcome", "received_at", "components"}))
	mock.ExpectQuery(`name: ListLatestNodeMistSends`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "package", "mist_version", "last_sent_at"}))
}

var nodeUpdateStatusColumns = []string{"node_id", "target_release", "phase", "last_error", "deadline", "updated_at", "attempt_id", "attempt_includes_mist", "row_version"}
