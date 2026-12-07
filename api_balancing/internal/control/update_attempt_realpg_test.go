//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

func TestNodeUpdateAttemptStart_RealPG(t *testing.T) {
	testNodeUpdateAttemptStart(t, startRealPG(t))
}

// node_update_state is colocated and node_mist_sends distributed, so the start
// and its package record commit in one transaction across both.
func TestNodeUpdateAttemptStart_RealYugabyte(t *testing.T) {
	conn, _, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "node_update_attempt", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	testNodeUpdateAttemptStart(t, conn)
}

func TestUnmatchedResultIsSavedBeforeAck_RealPG(t *testing.T) {
	testUnmatchedResultIsSavedBeforeAck(t, startRealPG(t))
}

func TestUnmatchedResultIsSavedBeforeAck_RealYugabyte(t *testing.T) {
	conn, _, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "node_update_results", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	testUnmatchedResultIsSavedBeforeAck(t, conn)
}

func useUpdateDB(t *testing.T, conn *sql.DB) context.Context {
	t.Helper()
	previous := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(previous) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// A start saves its attempt and raises the row version; a Mist start records
// its package with it. A start refused because the state changed records
// nothing. A save of a replica below update feature level 1 keeps the row
// version, and the next save is refused by its update time.
func testNodeUpdateAttemptStart(t *testing.T, conn *sql.DB) {
	ctx := useUpdateDB(t, conn)
	read := func(t *testing.T, node string) nodeUpdateProgress {
		t.Helper()
		got, found, err := currentNodeUpdateState(node)
		if err != nil || !found {
			t.Fatalf("read %s: found %t, %v", node, found, err)
		}
		return got
	}
	sends := func(t *testing.T, node string) []foghorndb.ListNodeMistSendsRow {
		t.Helper()
		rows, err := foghorndb.New(conn).ListNodeMistSends(ctx, node)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	mist := func(id string) *UpdateAttempt {
		return &UpdateAttempt{
			ID: id, IncludesMist: sql.NullBool{Bool: true, Valid: true}, ClusterID: "cluster-a",
			MistPackage: "sha256:aa", MistVersion: "v2",
		}
	}
	start := func(attempt *UpdateAttempt) SavedNodeUpdate {
		return SavedNodeUpdate{
			TargetRelease: "stable:v2", Phase: "updating", ExpectedComponents: map[string]string{"mist": "v2"},
			Deadline: time.Now().Add(15 * time.Minute), Attempt: attempt,
		}
	}

	t.Run("the first start of a node", func(t *testing.T) {
		const node = "attempt-first"
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, SavedNodeUpdate{}, start(mist("a1"))); err != nil || !saved {
			t.Fatalf("saved = %t, %v", saved, err)
		}
		got := read(t, node)
		if got.AttemptID != "a1" || !got.AttemptIncludesMist.Bool || !got.AttemptIncludesMist.Valid || got.ClusterID != "cluster-a" || got.RowVersion != 0 {
			t.Fatalf("state = %+v, want attempt a1 with Mist in cluster-a at row version 0", got)
		}
		if rows := sends(t, node); len(rows) != 1 || rows[0].Package != "sha256:aa" || rows[0].AttemptID != "a1" || rows[0].MistVersion != "v2" {
			t.Fatalf("Mist sends = %+v, want the package of attempt a1", rows)
		}
	})

	t.Run("a start over a saved state", func(t *testing.T) {
		const node = "attempt-next"
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, SavedNodeUpdate{}, SavedNodeUpdate{TargetRelease: "stable:v1", Phase: "idle"}); err != nil || !saved {
			t.Fatalf("saved = %t, %v", saved, err)
		}
		prev := read(t, node)
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, prev.saved(), start(mist("a2"))); err != nil || !saved {
			t.Fatalf("saved = %t, %v", saved, err)
		}
		started := read(t, node)
		if started.AttemptID != "a2" || started.RowVersion != prev.RowVersion+1 {
			t.Fatalf("state = %+v, want attempt a2 one row version after %d", started, prev.RowVersion)
		}
		// A later save keeps the attempt.
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, started.saved(), SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "failed", LastError: "x"}); err != nil || !saved {
			t.Fatalf("saved = %t, %v", saved, err)
		}
		if failed := read(t, node); failed.AttemptID != "a2" || !failed.AttemptIncludesMist.Bool || failed.RowVersion != started.RowVersion+1 {
			t.Fatalf("state = %+v, want the failure of attempt a2", failed)
		}
		// A start over the state before it is refused and records nothing.
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, started.saved(), start(&UpdateAttempt{
			ID: "a3", IncludesMist: sql.NullBool{Bool: true, Valid: true}, MistPackage: "sha256:bb", MistVersion: "v3",
		})); err != nil || saved {
			t.Fatalf("saved = %t, %v, want a refused start", saved, err)
		}
		if rows := sends(t, node); len(rows) != 1 || rows[0].Package != "sha256:aa" {
			t.Fatalf("Mist sends = %+v, want only the package of the saved start", rows)
		}
		// A start without an attempt ID replaces the saved one.
		current := read(t, node)
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, current.saved(), start(&UpdateAttempt{IncludesMist: sql.NullBool{Valid: true}})); err != nil || !saved {
			t.Fatalf("saved = %t, %v", saved, err)
		}
		if relayed := read(t, node); relayed.AttemptID != "" || relayed.AttemptIncludesMist.Bool || !relayed.AttemptIncludesMist.Valid {
			t.Fatalf("state = %+v, want a start without an attempt ID and without Mist", relayed)
		}
	})

	t.Run("a save of an older replica", func(t *testing.T) {
		const node = "attempt-older-writer"
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, SavedNodeUpdate{}, start(mist("a4"))); err != nil || !saved {
			t.Fatalf("saved = %t, %v", saved, err)
		}
		prev := read(t, node)
		if err := foghorndb.New(conn).UpsertNodeUpdateProgress(ctx, foghorndb.UpsertNodeUpdateProgressParams{
			NodeID: node, TargetRelease: prev.TargetRelease, Phase: prev.Phase,
		}); err != nil {
			t.Fatal(err)
		}
		if older := read(t, node); older.RowVersion != prev.RowVersion {
			t.Fatalf("row version %d after an older replica's save, want %d", older.RowVersion, prev.RowVersion)
		}
		if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, prev.saved(), SavedNodeUpdate{TargetRelease: "stable:v2", Phase: "idle"}); err != nil || saved {
			t.Fatalf("saved = %t, %v, want the save over the state before the older replica's refused", saved, err)
		}
	})
}

// Every delivered result is saved before it is acknowledged, also one that
// matches no saved update, and a resend of the same outbox row once.
func testUnmatchedResultIsSavedBeforeAck(t *testing.T, conn *sql.DB) {
	ctx := useUpdateDB(t, conn)
	const node = "results-saved"
	if saved, err := SaveNodeUpdateStateIfUnchanged(ctx, node, SavedNodeUpdate{}, SavedNodeUpdate{
		TargetRelease: "stable:v2", Phase: "updating", ExpectedComponents: map[string]string{"helmsman": "v2"},
		Deadline: time.Now().Add(15 * time.Minute), Attempt: &UpdateAttempt{ID: "a1", IncludesMist: sql.NullBool{Valid: true}},
	}); err != nil || !saved {
		t.Fatalf("saved = %t, %v", saved, err)
	}
	result := func(release string) *ipcpb.UpdateApplyResult {
		return &ipcpb.UpdateApplyResult{
			NodeId: node, TargetRelease: release,
			Components: []*ipcpb.ComponentApplyResult{{Component: "helmsman", Version: "v2", Success: true}},
		}
	}
	for range 2 {
		if err := ProcessDeliveredUpdateApplyResult(result("stable:v1"), UpdateResultDelivery{AttemptID: "a0", DeliveryID: "d1"}, node, nil); err != nil {
			t.Fatalf("an unmatched result was not acknowledged: %v", err)
		}
	}
	if err := ProcessDeliveredUpdateApplyResult(result("stable:v2"), UpdateResultDelivery{AttemptID: "a1", DeliveryID: "d2"}, node, nil); err != nil {
		t.Fatal(err)
	}
	if err := ProcessUpdateApplyResult(result("stable:v0"), "other-node", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := foghorndb.New(conn).ListNodeUpdateResults(ctx, foghorndb.ListNodeUpdateResultsParams{NodeID: node, RowLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]string{}
	for _, row := range rows {
		outcomes[row.DeliveryID+"/"+row.AttemptID] = row.Outcome
	}
	if len(rows) != 2 || outcomes["d1/a0"] != "unmatched" || outcomes["d2/a1"] != "matched" {
		t.Fatalf("saved results = %+v, want d1 unmatched once and d2 matched", rows)
	}
	// A result naming another node is saved under the connection's node.
	other, err := foghorndb.New(conn).ListNodeUpdateResults(ctx, foghorndb.ListNodeUpdateResultsParams{NodeID: "other-node", RowLimit: 10})
	if err != nil || len(other) != 1 || other[0].Outcome != "other_node" {
		t.Fatalf("saved results of the other connection = %+v, %v, want one other_node", other, err)
	}
	if got, _, _ := currentNodeUpdateState(node); got.Phase != "warming" {
		t.Fatalf("state = %+v, want the warm-up of the matched result", got)
	}
}
