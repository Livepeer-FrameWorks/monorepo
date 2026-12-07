package orchestrator

import (
	"testing"
	"time"
)

// While a cluster's control moves to another cell, no edge update starts
// there: the new cell has none of this cell's saved updates. An update
// already sent still ends at its deadline. Once the move is over, updates
// start again.
func TestNoUpdateStartsWhileTheClusterControlMovesOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1", "edge-2")
	r.switching = true
	r.db.setRow("edge-2", rolloutRowOrch{
		target: "stable:v1.2.3", phase: "updating", expected: `{"helmsman":"v2"}`, deadline: time.Now().Add(-time.Second), attemptID: "a1",
	})
	if sent := r.reconcileAll(); len(sent) != 0 {
		t.Fatalf("delivered %q while the cluster's control moves", sent)
	}
	if row := r.db.row("edge-2"); row.phase != "failed" {
		t.Fatalf("sent update = %+v, want it ended at its deadline", row)
	}
	if row := r.db.row("edge-1"); row.phase != "" {
		t.Fatalf("edge-1 = %+v, want nothing started", row)
	}
	r.switching = false
	if sent := r.reconcileAll(); len(sent) != 1 {
		t.Fatalf("delivered %q after the move, want one start", sent)
	}
}

// A hold that commits after a pass read its targets still stops that pass's
// starts: the target is read again right before each start is saved.
func TestHoldDuringAPassStopsItsStartsOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	r.switchAfterReads = 1
	if sent := r.reconcileAll(); len(sent) != 0 {
		t.Fatalf("delivered %q after the hold committed", sent)
	}
	if row := r.db.row("edge-1"); row.phase != "" {
		t.Fatalf("edge-1 = %+v, want nothing started", row)
	}
}
