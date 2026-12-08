//go:build schema_verify

package jobs

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// A retention pass deletes edge update results past the history horizon, over
// more than one batch, and keeps the newest result of each node's attempt,
// counting results without an attempt ID as one attempt per node, however old
// it is. Results are saved through RecordNodeUpdateResult, which marks the
// older results of an attempt superseded, and then aged.
func TestNodeUpdateResultRetentionKeepsTheNewestOfEachAttempt_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx := context.Background()
	q := foghorndb.New(conn)
	record := func(delivery, node, attempt string) {
		t.Helper()
		if err := q.RecordNodeUpdateResult(ctx, foghorndb.RecordNodeUpdateResultParams{
			NodeID: node, DeliveryID: delivery, AttemptID: attempt, TargetRelease: "stable:v2", Components: "[]", Outcome: "matched",
		}); err != nil {
			t.Fatal(err)
		}
	}
	result := func(delivery, node, attempt, age string) {
		t.Helper()
		record(delivery, node, attempt)
		retentionExec(t, conn, `UPDATE foghorn.node_update_results SET received_at = NOW() - $3::interval
			WHERE node_id = $1 AND delivery_id = $2`, node, delivery, age)
	}
	// The bulk attempt's older results, already superseded by its newest one, which is saved through the writer.
	retentionExec(t, conn, `
		INSERT INTO foghorn.node_update_results (node_id, attempt_id, target_release, outcome, received_at, superseded)
		SELECT 'node-bulk', 'bulk', 'stable:v2', 'unmatched', NOW() - INTERVAL '41 days' - g * INTERVAL '1 second', true
		FROM generate_series(1, $1::int) g`, historyPurgeBatch+199)
	result("bulk-newest", "node-bulk", "bulk", "40 days")
	// Each attempt's results are saved in the order they arrived.
	result("a1-old", "node-a", "a1", "60 days")    // older than the newest of a1: deleted
	result("a1-new", "node-a", "a1", "50 days")    // the newest of a1: kept
	result("a2-only", "node-a", "a2", "45 days")   // the only result of a2: kept
	result("none-old", "node-a", "", "40 days")    // older of the results without an ID: deleted
	result("none-new", "node-a", "", "35 days")    // the newest without an ID: kept
	result("b-a1-only", "node-b", "a1", "60 days") // another node's a1: kept
	result("a3-old", "node-a", "a3", "40 days")    // older of a3, its newest is recent: deleted
	result("a3-new", "node-a", "a3", "1 day")      // recent: kept
	// A resend of a1's older delivery saves nothing and leaves a1's newest result unsuperseded.
	record("a1-old", "node-a", "a1")

	purged, err := purgeRetainedHistory(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(historyPurgeBatch + 199 + 3); purged.updateResults != want {
		t.Fatalf("purged %d update results, want %d", purged.updateResults, want)
	}
	count := func(node, attempt string) int {
		t.Helper()
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM foghorn.node_update_results
			WHERE node_id = $1 AND attempt_id IS NOT DISTINCT FROM NULLIF($2, '')`, node, attempt).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, tc := range []struct {
		node, attempt string
		want          int
	}{{"node-bulk", "bulk", 1}, {"node-a", "a1", 1}, {"node-a", "a2", 1}, {"node-a", "", 1}, {"node-b", "a1", 1}, {"node-a", "a3", 1}} {
		if got := count(tc.node, tc.attempt); got != tc.want {
			t.Errorf("%s/%q keeps %d results, want %d", tc.node, tc.attempt, got, tc.want)
		}
	}
	if !retentionRowExists(t, conn, `SELECT 1 FROM foghorn.node_update_results WHERE node_id = 'node-a' AND attempt_id = 'a1' AND received_at < NOW() - INTERVAL '49 days'`) {
		t.Error("the kept a1 result is not its newest")
	}
	if retentionRowExists(t, conn, `SELECT 1 FROM foghorn.node_update_results WHERE superseded`) {
		t.Error("a kept result is marked superseded")
	}
	again, err := purgeRetainedHistory(ctx, q)
	if err != nil || again.updateResults != 0 {
		t.Fatalf("second pass purged %d update results (%v), want none", again.updateResults, err)
	}
}
