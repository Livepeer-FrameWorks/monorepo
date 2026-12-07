package orchestrator

import (
	"context"
	"fmt"
	"slices"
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

// notStartedOrch is a result with not_started, which only a Helmsman from
// between two releases sends.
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

func TestSuccessWithNotStartedCountsAsSuccessOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("caddy=v3"), "edge-1")
	r.expectPass("edge-1: caddy")
	r.result("edge-1", &ipcpb.ComponentApplyResult{Component: "caddy", Version: "v3", Success: true, NotStarted: true})
	if row := r.db.row("edge-1"); row.phase != "idle" || row.target != "stable:v1.2.3" || row.lastError != "" {
		t.Fatalf("recorded state = %+v, want a success that also has not_started to count as a success", row)
	}
}

// not_started says nothing that a failure does not: the update failed, and
// MistServer is not sent again to the last routable node.
func TestFailedMistIsNotSentAgainToLastRoutableNodeOrch(t *testing.T) {
	for name, tc := range map[string]struct {
		components []*ipcpb.ComponentApplyResult
		reason     string
	}{
		"failed":                           {[]*ipcpb.ComponentApplyResult{appliedOrch("caddy", "v3"), failedOrch("mist")}, "wrong username or password"},
		"not started":                      {[]*ipcpb.ComponentApplyResult{appliedOrch("caddy", "v3"), notStartedOrch("mist")}, notStartedReasonOrch},
		"not started, beside another one":  {[]*ipcpb.ComponentApplyResult{notStartedOrch("caddy"), notStartedOrch("mist")}, notStartedReasonOrch},
		"not started, beside a failed one": {[]*ipcpb.ComponentApplyResult{failedOrch("caddy"), notStartedOrch("mist")}, notStartedReasonOrch},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("caddy=v3", "mist=v2"), "edge-1")
			r.expectPass("edge-1: caddy,mist")
			r.result("edge-1", tc.components...)
			if row := r.db.row("edge-1"); row.phase != "failed" || row.target != "stable:v1.2.3" || !strings.Contains(row.lastError, tc.reason) {
				t.Fatalf("recorded state = %+v, want failed with the reason", row)
			}
			if !rolloutFailed(context.Background(), "cluster-a", "stable:v1.2.3", rolloutPlan{MaxFailed: 1}) {
				t.Error("a failed update did not count towards the failure limit")
			}
			r.expectPass()
		})
	}
}

// Helmsman reports a failure when Mist refuses its login before an update. On
// the last routable node, only Mist's new version ends that for this release:
// a healthy node does not. Another release sends it again.
func TestFailedLoginCheckBlocksMistForItsReleaseOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v0.3.17", "mist=v2"), "edge-1")
	r.db.report("edge-1", "helmsman", "v0.3.17")
	r.db.report("edge-1", "mist", "v1")
	r.expectPass("edge-1: mist")
	r.result("edge-1", &ipcpb.ComponentApplyResult{
		Component: "mist", Version: "v2", Detail: "MistServer not updated, its login check failed: MistServer does not accept the configured login",
	})
	for range 3 {
		r.sm.TouchNode("edge-1", true)
		r.expectPass()
	}
	failed := r.db.row("edge-1")
	if failed.phase != "failed" || !strings.Contains(failed.lastError, "login check failed") {
		t.Fatalf("recorded state = %+v, want the failed login check", failed)
	}

	r.db.report("edge-1", "mist", "v2")
	r.expectPass()
	r.db.report("edge-1", "mist", "v1")
	failed.target = "stable:v1.2.2"
	r.db.setRow("edge-1", failed)
	r.expectPass("edge-1: mist")
}

// A component that was applied does not start its warm-up when another one of
// the same update did not start.
func TestNotStartedComponentFailsTheWholeUpdateOrch(t *testing.T) {
	for name, components := range map[string][]*ipcpb.ComponentApplyResult{
		"beside Helmsman":   {appliedOrch("helmsman", "v2"), notStartedOrch("caddy")},
		"beside MistServer": {appliedOrch("mist", "v2"), notStartedOrch("caddy")},
	} {
		for _, phase := range []string{"updating", "updating_restore"} {
			t.Run(name+", "+phase, func(t *testing.T) {
				r := newRolloutOrch(t, "{}", "edge-1")
				if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
					t.Fatal(err)
				}
				r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: phase})
				r.result("edge-1", components...)
				if row := r.db.row("edge-1"); row.phase != "failed" {
					t.Errorf("recorded state = %+v, want failed", row)
				}
				if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeDraining {
					t.Errorf("node mode = %q, want it unchanged, as after any failure", mode)
				}
			})
		}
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

// An update that is held at its send uses the budget of its pass. The other
// nodes go first, and then the held ones take turns.
func TestHeldNodesLetOtherNodesUpdateFirstOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2", "edge-3")
	var tried []string
	deliver := sendDesiredStateUpdate
	sendDesiredStateUpdate = func(nodeID, attemptID string, update *ipcpb.DesiredStateUpdate) error {
		tried = append(tried, nodeID)
		if nodeID != "edge-3" {
			return fmt.Errorf("%w: %w", control.ErrMistUpdateHeld, control.ErrNotConnected)
		}
		return deliver(nodeID, attemptID, update)
	}
	r.expectPass()
	r.expectPass()
	r.expectPass("edge-3: mist")
	r.complete("edge-3", "mist", "v2")
	for range 3 {
		r.expectPass()
	}
	if want := []string{"edge-1", "edge-2", "edge-3", "edge-1", "edge-2", "edge-1"}; !slices.Equal(tried, want) {
		t.Errorf("sends were tried for %q, want %q", tried, want)
	}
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
