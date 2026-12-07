package orchestrator

import (
	"testing"
	"time"
)

// A late result of an earlier attempt never ends a later one, also with the
// same release and components: each result names its attempt.
func TestLateResultDoesNotEndTheNextAttemptOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	r.expectPass("edge-1: helmsman")
	first := r.last["edge-1"]
	// The first attempt misses its result deadline; the next pass ends it and
	// starts the second.
	row := r.db.row("edge-1")
	row.deadline = time.Now().Add(-time.Minute)
	r.db.setRow("edge-1", row)
	if sent := r.reconcileAll(); len(sent) != 1 {
		t.Fatalf("delivered %q, want the second attempt", sent)
	}
	second := r.last["edge-1"]
	if second == "" || second == first {
		t.Fatalf("attempts %q, want a second attempt with its own ID", r.attempts)
	}

	if err := r.deliverFor("edge-1", first, appliedOrch("helmsman", "v2")); err != nil {
		t.Fatalf("the late result was not acknowledged: %v", err)
	}
	if row := r.db.row("edge-1"); row.phase != "updating" || row.attemptID != second {
		t.Fatalf("state = %+v after the late result of %s, want attempt %s still updating", row, first, second)
	}
	if err := r.deliverFor("edge-1", second, appliedOrch("helmsman", "v2")); err != nil {
		t.Fatal(err)
	}
	if row := r.db.row("edge-1"); row.phase != "warming" {
		t.Fatalf("state = %+v after the result of %s, want its warm-up", row, second)
	}
}

// A result without an attempt ID comes from an update sent without one: a
// relayed update or one an older replica started. It can only end such an
// update. A result with an ID never ends an update sent without one.
func TestResultMatchesOnlyItsOwnAttemptOrch(t *testing.T) {
	for name, tc := range map[string]struct {
		saved, result, want string
	}{
		"saved with an ID, result without": {"a1", "", "updating"},
		"saved without an ID, result with": {"", "a1", "updating"},
		"another attempt":                  {"a1", "a2", "updating"},
		"the same attempt":                 {"a1", "a1", "warming"},
		"both without an ID":               {"", "", "warming"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
			r.db.setRow("edge-1", rolloutRowOrch{
				target: "stable:v1.2.3", phase: "updating", expected: `{"helmsman":"v2"}`,
				deadline: time.Now().Add(time.Minute).Truncate(time.Microsecond), attemptID: tc.saved, includesMist: false,
			})
			if err := r.deliverFor("edge-1", tc.result, appliedOrch("helmsman", "v2")); err != nil {
				t.Fatal(err)
			}
			if row := r.db.row("edge-1"); row.phase != tc.want {
				t.Fatalf("state = %+v, want %s", row, tc.want)
			}
		})
	}
}
