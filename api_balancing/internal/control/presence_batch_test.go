package control

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/lib/pq"
)

var errStatementTimeout = &pq.Error{Code: "57014", Message: "canceling statement due to statement timeout"}

// A part that holds the one item whose row stays locked times out; it is split until that item is alone, and every
// other item succeeds. A full batch of 25 isolates the item in three timed-out attempts (25, 5, 1), since each costs
// several successful ones on YugabyteDB.
func TestSplitOnStatementTimeoutIsolatesTheHeldItem(t *testing.T) {
	for _, held := range []int{0, 12, 17, 24} {
		items := make([]int, 25)
		for i := range items {
			items[i] = i
		}
		var attempts, timedOut int
		done := map[int]int{}
		var failed [][]int
		splitOnStatementTimeout(context.Background(), items, func(part []int) error {
			attempts++
			if slices.Contains(part, held) {
				timedOut++
				return errStatementTimeout
			}
			for _, i := range part {
				done[i]++
			}
			return nil
		}, func(part []int, err error) {
			if !isStatementTimeout(err) {
				t.Errorf("held %d: part %v failed with %v, want the statement timeout", held, part, err)
			}
			failed = append(failed, append([]int(nil), part...))
		})
		if len(failed) != 1 || len(failed[0]) != 1 || failed[0][0] != held {
			t.Errorf("held %d: failed parts %v, want only the held item alone", held, failed)
		}
		for _, i := range items {
			if i != held && done[i] != 1 {
				t.Errorf("held %d: item %d succeeded %d times, want once", held, i, done[i])
			}
		}
		if timedOut > 3 || attempts > 11 {
			t.Errorf("held %d: %d attempts of which %d timed out, want at most 3 timed out (25, 5, 1) and 11 in all", held, attempts, timedOut)
		}
	}
}

// A batch of one item has no smaller part to retry, so it is attempted a second time: a database that stalled for
// one statement does not fail the refresh, and a row that stays held costs two attempts.
func TestSplitOnStatementTimeoutRetriesALoneItemOnce(t *testing.T) {
	for name, tc := range map[string]struct{ timeouts, wantAttempts, wantFailed int }{
		"stalled once": {timeouts: 1, wantAttempts: 2, wantFailed: 0},
		"stays held":   {timeouts: 9, wantAttempts: 2, wantFailed: 1},
	} {
		attempts, failed := 0, 0
		splitOnStatementTimeout(context.Background(), []int{7}, func([]int) error {
			attempts++
			if attempts <= tc.timeouts {
				return errStatementTimeout
			}
			return nil
		}, func([]int, error) { failed++ })
		if attempts != tc.wantAttempts || failed != tc.wantFailed {
			t.Errorf("%s: %d attempts and %d failures, want %d and %d", name, attempts, failed, tc.wantAttempts, tc.wantFailed)
		}
	}
}

// Only a statement timeout splits a part; any other error fails the whole part at once.
func TestSplitOnStatementTimeoutFailsOtherErrorsWhole(t *testing.T) {
	boom := errors.New("connection reset")
	var attempts int
	var failed []int
	splitOnStatementTimeout(context.Background(), []int{1, 2, 3, 4}, func([]int) error {
		attempts++
		return boom
	}, func(part []int, err error) {
		if !errors.Is(err, boom) {
			t.Errorf("failed with %v, want %v", err, boom)
		}
		failed = append(failed, part...)
	})
	if attempts != 1 || len(failed) != 4 {
		t.Fatalf("%d attempts failing %v, want one attempt failing all four", attempts, failed)
	}
}

// Once the caller's context has ended, a timed-out part is not split any further.
func TestSplitOnStatementTimeoutStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var attempts int
	var failed []int
	splitOnStatementTimeout(ctx, []int{1, 2, 3, 4}, func([]int) error {
		attempts++
		return errStatementTimeout
	}, func(part []int, _ error) {
		failed = append(failed, part...)
	})
	if attempts != 1 || len(failed) != 4 {
		t.Fatalf("%d attempts failing %v, want one attempt failing all four", attempts, failed)
	}
}

// A healthy batch gets more time for more copies, up to a ceiling that keeps one held row cheap.
func TestPresenceStatementTimeoutGrowsWithCopiesUpToTheCeiling(t *testing.T) {
	if got := presenceStatementTimeout(0); got != presenceStatementBase {
		t.Errorf("no copies: %s, want %s", got, presenceStatementBase)
	}
	if got := presenceStatementTimeout(2500); got != presenceStatementBase+2500*time.Millisecond {
		t.Errorf("2500 copies: %s", got)
	}
	if got := presenceStatementTimeout(1_000_000); got != presenceStatementMax {
		t.Errorf("a million copies: %s, want the ceiling %s", got, presenceStatementMax)
	}
}

// Nodes of one batch that report the same artifact raise it once, to the highest values any of them reported.
func TestHighestArtifactReportStatsKeepsOneRowPerArtifact(t *testing.T) {
	got := highestArtifactReportStats([]state.ArtifactRecord{
		{ArtifactHash: "b", AccessCount: 3, LastAccessed: 50},
		{ArtifactHash: "a", AccessCount: 1, LastAccessed: 10, StreamName: "s-a"},
		{ArtifactHash: "b", AccessCount: 7, LastAccessed: 20, StreamName: "s-b"},
	})
	if len(got) != 2 || got[0].ArtifactHash != "a" || got[1].ArtifactHash != "b" {
		t.Fatalf("got %+v, want one record each for a and b, in artifact order", got)
	}
	if b := got[1]; b.AccessCount != 7 || b.LastAccessed != 50 || b.StreamName != "s-b" {
		t.Fatalf("b = %+v, want access count 7, last access 50 and the reported stream name", b)
	}
}
