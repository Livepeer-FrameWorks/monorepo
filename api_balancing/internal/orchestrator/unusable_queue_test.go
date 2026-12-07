package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
)

// A Mist drain under way on a node whose Helmsman then registers without a
// usable result queue is not sent: its result could be lost, and the attempt
// would end unknown and keep Mist from the node until an operator retry. The
// drain ends instead, the node returns to service and its state says why.
func TestDrainOnANodeThatLostItsQueueIsNotSentOrch(t *testing.T) {
	for _, phase := range []string{"cordoning", "draining", "drained"} {
		t.Run(phase, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
				t.Fatal(err)
			}
			prev := nodeUpdateResultsUnusable
			nodeUpdateResultsUnusable = func(string) bool { return true }
			t.Cleanup(func() { nodeUpdateResultsUnusable = prev })
			if err := ApplyMistUpdate(context.Background(), MistUpdateRequest{
				NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: "stable:v1.2.3",
				Components: desiredComponentsFromExpected(map[string]string{"mist": "v2"}),
			}.withRow(r, phase)); err != nil {
				t.Fatal(err)
			}
			if len(r.sent) != 0 {
				t.Fatalf("sent %q to a node without a result queue", r.sent)
			}
			row := r.db.row("edge-1")
			if row.phase != "idle" || !strings.Contains(row.lastError, "result queue") {
				t.Fatalf("state = %+v, want idle with the reason", row)
			}
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeNormal {
				t.Fatalf("node mode = %q, want normal", mode)
			}
		})
	}
}

// withRow saves the node in phase of a drain-required Mist update at the
// target before the request runs.
func (req MistUpdateRequest) withRow(r *rolloutOrch, phase string) MistUpdateRequest {
	r.db.setRow(req.NodeID, rolloutRowOrch{target: req.TargetRelease, phase: phase, deadline: time.Now().Add(time.Hour)})
	return req
}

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
