package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
)

// expire moves the node's saved deadline into the past, as waiting would.
func (r *rolloutOrch) expire(nodeID string) {
	r.t.Helper()
	row := r.db.row(nodeID)
	if row.deadline == nil {
		r.t.Fatalf("no saved deadline to expire: %+v", row)
	}
	row.deadline = time.Now().Add(-time.Second)
	r.db.setRow(nodeID, row)
}

// sentAnyMist reports whether one of the delivered updates carried Mist.
func sentAnyMist(sent []string) bool {
	for _, update := range sent {
		if strings.Contains(update, "mist") {
			return true
		}
	}
	return false
}

// The ways in which an attempt that included Mist ends without a success.
var mistAttemptFailuresOrch = []struct {
	name string
	fail func(r *rolloutOrch)
}{
	{"failed result", func(r *rolloutOrch) { r.result("edge-1", failedOrch("mist")) }},
	{"unknown result", func(r *rolloutOrch) { r.expire("edge-1"); r.expectPass() }},
	{"late successful result", func(r *rolloutOrch) {
		r.expire("edge-1")
		r.expectPass()
		r.result("edge-1", appliedOrch("mist", "v2"))
	}},
}

// failedMistAttemptOrch sends Mist to edge-1 and ends that attempt with fail.
// edge-2, when present, already runs the release and stays routable.
func failedMistAttemptOrch(t *testing.T, edges int, fail func(r *rolloutOrch)) *rolloutOrch {
	t.Helper()
	nodes := []string{"edge-1"}
	if edges == 2 {
		nodes = append(nodes, "edge-2")
	}
	r := newRolloutOrch(t, manifestOrch("mist=v2"), nodes...)
	if edges == 2 {
		r.db.report("edge-2", "mist", "v2")
	}
	r.expectPass("edge-1: mist")
	fail(r)
	if row := r.db.row("edge-1"); row.phase != "failed" || row.target != "stable:v1.2.3" {
		t.Fatalf("precondition: state = %+v, want the attempt failed", row)
	}
	if edges == 2 && control.NodeIsClusterLastRoutable("edge-1") {
		t.Fatal("precondition: edge-1 is the cluster's last routable node")
	}
	return r
}

// A Mist attempt that failed or whose outcome is unknown may still run on the
// edge. Foghorn never sends Mist to that node again by itself for the same
// target, whatever the number of edges: only a target change does.
func TestFailedMistIsNotSentAgainWithTwoEdgesOrch(t *testing.T) {
	for _, edges := range []int{1, 2} {
		for _, tc := range mistAttemptFailuresOrch {
			t.Run(fmt.Sprintf("%d edges/%s", edges, tc.name), func(t *testing.T) {
				r := failedMistAttemptOrch(t, edges, tc.fail)
				var sent []string
				for range 5 {
					sent = append(sent, r.pass()...)
				}
				if sentAnyMist(sent) {
					t.Errorf("Mist was sent again after an attempt without a success: %q; state %+v", sent, r.db.row("edge-1"))
				}
			})
		}
	}
}

// Nothing that keeps the target lets Foghorn send Mist again after an attempt
// whose outcome is unknown.
func TestFailedMistStaysUnsentWhateverHappensOrch(t *testing.T) {
	setMode := func(r *rolloutOrch, mode state.NodeOperationalMode, by string) {
		r.t.Helper()
		if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", mode, by); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, action := range []struct {
		name string
		act  func(r *rolloutOrch)
	}{
		{"nothing", func(*rolloutOrch) {}},
		{"later Mist success", func(r *rolloutOrch) { r.result("edge-1", appliedOrch("mist", "v2")) }},
		{"later Mist failure", func(r *rolloutOrch) { r.result("edge-1", failedOrch("mist")) }},
		{"disconnect and reconnect", func(r *rolloutOrch) {
			r.sm.MarkNodeDisconnected("edge-1")
			r.pass()
			r.sm.TouchNode("edge-1", true)
		}},
		{"operator maintenance, then normal", func(r *rolloutOrch) {
			setMode(r, state.NodeModeMaintenance, "operator")
			r.pass()
			setMode(r, state.NodeModeNormal, "operator")
		}},
		{"operator lifts an update fence", func(r *rolloutOrch) {
			setMode(r, state.NodeModeMaintenance, control.UpdateOrchestratorModeSetter)
			r.pass()
			setMode(r, state.NodeModeNormal, "operator")
		}},
		{"same version republished with other files", func(r *rolloutOrch) {
			r.manifest = strings.ReplaceAll(r.manifest, "sha256:bb", "sha256:cc")
		}},
		{"a second routable edge joins", func(r *rolloutOrch) {
			seedNativeNodeOrch(r.sm, "edge-2", "cluster-a")
			r.db.report("edge-2", "mist", "v2")
		}},
	} {
		t.Run(action.name, func(t *testing.T) {
			r := failedMistAttemptOrch(t, 1, mistAttemptFailuresOrch[1].fail)
			action.act(r)
			var sent []string
			for range 3 {
				sent = append(sent, r.pass()...)
			}
			if sentAnyMist(sent) {
				t.Errorf("Mist was sent again after an attempt with an unknown outcome: %q; state %+v", sent, r.db.row("edge-1"))
			}
		})
	}
}
