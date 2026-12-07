package orchestrator

import (
	"context"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const releaseOrch = "stable:v1.2.3"

// newerStartOrch is an update that another replica starts while a pass runs.
func newerStartOrch() rolloutRowOrch {
	return rolloutRowOrch{
		target: releaseOrch, phase: "updating", expected: `{"mist":"v2"}`,
		deadline: time.Now().Add(time.Hour).Truncate(time.Microsecond),
	}
}

// startNewerAfterRead saves newer once, right after the first read of the
// update state made inside frame.
func (r *rolloutOrch) startNewerAfterRead(frame string, newer rolloutRowOrch) *bool {
	started := new(bool)
	r.db.afterProgressRead = func() {
		if !*started && strings.Contains(string(debug.Stack()), frame) {
			*started = true
			r.db.saveRow("edge-1", newer)
		}
	}
	return started
}

// Each phase that a pass saves is saved only over the state it was decided on.
// A start that another replica saves in between stays, and so does the mode.
func TestDeadlineSaveDoesNotReplaceANewerStartOrch(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		before      rolloutRowOrch
		disconnect  bool
	}{
		{"update deadline", "orchestrator.ApplyDirectUpdate", rolloutRowOrch{
			target: releaseOrch, phase: "updating", expected: `{"mist":"v2"}`, deadline: time.Now().Add(-time.Second).Truncate(time.Microsecond),
		}, false},
		{"warm-up deadline", "orchestrator.ApplyMistUpdate", rolloutRowOrch{
			target: releaseOrch, phase: "warming", expected: `{"mist":"v2"}`, deadline: time.Now().Add(-time.Second).Truncate(time.Microsecond),
		}, false},
		{"warm-up deadline of a disconnected node", "orchestrator.followSentUpdates", rolloutRowOrch{
			target: releaseOrch, phase: "warming", expected: `{"helmsman":"v2"}`, deadline: time.Now().Add(-time.Second).Truncate(time.Microsecond),
		}, true},
		{"warm-up deadline, followed from the saved rows", "orchestrator.followSentUpdates", rolloutRowOrch{
			target: releaseOrch, phase: "warming", expected: `{"mist":"v2"}`, deadline: time.Now().Add(-time.Second).Truncate(time.Microsecond),
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
			r.db.report("edge-2", "mist", "v2")
			r.db.setRow("edge-1", tc.before)
			if tc.disconnect {
				r.sm.MarkNodeDisconnected("edge-1")
			}
			newer := newerStartOrch()
			started := r.startNewerAfterRead(tc.frame, newer)
			// A fence of edge-1 is pushed to an edge that this stand-in does
			// not have, so its error only shows that the fence was tried.
			var err error
			if tc.frame == "orchestrator.followSentUpdates" {
				err = ReconcileReleaseTargets(context.Background(), r.qm)
			} else {
				err = reconcileTarget(context.Background(), r.qm, &quartermasterpb.ClusterReleaseTarget{
					ClusterId: "cluster-a", Channel: "stable", TargetVersion: "v1.2.3", RolloutPlanJson: `{"batch_size":1}`,
				})
			}
			if err != nil {
				t.Logf("reconcile: %v", err)
			}
			if !*started {
				t.Fatalf("precondition: no read of the update state in %s", tc.frame)
			}
			if row := r.db.row("edge-1"); row != newer {
				t.Errorf("state = %+v, want the newer start %+v", row, newer)
			}
			if control.NodeFencedByUpdateOrchestrator("edge-1") {
				t.Error("the node was fenced for an update that another one replaced")
			}
		})
	}
}

// The warm-up ends between the pass that read it and the helper that reads the
// state again.
func TestWarmupThatEndsDuringAPassStartsNoDrainOrch(t *testing.T) {
	for _, ended := range []string{"idle", "failed"} {
		t.Run(ended, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			r.db.report("edge-1", "mist", "v2")
			r.db.setRow("edge-1", rolloutRowOrch{
				target: releaseOrch, phase: "warming", expected: `{"mist":"v2"}`, deadline: time.Now().Add(time.Minute),
			})
			changed := false
			drained := false
			r.db.afterProgressRead = func() {
				stack := string(debug.Stack())
				if !changed && strings.Contains(stack, "orchestrator.reconcileWarmups") && !strings.Contains(stack, "orchestrator.ApplyMistUpdate") {
					changed = true
					r.db.saveRow("edge-1", rolloutRowOrch{target: releaseOrch, phase: ended})
				}
				drained = drained || r.sm.GetNodeOperationalMode("edge-1") == state.NodeModeDraining
			}
			sent := r.pass()
			if !changed {
				t.Fatal("the pass did not read the warm-up")
			}
			if drained || r.sm.GetNodeOperationalMode("edge-1") == state.NodeModeDraining {
				t.Errorf("the node was drained for a warm-up that had ended (sent %q, state now %+v)", sent, r.db.row("edge-1"))
			}
		})
	}
}

// A second copy of one result changes nothing that the first one saved.
func TestRepeatedResultOfOneAttemptIsHarmlessOrch(t *testing.T) {
	for name, result := range map[string]*ipcpb.ComponentApplyResult{
		"not started":          notStartedOrch("mist"),
		"failed":               failedOrch("mist"),
		"applied without Mist": appliedOrch("caddy", "v3"),
		"applied Helmsman":     appliedOrch("helmsman", "v3"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			r.expectPass("edge-1: mist")
			r.result("edge-1", result)
			first := r.db.row("edge-1")
			r.result("edge-1", result)
			second := r.db.row("edge-1")
			if second.phase != first.phase || second.target != first.target || second.lastError != first.lastError || second.expected != first.expected {
				t.Errorf("after the second copy = %+v, want %+v", second, first)
			}
		})
	}
}

// A saved deadline identifies an attempt only if nothing replaces it after that
// attempt was sent. Every replica reconciles. One that may not send Mist still
// starts the other components, and its start is conditional on the state that
// it read.
func TestDeadlineOfASentMistUpdateIsKeptOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2", "caddy=v3"), "edge-1")
	var mistDeadline any
	send := sendDesiredStateUpdate
	sendDesiredStateUpdate = func(nodeID, attemptID string, update *ipcpb.DesiredStateUpdate) error {
		if desiredComponentsInclude(update.GetComponents(), "mist") {
			mistDeadline = r.db.row(nodeID).deadline
		}
		return send(nodeID, attemptID, update)
	}
	var owner []string
	r.db.afterProgressRead = func() {
		if owner != nil || !strings.Contains(string(debug.Stack()), "orchestrator.ApplyDirectUpdate") {
			return
		}
		// The other replica has read the state and has not saved its start.
		delete(r.hold, "edge-1")
		owner = []string{}
		owner = append(owner, r.pass()...)
		r.hold["edge-1"] = errHoldUndecidedOrch
		r.sent = nil
	}
	r.hold["edge-1"] = errHoldUndecidedOrch
	other := r.pass()
	t.Logf("owner sent %q, the other replica sent %q", owner, other)
	if mistDeadline == nil {
		t.Fatal("the owner did not send Mist")
	}
	if saved := r.db.row("edge-1").deadline; saved != mistDeadline {
		t.Errorf("saved deadline = %v, want %v of the Mist update that was sent", saved, mistDeadline)
	}
}

// A late result of an earlier attempt does not end the drain of the next one.
func TestLateResultDoesNotEndTheNextAttemptsDrainOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
	if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
		t.Fatal(err)
	}
	r.db.setRow("edge-1", rolloutRowOrch{target: releaseOrch, phase: "drained", deadline: time.Now().Add(time.Hour)})
	if err := ApplyMistUpdate(context.Background(), MistUpdateRequest{
		NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: releaseOrch, Components: drainRequiredMist(),
	}); err != nil {
		t.Fatal(err)
	}
	if row := r.db.row("edge-1"); row.phase != "updating_restore" {
		t.Fatalf("recorded state = %+v, want attempt B to be sent", row)
	}
	r.result("edge-1", notStartedOrch("mist"))
	if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeDraining {
		t.Errorf("node mode during attempt B = %q, want draining", mode)
	}
}
