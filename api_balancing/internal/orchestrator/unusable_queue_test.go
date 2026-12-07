package orchestrator

import "testing"

// A node whose Helmsman registered without a usable result queue could lose
// an update's result, so no update starts on it; it updates once it
// registers with a usable queue.
func TestNoUpdateStartsOnANodeWithoutAQueueOrch(t *testing.T) {
	for name, manifest := range map[string]string{"helmsman": manifestOrch("helmsman=v2"), "mist": manifestOrch("mist=v2")} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifest, "edge-1")
			unusable := true
			prev := nodeUpdateResultsUnusable
			nodeUpdateResultsUnusable = func(string) bool { return unusable }
			t.Cleanup(func() { nodeUpdateResultsUnusable = prev })
			r.expectPass()
			if row := r.db.row("edge-1"); row.phase != "" {
				t.Fatalf("state = %+v, want nothing started", row)
			}
			unusable = false
			r.expectPass("edge-1: " + name)
		})
	}
}
