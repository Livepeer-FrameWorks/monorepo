//go:build schema_verify

package control

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// TestInventoryWriteSurvivesALostCommit_RealYugabyte drops the database connection of an inventory write at its COMMIT,
// before the database receives it, and after the database confirmed it but before Foghorn sees the reply. Both look
// the same to Foghorn. A third case keeps the connection open and refuses the COMMIT with the error YugabyteDB gives a
// transaction that must restart. A proxy injects that error and rolls the transaction back, so the case tests how
// inventory recovers from it and not why YugabyteDB raises it. The database is checked before the next report, so each
// case is known to have done what it says. A lost COMMIT fails the write once without a replay, because Foghorn cannot
// tell whether it landed; the node's next report, with a newer sequence, must repair it. A refused COMMIT did not land,
// so Foghorn replays the write at once and no write fails. Either way every copy must end right and every transition
// be recorded exactly once, for a first full write that restores and orphans copies and for a later write of one new
// copy.
func TestInventoryWriteSurvivesALostCommit_RealYugabyte(t *testing.T) {
	for _, lost := range []struct {
		name      string
		mode      int32
		committed bool
	}{
		{"request", loseCommitRequest, false},
		{"reply", loseCommitReply, true},
		{"refused (injected)", refuseCommit, false},
	} {
		t.Run(lost.name, func(t *testing.T) { verifyLostCommit(t, lost.mode, lost.committed) })
	}
}

// lockedBuffer collects log output written by the writer's goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func verifyLostCommit(t *testing.T, mode int32, committed bool) {
	t.Helper()
	const (
		restored, stale = 30, 10
		fence           = int64(4503599627370501)
		tenantID        = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		firstVersion    = int64(4503599627370497)
	)
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "lost_commit", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	ctx := context.Background()
	tag := uuid.NewString()[:8]
	nodeID := "lost-commit-" + tag
	hash := func(i int) string { return fmt.Sprintf("%s-%03d", tag, i) }
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
SELECT $1 || '-' || lpad(i::text, 3, '0'), 'vod', $2::uuid, 'ready' FROM generate_series(0, $3::int) i`, []any{tag, tenantID, restored + stale}},
		{`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role,
    inventory_reported_at_ms, last_seen_at, last_emitted_version)
SELECT $1 || '-' || lpad(i::text, 3, '0'), $2, '/data/vod', 1, true, i < $3::int, CASE WHEN i = 0 THEN 'origin' ELSE 'cache' END, 1,
       NOW() - INTERVAL '20 minutes', CASE WHEN i < $3::int THEN 0 ELSE 1 END
FROM generate_series(0, $4::int - 1) i`, []any{tag, nodeID, restored, restored + stale}},
	} {
		if _, err := admin.ExecContext(ctx, seed.query, seed.args...); err != nil {
			t.Fatal(err)
		}
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	_, _, cfg := database.BulkheadConfigs()
	proxy := startLatencyProxy(t, u.Host, 2*time.Millisecond)
	cfg.ServiceName, cfg.URL = "foghorn", proxy.dsn(t, dsn)
	pool, err := database.Connect(cfg, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	previousDB, previousBG, previousInv := db, bgDB, invDB
	SetDB(admin)
	SetBackgroundDB(admin)
	SetInventoryDB(pool) // only the inventory writer's connections run through the proxy
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetInventoryDB(previousInv) })

	logs := &lockedBuffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	state.SetLogger(logger)
	t.Cleanup(func() { state.SetLogger(nil) })
	var mu sync.Mutex
	results := make(map[string]int)
	state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{Write: func(kind, result string, _ float64) {
		mu.Lock()
		defer mu.Unlock()
		results[kind+"/"+result]++
	}})
	t.Cleanup(func() { state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{}) })
	count := func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return results[key]
	}
	waitFor := func(key string, n int) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); count(key) < n; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("no %s within 20s", key)
			}
		}
	}

	registerPlatformNodes(t, nodeID)
	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})
	shutdown := sync.OnceFunc(sm.Shutdown)
	t.Cleanup(shutdown)
	var seq int64
	report := func(copies []int) {
		t.Helper()
		seq++
		snapshot := make([]*ipcpb.StoredArtifact, 0, len(copies))
		for _, i := range copies {
			snapshot = append(snapshot, &ipcpb.StoredArtifact{
				ClipHash: hash(i), FilePath: "/data/vod", SizeBytes: 1, Format: "mp4",
				ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, Role: ipcpb.StoredArtifact_ROLE_CACHE,
			})
		}
		order := state.ArtifactReportOrder{Fence: fence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
		if rerr := sm.SetNodeArtifacts(nodeID, snapshot, order); rerr != nil {
			t.Fatalf("report seq %d not accepted: %v", seq, rerr)
		}
	}
	type stored struct{ present, orphaned, gained, lost, legacy, paired, versions, unmatched, seq int }
	read := func() stored {
		t.Helper()
		var s stored
		if qerr := admin.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND NOT is_orphaned AND last_seen_at > NOW() - INTERVAL '10 minutes'),
  (SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND is_orphaned),
  (SELECT count(*) FROM foghorn.artifact_event_outbox WHERE artifact_id LIKE $2 || '-%' AND payload->>'transition' = 'GAINED'),
  (SELECT count(*) FROM foghorn.artifact_event_outbox WHERE artifact_id LIKE $2 || '-%' AND payload->>'transition' = 'LOST'),
  (SELECT count(*) FROM foghorn.artifact_event_outbox WHERE artifact_id LIKE $2 || '-%'),
  (SELECT count(*) FROM foghorn.domain_event_outbox d JOIN foghorn.artifact_event_outbox o ON o.id = d.event_id AND o.artifact_id = d.aggregate_id AND o.tenant_id = d.tenant_id
   WHERE d.aggregate_id LIKE $2 || '-%'),
  (SELECT count(*) FROM foghorn.artifact_node_copy_version_counter WHERE node_id = $1 AND value = $3),
  (SELECT count(*) FROM foghorn.artifact_node_copy_version_counter WHERE node_id = $1 AND value <> $3)
  + (SELECT count(*) FROM foghorn.domain_event_outbox WHERE aggregate_id LIKE $2 || '-%')
  - (SELECT count(*) FROM foghorn.artifact_event_outbox WHERE artifact_id LIKE $2 || '-%'),
  COALESCE((SELECT seq FROM foghorn.node_artifact_report_watermark WHERE node_id = $1), 0)`,
			nodeID, tag, firstVersion).Scan(&s.present, &s.orphaned, &s.gained, &s.lost, &s.legacy, &s.paired, &s.versions, &s.unmatched, &s.seq); qerr != nil {
			t.Fatal(qerr)
		}
		return s
	}
	require := func(when string, want stored) {
		t.Helper()
		// A server that loses its client mid-transaction rolls back when it notices.
		var got stored
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if got = read(); got == want || time.Now().After(deadline) {
				break
			}
		}
		if got != want {
			t.Fatalf("%s: stored %+v, want %+v", when, got, want)
		}
	}

	// The node returns with orphaned copies to restore, and no longer reports the stale ones.
	reported := make([]int, 0, restored+1)
	for i := range restored {
		reported = append(reported, i)
	}
	before := stored{orphaned: restored}
	after := stored{present: restored, orphaned: stale, gained: restored, lost: stale, legacy: restored + stale,
		paired: restored + stale, versions: restored + stale, seq: 1}
	proxy.loseCommit.Store(mode)
	report(reported)
	if mode == refuseCommit {
		waitFor("full/ok", 1)
		if proxy.loseCommit.Load() != 0 {
			t.Fatal("the write succeeded without its COMMIT being refused")
		}
		require("after the first write's refused COMMIT was replayed", after)
	} else {
		waitFor("full/failed", 1)
		if proxy.loseCommit.Load() != 0 {
			t.Fatal("the write failed before its COMMIT")
		}
		time.Sleep(time.Second) // long enough for a replay, which must not happen
		if committed {
			require("after the first write's COMMIT reply was lost", after)
		} else {
			require("after the first write's COMMIT failed", before)
		}
		if n := count("full/ok") + count("diff/ok"); n != 0 {
			t.Fatalf("%d writes succeeded before the next report: the write was replayed", n)
		}
		report(reported)
		waitFor("full/ok", 1)
		after.seq = 2
		require("after the report that followed the first write", after)
	}

	// One new copy, with the writer's memory of the node intact.
	reported = append(reported, restored+stale)
	withNew := after
	withNew.present++
	withNew.gained++
	withNew.legacy++
	withNew.paired++
	withNew.versions++
	withNew.seq = after.seq + 1
	proxy.loseCommit.Store(mode)
	report(reported)
	if mode == refuseCommit {
		waitFor("diff/ok", 1)
		if proxy.loseCommit.Load() != 0 {
			t.Fatal("the new copy's write succeeded without its COMMIT being refused")
		}
		require("after the new copy's refused COMMIT was replayed", withNew)
	} else {
		waitFor("diff/failed", 1)
		time.Sleep(time.Second)
		if committed {
			require("after the new copy's COMMIT reply was lost", withNew)
		} else {
			require("after the new copy's COMMIT failed", after)
		}
		if n := count("diff/ok") + count("full/ok"); n != 1 {
			t.Fatalf("%d writes succeeded before the report after the new copy, want 1: the write was replayed", n)
		}
		report(reported)
		waitFor("diff/ok", 1)
		withNew.seq++
		require("after the report that followed the new copy", withNew)
	}

	var origins, matching int
	if err = admin.QueryRowContext(ctx, `SELECT
  count(*) FILTER (WHERE an.role = 'origin' AND an.is_complete AND NOT an.is_orphaned),
  count(*) FILTER (WHERE an.last_emitted_version = CASE WHEN an.is_orphaned THEN 0 ELSE v.value END)
FROM foghorn.artifact_nodes an
JOIN foghorn.artifact_node_copy_version_counter v ON v.artifact_hash = an.artifact_hash AND v.node_id = an.node_id
WHERE an.node_id = $1`, nodeID).Scan(&origins, &matching); err != nil {
		t.Fatal(err)
	}
	if origins != 1 || matching != restored+stale+1 {
		t.Errorf("complete origins = %d, copies recording their last event's version = %d; want 1 and %d", origins, matching, restored+stale+1)
	}
	shutdown()
	mu.Lock()
	defer mu.Unlock()
	failures := make([]string, 0, 2)
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "Failed to persist node artifact inventory") {
			failures = append(failures, strings.TrimSpace(line))
		}
	}
	if mode == refuseCommit {
		if results["full/failed"] != 0 || results["diff/failed"] != 0 || len(failures) != 0 {
			t.Errorf("results = %v with %d logged failures, want none: a refused COMMIT is replayed", results, len(failures))
		}
		if reused := proxy.reusedAfterRefusal.Load(); reused == 0 {
			t.Error("no refused connection was used again, want the pool to keep it")
		}
	} else if results["full/failed"] != 1 || results["diff/failed"] != 1 {
		t.Errorf("results = %v, want exactly one failed full and one failed diff write", results)
	}
	t.Logf("results %v; the writer's errors:\n%s", results, strings.Join(failures, "\n"))
}
