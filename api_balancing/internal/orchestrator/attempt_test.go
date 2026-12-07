package orchestrator

import (
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Every start saves the attempt it sends: its ID, whether it includes Mist,
// and its cluster. Each start has its own ID.
func TestStartSavesTheAttemptItSendsOrch(t *testing.T) {
	for name, tc := range map[string]struct {
		manifest, sent string
		mist           bool
	}{
		"mist":     {manifestOrch("mist=v2"), "edge-1: mist", true},
		"helmsman": {manifestOrch("helmsman=v2"), "edge-1: helmsman", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, tc.manifest, "edge-1")
			r.expectPass(tc.sent)
			row := r.db.row("edge-1")
			if len(r.attempts) != 1 || r.attempts[0] == "" || row.attemptID != r.attempts[0] || row.includesMist != tc.mist || row.clusterID != "cluster-a" {
				t.Fatalf("sent attempts %q, saved %+v; want one attempt ID, saved with includes Mist %t and cluster-a", r.attempts, row, tc.mist)
			}
		})
	}

	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	r.expectPass("edge-1: helmsman")
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "failed", attemptID: r.attempts[0], includesMist: false})
	r.expectPass("edge-1: helmsman")
	if len(r.attempts) != 2 || r.attempts[1] == r.attempts[0] || r.db.row("edge-1").attemptID != r.attempts[1] {
		t.Fatalf("attempts %q, saved %q; want a new ID for the second start", r.attempts, r.db.row("edge-1").attemptID)
	}
}

// Only the replica that holds the node's connection starts an update: a
// replica without it saves no start and sends nothing, so no update is ever
// relayed.
func TestReplicaWithoutTheConnectionStartsNothingOrch(t *testing.T) {
	for name, manifest := range map[string]string{"helmsman": manifestOrch("helmsman=v2"), "caddy": manifestOrch("caddy=v3")} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifest, "edge-1")
			r.relayed["edge-1"] = true
			before := rolloutRowOrch{target: "stable:v1.2.2", phase: "idle", attemptID: "earlier", includesMist: true}
			r.db.setRow("edge-1", before)
			r.expectPass()
			if row := r.db.row("edge-1"); row != before {
				t.Fatalf("saved %+v, want the state left to the replica with the connection", row)
			}
			delete(r.relayed, "edge-1")
			r.expectPass("edge-1: " + name)
			if row := r.db.row("edge-1"); r.attempts[0] == "" || row.attemptID != r.attempts[0] {
				t.Fatalf("sent attempt %q, saved %+v; want the owner's start with its attempt ID", r.attempts[0], row)
			}
		})
	}
}

// A Mist start records its package in the transaction that saves the start.
// A start that is not saved, and one without Mist, record nothing.
func TestMistStartRecordsItsPackageOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.expectPass("edge-1: mist")
	if got := r.db.mistSends["edge-1 sha256:bb"]; len(r.db.mistSends) != 1 || got != r.attempts[0] {
		t.Fatalf("Mist sends %v, want the package sent with attempt %q", r.db.mistSends, r.attempts[0])
	}

	r = newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	r.expectPass("edge-1: helmsman")
	if len(r.db.mistSends) != 0 {
		t.Fatalf("Mist sends %v after an update without Mist", r.db.mistSends)
	}

	r = newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})
	r.db.beforeSave = func() {
		r.db.saveRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`})
	}
	r.expectPass()
	if len(r.db.mistSends) != 0 {
		t.Fatalf("Mist sends %v after a start another replica saved first", r.db.mistSends)
	}
}

// New starts wait while a live replica is below the update feature level: it
// would save rows without attempt IDs and acknowledge results without saving
// them. Updates already sent still end.
func TestStartRefusedWhileAnOlderReplicaIsLiveOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
	r.db.olderReplicas = 1
	r.db.setRow("edge-1", rolloutRowOrch{
		target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`, deadline: time.Now().Add(-time.Minute),
	})
	if sent := r.reconcileAll(); len(sent) != 0 {
		t.Fatalf("delivered %q while an older replica is live", sent)
	}
	if row := r.db.row("edge-2"); row.phase != "" {
		t.Fatalf("edge-2 state = %+v, want no start saved", row)
	}
	if row := r.db.row("edge-1"); row.phase != "failed" {
		t.Fatalf("edge-1 state = %+v, want its sent update ended at its deadline", row)
	}
	r.db.olderReplicas = 0
	r.expectPass("edge-2: mist")
}

// Every result is saved before it is acknowledged, also one that matches no
// saved update. A result whose save fails is not acknowledged and changes
// nothing, so Helmsman delivers it again.
func TestEveryResultIsSavedBeforeItIsAcknowledgedOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
	r.expectPass("edge-1: helmsman")
	attempt := r.attempts[0]
	deliver := func(release, delivery string) error {
		return control.ProcessDeliveredUpdateApplyResult(&ipcpb.UpdateApplyResult{
			NodeId: "edge-1", TargetRelease: release, Components: []*ipcpb.ComponentApplyResult{appliedOrch("helmsman", "v2")},
		}, control.UpdateResultDelivery{AttemptID: attempt, DeliveryID: delivery}, "edge-1", nil)
	}

	if err := deliver("stable:v0.0.1", "delivery-1"); err != nil {
		t.Fatalf("a result of another release was not acknowledged: %v", err)
	}
	r.db.failRecord = errors.New("database unavailable")
	before := r.db.row("edge-1")
	if err := deliver("stable:v1.2.3", "delivery-2"); err == nil {
		t.Fatal("a result whose save failed was acknowledged")
	}
	if after := r.db.row("edge-1"); after != before {
		t.Fatalf("state = %+v after a result whose save failed, want %+v", after, before)
	}
	r.db.failRecord = nil
	for range 2 {
		if err := deliver("stable:v1.2.3", "delivery-2"); err != nil {
			t.Fatal(err)
		}
	}
	want := []savedResultOrch{
		{nodeID: "edge-1", deliveryID: "delivery-1", attemptID: attempt, outcome: "unmatched"},
		{nodeID: "edge-1", deliveryID: "delivery-2", attemptID: attempt, outcome: "matched"},
	}
	if len(r.db.results) != len(want) || r.db.results[0] != want[0] || r.db.results[1] != want[1] {
		t.Fatalf("saved results %+v, want %+v", r.db.results, want)
	}
	if row := r.db.row("edge-1"); row.phase != "warming" {
		t.Fatalf("state = %+v, want the warm-up of the matched result", row)
	}
}
