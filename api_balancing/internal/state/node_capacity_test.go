package state

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

func TestNodeLifecycleCannotAuthorBandwidthBudget(t *testing.T) {
	manager := NewStreamStateManager()
	defer manager.Shutdown()
	for _, reported := range []uint64{0, 134217728, 9000000000} {
		if err := manager.ApplyNodeLifecycle(context.Background(), &ipcpb.NodeLifecycleUpdate{NodeId: "edge", BwLimit: reported, IsHealthy: true}); err != nil {
			t.Fatal(err)
		}
		if got := manager.GetNodeState("edge").BWLimit; got != float64(capacity.DefaultBudget) {
			t.Errorf("reported budget %d changed authoritative default to %v", reported, got)
		}
	}
}

func TestNodeCapacityPreservesValidObservationAndFencesRevision(t *testing.T) {
	manager := NewStreamStateManager()
	defer manager.Shutdown()
	budget := DefaultNodeCapacity()
	budget.EgressBudgetBytesPerSec, budget.Revision = 300000000, 4
	manager.SetNodeCapacity("edge", budget)
	for _, update := range []*ipcpb.NodeLifecycleUpdate{
		{NodeId: "edge", IsHealthy: true, UpSpeed: 100, DownSpeed: 200, ObservedValid: proto.Bool(true)},
		{NodeId: "edge", IsHealthy: true, UpSpeed: 0, DownSpeed: 0, ObservedValid: proto.Bool(false)},
	} {
		if err := manager.ApplyNodeLifecycle(context.Background(), update); err != nil {
			t.Fatal(err)
		}
	}
	manager.SetNodeCapacity("edge", DefaultNodeCapacity())
	node := manager.GetNodeState("edge")
	if node.UpSpeed != 100 || node.DownSpeed != 200 || node.BWLimit != 300000000 || node.Capacity.GetRevision() != 4 {
		t.Fatalf("invalid report or old seed replaced trusted observation: %+v", node)
	}
	now := time.Now()
	if !manager.ShouldResendNodeCapacity("edge", proto.Uint64(3), now) || manager.ShouldResendNodeCapacity("edge", proto.Uint64(3), now.Add(time.Second)) || !manager.ShouldResendNodeCapacity("edge", proto.Uint64(3), now.Add(31*time.Second)) {
		t.Fatal("capacity mismatch re-send must be limited to once per 30 seconds")
	}
	if manager.ShouldResendNodeCapacity("edge", proto.Uint64(4), now.Add(time.Minute)) || manager.ShouldResendNodeCapacity("edge", nil, now.Add(time.Minute)) {
		t.Fatal("applied capacity or an older sidecar must not trigger a mismatch resend")
	}
	local := manager.GetNodeState("edge")
	incoming := &NodeState{NodeID: "edge", BWLimit: 9000000000}
	mergeIncomingNode(incoming, local)
	if incoming.BWLimit != 300000000 {
		t.Fatal("an older peer's report overwrote composed capacity")
	}
}

func TestPeerBudgetCannotComeFromALegacyNodeReport(t *testing.T) {
	incoming := &NodeState{NodeID: "node", BWLimit: 9000000000, MetricsObservedAt: time.Now()}
	mergeIncomingNode(incoming, nil)
	if incoming.BWLimit != float64(capacity.DefaultBudget) || incoming.Capacity == nil {
		t.Fatalf("legacy peer authored budget: %+v", incoming)
	}
	if incoming.ObservedSource != ipcpb.ObservedSource_OBSERVED_SOURCE_MIST || !incoming.ObservedValid {
		t.Fatal("legacy metric provenance was not marked MIST")
	}
}

func TestPeerCapacityAndMeasurementHaveIndependentClocks(t *testing.T) {
	now := time.Now()
	oldBudget, newBudget := DefaultNodeCapacity(), DefaultNodeCapacity()
	oldBudget.EgressBudgetBytesPerSec, oldBudget.Revision = 100000000, 1
	newBudget.EgressBudgetBytesPerSec, newBudget.Revision = 200000000, 2
	local := &NodeState{NodeID: "node", Capacity: oldBudget, BWLimit: 100000000, MetricsObservedAt: now, UpSpeed: 50000000, ObservedSource: ipcpb.ObservedSource_OBSERVED_SOURCE_MIST, ObservedValid: true, SampleWindowStartMS: 10000, SampleWindowEndMS: 20000, CapacityRevisionApplied: proto.Uint64(1)}
	incoming := &NodeState{NodeID: "node", Capacity: newBudget, BWLimit: 200000000, MetricsObservedAt: now.Add(-time.Second), UpSpeed: 75000000, ObservedSource: ipcpb.ObservedSource_OBSERVED_SOURCE_NIC, SampleWindowStartMS: 0, SampleWindowEndMS: 1000, CapacityRevisionApplied: proto.Uint64(0)}
	mergeIncomingNode(incoming, local)
	if incoming.Capacity.GetRevision() != 2 || incoming.BWLimit != 200000000 || incoming.UpSpeed != 50000000 {
		t.Errorf("budget or measurement clock regressed: %+v", incoming)
	}
	if incoming.ObservedSource != local.ObservedSource || !incoming.ObservedValid || incoming.SampleWindowEndMS != 20000 || incoming.CapacityRevisionApplied == nil || *incoming.CapacityRevisionApplied != 1 {
		t.Errorf("measurement provenance regressed: %+v", incoming)
	}
}

// A recording upload gives its bandwidth back as viewers arrive, so it neither
// fills the node for admission nor raises the estimated cost of one viewer.
func TestYieldingUploadsLeaveViewerCapacityFree(t *testing.T) {
	manager := NewStreamStateManager()
	defer manager.Shutdown()
	apply := func(update *ipcpb.NodeLifecycleUpdate) {
		t.Helper()
		if err := manager.ApplyNodeLifecycle(context.Background(), update); err != nil {
			t.Fatal(err)
		}
	}
	apply(&ipcpb.NodeLifecycleUpdate{NodeId: "edge", IsHealthy: true, UpSpeed: 124_000_000, YieldingUpSpeed: 120_000_000, ObservedValid: proto.Bool(true)})
	node := manager.GetNodeState("edge")
	if link := node.EgressLink(); link.Observed != 4_000_000 || !link.Admits(1_000_000) {
		t.Fatalf("an upload refused a viewer: %+v", link)
	}
	if node.UpSpeed != 124_000_000 {
		t.Fatalf("reported total = %v, want the measured total", node.UpSpeed)
	}
	for _, snapshot := range manager.GetBalancerSnapshotAtomic().Nodes {
		if link := snapshot.EgressLink(); snapshot.NodeID == "edge" && link.Observed != 4_000_000 {
			t.Fatalf("placement snapshot counts the upload: %+v", link)
		}
	}

	// An invalid sample keeps both halves of the last valid one.
	apply(&ipcpb.NodeLifecycleUpdate{NodeId: "edge", IsHealthy: true, ObservedValid: proto.Bool(false)})
	if link := manager.GetNodeState("edge").EgressLink(); link.Observed != 4_000_000 {
		t.Fatalf("invalid sample changed the viewer load: %+v", link)
	}

	// More upload than total cannot turn into negative load.
	apply(&ipcpb.NodeLifecycleUpdate{NodeId: "edge", IsHealthy: true, UpSpeed: 10, YieldingUpSpeed: 20, ObservedValid: proto.Bool(true)})
	if link := manager.GetNodeState("edge").EgressLink(); link.Observed != 0 {
		t.Fatalf("viewer load = %d, want 0", link.Observed)
	}

	// Real viewer traffic still fills the node.
	apply(&ipcpb.NodeLifecycleUpdate{NodeId: "edge", IsHealthy: true, UpSpeed: 124_000_000, YieldingUpSpeed: 2_500_000, ObservedValid: proto.Bool(true)})
	if manager.GetNodeState("edge").EgressLink().Admits(1_000_000) {
		t.Fatal("a node full of viewers admitted another one")
	}
}

func TestYieldingUploadsSurviveAnOlderPeerSnapshot(t *testing.T) {
	now := time.Now()
	local := &NodeState{NodeID: "edge", UpSpeed: 124_000_000, YieldingUpSpeed: 120_000_000, MetricsObservedAt: now}
	incoming := &NodeState{NodeID: "edge", UpSpeed: 5, MetricsObservedAt: now.Add(-time.Minute)}
	mergeIncomingNode(incoming, local)
	if incoming.UpSpeed != 124_000_000 || incoming.YieldingUpSpeed != 120_000_000 {
		t.Fatalf("merged speeds = %v/%v", incoming.UpSpeed, incoming.YieldingUpSpeed)
	}
}
