package orchestrator

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
)

// readyWarmupProbe answers every warm-up probe of the edge with 200.
func readyWarmupProbe(t *testing.T) {
	t.Helper()
	t.Cleanup(control.SetupTestWarmupProbe(func(*http.Request, bool) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
}

// A sent update ends at its deadline whatever happens to its target or node:
// a pause, a release that went missing, or a node that Foghorn forgot.
func TestPausedTargetStillExpiresASentUpdateOrch(t *testing.T) {
	expired := func() any { return time.Now().Add(-time.Second).Truncate(time.Microsecond) }
	// edge-1 runs the release, so the forgotten node is the only one to follow.
	upToDate := func(r *rolloutOrch) { r.db.report("edge-1", "mist", "v2") }
	for _, tc := range []struct {
		name  string
		node  string
		row   rolloutRowOrch
		setup func(r *rolloutOrch)
		want  string
	}{
		{"update, target paused", "edge-1",
			rolloutRowOrch{target: releaseOrch, phase: "updating", expected: `{"mist":"v2"}`, deadline: expired()},
			func(r *rolloutOrch) { r.paused = true }, "update apply result deadline reached"},
		{"update, release missing", "edge-1",
			rolloutRowOrch{target: releaseOrch, phase: "updating", expected: `{"mist":"v2"}`, deadline: expired()},
			func(r *rolloutOrch) { r.noRelease = true }, "update apply result deadline reached"},
		{"update, node forgotten", "edge-9",
			rolloutRowOrch{target: releaseOrch, phase: "updating_restore", expected: `{"mist":"v2"}`, deadline: expired()},
			upToDate, "update apply result deadline reached"},
		{"update of an earlier target, target paused", "edge-1",
			rolloutRowOrch{target: "stable:v1.2.2", phase: "updating", expected: `{"mist":"v1"}`, deadline: expired()},
			func(r *rolloutOrch) { r.paused = true }, "update apply result deadline reached"},
		{"Helmsman warm-up, node forgotten", "edge-9",
			rolloutRowOrch{target: releaseOrch, phase: "warming", expected: `{"helmsman":"v2"}`, deadline: expired()},
			upToDate, control.HelmsmanReconnectFailure},
		{"Mist warm-up, target paused", "edge-1",
			rolloutRowOrch{target: releaseOrch, phase: "warming", expected: `{"mist":"v2"}`, deadline: expired()},
			func(r *rolloutOrch) { r.paused = true }, "warmup deadline reached: fresh heartbeat pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			r.db.setRow(tc.node, tc.row)
			tc.setup(r)
			if sent := r.reconcileAll(); len(sent) != 0 {
				t.Errorf("sent %q, want nothing", sent)
			}
			row := r.db.row(tc.node)
			if row.phase != "failed" || row.lastError != tc.want || row.target != tc.row.target {
				t.Errorf("state = %+v, want failed for %s with %q", row, tc.row.target, tc.want)
			}
		})
	}
}

// A warm-up that fails at its deadline names what it still waited for, here a
// warm-up probe that could not connect, as a customer's edge at a private
// address gets.
func TestWarmupFailureNamesWhatItWaitedFor(t *testing.T) {
	t.Cleanup(control.SetupTestWarmupProbe(func(*http.Request, bool) (*http.Response, error) {
		return nil, errors.New("address not allowed")
	}))
	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	r.sm.SetNodeInfo("edge-1", "https://edge-1.example", true, nil, nil, "", "", nil)
	r.db.report("edge-1", "helmsman", "v1")
	if sent := r.reconcileAll(); len(sent) != 1 || sent[0] != "edge-1: helmsman" {
		t.Fatalf("precondition: sent %q, want the Helmsman step", sent)
	}
	r.result("edge-1", appliedOrch("helmsman", "v2"))
	r.db.report("edge-1", "helmsman", "v2")
	r.sm.TouchNode("edge-1", true)
	r.expire("edge-1")
	r.reconcileAll()
	want := "warmup deadline reached: warmup endpoint probe failed: address not allowed"
	if row := r.db.row("edge-1"); row.phase != "failed" || row.lastError != want {
		t.Errorf("state = %+v, want failed with %q", row, want)
	}
}

// A sent update whose deadline has not passed stays as it is.
func TestPausedTargetKeepsAnUpdateBeforeItsDeadlineOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.paused = true
	running := rolloutRowOrch{target: releaseOrch, phase: "updating", expected: `{"mist":"v2"}`, deadline: time.Now().Add(time.Hour).Truncate(time.Microsecond)}
	r.db.setRow("edge-1", running)
	r.reconcileAll()
	if row := r.db.row("edge-1"); row != running {
		t.Errorf("state = %+v, want it unchanged", row)
	}
}

// A Helmsman result and its repeat both arrive while the target is paused. The
// repeat changes nothing, the warm-up of the new Helmsman ends without an
// unpause, and a warm-up that never gets ready fails at its deadline.
func TestFirstResultAndRepeatWhilePaused(t *testing.T) {
	readyWarmupProbe(t)
	start := func(t *testing.T) *rolloutOrch {
		t.Helper()
		r := newRolloutOrch(t, manifestOrch("helmsman=v2", "mist=v2"), "edge-1")
		r.sm.SetNodeInfo("edge-1", "https://edge-1.example", true, nil, nil, "", "", nil)
		r.db.report("edge-1", "helmsman", "v1")
		if sent := r.reconcileAll(); len(sent) != 1 || sent[0] != "edge-1: helmsman" {
			t.Fatalf("precondition: sent %q, want the Helmsman step", sent)
		}
		r.paused = true
		r.result("edge-1", appliedOrch("helmsman", "v2"))
		if row := r.db.row("edge-1"); row.phase != "warming" {
			t.Fatalf("precondition: state = %+v, want the warm-up", row)
		}
		return r
	}

	t.Run("ready", func(t *testing.T) {
		r := start(t)
		first := r.db.row("edge-1")
		r.db.report("edge-1", "helmsman", "v2")
		r.sm.TouchNode("edge-1", true)
		r.result("edge-1", appliedOrch("helmsman", "v2"))
		if after := r.db.row("edge-1"); after != first {
			t.Errorf("the repeat changed the warm-up on a paused target: %+v, was %+v", after, first)
		}
		for range 3 {
			if sent := r.reconcileAll(); len(sent) != 0 {
				t.Fatalf("a paused target sent %q", sent)
			}
		}
		if row := r.db.row("edge-1"); row.phase != "idle" || row.target != releaseOrch {
			t.Errorf("state = %+v, want the ready warm-up ended while paused", row)
		}
	})

	t.Run("never ready", func(t *testing.T) {
		r := start(t)
		r.expire("edge-1")
		r.reconcileAll()
		if row := r.db.row("edge-1"); row.phase != "failed" {
			t.Errorf("state = %+v, want the warm-up failed at its deadline while paused", row)
		}
	})
}
