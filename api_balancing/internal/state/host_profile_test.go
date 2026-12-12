package state

import (
	"encoding/json"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node snapshot from a replica that does not know host profiles, or one
// serialized before the newest report, never erases or rolls back the
// capability and status this replica holds; a newer one replaces them.
func TestNodeSnapshotKeepsTheNewerHostProfileStatus(t *testing.T) {
	now := time.Now()
	local := &NodeState{
		NodeID: "edge-1", HostProfileReported: true, HostProfileReportedAt: now,
		HostProfileStatus: &ipcpb.EdgeHostProfileStatus{AppliedRevision: 2}, HostProfileStatusAt: now,
	}

	var older NodeState
	if err := json.Unmarshal([]byte(`{"node_id":"edge-1","is_healthy":true}`), &older); err != nil {
		t.Fatal(err)
	}
	mergeIncomingNode(&older, local)
	if !older.HostProfileReported || older.HostProfileStatus.GetAppliedRevision() != 2 {
		t.Fatalf("after an older replica's snapshot: reported %t, status %+v; want both kept", older.HostProfileReported, older.HostProfileStatus)
	}

	stale := &NodeState{
		NodeID: "edge-1", HostProfileReported: true, HostProfileReportedAt: now.Add(-time.Minute),
		HostProfileStatus: &ipcpb.EdgeHostProfileStatus{AppliedRevision: 1}, HostProfileStatusAt: now.Add(-time.Minute),
	}
	mergeIncomingNode(stale, local)
	if stale.HostProfileStatus.GetAppliedRevision() != 2 {
		t.Fatalf("an earlier snapshot replaced the status with %+v", stale.HostProfileStatus)
	}

	newer := &NodeState{
		NodeID: "edge-1", HostProfileReported: false, HostProfileReportedAt: now.Add(time.Minute),
		HostProfileStatus: &ipcpb.EdgeHostProfileStatus{AppliedRevision: 3}, HostProfileStatusAt: now.Add(time.Minute),
	}
	mergeIncomingNode(newer, local)
	if newer.HostProfileReported || newer.HostProfileStatus.GetAppliedRevision() != 3 {
		t.Fatalf("a newer snapshot did not replace: reported %t, status %+v", newer.HostProfileReported, newer.HostProfileStatus)
	}
}
