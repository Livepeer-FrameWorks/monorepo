//go:build schema_verify

package control

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

func TestNodeUpdateStateChainedSaves_RealPG(t *testing.T) {
	testNodeUpdateStateChainedSaves(t, startRealPG(t))
}

func TestNodeUpdateStateChainedSaves_RealYugabyte(t *testing.T) {
	conn, _, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "node_update_state", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	testNodeUpdateStateChainedSaves(t, conn)
}

// A step that saves several phases in a row gives each saved state back as the
// condition of the next save, without its update time. The database keeps a
// deadline to the microsecond, and a deadline given with nanoseconds still
// matches the state it saved.
func testNodeUpdateStateChainedSaves(t *testing.T, conn *sql.DB) {
	previous := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(previous) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	save := func(t *testing.T, node string, prev, next SavedNodeUpdate, want bool) {
		t.Helper()
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, prev, next); err != nil || saved != want {
			t.Fatalf("saved = %t, %v, want %t; previous %+v", saved, err, want, prev)
		}
	}
	deadline := time.Now().Add(4 * time.Hour).Truncate(time.Microsecond).Add(789 * time.Nanosecond)

	t.Run("each phase over the one saved before", func(t *testing.T) {
		const node = "chained"
		cordoning := SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "cordoning", Deadline: deadline}
		save(t, node, SavedNodeUpdate{}, cordoning, true)
		draining := SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "draining", Deadline: deadline}
		save(t, node, cordoning, draining, true)
		sent := SavedNodeUpdate{
			TargetRelease: "stable:v2", Phase: "updating_restore", ExpectedComponents: map[string]string{"mist": "v2"},
			Deadline: time.Now().Add(15 * time.Minute).Add(321 * time.Nanosecond),
		}
		save(t, node, draining, sent, true)
		save(t, node, sent, SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "failed", LastError: "send failed"}, true)
	})

	t.Run("a warm-up failure over a newer start is refused", func(t *testing.T) {
		const node = "warmup-then-start"
		warmup := SavedNodeUpdate{
			TargetRelease: "stable:v2", Phase: "warming", ExpectedComponents: map[string]string{"mist": "v2"},
			Deadline: time.Now().Add(90 * time.Second).Add(123 * time.Nanosecond),
		}
		save(t, node, SavedNodeUpdate{}, warmup, true)
		newer := SavedNodeUpdate{
			TargetRelease: "stable:v2", Phase: "updating", ExpectedComponents: map[string]string{"mist": "v2"},
			Deadline: deadline,
		}
		save(t, node, warmup, newer, true)
		save(t, node, warmup, SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "failed", LastError: "warmup probe timed out"}, false)
		current, found, err := currentNodeUpdateState(node)
		if err != nil || !found || current.Phase != "updating" || !current.Deadline.Equal(deadline.Truncate(time.Microsecond)) {
			t.Fatalf("state = %+v (found %t, %v), want the newer start", current, found, err)
		}
	})
}

func TestNodeUpdateStateConditionalSaves_RealPG(t *testing.T) {
	testNodeUpdateStateConditionalSaves(t, startRealPG(t))
}

func TestNodeUpdateStateConditionalSaves_RealYugabyte(t *testing.T) {
	conn, _, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "node_update_state", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	testNodeUpdateStateConditionalSaves(t, conn)
}

func testNodeUpdateStateConditionalSaves(t *testing.T, conn *sql.DB) {
	previous := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(previous) })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	read := func(t *testing.T, node string) SavedNodeUpdate {
		t.Helper()
		current, found, err := currentNodeUpdateState(node)
		if err != nil || !found {
			t.Fatalf("read %s: found %t, %v", node, found, err)
		}
		return SavedNodeUpdate{
			TargetRelease: current.TargetRelease, Phase: current.Phase, Deadline: current.Deadline,
			UpdatedAt: current.UpdatedAt, ExpectedComponents: current.ExpectedComponents,
		}
	}
	save := func(t *testing.T, node string, prev, next SavedNodeUpdate, want bool) {
		t.Helper()
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, prev, next); err != nil || saved != want {
			t.Fatalf("saved = %t, %v, want %t; previous %+v", saved, err, want, prev)
		}
	}
	start := func(i int) SavedNodeUpdate {
		return SavedNodeUpdate{
			TargetRelease: "stable:v2", Phase: "updating", ExpectedComponents: map[string]string{"mist": "v2", "caddy": "v3"},
			Deadline: time.Now().Add(time.Hour + time.Duration(i)*time.Second).Truncate(time.Microsecond),
		}
	}

	for _, state := range []string{"none", "idle", "failed"} {
		t.Run("one of many starts from "+state, func(t *testing.T) {
			node := "start-" + state
			var prev SavedNodeUpdate
			if state != "none" {
				save(t, node, SavedNodeUpdate{}, SavedNodeUpdate{TargetRelease: "stable:v1", Phase: state}, true)
				prev = read(t, node)
			}
			var (
				wg    sync.WaitGroup
				mu    sync.Mutex
				saved []SavedNodeUpdate
				errs  []error
			)
			for i := range 8 {
				wg.Go(func() {
					next := start(i)
					ok, err := SaveNodeUpdateStateIfUnchanged(ctx, node, prev, next)
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						errs = append(errs, err)
					} else if ok {
						saved = append(saved, next)
					}
				})
			}
			wg.Wait()
			// A conflict can end a start with an error. Nothing is sent then.
			if len(saved) > 1 || len(saved)+len(errs) == 0 {
				t.Fatalf("%d starts were saved, errors %v, want one at most", len(saved), errs)
			}
			got := read(t, node)
			if got.Phase != "updating" || len(got.ExpectedComponents) != 2 {
				t.Fatalf("state = %+v, want one complete start", got)
			}
			if len(saved) == 1 && !got.Deadline.Equal(saved[0].Deadline) {
				t.Fatalf("saved deadline = %v, want %v, the winner's", got.Deadline, saved[0].Deadline)
			}
		})
	}

	// A start whose save returned an error is undone. Starts that were decided
	// on the state before it cannot be saved, even though the undo puts that
	// state back while they try.
	for _, state := range []string{"none", "idle", "failed"} {
		t.Run("undo of a start from "+state, func(t *testing.T) {
			node := "undo-" + state
			var prev SavedNodeUpdate
			if state != "none" {
				save(t, node, SavedNodeUpdate{}, SavedNodeUpdate{TargetRelease: "stable:v1", Phase: state}, true)
				prev = read(t, node)
			}
			started := start(0)
			save(t, node, prev, started, true)
			before := prev
			before.Phase, before.LastError = cmp.Or(prev.Phase, "idle"), "nothing was sent"
			other := started
			other.Deadline = other.Deadline.Add(time.Microsecond)
			save(t, node, other, before, false)

			var wg sync.WaitGroup
			for i := range 7 {
				wg.Go(func() {
					if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, prev, start(i+1)); saved {
						t.Errorf("a start for the state before the undo was saved, %v", err)
					}
				})
			}
			undone, err := SaveNodeUpdateStateIfUnchanged(ctx, node, started, before)
			wg.Wait()
			if err != nil {
				// A conflict can end the undo with an error.
				t.Logf("undo: %v", err)
				undone, err = SaveNodeUpdateStateIfUnchanged(ctx, node, started, before)
			}
			got := read(t, node)
			if err != nil || !undone || got.Phase != before.Phase || got.TargetRelease != before.TargetRelease {
				t.Fatalf("undone = %t, %v, state = %+v, want %s of %q", undone, err, got, before.Phase, before.TargetRelease)
			}
			if !got.Deadline.Equal(started.Deadline) || len(got.ExpectedComponents) != 2 {
				t.Errorf("state = %+v, want the deadline and components of the start, as there were none", got)
			}
			save(t, node, started, before, false)
			save(t, node, got, start(9), true)
			save(t, node, started, before, false)
		})
	}

	t.Run("every compared value counts", func(t *testing.T) {
		const node = "compare"
		save(t, node, SavedNodeUpdate{}, start(0), true)
		current := read(t, node)
		next := SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "failed", LastError: "x"}
		for name, change := range map[string]func(*SavedNodeUpdate){
			"release":     func(s *SavedNodeUpdate) { s.TargetRelease = "stable:v1" },
			"phase":       func(s *SavedNodeUpdate) { s.Phase = "warming" },
			"components":  func(s *SavedNodeUpdate) { s.ExpectedComponents = map[string]string{"mist": "v2"} },
			"versions":    func(s *SavedNodeUpdate) { s.ExpectedComponents = map[string]string{"mist": "v2", "caddy": "v4"} },
			"update time": func(s *SavedNodeUpdate) { s.UpdatedAt = s.UpdatedAt.Add(time.Microsecond) },
			"deadline":    func(s *SavedNodeUpdate) { s.Deadline = s.Deadline.Add(-time.Microsecond) },
			"no state":    func(s *SavedNodeUpdate) { *s = SavedNodeUpdate{} },
		} {
			t.Run(name, func(t *testing.T) {
				prev := current
				change(&prev)
				save(t, node, prev, next, false)
			})
		}
		// The start itself knows only its own values, without the update time.
		own := current
		own.UpdatedAt = time.Time{}
		save(t, node, own, next, true)
		if got := read(t, node); got.Phase != "failed" || !got.Deadline.Equal(current.Deadline) || len(got.ExpectedComponents) != 2 {
			t.Fatalf("state = %+v, want failed with the deadline and components of its start", got)
		}
	})

	t.Run("each conditional save has a later time", func(t *testing.T) {
		const node = "times"
		save(t, node, SavedNodeUpdate{}, start(0), true)
		for i := range 20 {
			prev := read(t, node)
			save(t, node, prev, start(i), true)
			if got := read(t, node); !got.UpdatedAt.After(prev.UpdatedAt) {
				t.Fatalf("update time %v does not follow %v", got.UpdatedAt, prev.UpdatedAt)
			}
			save(t, node, prev, start(i), false)
		}
	})

	t.Run("a save that does not know the condition is noticed", func(t *testing.T) {
		const node = "older-foghorn"
		save(t, node, SavedNodeUpdate{}, start(0), true)
		prev := read(t, node)
		// The save of a Foghorn from before conditional saves.
		if err := foghorndb.New(db).UpsertNodeUpdateProgress(ctx, foghorndb.UpsertNodeUpdateProgressParams{
			NodeID: node, TargetRelease: prev.TargetRelease, Phase: prev.Phase,
		}); err != nil {
			t.Fatal(err)
		}
		save(t, node, prev, SavedNodeUpdate{Phase: "idle"}, false)
	})

	t.Run("many copies of a result start one warmup", func(t *testing.T) {
		const node = "results"
		sent := start(0)
		sent.ExpectedComponents = map[string]string{"helmsman": "v2"}
		save(t, node, SavedNodeUpdate{}, sent, true)
		result := &ipcpb.UpdateApplyResult{
			NodeId: node, TargetRelease: "stable:v2",
			Components: []*ipcpb.ComponentApplyResult{{Component: "helmsman", Version: "v2", Success: true}},
		}
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() { errs[i] = ProcessUpdateApplyResult(result, node, nil) })
		}
		wg.Wait()
		// A copy that lost the race comes again, and is then acknowledged.
		if err := errors.Join(errs...); err != nil {
			t.Logf("refused for now: %v", err)
		}
		if err := ProcessUpdateApplyResult(result, node, nil); err != nil {
			t.Fatalf("the copy that came again was refused: %v", err)
		}
		warming := read(t, node)
		if warming.Phase != "warming" {
			t.Fatalf("state = %+v, want the warmup", warming)
		}
		for i := range 3 {
			if err := ProcessUpdateApplyResult(result, node, nil); err != nil {
				t.Fatal(err)
			}
			if got := read(t, node); fmt.Sprint(got) != fmt.Sprint(warming) {
				t.Fatalf("repeat %d changed the warmup from %+v to %+v", i, warming, got)
			}
		}
		// The next step of the release does not take it either.
		next := start(1)
		next.ExpectedComponents = map[string]string{"mist": "v2"}
		save(t, node, warming, next, true)
		mist := read(t, node)
		if err := ProcessUpdateApplyResult(result, node, nil); err != nil {
			t.Fatal(err)
		}
		if got := read(t, node); fmt.Sprint(got) != fmt.Sprint(mist) {
			t.Fatalf("the Helmsman result changed the Mist step from %+v to %+v", mist, got)
		}
	})
}
