//go:build schema_verify

package foghorndb

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

func TestNotStartedMistRetriesAreBoundedAndSurviveRestart_RealPG(t *testing.T) {
	verifyNodeMistRetries(t, startFoghornCatalogPostgres(t))
}

func TestNotStartedMistRetriesAreBoundedAndSurviveRestart_RealYugabyte(t *testing.T) {
	verifyNodeMistRetries(t, startFoghornCatalogYugabyte(t))
}

// A Mist attempt that proved it changed nothing may be sent again after 1, 2,
// 4 and 8 minutes, and never after the fifth such failure at its target. The
// count lives in the database, so a restarted Foghorn keeps it; a repeated
// result of one attempt counts once; a new target starts the count again.
func verifyNodeMistRetries(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	q := New(db)
	send := func(attempt, target string) {
		t.Helper()
		if err := q.RecordNodeMistSend(ctx, RecordNodeMistSendParams{
			NodeID: "retry-node", Package: "sha256:aa", MistVersion: "v2", TargetRelease: target, AttemptID: attempt,
		}); err != nil {
			t.Fatal(err)
		}
	}
	unchanged := func(attempt string) int64 {
		t.Helper()
		n, err := q.RecordNodeMistUnchanged(ctx, RecordNodeMistUnchangedParams{NodeID: "retry-node", AttemptID: attempt})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	due := func(attempt string) bool {
		t.Helper()
		ok, err := q.NodeMistRetryDue(ctx, NodeMistRetryDueParams{NodeID: "retry-node", AttemptID: attempt})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	// waited moves the saved retry time into the past and returns how far
	// after the proof it lay, in whole minutes.
	waited := func() int {
		t.Helper()
		var minutes float64
		if err := db.QueryRowContext(ctx, `SELECT EXTRACT(EPOCH FROM next_retry_at - NOW()) / 60 FROM foghorn.node_mist_sends WHERE node_id = 'retry-node'`).Scan(&minutes); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE foghorn.node_mist_sends SET next_retry_at = NOW() - INTERVAL '1 second' WHERE node_id = 'retry-node'`); err != nil {
			t.Fatal(err)
		}
		return int(minutes + 0.5)
	}

	for i, wantWait := range []int{1, 2, 4, 8} {
		attempt := fmt.Sprintf("a%d", i+1)
		send(attempt, "stable:v2")
		if due(attempt) {
			t.Fatalf("%s: due before any proof", attempt)
		}
		if unchanged(attempt) != 1 || unchanged(attempt) != 0 {
			t.Fatalf("%s: the proof was not recorded exactly once", attempt)
		}
		if due(attempt) {
			t.Fatalf("%s: due before its wait", attempt)
		}
		if got := waited(); got != wantWait {
			t.Fatalf("%s: waits %d minutes, want %d", attempt, got, wantWait)
		}
		if !due(attempt) || due("other") {
			t.Fatalf("%s: not due after its wait, or another attempt is", attempt)
		}
	}
	send("a5", "stable:v2")
	if unchanged("a5") != 1 {
		t.Fatal("the fifth proof was not recorded")
	}
	waited()
	if due("a5") {
		t.Fatal("due after the fifth failure that changed nothing")
	}

	send("b1", "stable:v3")
	if unchanged("b1") != 1 {
		t.Fatal("the proof at a new target was not recorded")
	}
	if got := waited(); got != 1 || !due("b1") {
		t.Fatalf("at a new target: waits %d minutes, want the count to start again", got)
	}
}
