package state

import (
	"encoding/json"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node snapshot from a replica that does not know the local warm-up check,
// or one serialized before the newest report, never erases or rolls back the
// capability and check this replica holds; a newer one replaces them.
func TestNodeSnapshotKeepsTheNewerLocalWarmupCheck(t *testing.T) {
	now := time.Now()
	local := &NodeState{
		NodeID: "edge-1", LocalWarmupCheckReported: true, LocalWarmupCheckReportedAt: now,
		LocalWarmupCheck: &ipcpb.LocalWarmupCheck{Ready: true, RequestId: "attempt-2"}, LocalWarmupCheckAt: now,
	}

	var older NodeState
	if err := json.Unmarshal([]byte(`{"node_id":"edge-1","is_healthy":true}`), &older); err != nil {
		t.Fatal(err)
	}
	mergeIncomingNode(&older, local)
	if !older.LocalWarmupCheckReported || older.LocalWarmupCheck.GetRequestId() != "attempt-2" {
		t.Fatalf("after an older replica's snapshot: reported %t, check %+v; want both kept", older.LocalWarmupCheckReported, older.LocalWarmupCheck)
	}

	stale := &NodeState{
		NodeID: "edge-1", LocalWarmupCheckReported: true, LocalWarmupCheckReportedAt: now.Add(-time.Minute),
		LocalWarmupCheck: &ipcpb.LocalWarmupCheck{Ready: true, RequestId: "attempt-1"}, LocalWarmupCheckAt: now.Add(-time.Minute),
	}
	mergeIncomingNode(stale, local)
	if stale.LocalWarmupCheck.GetRequestId() != "attempt-2" {
		t.Fatalf("an earlier snapshot replaced the check with %+v", stale.LocalWarmupCheck)
	}

	newer := &NodeState{
		NodeID: "edge-1", LocalWarmupCheckReported: false, LocalWarmupCheckReportedAt: now.Add(time.Minute),
		LocalWarmupCheck: &ipcpb.LocalWarmupCheck{RequestId: "attempt-3"}, LocalWarmupCheckAt: now.Add(time.Minute),
	}
	mergeIncomingNode(newer, local)
	if newer.LocalWarmupCheckReported || newer.LocalWarmupCheck.GetRequestId() != "attempt-3" {
		t.Fatalf("a newer snapshot did not replace: reported %t, check %+v", newer.LocalWarmupCheckReported, newer.LocalWarmupCheck)
	}
}

// Every node report with a check replaces it; one without keeps it.
func TestNodeLifecycleReportsReplaceAndKeepTheLocalWarmupCheck(t *testing.T) {
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeLocalWarmupCheckReported("edge-1", true)
	sm.SetNodeLocalWarmupCheck("edge-1", &ipcpb.LocalWarmupCheck{Ready: true, RequestId: "attempt-1"})
	sm.SetNodeLocalWarmupCheck("edge-1", nil)
	node := sm.GetNodeState("edge-1")
	if !node.LocalWarmupCheckReported || node.LocalWarmupCheck.GetRequestId() != "attempt-1" || node.LocalWarmupCheckAt.IsZero() {
		t.Fatalf("node %+v, want the capability and the check of attempt-1 kept over a report without one", node)
	}
	sm.SetNodeLocalWarmupCheckReported("edge-1", false)
	if sm.GetNodeState("edge-1").LocalWarmupCheckReported {
		t.Fatal("a registration without the capability kept it")
	}
}
