package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const notStartedReasonOrch = "MistServer did not answer"

func appliedOrch(component, version string) *ipcpb.ComponentApplyResult {
	return &ipcpb.ComponentApplyResult{Component: component, Version: version, Success: true, Detail: "artifact installed"}
}

func failedOrch(component string) *ipcpb.ComponentApplyResult {
	return &ipcpb.ComponentApplyResult{Component: component, Version: "v2", Detail: "wrong username or password"}
}

func notStartedOrch(component string) *ipcpb.ComponentApplyResult {
	return &ipcpb.ComponentApplyResult{Component: component, Version: "v2", Detail: notStartedReasonOrch, NotStarted: true}
}

// result handles the node's result for stable:v1.2.3.
func (r *rolloutOrch) result(nodeID string, components ...*ipcpb.ComponentApplyResult) {
	r.t.Helper()
	if err := control.ProcessUpdateApplyResult(&ipcpb.UpdateApplyResult{
		NodeId: nodeID, TargetRelease: "stable:v1.2.3", Components: components,
	}, nodeID, nil); err != nil {
		r.t.Fatalf("ProcessUpdateApplyResult: %v", err)
	}
}

func (r *rolloutOrch) expectNotStarted(nodeID string) {
	r.t.Helper()
	row := r.db.row(nodeID)
	if row.phase != "idle" || row.target != "" || !strings.Contains(row.lastError, notStartedReasonOrch) || !strings.Contains(row.lastError, "stable:v1.2.3") {
		r.t.Errorf("recorded state of %s = %+v, want idle without a finished release, and the reason and the release it waits for", nodeID, row)
	}
	ctx, node := context.Background(), []*state.NodeState{{NodeID: nodeID}}
	if failed, active, completed := failedTargetCount(ctx, node, "stable:v1.2.3"), activeUpdateCount(ctx, node), completedTargetCount(ctx, node, "stable:v1.2.3"); failed+active+completed != 0 {
		r.t.Errorf("%s counts as %d failed, %d active and %d completed, want none", nodeID, failed, active, completed)
	}
}

func TestNotStartedMistIsSentAgainToLastRoutableNodeOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	for range 2 {
		r.expectPass("edge-1: mist")
		r.result("edge-1", notStartedOrch("mist"))
		r.expectNotStarted("edge-1")
		if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeNormal {
			t.Fatalf("node mode = %q, want normal", mode)
		}
		if rolloutFailed(context.Background(), "cluster-a", "stable:v1.2.3", rolloutPlan{MaxFailed: 1}) {
			t.Fatal("an update that did not start reached the failure limit")
		}
	}
	// The reason stays until the update is sent, also while Mist is held.
	r.hold["edge-1"] = errHoldMissingOrch
	r.expectPass()
	delete(r.hold, "edge-1")
	r.expectPass("edge-1: mist")
}

func TestSuccessWithNotStartedCountsAsSuccessOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("caddy=v3"), "edge-1")
	r.expectPass("edge-1: caddy")
	r.result("edge-1", &ipcpb.ComponentApplyResult{Component: "caddy", Version: "v3", Success: true, NotStarted: true})
	if row := r.db.row("edge-1"); row.phase != "idle" || row.target != "stable:v1.2.3" || row.lastError != "" {
		t.Fatalf("recorded state = %+v, want a success that also has not_started to count as a success", row)
	}
}

func TestFailedMistIsNotSentAgainToLastRoutableNodeOrch(t *testing.T) {
	for name, components := range map[string][]*ipcpb.ComponentApplyResult{
		"failed": {failedOrch("mist")},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			r.expectPass("edge-1: mist")
			r.result("edge-1", components...)
			if row := r.db.row("edge-1"); row.phase != "failed" || row.target != "stable:v1.2.3" {
				t.Fatalf("recorded state = %+v, want failed", row)
			}
			if !rolloutFailed(context.Background(), "cluster-a", "stable:v1.2.3", rolloutPlan{MaxFailed: 1}) {
				t.Error("a failed update did not count towards the failure limit")
			}
			r.expectPass()
		})
	}
}

func TestNotStartedResultEndsOnlyTheDrainOfTheUpdateOrch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  state.NodeOperationalMode
		setBy string
		want  state.NodeOperationalMode
	}{
		{"drained for the update", state.NodeModeDraining, control.UpdateOrchestratorModeSetter, state.NodeModeNormal},
		{"drained by an operator", state.NodeModeDraining, "operator", state.NodeModeDraining},
		{"in maintenance by an operator", state.NodeModeMaintenance, "operator", state.NodeModeMaintenance},
		{"fenced by an earlier failure", state.NodeModeMaintenance, control.UpdateOrchestratorModeSetter, state.NodeModeMaintenance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
			r.db.report("edge-2", "mist", "v2")
			if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", tc.mode, tc.setBy); err != nil {
				t.Fatal(err)
			}
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "updating_restore"})
			r.result("edge-1", notStartedOrch("mist"))
			r.expectNotStarted("edge-1")
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != tc.want {
				t.Fatalf("node mode = %q, want %q", mode, tc.want)
			}
			if tc.setBy == control.UpdateOrchestratorModeSetter {
				r.expectPass("edge-1: mist")
			} else {
				r.expectPass()
			}
		})
	}
}

func TestNotStartedMistWaitsForTheHelmsmanAppliedWithItOrch(t *testing.T) {
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(edge.Close)
	for _, phase := range []string{"updating", "updating_restore"} {
		t.Run(phase, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.17", "mist=v2"), "edge-1")
			r.sm.SetNodeInfo("edge-1", edge.URL, true, nil, nil, "", "", nil)
			r.db.report("edge-1", "helmsman", "v0.3.16")
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: phase})
			if phase == "updating_restore" {
				if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
					t.Fatal(err)
				}
			}
			r.hold["edge-1"] = errHoldMissingOrch
			r.result("edge-1", appliedOrch("helmsman", "v0.3.17"), notStartedOrch("mist"))

			row := r.db.row("edge-1")
			if !strings.HasPrefix(row.phase, "warming") || row.target != "stable:v1.2.3" || row.expected != `{"helmsman":"v0.3.17"}` || !strings.Contains(row.lastError, notStartedReasonOrch) {
				t.Fatalf("recorded state = %+v, want only Helmsman's warm-up, with the reason Mist did not start", row)
			}
			delete(r.hold, "edge-1")
			r.expectPass() // Helmsman still reports its previous version.

			if phase == "updating_restore" {
				return // Completing this phase pushes the mode over a connection.
			}
			r.db.report("edge-1", "helmsman", "v0.3.17")
			r.sm.TouchNode("edge-1", true)
			r.hold["edge-1"] = errHoldMissingOrch
			r.expectPass() // The connection may not receive Mist.
			if row := r.db.row("edge-1"); row.phase != "idle" {
				t.Fatalf("recorded state = %+v, want Helmsman's warm-up to be complete", row)
			}
			delete(r.hold, "edge-1")
			r.expectPass("edge-1: mist")
		})
	}
}

// Neither result changes anything that a running warm-up checks.
func TestNotStartedResultKeepsARunningWarmupOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("caddy=v3", "mist=v2"), "edge-1")
	for _, phase := range []string{"warming", "warming_restore"} {
		for _, components := range [][]*ipcpb.ComponentApplyResult{
			{notStartedOrch("mist")},
			{appliedOrch("caddy", "v3"), notStartedOrch("mist")},
		} {
			before := rolloutRowOrch{target: "stable:v1.2.3", phase: phase, expected: `{"mist":"v2"}`}
			r.db.setRow("edge-1", before)
			r.result("edge-1", components...)
			if row := r.db.row("edge-1"); row != before {
				t.Fatalf("recorded state = %+v, want the running warm-up kept: %+v", row, before)
			}
		}
	}
}

func TestNotStartedComponentIsSentAfterTheOtherWasAppliedOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("caddy=v3", "mist=v2"), "edge-1")
	r.expectPass("edge-1: caddy,mist")
	r.result("edge-1", appliedOrch("caddy", "v3"), notStartedOrch("mist"))
	r.expectNotStarted("edge-1")
	r.db.report("edge-1", "caddy", "v3")
	r.expectPass("edge-1: mist")
}

func TestNotStartedNodesLetOtherNodesUpdateFirstOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2", "edge-3")
	r.expectPass("edge-1: mist")
	r.result("edge-1", notStartedOrch("mist"))
	r.expectPass("edge-2: mist")
	r.result("edge-2", notStartedOrch("mist"))
	r.expectPass("edge-3: mist")
	r.complete("edge-3", "mist", "v2")
	// Only nodes whose update did not start are left. They take turns.
	for _, nodeID := range []string{"edge-1", "edge-2", "edge-1"} {
		r.expectPass(nodeID + ": mist")
		r.result(nodeID, notStartedOrch("mist"))
	}
	r.expectPass("edge-2: mist")
	r.expectPass() // An update that is in progress still uses the budget.
}

func TestNotStartedResultForAnotherReleaseOrPhaseIsRejectedOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	for _, row := range []rolloutRowOrch{
		{target: "stable:v1.2.4", phase: "updating"},
		{target: "stable:v1.2.3", phase: "idle"},
		{target: "stable:v1.2.3", phase: "failed", lastError: "apply failed"},
		{target: "stable:v1.2.3", phase: "draining"},
	} {
		r.db.setRow("edge-1", row)
		r.result("edge-1", notStartedOrch("mist"))
		if got := r.db.row("edge-1"); got != row {
			t.Errorf("recorded state = %+v, want it unchanged: %+v", got, row)
		}
	}
}
