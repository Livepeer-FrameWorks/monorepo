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
