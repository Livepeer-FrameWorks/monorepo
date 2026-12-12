package orchestrator

import (
	"context"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestDeliverHostProfilesSendsOnlyToTheClustersNodesThatLackIt(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	var sent []string
	prev := sendHostProfile
	sendHostProfile = func(nodeID string) bool { sent = append(sent, nodeID); return true }
	t.Cleanup(func() { sendHostProfile = prev })

	node := func(id, cluster string, status *ipcpb.EdgeHostProfileStatus) {
		sm.SetNodeInfo(id, "", true, nil, nil, "", "", nil)
		sm.TouchNode(id, true)
		sm.SetNodeConnectionInfo(context.Background(), id, "", "", cluster, nil)
		sm.SetNodeHostProfileReported(id, true)
		sm.SetNodeHostProfileStatus(id, status)
	}
	node("never-received", "media-eu-1", nil)
	node("received-older", "media-eu-1", &ipcpb.EdgeHostProfileStatus{DesiredRevision: edgehostprofile.Revision - 1})
	node("received", "media-eu-1", &ipcpb.EdgeHostProfileStatus{DesiredRevision: edgehostprofile.Revision})
	node("other-cluster", "media-us-1", nil)

	deliverHostProfiles("media-eu-1")
	slices.Sort(sent)
	if !slices.Equal(sent, []string{"never-received", "received-older"}) {
		t.Fatalf("sent to %v", sent)
	}
}
