//go:build schema_verify

package control

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// TestPresenceBatchNeverWaitsForOneNode_RealYugabyte refreshes one batch of 25 nodes, 20 copies each, from a Foghorn
// whose database round trip costs 110 ms, while a slow write on another session holds one node's rows: its report
// watermark, or one of its copies. YugabyteDB lets the batch wait for that row until statement_timeout. The other 24
// nodes must still be refreshed within the batch deadline, every one of their copies, while the held node alone fails
// and keeps its copies' old last_seen_at. Once the slow write ends, the held node is refreshed too.
func TestPresenceBatchNeverWaitsForOneNode_RealYugabyte(t *testing.T) {
	for _, held := range []string{"watermark", "copy"} {
		t.Run(held, func(t *testing.T) {
			presenceBatchNeverWaitsForOneNode(t, held)
		})
	}
}

func presenceBatchNeverWaitsForOneNode(t *testing.T, held string) {
	const (
		nodeCount     = 25
		copiesPerNode = 20
		heldNode      = 11
		batchDeadline = 30 * time.Second
		fence         = int64(4503599627370502)
		tenantID      = "66666666-6666-4666-8666-666666666667"
	)
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "presence_batch_"+held, "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	ctx := context.Background()
	prefix := "presence-batch-" + held + "-" + uuid.NewString()[:8]
	nodeID := func(i int) string { return fmt.Sprintf("%s-node-%03d", prefix, i) }

	// Every copy was last seen five minutes ago; the watermarks hold the report the batch re-asserts.
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
SELECT md5($3 || i), 'vod', $1::uuid, 'ready', 'stream-' || i FROM generate_series(1, $2::int) AS i`,
		tenantID, copiesPerNode, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role,
    inventory_reported_at_ms, last_seen_at, last_emitted_version)
SELECT md5($3 || a), $3 || '-node-' || lpad(n::text, 3, '0'), '/data/vod/' || md5($3 || a) || '.mp4', 1048576, true,
    false, 'cache', 1, LOCALTIMESTAMP - INTERVAL '5 minutes', 1
FROM generate_series(1, $2::int) AS a, generate_series(0, $1::int - 1) AS n`, nodeCount, copiesPerNode, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.node_artifact_report_watermark (node_id, connection_fence, seq)
SELECT $2 || '-node-' || lpad(n::text, 3, '0'), $3, 5 FROM generate_series(0, $1::int - 1) AS n`, nodeCount, prefix, fence); err != nil {
		t.Fatal(err)
	}
	reportedAt := time.Now().UnixMilli()
	batch := make([]state.NodePresenceRefresh, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		records := make([]state.ArtifactRecord, 0, copiesPerNode)
		for a := 1; a <= copiesPerNode; a++ {
			var hash string
			if err := admin.QueryRowContext(ctx, `SELECT md5($1 || $2::int)`, prefix, a).Scan(&hash); err != nil {
				t.Fatal(err)
			}
			records = append(records, state.ArtifactRecord{
				ArtifactHash: hash, FilePath: "/data/vod/" + hash + ".mp4", SizeBytes: 1048576, Role: "cache", IsComplete: true,
				ReportConnectionFence: fence, ReportSeq: 6, ReportedAtMs: reportedAt,
			})
		}
		batch = append(batch, state.NodePresenceRefresh{NodeID: nodeID(i), Artifacts: records})
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	slowDSN := startLatencyProxy(t, u.Host, remoteLeaderOneWay).dsn(t, dsn)
	_, _, inventoryCfg := database.BulkheadConfigs()
	inventoryCfg.ServiceName, inventoryCfg.URL = "foghorn", slowDSN
	inventoryPool, err := database.Connect(inventoryCfg, logging.NewLogger())
	if err != nil {
		t.Fatalf("connect production-configured inventory pool through the latency proxy: %v", err)
	}
	t.Cleanup(func() { _ = inventoryPool.Close() })
	previousDB, previousInv := db, invDB
	SetDB(inventoryPool)
	SetInventoryDB(inventoryPool)
	t.Cleanup(func() { SetDB(previousDB); SetInventoryDB(previousInv) })

	// The slow write: another session holds one of the node's rows for longer than the batch may take.
	holder, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	hold := `UPDATE foghorn.node_artifact_report_watermark SET seq = seq WHERE node_id = $1`
	if held == "copy" {
		hold = `UPDATE foghorn.artifact_nodes SET size_bytes = size_bytes WHERE node_id = $1 AND artifact_hash = md5($2 || 7)`
	}
	holdArgs := []any{nodeID(heldNode)}
	if held == "copy" {
		holdArgs = append(holdArgs, prefix)
	}
	if res, holdErr := holder.ExecContext(ctx, hold, holdArgs...); holdErr != nil {
		t.Fatal(holdErr)
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("the slow write holds %d rows of %s, want 1", n, nodeID(heldNode))
	}

	var attempts []string
	previousObserved := presenceAttemptObserved
	presenceAttemptObserved = func(kind string, nodes int, took time.Duration, attemptErr error) {
		attempts = append(attempts, fmt.Sprintf("%s %d nodes %s %s", kind, nodes, took.Round(time.Millisecond), database.SQLState(attemptErr)))
	}
	t.Cleanup(func() { presenceAttemptObserved = previousObserved })
	refreshCtx, cancel := context.WithTimeout(ctx, batchDeadline)
	refreshStarted := time.Now()
	results := NewArtifactRepository().RefreshNodesPresence(refreshCtx, batch)
	took := time.Since(refreshStarted)
	cancel()
	for _, a := range attempts {
		t.Logf("attempt: %s", a)
	}

	refreshedCopies := func(node string) int {
		var n int
		if queryErr := admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.artifact_nodes
WHERE node_id = $1 AND NOT is_orphaned AND last_seen_at > LOCALTIMESTAMP - INTERVAL '1 minute'`, node).Scan(&n); queryErr != nil {
			t.Fatal(queryErr)
		}
		return n
	}
	var current, failed int
	for i, r := range results {
		if i == heldNode {
			continue
		}
		if r.Err == nil && !r.Stale && r.Present == copiesPerNode && refreshedCopies(nodeID(i)) == copiesPerNode {
			current++
		} else {
			failed++
			t.Errorf("%s: result %+v with %d of %d copies refreshed, want every copy refreshed although only %s is held",
				nodeID(i), r, refreshedCopies(nodeID(i)), copiesPerNode, nodeID(heldNode))
		}
	}
	t.Logf("held %s of %s: the batch of %d nodes returned after %s at %s per round trip; %d other nodes current, %d not; held node: %v",
		held, nodeID(heldNode), nodeCount, took.Round(time.Millisecond), 2*remoteLeaderOneWay, current, failed, results[heldNode].Err)

	// The held node is isolated in three timed-out attempts (25, 5, 1 nodes), each its statement_timeout plus up to
	// 2.5 s for YugabyteDB to cancel the wait and the round trips, beside eight successful attempts of about 1 s.
	timedOut := 0
	for _, a := range attempts {
		if strings.HasSuffix(a, " 57014") {
			timedOut++
		}
	}
	if timedOut > 3 {
		t.Errorf("%d attempts timed out isolating one held node, want at most 3 (25, 5, 1 nodes)", timedOut)
	}
	if bound := 20 * time.Second; took >= bound {
		t.Errorf("the batch took %s, want it back within %s, well inside its %s deadline", took.Round(time.Millisecond), bound, batchDeadline)
	}
	if results[heldNode].Err == nil || database.SQLState(results[heldNode].Err) != "57014" {
		t.Errorf("held node result %+v, want it failed alone by the statement timeout", results[heldNode])
	}
	if n := refreshedCopies(nodeID(heldNode)); n != 0 {
		t.Errorf("%d copies of the held node were refreshed while its row was held, want none", n)
	}

	if err = holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	again := NewArtifactRepository().RefreshNodesPresence(ctx, batch[heldNode:heldNode+1])
	if again[0].Err != nil || again[0].Present != copiesPerNode || refreshedCopies(nodeID(heldNode)) != copiesPerNode {
		t.Errorf("after the slow write ended, the held node's refresh = %+v with %d copies refreshed, want all %d",
			again[0], refreshedCopies(nodeID(heldNode)), copiesPerNode)
	}
}
