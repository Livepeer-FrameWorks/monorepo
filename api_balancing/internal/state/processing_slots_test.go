package state

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// A node that reports a processing class without a slot total is not
// unbounded: edge-eu-1, with HELMSMAN_MAX_TRANSCODES unset, ran 85 chapter
// finalizes at once while Foghorn still saw free capacity.
func TestCanRunClassBoundsANodeWithoutASlotTotal(t *testing.T) {
	n := &NodeState{ProcessingClasses: map[string]ClassCapacity{mist.ProcessingClassVideoTranscode: {Total: 0, Used: 85}}}
	if n.CanRunClass(mist.ProcessingClassVideoTranscode) {
		t.Fatal("node without a slot total running 85 jobs can take another one")
	}
	n.ProcessingClasses[mist.ProcessingClassVideoTranscode] = ClassCapacity{Total: 0, Used: 0}
	if !n.CanRunClass(mist.ProcessingClassVideoTranscode) {
		t.Fatal("idle node without a slot total refuses a job")
	}
}

// An edge whose Helmsman predates slot reporting still registers its CPU count
// and reports its memory; Foghorn bounds it as the edge's own Helmsman would,
// not at the two slots of a node it knows nothing about.
func TestNodeWithoutASlotTotalIsBoundedByItsCPUsAndMemory(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	sm := NewStreamStateManager()
	defer sm.Shutdown()
	sm.TouchNode("edge", true)
	sm.SetNodeCPUCores("edge", 32)
	sm.updateNodeMetrics("edge", NodeMetrics{
		CapProcessing:     true,
		RAMMax:            float64(126 * gib),
		ProcessingClasses: map[string]ClassCapacity{mist.ProcessingClassVideoTranscode: {Total: 0, Used: 0}},
	}, 0, nil)
	want := mist.DefaultProcessingSlots(32, 126*gib)
	if want <= mist.UnreportedProcessingSlots {
		t.Fatalf("fixture does not separate the derived bound %d from the fallback", want)
	}
	reserved := 0
	for sm.ReserveProcessingSlot("edge", mist.ProcessingClassVideoTranscode) {
		reserved++
		if reserved > want {
			break
		}
	}
	if reserved != want {
		t.Fatalf("32-CPU/126 GiB node without a slot total took %d jobs, want %d", reserved, want)
	}

	sm.TouchNode("bare", true)
	sm.updateNodeMetrics("bare", NodeMetrics{
		CapProcessing:     true,
		ProcessingClasses: map[string]ClassCapacity{mist.ProcessingClassVideoTranscode: {Total: 0, Used: mist.UnreportedProcessingSlots}},
	}, 0, nil)
	if sm.GetNodeState("bare").CanRunClass(mist.ProcessingClassVideoTranscode) {
		t.Fatalf("node with no slot total, CPU count or memory took more than %d jobs", mist.UnreportedProcessingSlots)
	}
}

// A replica that does not know the CPU count replicates it as 0; that keeps
// the count this replica holds.
func TestReplicatedNodeWithoutCPUCoresKeepsTheKnownCount(t *testing.T) {
	sm := NewStreamStateManager()
	defer sm.Shutdown()
	sm.TouchNode("edge", true)
	sm.SetNodeCPUCores("edge", 32)
	incoming := sm.GetNodeState("edge")
	incoming.CPUCores = 0
	sm.applyRedisChange(StateChange{Entity: StateEntityNode, Operation: StateOpUpsert, NodeID: "edge", Payload: marshalNodeState(incoming)})
	if got := sm.GetNodeState("edge").CPUCores; got != 32 {
		t.Fatalf("replicated snapshot without a CPU count left %d, want 32", got)
	}
}

// A CPU count registered after the node's first report raises its derived
// bound, which wakes the jobs waiting for a slot.
func TestRegisteredCPUCoresWakeJobsWaitingForASlot(t *testing.T) {
	sm := NewStreamStateManager()
	defer sm.Shutdown()
	sm.TouchNode("edge", true)
	sm.updateNodeMetrics("edge", NodeMetrics{
		CapProcessing:     true,
		ProcessingClasses: map[string]ClassCapacity{mist.ProcessingClassVideoTranscode: {Total: 0, Used: mist.UnreportedProcessingSlots}},
	}, 0, nil)
	woken := 0
	sm.SetProcessingCapacityHandler(func(_ string) { woken++ })
	sm.SetNodeCPUCores("edge", 32)
	if woken != 1 {
		t.Fatalf("registered CPU count raising the bound woke %d times, want 1", woken)
	}
	if !sm.GetNodeState("edge").CanRunClass(mist.ProcessingClassVideoTranscode) {
		t.Fatal("32-CPU node without a slot total stays full at the fallback bound")
	}
	sm.SetNodeCPUCores("edge", 32)
	if woken != 1 {
		t.Fatalf("unchanged CPU count woke waiting jobs: %d", woken)
	}
}
