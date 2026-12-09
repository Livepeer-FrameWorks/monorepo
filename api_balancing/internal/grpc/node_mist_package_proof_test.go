package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Rollout status carries each node's newest check of its installed MistServer.
func TestListNodeUpdateStatusShowsTheMistPackageProof(t *testing.T) {
	srv, mock := newLifecycleServer(t)
	sm := seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1")
	sm.SetNodeConnectionInfo(context.Background(), "node-2", "10.0.0.2", "tenant-owner", "cluster-1", nil)
	sm.SetNodeMistPackageProof("node-1", &ipcpb.MistPackageProof{
		State: "mismatch", Version: "v3.10.2", ListSha256: "ab", FilesChecked: 40, FilesFailed: 1,
		Failures: []string{"bin/MistInHLS: missing"}, RequestId: "attempt-1", CheckedAtUnix: 1765000000,
	})
	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WillReturnRows(sqlmock.NewRows(nodeUpdateStatusColumns))
	mock.ExpectQuery(`FROM foghorn\.node_components`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "component", "current_version"}))
	expectNoAttemptHistory(mock)

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.ListNodeUpdateStatus(ctx, &foghorncontrolpb.ListNodeUpdateStatusRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatal(err)
	}
	proofs := map[string]*foghorncontrolpb.NodeMistPackageProof{}
	for _, node := range resp.GetNodes() {
		proofs[node.GetNodeId()] = node.GetMistPackageProof()
	}
	got := proofs["node-1"]
	if got.GetState() != "mismatch" || got.GetVersion() != "v3.10.2" || got.GetFilesChecked() != 40 || got.GetFilesFailed() != 1 ||
		len(got.GetFailures()) != 1 || got.GetRequestId() != "attempt-1" || got.GetListSha256() != "ab" || got.GetCheckedAtUnix() != 1765000000 {
		t.Fatalf("node-1 proof %+v, want the reported check", got)
	}
	if proofs["node-2"] != nil {
		t.Fatalf("node-2 proof %+v, want none for a node that reported none", proofs["node-2"])
	}
}
