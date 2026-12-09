package state

import (
	"encoding/json"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node snapshot from a replica that does not know the Mist package proof
// (or one serialized before the newest report) never erases or rolls back the
// capability and proof this replica holds; a newer one replaces them.
func TestNodeSnapshotKeepsTheNewerMistPackageProof(t *testing.T) {
	now := time.Now()
	local := &NodeState{
		NodeID: "edge-1", MistPackageProofReported: true, MistPackageProofReportedAt: now,
		MistPackageProof: &ipcpb.MistPackageProof{State: "verified", RequestId: "attempt-2"}, MistPackageProofAt: now,
	}

	// An older replica's snapshot has none of the fields.
	var older NodeState
	if err := json.Unmarshal([]byte(`{"node_id":"edge-1","is_healthy":true}`), &older); err != nil {
		t.Fatal(err)
	}
	mergeIncomingNode(&older, local)
	if !older.MistPackageProofReported || older.MistPackageProof.GetRequestId() != "attempt-2" {
		t.Fatalf("after an older replica's snapshot: reported %t, proof %+v; want both kept", older.MistPackageProofReported, older.MistPackageProof)
	}

	stale := &NodeState{
		NodeID: "edge-1", MistPackageProofReported: true, MistPackageProofReportedAt: now.Add(-time.Minute),
		MistPackageProof: &ipcpb.MistPackageProof{State: "verified", RequestId: "attempt-1"}, MistPackageProofAt: now.Add(-time.Minute),
	}
	mergeIncomingNode(stale, local)
	if stale.MistPackageProof.GetRequestId() != "attempt-2" {
		t.Fatalf("an earlier snapshot replaced the proof with %+v", stale.MistPackageProof)
	}

	newer := &NodeState{
		NodeID: "edge-1", MistPackageProofReported: false, MistPackageProofReportedAt: now.Add(time.Minute),
		MistPackageProof: &ipcpb.MistPackageProof{State: "mismatch", RequestId: "attempt-3"}, MistPackageProofAt: now.Add(time.Minute),
	}
	mergeIncomingNode(newer, local)
	if newer.MistPackageProofReported || newer.MistPackageProof.GetState() != "mismatch" {
		t.Fatalf("a newer snapshot did not replace: reported %t, proof %+v", newer.MistPackageProofReported, newer.MistPackageProof)
	}
}

func TestNodeMistPackageProofReportsReplaceAndKeep(t *testing.T) {
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeMistPackageProofReported("edge-1", true)
	sm.SetNodeMistPackageProof("edge-1", &ipcpb.MistPackageProof{State: "verified", RequestId: "attempt-1"})
	sm.SetNodeMistPackageProof("edge-1", nil)
	node := sm.GetNodeState("edge-1")
	if !node.MistPackageProofReported || node.MistPackageProof.GetRequestId() != "attempt-1" || node.MistPackageProofAt.IsZero() {
		t.Fatalf("node %+v, want the capability and the proof of attempt-1 kept over a report without one", node)
	}
	sm.SetNodeMistPackageProofReported("edge-1", false)
	if sm.GetNodeState("edge-1").MistPackageProofReported {
		t.Fatal("a registration without the capability kept it")
	}
}
