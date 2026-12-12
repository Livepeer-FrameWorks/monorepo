package control

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

func resetHostProfileSendsForTest(t *testing.T) {
	t.Helper()
	reset := func() {
		hostProfileSends.Lock()
		hostProfileSends.last = make(map[string]time.Time)
		hostProfileSends.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

func sentHostProfiles(stream *fakeControlStream) []*ipcpb.EdgeHostProfile {
	var out []*ipcpb.EdgeHostProfile
	for _, msg := range stream.sent {
		if p := msg.GetHostProfile(); p != nil {
			out = append(out, p)
		}
	}
	return out
}

// Foghorn's half of the flow: a Helmsman that registered with host_profile
// gets the desired profile over its connection until its report shows it
// received that revision; the report then decides the node's state, and only
// a reported applied revision counts as applied.
func TestHostProfileIsDeliveredUntilReceivedAndAppliedOnlyWhenReported(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	ensureRegistry(t)
	resetHostProfileSendsForTest(t)
	stream := &fakeControlStream{}
	installConn("edge-1", &conn{stream: stream, release: make(chan struct{}), registeredAt: time.Now()})
	sm.SetNodeInfo("edge-1", "https://edge-1.example/view", true, nil, nil, "", "", nil)
	sm.TouchNode("edge-1", true)
	sm.SetNodeHostProfileReported("edge-1", true)

	if !HostProfileDue(sm.GetNodeState("edge-1")) {
		t.Fatal("a node that never received the profile is not due")
	}
	if !SendHostProfile("edge-1") {
		t.Fatal("profile not sent")
	}
	if SendHostProfile("edge-1") {
		t.Fatal("profile sent twice within HostProfileSendEvery")
	}
	sent := sentHostProfiles(stream)
	if len(sent) != 1 || !proto.Equal(sent[0], edgehostprofile.Desired()) {
		t.Fatalf("sent %v, want the desired profile once", sent)
	}

	// Helmsman spooled it; the helper has not run yet.
	if err := sm.ApplyNodeLifecycle(context.Background(), &ipcpb.NodeLifecycleUpdate{
		NodeId: "edge-1", IsHealthy: true,
		HostProfileStatus: &ipcpb.EdgeHostProfileStatus{DesiredRevision: edgehostprofile.Revision, State: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING},
	}); err != nil {
		t.Fatal(err)
	}
	node := sm.GetNodeState("edge-1")
	if HostProfileDue(node) {
		t.Fatal("a node that reported the desired revision is still due")
	}
	if got := edgehostprofile.Classify(edgehostprofile.Revision, node.HostProfileStatus); got != edgehostprofile.StatePending {
		t.Fatalf("received but not applied counts as %s", got)
	}

	// A report without a status (the restart announcement) keeps the last one.
	if err := sm.ApplyNodeLifecycle(context.Background(), &ipcpb.NodeLifecycleUpdate{NodeId: "edge-1", IsHealthy: true}); err != nil {
		t.Fatal(err)
	}
	if sm.GetNodeState("edge-1").HostProfileStatus == nil {
		t.Fatal("a report without a host profile status erased the recorded one")
	}

	if err := sm.ApplyNodeLifecycle(context.Background(), &ipcpb.NodeLifecycleUpdate{
		NodeId: "edge-1", IsHealthy: true,
		HostProfileStatus: &ipcpb.EdgeHostProfileStatus{DesiredRevision: edgehostprofile.Revision, AppliedRevision: edgehostprofile.Revision, State: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_APPLIED},
	}); err != nil {
		t.Fatal(err)
	}
	if got := edgehostprofile.Classify(edgehostprofile.Revision, sm.GetNodeState("edge-1").HostProfileStatus); got != edgehostprofile.StateApplied {
		t.Fatalf("applied report counts as %s", got)
	}
}

func TestHostProfileGoesOnlyToCapableConnectedNodesThisReplicaHolds(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	ensureRegistry(t)
	resetHostProfileSendsForTest(t)

	sm.SetNodeInfo("old-helmsman", "", true, nil, nil, "", "", nil)
	sm.TouchNode("old-helmsman", true)
	sm.SetNodeHostProfileReported("old-helmsman", false)
	if HostProfileDue(sm.GetNodeState("old-helmsman")) {
		t.Fatal("a Helmsman without host_profile is due")
	}

	sm.SetNodeInfo("unhealthy", "", false, nil, nil, "", "", nil)
	sm.SetNodeHostProfileReported("unhealthy", true)
	if HostProfileDue(sm.GetNodeState("unhealthy")) {
		t.Fatal("an unhealthy node is due")
	}

	// Held by another replica: nothing is sent from here.
	if SendHostProfile("elsewhere") {
		t.Fatal("sent to a node this replica holds no connection for")
	}
}
