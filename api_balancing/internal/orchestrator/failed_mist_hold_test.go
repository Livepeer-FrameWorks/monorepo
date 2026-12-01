package orchestrator

import (
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/control"
)

// A failed update blocks Mist on the cluster's last routable node. A replica
// that holds Mist back must not send the rest either: its success would clear
// the failure, and the replica that owns the connection would send Mist again.
func TestHeldMistKeepsFailedUpdateOfLastRoutableNode(t *testing.T) {
	for name, hold := range map[string]error{
		"no hold":                         nil,
		"not the owner":                   fmt.Errorf("%w: %w", control.ErrMistUpdateHeld, control.ErrNotConnected),
		"connection lacks the Mist login": errHoldMissingOrch,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2", "caddy=v2"), "edge-1")
			failed := rolloutRowOrch{target: "stable:v1.2.3", phase: "failed"}
			r.db.setRow("edge-1", failed)
			if hold != nil {
				r.hold["edge-1"] = hold
			}
			r.expectPass()
			delete(r.hold, "edge-1")
			r.expectPass()
			if row := r.db.row("edge-1"); row.phase != failed.phase || row.target != failed.target {
				t.Errorf("row = %+v, want it to stay failed for %s", row, failed.target)
			}
		})
	}
}
