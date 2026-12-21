//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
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

// remoteLeaderInventory is one node's placement on a Foghorn whose database round trip costs about 110 ms, as it does
// between regions.
type remoteLeaderInventory struct {
	admin  *sql.DB
	nodeID string
	hashes []string
	sm     *state.StreamStateManager
	mu     sync.Mutex
	writes map[string]int
}

const (
	remoteLeaderOneWay = 55 * time.Millisecond
	remoteLeaderFence  = int64(4503599627370498)
	remoteLeaderTenant = "55555555-5555-4555-8555-555555555555"
)

func newRemoteLeaderInventory(t *testing.T, name string, copies int) *remoteLeaderInventory {
	t.Helper()
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, name, "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	ctx := context.Background()
	prefix := name + "-" + uuid.NewString()[:8]
	f := &remoteLeaderInventory{admin: admin, nodeID: prefix + "-node", writes: make(map[string]int)}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
SELECT md5($3 || i), 'vod', $1::uuid, 'ready', 'stream-' || i FROM generate_series(1, $2::int) AS i`,
		remoteLeaderTenant, copies, prefix); err != nil {
		t.Fatal(err)
	}
	rows, err := admin.QueryContext(ctx, `SELECT md5($2 || i) FROM generate_series(1, $1::int) AS i ORDER BY 1`, copies, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var hash string
		if scanErr := rows.Scan(&hash); scanErr != nil {
			t.Fatal(scanErr)
		}
		f.hashes = append(f.hashes, hash)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatal(rowsErr)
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
		pool, err := database.Connect(cfg, logging.NewLogger())
		if err != nil {
			t.Fatalf("connect production-configured pool through the latency proxy: %v", err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	previousDB, previousBG, previousInv := db, bgDB, invDB
	SetDB(openPool(foregroundCfg))
	SetBackgroundDB(openPool(backgroundCfg))
	SetInventoryDB(openPool(inventoryCfg))
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetInventoryDB(previousInv) })

	state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{Write: func(kind, result string, seconds float64) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.writes[kind+"/"+result]++
		t.Logf("%s write %s after %.1fs", kind, result, seconds)
	}})
	t.Cleanup(func() { state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{}) })
	registerPlatformNodes(t, f.nodeID)
	f.sm = state.NewStreamStateManager()
	f.sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})
	t.Cleanup(f.sm.Shutdown)
	return f
}

// seedCopies places the given artifacts on the node; a copy that is not orphaned has already emitted its GAINED.
func (f *remoteLeaderInventory) seedCopies(t *testing.T, hashes []string, role string, orphaned bool, unseenFor time.Duration) {
	t.Helper()
	for _, hash := range hashes {
		if _, err := f.admin.ExecContext(context.Background(), `
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role,
    inventory_reported_at_ms, last_seen_at, last_emitted_version)
VALUES ($1::text, $2, '/data/vod/' || $1::text || '.mp4', 1048576, true, $3::boolean, $4, 1,
    NOW() - make_interval(secs => $5::double precision), CASE WHEN $3::boolean THEN 0 ELSE 1 END)`,
			hash, f.nodeID, orphaned, role, unseenFor.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
}

// reportUntil sends the node's inventory every 10 s, as its sidecar does, until done or the deadline.
func (f *remoteLeaderInventory) reportUntil(t *testing.T, hashes []string, within time.Duration, done func() bool) (time.Duration, bool) {
	t.Helper()
	snapshot := make([]*ipcpb.StoredArtifact, 0, len(hashes))
	for _, hash := range hashes {
		snapshot = append(snapshot, &ipcpb.StoredArtifact{
			ClipHash: hash, FilePath: "/data/vod/" + hash + ".mp4", SizeBytes: 1048576, Format: "mp4",
			ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, Role: ipcpb.StoredArtifact_ROLE_CACHE,
		})
	}
	started := time.Now()
	for seq := int64(1); time.Since(started) < within; seq++ {
		order := state.ArtifactReportOrder{Fence: remoteLeaderFence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
		if err := f.sm.SetNodeArtifacts(f.nodeID, snapshot, order); err != nil {
			t.Fatalf("report seq %d not accepted: %v", seq, err)
		}
		for next := time.Now().Add(10 * time.Second); time.Now().Before(next); time.Sleep(500 * time.Millisecond) {
			if done() {
				return time.Since(started), true
			}
		}
	}
	return time.Since(started), false
}

func (f *remoteLeaderInventory) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.admin.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// requireOneEventPerCopy checks both outboxes: every given transition is recorded once per copy, under one event ID.
func (f *remoteLeaderInventory) requireOneEventPerCopy(t *testing.T, transition string, copies int) {
	t.Helper()
	var events, artifacts, paired int
	if err := f.admin.QueryRowContext(context.Background(), `
SELECT count(*), count(DISTINCT o.artifact_id), count(d.event_id)
FROM foghorn.artifact_event_outbox o
LEFT JOIN foghorn.domain_event_outbox d ON d.event_id = o.id AND d.aggregate_id = o.artifact_id AND d.tenant_id = o.tenant_id
WHERE o.event_kind = 'artifact_node_copy' AND o.tenant_id = $1::uuid
  AND COALESCE(o.payload->>'nodeId', o.payload->>'node_id') = $2
  AND COALESCE(o.payload->>'transition', 'GAINED') LIKE '%' || $3`,
		remoteLeaderTenant, f.nodeID, transition).Scan(&events, &artifacts, &paired); err != nil {
		t.Fatal(err)
	}
	if events != copies || artifacts != copies || paired != copies {
		t.Errorf("%s events = %d for %d artifacts, %d paired with their domain event; want %d of each", transition, events, artifacts, paired, copies)
	}
}

// TestReturningNodeRestoresItsCopiesFromARemoteLeader_RealYugabyte returns a node whose 220 copies were orphaned while
// it was away. Every copy is a placement transition with its own GAINED. The node's first inventory write must land
// within the writer's deadline, so its copies become present instead of the same write starting over on every report.
func TestReturningNodeRestoresItsCopiesFromARemoteLeader_RealYugabyte(t *testing.T) {
	const copies = 220
	f := newRemoteLeaderInventory(t, "node_return", copies)
	f.seedCopies(t, f.hashes[:1], "origin", true, 20*time.Minute)
	f.seedCopies(t, f.hashes[1:], "cache", true, 20*time.Minute)

	present := func() int {
		return f.count(t, `SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND NOT is_orphaned`, f.nodeID)
	}
	took, ok := f.reportUntil(t, f.hashes, 100*time.Second, func() bool { return present() == copies })
	f.mu.Lock()
	summary := fmt.Sprint(f.writes)
	f.mu.Unlock()
	t.Logf("%d of %d copies present after %s at %s per round trip, writes %s", present(), copies, took.Round(time.Second), 2*remoteLeaderOneWay, summary)
	if !ok {
		t.Fatalf("a returning node still has %d of %d copies present after %s, writes %s", present(), copies, took.Round(time.Second), summary)
	}
	f.requireOneEventPerCopy(t, "GAINED", copies)
	if got := f.count(t, `SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND role = 'origin' AND is_complete`, f.nodeID); got != 1 {
		t.Errorf("complete origin copies after the return = %d, want the 1 the node held before", got)
	}
}

// TestStaleCopiesDoNotStopPresenceRefreshFromARemoteLeader_RealYugabyte reports half of a node's copies; the other half
// left the node without a deletion report and are past the stale window. Their sweep runs in the presence refresh's
// transaction, so it must fit the refresh deadline: otherwise the rollback also drops the refresh of the copies the
// node still reports, and those leave the 90 s origin-liveness window.
func TestStaleCopiesDoNotStopPresenceRefreshFromARemoteLeader_RealYugabyte(t *testing.T) {
	const reported, stale = 110, 110
	f := newRemoteLeaderInventory(t, "stale_sweep", reported+stale)
	f.seedCopies(t, f.hashes[:reported], "cache", false, 0)

	live := f.hashes[:reported]
	refreshed := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.writes["refresh/ok"]
	}
	if _, ok := f.reportUntil(t, live, 90*time.Second, func() bool { return refreshed() > 0 }); !ok {
		t.Fatal("the node's copies were never refreshed before any copy went stale")
	}
	before := refreshed()
	f.seedCopies(t, f.hashes[reported:], "cache", false, 11*time.Minute)

	started := time.Now()
	for seq := int64(1000); time.Since(started) < 100*time.Second && refreshed() == before; seq++ {
		snapshot := make([]*ipcpb.StoredArtifact, 0, len(live))
		for _, hash := range live {
			snapshot = append(snapshot, &ipcpb.StoredArtifact{
				ClipHash: hash, FilePath: "/data/vod/" + hash + ".mp4", SizeBytes: 1048576, Format: "mp4",
				ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, Role: ipcpb.StoredArtifact_ROLE_CACHE,
			})
		}
		order := state.ArtifactReportOrder{Fence: remoteLeaderFence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
		if err := f.sm.SetNodeArtifacts(f.nodeID, snapshot, order); err != nil {
			t.Fatalf("report seq %d not accepted: %v", seq, err)
		}
		time.Sleep(5 * time.Second)
	}
	var age float64
	if err := f.admin.QueryRowContext(context.Background(), `
SELECT EXTRACT(EPOCH FROM NOW() - MIN(last_seen_at))::float8 FROM foghorn.artifact_nodes
WHERE node_id = $1 AND artifact_hash = ANY($2::text[])`, f.nodeID, live).Scan(&age); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	summary := fmt.Sprint(f.writes)
	f.mu.Unlock()
	t.Logf("oldest reported copy seen %.1fs ago, writes %s", age, summary)
	if refreshed() == before {
		t.Fatalf("no presence refresh succeeded in %s once %d copies went stale; the oldest copy the node still reports was seen %.1fs ago (origin-liveness window 90s), writes %s",
			time.Since(started).Round(time.Second), stale, age, summary)
	}
	if got := f.count(t, `SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND is_orphaned`, f.nodeID); got != stale {
		t.Errorf("orphaned copies = %d, want %d", got, stale)
	}
	f.requireOneEventPerCopy(t, "LOST", stale)
}
