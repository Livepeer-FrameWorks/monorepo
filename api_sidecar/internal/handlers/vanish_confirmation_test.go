package handlers

import (
	"reflect"
	"testing"
	"time"
)

// A Mist controller that has just restarted can answer a stream list before it has read the
// running streams. Such a list reports nothing; a stream still missing after the confirmation
// time is reported, and keeps being reported until the send succeeds.
func TestVanishIsReportedOnlyOnceAbsenceIsConfirmed(t *testing.T) {
	const name = "live+alpha"
	pm := newStreamWSTestMonitor(t)
	now := time.Now()
	list := func(at time.Time, names ...string) []string {
		present := make(map[string]struct{}, len(names))
		for _, n := range names {
			present[n] = struct{}{}
		}
		_, toReport := pm.reconcileStreamPresenceSnapshot(present, pm.beginStreamObservation(), at)
		return toReport
	}

	list(now, name)
	if got := list(now.Add(time.Second)); len(got) != 0 {
		t.Fatalf("one empty stream list reported %v as gone", got)
	}
	if got := list(now.Add(3*time.Second), name); len(got) != 0 {
		t.Fatalf("a stream that was listed again was reported gone: %v", got)
	}

	gone := now.Add(10 * time.Second)
	if got := list(gone); len(got) != 0 {
		t.Fatalf("a new absence inherited the earlier one's age: %v", got)
	}
	if got := list(gone.Add(vanishConfirmation - time.Millisecond)); len(got) != 0 {
		t.Fatalf("absence reported before its confirmation time: %v", got)
	}
	for _, at := range []time.Time{gone.Add(vanishConfirmation), gone.Add(2 * vanishConfirmation)} {
		if got := list(at); !reflect.DeepEqual(got, []string{"alpha"}) {
			t.Fatalf("confirmed absence reported %v, want alpha until its report is delivered", got)
		}
	}
}
