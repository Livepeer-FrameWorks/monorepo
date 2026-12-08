package orchestrator

import (
	"testing"
	"time"
)

// The stand-in database keeps times as PostgreSQL does, in microseconds. A
// deadline given with nanoseconds, as time.Now() returns on Linux, is read
// back without them, so the conditional save that ends the expired update
// compares the value it read, as against PostgreSQL.
func TestSentUpdateWithANanosecondDeadlineEndsOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	deadline := time.Now().Add(-time.Minute).Truncate(time.Microsecond).Add(789 * time.Nanosecond)
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`, deadline: deadline, attemptID: "a1", includesMist: true})
	r.pass()
	if row := r.db.row("edge-1"); row.phase != "failed" {
		t.Fatalf("state = %+v, want the expired update ended at its deadline", row)
	}
}
