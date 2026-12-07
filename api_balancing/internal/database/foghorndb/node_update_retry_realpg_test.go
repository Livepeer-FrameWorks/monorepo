//go:build schema_verify

package foghorndb

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestRetryFailedNodeUpdate_RealPG(t *testing.T) {
	verifyRetryFailedNodeUpdate(t, startFoghornCatalogPostgres(t))
}

func TestRetryFailedNodeUpdate_RealYugabyte(t *testing.T) {
	verifyRetryFailedNodeUpdate(t, startFoghornCatalogYugabyte(t))
}

// A retry changes only the named failed attempt at the named row version: it
// saves the node idle without a target or error, with the note, one row
// version later, and keeps the attempt.
func verifyRetryFailedNodeUpdate(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	q := New(db)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO foghorn.node_update_state (node_id, target_release, phase, last_error, attempt_id, attempt_includes_mist, cluster_id, row_version)
		VALUES ('retry-node', 'stable:v2', 'failed', 'mist: reload failed', 'a1', true, 'cluster-1', 4),
		       ('retry-open', 'stable:v2', 'updating', NULL, 'a1', true, 'cluster-1', 4)`); err != nil {
		t.Fatal(err)
	}
	retry := func(node, attempt string, version int64) int64 {
		t.Helper()
		n, err := q.RetryFailedNodeUpdate(ctx, RetryFailedNodeUpdateParams{OperatorNote: "checked", NodeID: node, AttemptID: attempt, RowVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if retry("retry-node", "a2", 4) != 0 || retry("retry-node", "a1", 3) != 0 || retry("retry-open", "a1", 4) != 0 {
		t.Fatal("a retry of another attempt, row version or an open update changed a row")
	}
	if retry("retry-node", "a1", 4) != 1 {
		t.Fatal("the retry of the named failed attempt was not saved")
	}
	row, err := q.GetNodeUpdateProgress(ctx, "retry-node")
	if err != nil {
		t.Fatal(err)
	}
	var note, lastError sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT operator_note, last_error FROM foghorn.node_update_state WHERE node_id = 'retry-node'").Scan(&note, &lastError); err != nil {
		t.Fatal(err)
	}
	if row.Phase != "idle" || row.TargetRelease != "" || row.RowVersion != 5 || row.AttemptID != "a1" || note.String != "checked" || lastError.Valid {
		t.Fatalf("state = %+v, note %v, last error %v; want idle without a target at row version 5, attempt a1 and the note", row, note, lastError)
	}
	if retry("retry-node", "a1", 5) != 0 {
		t.Fatal("a second retry of an idle node changed it")
	}
}
