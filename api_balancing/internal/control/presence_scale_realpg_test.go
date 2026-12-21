//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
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

// TestHundredsOfNodesStayLiveFromARemoteLeader_RealYugabyte hands 100, then 300, nodes to one Foghorn replica whose
// database round trip costs 110 ms. Every node holds 40 live copies, last seen just before the nodes arrived, and
// reports them unchanged every 10 s. Each node's first snapshot on this replica is written in full, and those writes
// queue for minutes behind two write workers; meanwhile the refresh lane keeps the waiting nodes' copies warm and the
// written nodes' copies refreshed. Throughout, every live copy must have been refreshed within the last 90 s, the
// origin-liveness window relay and federation read from last_seen_at, and no copy may be orphaned.
func TestHundredsOfNodesStayLiveFromARemoteLeader_RealYugabyte(t *testing.T) {
	for _, nodeCount := range []int{100, 300} {
		t.Run(fmt.Sprintf("%d_nodes", nodeCount), func(t *testing.T) {
			hundredsOfNodesStayLive(t, nodeCount)
		})
	}
}

func hundredsOfNodesStayLive(t *testing.T, nodeCount int) {
	const (
		copiesPerNode  = 40
		reportInterval = 10 * time.Second
		observeFor     = 150 * time.Second
		originWindow   = 90 * time.Second
		fence          = int64(4503599627370501)
		tenantID       = "66666666-6666-4666-8666-666666666666"
	)
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "presence_scale", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	ctx := context.Background()
	prefix := fmt.Sprintf("presence-%d-%s", nodeCount, uuid.NewString()[:8])
	nodeID := func(i int) string { return fmt.Sprintf("%s-node-%03d", prefix, i) }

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
    false, 'cache', 1, NOW(), 1
FROM generate_series(1, $2::int) AS a, generate_series(0, $1::int - 1) AS n`, nodeCount, copiesPerNode, prefix); err != nil {
		t.Fatal(err)
	}
	var hashes []string
	rows, err := admin.QueryContext(ctx, `SELECT md5($2 || i) FROM generate_series(1, $1::int) AS i ORDER BY i`, copiesPerNode, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var hash string
		if scanErr := rows.Scan(&hash); scanErr != nil {
			t.Fatal(scanErr)
		}
		hashes = append(hashes, hash)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := make([]*ipcpb.StoredArtifact, 0, len(hashes))
	for i, hash := range hashes {
		snapshot = append(snapshot, &ipcpb.StoredArtifact{
			ClipHash: hash, StreamName: fmt.Sprintf("stream-%d", i+1), FilePath: "/data/vod/" + hash + ".mp4", SizeBytes: 1048576,
			Format: "mp4", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, Role: ipcpb.StoredArtifact_ROLE_CACHE, IsComplete: true,
		})
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	slowDSN := startLatencyProxy(t, u.Host, remoteLeaderOneWay).dsn(t, dsn)
	foregroundCfg, backgroundCfg, inventoryCfg := database.BulkheadConfigs()
	openPool := func(cfg database.Config) *sql.DB {
		cfg.ServiceName = "foghorn"
		cfg.URL = slowDSN
		pool, connectErr := database.Connect(cfg, logging.NewLogger())
		if connectErr != nil {
			t.Fatalf("connect production-configured pool through the latency proxy: %v", connectErr)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	previousDB, previousBG, previousInv := db, bgDB, invDB
	SetDB(openPool(foregroundCfg))
	SetBackgroundDB(openPool(backgroundCfg))
	SetInventoryDB(openPool(inventoryCfg))
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetInventoryDB(previousInv) })

	var writesMu sync.Mutex
	writes := make(map[string]int)
	state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{Write: func(kind, result string, _ float64) {
		writesMu.Lock()
		writes[kind+"/"+result]++
		writesMu.Unlock()
	}})
	t.Cleanup(func() { state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{}) })
	var attemptsMu sync.Mutex
	var refreshAttempts []time.Duration
	var timedOutAttempts int
	previousObserved := presenceAttemptObserved
	presenceAttemptObserved = func(kind string, _ int, took time.Duration, attemptErr error) {
		attemptsMu.Lock()
		defer attemptsMu.Unlock()
		if kind == "refresh" {
			refreshAttempts = append(refreshAttempts, took)
		}
		if isStatementTimeout(attemptErr) {
			timedOutAttempts++
		}
	}
	t.Cleanup(func() { presenceAttemptObserved = previousObserved })
	for i := range nodeCount {
		registerPlatformNodes(t, nodeID(i))
	}
	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})
	t.Cleanup(sm.Shutdown)

	oldestLive := func() float64 {
		var age sql.NullFloat64
		if queryErr := admin.QueryRowContext(ctx, `
SELECT EXTRACT(EPOCH FROM NOW() - MIN(last_seen_at))::float8 FROM foghorn.artifact_nodes
WHERE node_id LIKE $1 || '-node-%' AND NOT is_orphaned`, prefix).Scan(&age); queryErr != nil {
			t.Fatal(queryErr)
		}
		return age.Float64
	}

	started := time.Now()
	var worstAge float64
	var worstAt time.Duration
	for seq := int64(1); time.Since(started) < observeFor; seq++ {
		for i := 0; i < nodeCount; i++ {
			order := state.ArtifactReportOrder{Fence: fence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
			if reportErr := sm.SetNodeArtifacts(nodeID(i), snapshot, order); reportErr != nil {
				t.Fatalf("report seq %d of %s not accepted: %v", seq, nodeID(i), reportErr)
			}
		}
		for next := time.Now().Add(reportInterval); time.Now().Before(next); time.Sleep(2 * time.Second) {
			if age := oldestLive(); age > worstAge {
				worstAge, worstAt = age, time.Since(started)
			}
		}
	}

	var orphaned, written int
	if err = admin.QueryRowContext(ctx, `
SELECT count(*) FILTER (WHERE is_orphaned) FROM foghorn.artifact_nodes WHERE node_id LIKE $1 || '-node-%'`, prefix).Scan(&orphaned); err != nil {
		t.Fatal(err)
	}
	if err = admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.node_artifact_report_watermark WHERE node_id LIKE $1 || '-node-%'`, prefix).Scan(&written); err != nil {
		t.Fatal(err)
	}
	writesMu.Lock()
	summary := fmt.Sprint(writes)
	writesMu.Unlock()
	t.Logf("%d nodes x %d copies at %s per round trip over %s: oldest live copy %.1fs (at %s), %d nodes written, %d copies orphaned, writes %s",
		nodeCount, copiesPerNode, 2*remoteLeaderOneWay, observeFor, worstAge, worstAt.Round(time.Second), written, orphaned, summary)

	if worstAge >= originWindow.Seconds() {
		t.Errorf("a live copy went %.1fs without a presence refresh (at %s), want less than the %s origin-liveness window",
			worstAge, worstAt.Round(time.Second), originWindow)
	}
	if orphaned != 0 {
		t.Errorf("%d copies of reporting nodes were orphaned, want none", orphaned)
	}
	attemptsMu.Lock()
	defer attemptsMu.Unlock()
	sorted := slices.Clone(refreshAttempts)
	slices.Sort(sorted)
	if len(sorted) > 0 {
		t.Logf("refresh batch attempts: %d, p50 %s, p95 %s, max %s; %d timed out", len(sorted), sorted[len(sorted)/2].Round(time.Millisecond),
			sorted[len(sorted)*95/100].Round(time.Millisecond), sorted[len(sorted)-1].Round(time.Millisecond), timedOutAttempts)
	}
	// No row is held here, so a healthy batch must fit its statement_timeout and never split.
	if timedOutAttempts != 0 {
		t.Errorf("%d presence attempts ran into statement_timeout with no row held, want none", timedOutAttempts)
	}
}
