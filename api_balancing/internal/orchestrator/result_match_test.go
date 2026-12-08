package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// deliver delivers a result of the newest update sent to the node, with its
// attempt ID as Helmsman echoes it.
func (r *rolloutOrch) deliver(nodeID string, components ...*ipcpb.ComponentApplyResult) error {
	return r.deliverFor(nodeID, r.last[nodeID], components...)
}

// deliverFor delivers a result of the attempt with that ID.
func (r *rolloutOrch) deliverFor(nodeID, attemptID string, components ...*ipcpb.ComponentApplyResult) error {
	return control.ProcessDeliveredUpdateApplyResult(&ipcpb.UpdateApplyResult{
		NodeId: nodeID, TargetRelease: "stable:v1.2.3", Components: components,
	}, control.UpdateResultDelivery{AttemptID: attemptID}, nodeID, nil)
}

// A result counts only for exactly the components that its update sent. Any
// other one is acknowledged and changes nothing, and the real one still counts.
func TestResultCountsOnlyForTheComponentsThatWereSent(t *testing.T) {
	for name, other := range map[string][]*ipcpb.ComponentApplyResult{
		"of the Helmsman step before it": {appliedOrch("helmsman", "v2")},
		"failure of another component":   {failedOrch("helmsman")},
		"only a part":                    {appliedOrch("mist", "v2")},
		"one more":                       {appliedOrch("mist", "v2"), appliedOrch("caddy", "v2"), appliedOrch("helmsman", "v2")},
		"one twice":                      {appliedOrch("mist", "v2"), appliedOrch("mist", "v2")},
		"none":                           nil,
		"not started, another component": {notStartedOrch("helmsman")},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2", "caddy=v2"), "edge-1")
			r.expectPass("edge-1: caddy,mist")
			before := r.db.row("edge-1")
			if err := r.deliver("edge-1", other...); err != nil {
				t.Fatalf("a result that cannot be for this update was not acknowledged: %v", err)
			}
			if after := r.db.row("edge-1"); after != before {
				t.Fatalf("state = %+v, want it unchanged: %+v", after, before)
			}
			r.expectPass()
			// Order, case and spaces do not matter.
			if err := r.deliver("edge-1", failedOrch(" Caddy "), appliedOrch("mist", "v2")); err != nil {
				t.Fatal(err)
			}
			if row := r.db.row("edge-1"); row.phase != "failed" {
				t.Errorf("state = %+v, want the failure of this update", row)
			}
		})
	}
}

// Every start replaces the components of the update before it.
func TestStartReplacesTheSavedComponents(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "idle", expected: `{"helmsman":"v2"}`})
	r.expectPass("edge-1: mist")
	if row := r.db.row("edge-1"); !sameComponents(row.expected, `{"mist":"v2"}`) {
		t.Errorf("saved components = %s, want only those that were sent", row.expected)
	}
}

func TestStartRefusesAnIncompleteComponentList(t *testing.T) {
	for name, components := range map[string][]*ipcpb.DesiredComponent{
		"no version": {{Component: "mist"}},
		"no name":    {{Version: "v2"}},
		"nil":        {nil, {Component: "mist", Version: "v2"}},
		"twice":      {{Component: "mist", Version: "v2"}, {Component: " MIST", Version: "v2"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			err := ApplyDirectUpdate(context.Background(), DirectUpdateRequest{
				NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: "stable:v1.2.3", Components: components,
			})
			if err == nil || len(r.sent) != 0 || r.db.row("edge-1").phase != "" {
				t.Errorf("err = %v, sent = %q, state = %+v, want a refusal before anything is saved or sent", err, r.sent, r.db.row("edge-1"))
			}
		})
	}
}

// v0.3.16 does not save what a direct start sends. Its update without saved
// components takes any result of its release, as there. One that kept those of
// an earlier update takes only a result for them, and otherwise ends at its
// deadline.
func TestResultOfAnUpdateThatAnOlderFoghornStarted(t *testing.T) {
	for name, tc := range map[string]struct{ expected, want string }{
		"no components":                   {"", "warming"},
		"components of an earlier update": {`{"caddy":"v2"}`, "updating"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
			r.db.setRow("edge-1", rolloutRowOrch{
				target: "stable:v1.2.3", phase: "updating", expected: tc.expected, deadline: time.Now().Add(time.Minute),
			})
			if err := r.deliver("edge-1", appliedOrch("helmsman", "v2")); err != nil {
				t.Fatal(err)
			}
			if row := r.db.row("edge-1"); row.phase != tc.want {
				t.Errorf("state = %+v, want %s", row, tc.want)
			}
		})
	}
}

// A hold may only return the state that was read or saved for it to idle. The
// update that another replica started in between stays, and so does the mode.
func TestHeldUpdateKeepsTheStartOfAnotherReplica(t *testing.T) {
	newer := rolloutRowOrch{
		target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`,
		deadline: time.Now().Add(time.Hour).Truncate(time.Microsecond),
	}
	for _, saved := range []bool{true, false} {
		t.Run(fmt.Sprintf("held after its own save %t", saved), func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
				t.Fatal(err)
			}
			if saved {
				sendDesiredStateUpdate = func(string, string, *ipcpb.DesiredStateUpdate) error {
					r.db.setRow("edge-1", newer)
					return fmt.Errorf("%w: %w", control.ErrMistUpdateHeld, control.ErrMistRequestLoginMissing)
				}
			} else {
				r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "idle"})
				mistUpdateHold = func(string) error {
					r.db.setRow("edge-1", newer)
					return errHoldMissingOrch
				}
			}
			if err := ApplyDirectUpdate(context.Background(), DirectUpdateRequest{
				NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: "stable:v1.2.3",
				Components: []*ipcpb.DesiredComponent{{Component: "mist", Version: "v2"}},
			}); err != nil {
				t.Fatal(err)
			}
			if row := r.db.row("edge-1"); row != newer {
				t.Errorf("state = %+v, want the newer update %+v", row, newer)
			}
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeDraining {
				t.Errorf("mode = %q, want it unchanged", mode)
			}
		})
	}
}

// When a save fails, it can still have happened. Reading the state back shows
// a saved warmup. Otherwise, the result has to come again, and still counts.
func TestResultWithAnUnknownSave(t *testing.T) {
	for _, happened := range []bool{true, false} {
		t.Run(fmt.Sprintf("save happened %t", happened), func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("helmsman=v2"), "edge-1")
			r.expectPass("edge-1: helmsman")
			r.db.failSave = func(apply func()) error {
				if happened {
					apply()
				}
				return errors.New("connection lost")
			}
			err := r.deliver("edge-1", appliedOrch("helmsman", "v2"))
			r.db.failSave = nil
			if (err == nil) != happened {
				t.Fatalf("err = %v, want an error only if the save did not happen", err)
			}
			saved := r.db.row("edge-1")
			if err := r.deliver("edge-1", appliedOrch("helmsman", "v2")); err != nil {
				t.Fatal(err)
			}
			if row := r.db.row("edge-1"); row.phase != "warming" || (happened && row != saved) {
				t.Errorf("state = %+v after the repeat, first state %+v, want one warmup that the repeat does not change", row, saved)
			}
		})
	}
}

// A result whose update is replaced while it is handled changes nothing.
func TestResultOfAReplacedUpdateIsDecidedAgain(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.expectPass("edge-1: mist")
	newer := rolloutRowOrch{target: "stable:v1.2.4", phase: "updating", expected: `{"mist":"v3"}`, deadline: time.Now().Add(time.Hour).Truncate(time.Microsecond)}
	r.db.beforeSave = func() { r.db.setRow("edge-1", newer) }
	if err := r.deliver("edge-1", failedOrch("mist")); err == nil {
		t.Error("a result that could not be saved was acknowledged")
	}
	if row := r.db.row("edge-1"); row != newer {
		t.Errorf("state = %+v, want the newer update %+v", row, newer)
	}
}

// Two replicas can hold back the first update of a node. Neither may replace
// the state that the other one, or a start, saved first.
func TestHoldOnANodeWithoutAStateInsertsOnlyOnce(t *testing.T) {
	started := rolloutRowOrch{target: "stable:v1.2.3", phase: "updating", expected: `{"caddy":"v2"}`}
	for name, first := range map[string]*rolloutRowOrch{"first": nil, "after a start": &started} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			mistUpdateHold = func(string) error {
				if first != nil {
					r.db.setRow("edge-1", *first)
				}
				return errHoldMissingOrch
			}
			for range 2 {
				if err := returnHeldNodeToIdle(context.Background(), "edge-1", "stable:v1.2.3", updateProgress{}, updateProgress{}, mistUpdateHold("edge-1")); err != nil {
					t.Fatal(err)
				}
			}
			row := r.db.row("edge-1")
			if first != nil && row != *first {
				t.Errorf("state = %+v, want the update that was started first: %+v", row, *first)
			}
			if first == nil && (row.phase != "idle" || row.lastError == "") {
				t.Errorf("state = %+v, want idle with the reason", row)
			}
		})
	}
}

// Two replicas read the same state, and both may send. The one that starts
// second must not replace the update that the first one sent. It is held at
// its send, and would otherwise return that update to idle.
func TestSecondStartChangesNothing(t *testing.T) {
	for name, row := range map[string]*rolloutRowOrch{
		"no state":       nil,
		"idle":           {target: "stable:v1.2.2", phase: "idle", expected: `{"helmsman":"v2"}`},
		"failed":         {target: "stable:v1.2.2", phase: "failed"},
		"update expired": {target: "stable:v1.2.2", phase: "failed", expected: `{"mist":"v2"}`},
	} {
		for _, release := range []string{"stable:v1.2.3", "stable:v1.2.4"} {
			t.Run(name+", first starts "+release, func(t *testing.T) {
				r := newRolloutOrch(t, "{}", "edge-1")
				if row != nil {
					r.db.setRow("edge-1", *row)
				}
				start := func(release string) error {
					return ApplyDirectUpdate(context.Background(), DirectUpdateRequest{
						NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: release,
						Components: []*ipcpb.DesiredComponent{{Component: "mist", Version: "v2"}},
					})
				}
				send := sendDesiredStateUpdate
				var first rolloutRowOrch
				mistUpdateHold = func(string) error {
					mistUpdateHold = func(string) error { return nil }
					if err := start(release); err != nil {
						t.Fatal(err)
					}
					first = r.db.row("edge-1")
					sendDesiredStateUpdate = func(string, string, *ipcpb.DesiredStateUpdate) error {
						return fmt.Errorf("%w: %w", control.ErrMistUpdateHeld, control.ErrNotConnected)
					}
					return nil
				}
				if err := start("stable:v1.2.3"); err != nil {
					t.Fatal(err)
				}
				sendDesiredStateUpdate = send
				if got := r.db.row("edge-1"); got != first || got.phase != "updating" {
					t.Errorf("state = %+v, want the update that was sent first: %+v", got, first)
				}
				if len(r.sent) != 1 {
					t.Errorf("delivered updates = %q, want one", r.sent)
				}
			})
		}
	}
}

// A start is for the state that was decided on. The other replica's update
// ends between that decision and the read before the start.
func TestStartNeedsTheStateThatWasDecidedOn(t *testing.T) {
	r := newRolloutOrch(t, "{}", "edge-1")
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})
	decided, err := loadProgress(context.Background(), "edge-1")
	if err != nil {
		t.Fatal(err)
	}
	failed := rolloutRowOrch{target: "stable:v1.2.3", phase: "failed", expected: `{"mist":"v2"}`}
	r.db.setRow("edge-1", failed)
	if err := ApplyDirectUpdate(context.Background(), DirectUpdateRequest{
		NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: "stable:v1.2.3", Decided: &decided,
		Components: []*ipcpb.DesiredComponent{{Component: "mist", Version: "v2"}},
	}); err != nil {
		t.Fatal(err)
	}
	if row := r.db.row("edge-1"); row != failed || len(r.sent) != 0 {
		t.Errorf("state = %+v, sent = %q, want the failure of the other replica and nothing sent", row, r.sent)
	}
}

// A missing artifact is saved as a failure of the node, in every pass, and
// does not stop the components that the release has.
func TestMissingArtifactDoesNotStopOtherComponents(t *testing.T) {
	manifest := `{"caddy":{"version":"v2","artifacts":{"darwin/arm64":{"artifact_url":"https://e/c.tgz","checksum":"sha256:bb"}}},` +
		manifestOrch("mist=v2")[1:]
	for name, row := range map[string]*rolloutRowOrch{"no state": nil, "idle": {target: "stable:v1.2.2", phase: "idle"}} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifest, "edge-1")
			if row != nil {
				r.db.setRow("edge-1", *row)
			}
			r.expectPass("edge-1: mist")
			if row := r.db.row("edge-1"); row.phase != "updating" || !sameComponents(row.expected, `{"mist":"v2"}`) {
				t.Errorf("state = %+v, want the update of Mist", row)
			}
		})
	}
}

func directMist(ctx context.Context) error {
	return ApplyDirectUpdate(ctx, DirectUpdateRequest{
		NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: "stable:v1.2.3",
		Components: []*ipcpb.DesiredComponent{{Component: "mist", Version: "v2"}},
	})
}

var errSaveReplyLost = errors.New("connection lost")

// The save of a start happened, but its reply was lost, so nothing is sent.
// Another replica read the same state, and cannot save its own start, before or
// after the first one is undone. Either replica can then send the update once.
func TestSavedStartWithALostReplyIsUndone(t *testing.T) {
	expired := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	for name, before := range map[string]*rolloutRowOrch{
		"no state":             nil,
		"idle":                 {target: "stable:v1.2.2", phase: "idle", expected: `{"helmsman":"v2"}`},
		"idle, held before":    {phase: "idle", lastError: "held"},
		"failed":               {target: "stable:v1.2.2", phase: "failed"},
		"failed at a deadline": {target: "stable:v1.2.2", phase: "failed", expected: `{"mist":"v1"}`, deadline: expired},
	} {
		for _, second := range []string{"no second start", "second save before the undo", "second save after the undo"} {
			t.Run(name+", "+second, func(t *testing.T) {
				r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
				want := rolloutRowOrch{phase: "idle"}
				if before != nil {
					r.db.setRow("edge-1", *before)
					want = *before
				}
				read, err := loadProgress(context.Background(), "edge-1")
				if err != nil {
					t.Fatal(err)
				}
				first := func() {
					r.db.failSave = func(apply func()) error {
						apply()
						if second == "second save before the undo" {
							start := control.SavedNodeUpdate{
								TargetRelease: "stable:v1.2.3", Phase: "updating",
								Deadline: time.Now().Add(time.Hour), ExpectedComponents: map[string]string{"mist": "v2"},
							}
							if saved, err := control.SaveNodeUpdateStateIfUnchanged(context.Background(), "edge-1", read.saved(), start); saved || err != nil {
								t.Errorf("second start saved = %t, %v, want neither", saved, err)
							}
						}
						return errSaveReplyLost
					}
					if err := directMist(context.Background()); !errors.Is(err, errSaveReplyLost) {
						t.Errorf("err = %v, want the error of the save", err)
					}
				}
				if second == "second save after the undo" {
					r.db.beforeSave = first
					if err := directMist(context.Background()); err != nil {
						t.Fatal(err)
					}
				} else {
					first()
				}

				row := r.db.row("edge-1")
				if row.target != want.target || row.phase != want.phase || !strings.Contains(row.lastError, "nothing was sent") {
					t.Errorf("state = %+v, want %s of %q again, with the reason", row, want.phase, want.target)
				}
				if want.deadline != nil && !matchesIfGiven(want.deadline, row.deadline) {
					t.Errorf("deadline = %v, want %v again", row.deadline, want.deadline)
				}
				if want.expected != "" && !sameComponents(row.expected, want.expected) {
					t.Errorf("components = %s, want %s again", row.expected, want.expected)
				}
				if len(r.sent) != 0 {
					t.Errorf("delivered updates = %q, want none", r.sent)
				}
				r.expectPass("edge-1: mist")
				r.expectPass()
			})
		}
	}
}

// An unconfirmed start is undone even when the error is the end of its context.
func TestSavedStartIsUndoneAfterItsContextEnded(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.db.failSave = func(apply func()) error {
		apply()
		cancel()
		return ctx.Err()
	}
	if err := directMist(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the error of the save", err)
	}
	if row := r.db.row("edge-1"); row.phase != "idle" || len(r.sent) != 0 {
		t.Errorf("state = %+v, delivered updates = %q, want idle and none", row, r.sent)
	}
	r.expectPass("edge-1: mist")
}

// The undo changes only exactly the start that it is for, and no mode.
func TestUndoKeepsEveryOtherState(t *testing.T) {
	before := rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"}
	for name, newer := range map[string]func(started rolloutRowOrch) rolloutRowOrch{
		"not saved": nil,
		"start with another deadline": func(row rolloutRowOrch) rolloutRowOrch {
			started, _ := row.deadline.(time.Time)
			row.deadline = started.Add(time.Microsecond)
			return row
		},
		"start of another release": func(row rolloutRowOrch) rolloutRowOrch {
			row.target = "stable:v1.2.4"
			return row
		},
		"start of other components": func(row rolloutRowOrch) rolloutRowOrch {
			row.expected = `{"mist":"v3"}`
			return row
		},
		"result of the start": func(row rolloutRowOrch) rolloutRowOrch {
			row.phase = "warming"
			return row
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
				t.Fatal(err)
			}
			r.db.setRow("edge-1", before)
			want := before
			r.db.failSave = func(apply func()) error {
				r.db.failSave = nil
				if newer != nil {
					apply()
					want = newer(r.db.row("edge-1"))
					r.db.setRow("edge-1", want)
				}
				return errSaveReplyLost
			}
			if err := directMist(context.Background()); err == nil || err.Error() != errSaveReplyLost.Error() {
				t.Errorf("err = %v, want only the error of the save", err)
			}
			if row := r.db.row("edge-1"); row != want || len(r.sent) != 0 {
				t.Errorf("state = %+v, delivered updates = %q, want %+v and none", row, r.sent, want)
			}
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeDraining {
				t.Errorf("mode = %q, want it unchanged", mode)
			}
		})
	}
}

// Some saved starts cannot be undone. Nothing is sent for them, and they end at
// their deadline.
func TestStartThatCannotBeUndoneEndsAtItsDeadline(t *testing.T) {
	errUndo := errors.New("database unavailable")
	for _, saved := range []bool{true, false} {
		name := "the undo fails"
		if !saved {
			name = "the save happens after the undo"
		}
		t.Run(name, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})
			var late func()
			r.db.failSave = func(apply func()) error {
				if !saved {
					r.db.failSave, late = nil, apply
					return errSaveReplyLost
				}
				apply()
				r.db.failSave = func(func()) error { return errUndo }
				return errSaveReplyLost
			}
			err := directMist(context.Background())
			if !errors.Is(err, errSaveReplyLost) || errors.Is(err, errUndo) != saved {
				t.Errorf("err = %v, want the error of the save, and of an undo that failed", err)
			}
			r.db.failSave = nil
			if late != nil {
				late()
			}
			row := r.db.row("edge-1")
			if row.phase != "updating" {
				t.Fatalf("state = %+v, want the saved start", row)
			}
			r.expectPass()
			row.deadline = time.Now().Add(-time.Second)
			r.db.setRow("edge-1", row)
			r.expectPass()
			if row := r.db.row("edge-1"); row.phase != "failed" {
				t.Errorf("state = %+v, want failed at the deadline", row)
			}
			r.expectPass() // Mist stays blocked on the last routable node.
		})
	}
}

// Without a failure limit, a start of only Helmsman that ended at its deadline
// does not block the last routable node: Mist follows once Helmsman is current.
func TestFailedHelmsmanStartIsSentAgainToLastRoutableNode(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2", "mist=v2"), "edge-1")
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: "failed", expected: `{"helmsman":"v2"}`})
	r.expectPass("edge-1: helmsman")
}

func directHelmsman(release string) error {
	return ApplyDirectUpdate(context.Background(), DirectUpdateRequest{
		NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: release,
		Components: []*ipcpb.DesiredComponent{{Component: "helmsman", Version: "v2"}},
	})
}

// The result of the first start can arrive before or after the second start
// tries to save. Either way, it counts and the second one sends nothing.
func TestResultOfTheFirstStartCountsBesideASecondStart(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("result before the second save %t", before), func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})
			result := func() {
				if err := r.deliver("edge-1", appliedOrch("helmsman", "v2")); err != nil {
					t.Fatal(err)
				}
			}
			r.db.beforeSave = func() {
				if err := directHelmsman("stable:v1.2.3"); err != nil {
					t.Fatal(err)
				}
				if before {
					result()
				}
			}
			if err := directHelmsman("stable:v1.2.3"); err != nil {
				t.Fatal(err)
			}
			if !before {
				result()
			}
			if row := r.db.row("edge-1"); row.phase != "warming" || !sameComponents(row.expected, `{"helmsman":"v2"}`) {
				t.Errorf("state = %+v, want the warmup of the first start", row)
			}
			if len(r.sent) != 1 {
				t.Errorf("delivered updates = %q, want one", r.sent)
			}
		})
	}
}

// If the save of the first start failed and did not happen, the second start
// is the only one, and the undo of the first one does not change it.
func TestSecondStartAfterAFailedSave(t *testing.T) {
	r := newRolloutOrch(t, "{}", "edge-1")
	r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})
	r.db.failSave = func(func()) error {
		r.db.failSave = nil
		time.Sleep(time.Millisecond) // The second start needs another deadline.
		if err := directHelmsman("stable:v1.2.3"); err != nil {
			t.Error(err)
		}
		return errSaveReplyLost
	}
	if err := directHelmsman("stable:v1.2.3"); !errors.Is(err, errSaveReplyLost) {
		t.Errorf("err = %v, want the error of the first save", err)
	}
	if row := r.db.row("edge-1"); len(r.sent) != 1 || row.phase != "updating" {
		t.Errorf("delivered updates = %q, state = %+v, want the second start", r.sent, row)
	}
}

// With a missing artifact, only the read before the start is compared. An
// update that another replica starts after the decision is still kept.
func TestMissingArtifactKeepsTheStartOfAnotherReplica(t *testing.T) {
	manifest := `{"caddy":{"version":"v2","artifacts":{"darwin/arm64":{"artifact_url":"https://e/c.tgz","checksum":"sha256:bb"}}},` +
		manifestOrch("mist=v2")[1:]
	newer := rolloutRowOrch{
		target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`,
		deadline: time.Now().Add(time.Hour).Truncate(time.Microsecond),
	}
	for _, atSave := range []bool{true, false} {
		t.Run(fmt.Sprintf("at the save %t", atSave), func(t *testing.T) {
			r := newRolloutOrch(t, manifest, "edge-1")
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.2", phase: "idle"})
			if atSave {
				r.db.beforeSave = func() { r.db.setRow("edge-1", newer) }
			} else {
				// holdComponents checks the hold after the failure is saved.
				mistUpdateHold = func(string) error {
					r.db.setRow("edge-1", newer)
					return nil
				}
			}
			r.expectPass()
			if row := r.db.row("edge-1"); row != newer {
				t.Errorf("state = %+v, want the other replica's update %+v", row, newer)
			}
		})
	}
}

// Foghorn can stop after it saved a result, before anything follows it up. On
// a target that is not paused, the next pass ends that warmup at its deadline,
// without another copy of the result and without sending anything.
func TestSavedWarmupEndsWithoutItsWatcher(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	warming := rolloutRowOrch{target: "stable:v1.2.3", phase: "warming", expected: `{"mist":"v2"}`, deadline: time.Now().Add(time.Hour).Truncate(time.Microsecond)}
	r.db.setRow("edge-1", warming)
	r.expectPass()
	if row := r.db.row("edge-1"); row != warming {
		t.Fatalf("state = %+v, want the warmup before its deadline", row)
	}
	warming.deadline = time.Now().Add(-time.Second)
	r.db.setRow("edge-1", warming)
	r.expectPass()
	if row := r.db.row("edge-1"); row.phase != "failed" {
		t.Errorf("state = %+v, want failed at the deadline", row)
	}
}
