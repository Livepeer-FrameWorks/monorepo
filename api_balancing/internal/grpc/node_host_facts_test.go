package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// The host facts a node's lifecycle report carries reach node health, and a
// later report without them (an older sidecar) keeps the recorded facts.
func TestGetNodeHealth_ReportsHostFacts(t *testing.T) {
	srv, mock := newLifecycleServer(t)
	sm := seedHealthyNode(t, "node-1", "tenant-owner", "cluster-1")
	nnp, mptcp, domain := false, true, false
	sm.SetNodeHostFacts("node-1", &ipcpb.EdgeHostFacts{
		KernelVersion: "6.12.1", LandlockAbi: 6, MptcpEnabled: &mptcp, ShmSizeBytes: 1 << 30,
		MistNoNewPrivileges: &nnp, MistEnvironmentRead: true, MistSandboxEnv: map[string]string{"MIST_ALLOWED_COMMANDS": "ffmpeg"},
		FfmpegPath: "/usr/bin/ffmpeg", MistInstalledControllerSha256: "aa", MistRunningControllerSha256: "bb", HasEdgeDomain: &domain,
	})
	sm.SetNodeHostFacts("node-1", nil)
	mock.ExpectQuery(`SELECT component, COALESCE\(current_version`).WithArgs("node-1").WillReturnRows(sqlmock.NewRows([]string{"component", "version"}))

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.GetNodeHealth(ctx, &foghorncontrolpb.GetNodeHealthRequest{NodeId: "node-1"})
	if err != nil {
		t.Fatal(err)
	}
	facts := resp.GetHostFacts()
	if facts == nil || facts.GetKernelVersion() != "6.12.1" || facts.GetLandlockAbi() != 6 || facts.MptcpEnabled == nil || !facts.GetMptcpEnabled() ||
		facts.MistNoNewPrivileges == nil || facts.GetMistNoNewPrivileges() || facts.HasEdgeDomain == nil || facts.GetHasEdgeDomain() ||
		facts.GetMistSandboxEnv()["MIST_ALLOWED_COMMANDS"] != "ffmpeg" || facts.GetMistRunningControllerSha256() != "bb" {
		t.Fatalf("host facts in node health = %v", facts)
	}
}
