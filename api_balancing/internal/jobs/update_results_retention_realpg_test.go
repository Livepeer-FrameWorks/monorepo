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
// it is.
func TestNodeUpdateResultRetentionKeepsTheNewestOfEachAttempt_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx := context.Background()
	result := func(node, attempt, age string) {
		t.Helper()
		retentionExec(t, conn, `
			INSERT INTO foghorn.node_update_results (node_id, attempt_id, target_release, outcome, received_at)
			VALUES ($1, NULLIF($2, ''), 'stable:v2', 'matched', NOW() - $3::interval)`, node, attempt, age)
	}
	retentionExec(t, conn, `
		INSERT INTO foghorn.node_update_results (node_id, attempt_id, target_release, outcome, received_at)
		SELECT 'node-bulk', 'bulk', 'stable:v2', 'unmatched', NOW() - INTERVAL '40 days' - g * INTERVAL '1 second'
		FROM generate_series(1, $1::int) g`, historyPurgeBatch+200)
	result("node-a", "a1", "60 days") // older than the newest of a1: deleted
	result("node-a", "a1", "50 days") // the newest of a1: kept
	result("node-a", "a2", "45 days") // the only result of a2: kept
	result("node-a", "", "40 days")   // older of the results without an ID: deleted
	result("node-a", "", "35 days")   // the newest without an ID: kept
	result("node-b", "a1", "60 days") // another node's a1: kept
	result("node-a", "a3", "40 days") // older of a3, its newest is recent: deleted
	result("node-a", "a3", "1 day")   // recent: kept

	purged, err := purgeRetainedHistory(ctx, foghorndb.New(conn))
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(historyPurgeBatch + 200 - 1 + 3); purged.updateResults != want {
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
	again, err := purgeRetainedHistory(ctx, foghorndb.New(conn))
	if err != nil || again.updateResults != 0 {
		t.Fatalf("second pass purged %d update results (%v), want none", again.updateResults, err)
	}
}
