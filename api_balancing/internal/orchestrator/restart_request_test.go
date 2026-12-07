package orchestrator

import (
	"context"
	"slices"
	"testing"
	"time"
)

// restartRequestsOrch records the restart requests the orchestrator makes, as
// "node attempt target version".
func restartRequestsOrch(t *testing.T) *[]string {
	t.Helper()
	var asked []string
	prev := requestHelmsmanRestart
	requestHelmsmanRestart = func(nodeID, attemptID, targetRelease, version string, _ time.Time) (bool, error) {
		asked = append(asked, nodeID+" "+attemptID+" "+targetRelease+" "+version)
		return true, nil
	}
	t.Cleanup(func() { requestHelmsmanRestart = prev })
	return &asked
}

// A Helmsman update whose result arrived waits for the new Helmsman to
// connect. While it waits, Foghorn asks the node's Helmsman to restart into
// the version it installed; once that version runs, it asks no more.
func TestWaitingHelmsmanWarmupAsksForARestartOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	asked := restartRequestsOrch(t)
	r.expectPass("edge-1: helmsman")
	attempt := r.attempts[0]
	r.result("edge-1", appliedOrch("helmsman", "v2"))
	if row := r.db.row("edge-1"); row.phase != "warming" {
		t.Fatalf("precondition: state = %+v, want warming", row)
	}
	if err := followSentUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "edge-1 " + attempt + " stable:v1.2.3 v2"
	if !slices.Equal(*asked, []string{want}) {
		t.Fatalf("restart requests = %q, want %q", *asked, want)
	}

	r.complete("edge-1", "helmsman", "v2")
	*asked = nil
	if err := followSentUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.pass()
	if len(*asked) != 0 {
		t.Fatalf("restart requests after the update ended: %q", *asked)
	}
}

// A warm-up of an update without Helmsman never asks for a restart.
func TestMistWarmupAsksForNoRestartOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	asked := restartRequestsOrch(t)
	r.db.setRow("edge-1", rolloutRowOrch{
		target: "stable:v1.2.3", phase: "warming", expected: `{"mist":"v2"}`, deadline: time.Now().Add(time.Minute), attemptID: "a1",
	})
	if err := followSentUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 0 {
		t.Fatalf("restart requests for a Mist warm-up: %q", *asked)
	}
}
