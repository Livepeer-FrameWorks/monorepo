//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// TestManyNodesReturnTogetherFromARemoteLeader_RealYugabyte returns 100 nodes to one Foghorn replica at once, with
// every database round trip costing 110 ms. Each node has 100 orphaned copies to restore (40 of artifacts that 20
// nodes hold, 60 of its own, 5 of them origins), 10 copies that are still live, and 10 stale copies it no longer
// reports, which its sweep must orphan. Meanwhile cache fills take FOR UPDATE on the shared artifacts, and publisher
// preflights read on the foreground pool. Reports continue after the restore for more than two refresh passes.
//
// Restore limit: a write that restores copies and sweeps stale ones costs massReturnWriteTrips round trips. Two write
// workers share 100 nodes, so each makes 50 writes one after another. The limit is twice that wire time: every write
// may be replayed once in full, or spend as long in the database as on the wire. A statement per copy exceeds it.
// Replays are bounded by the same allowance, one per node.
func TestManyNodesReturnTogetherFromARemoteLeader_RealYugabyte(t *testing.T) {
	const (
		nodeCount     = 100
		writeWorkers  = 2
		sharedPool    = 200 // artifacts held by several nodes
		sharedPerNode = 40
		ownPerNode    = 60
		originsOfOwn  = 5
		livePerNode   = 10
		stalePerNode  = 10
		roundTrip     = 110 * time.Millisecond
		// BEGIN, report watermark, unchanged-copy refresh, parent locks, deletion guard, prior copies, upsert; versions,
		// emitted versions and two outboxes for GAINED; stale sweep; tenants, versions, emitted versions and two
		// outboxes for LOST; COMMIT; access statistics; pending .dtsh check.
		massReturnWriteTrips = 7 + 4 + 1 + 5 + 1 + 2
		// BEGIN, watermark, presence update, stale sweep, COMMIT; pending .dtsh check.
		refreshTrips   = 6
		originWindow   = 90 * time.Second
		reportInterval = 10 * time.Second
		preflighters   = 8
		fence          = int64(4503599627370499)
	)
	restoreLimit := 2 * (nodeCount / writeWorkers) * massReturnWriteTrips * roundTrip
	steadyFor := 5 * nodeCount * refreshTrips * roundTrip / 2
	restored := nodeCount * (sharedPerNode + ownPerNode)
	tenants := [2]string{"77777777-7777-4777-8777-77777777777a", "77777777-7777-4777-8777-77777777777b"}

	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "mass_return", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	ctx := context.Background()
	prefix := "mass-" + uuid.NewString()[:8]
	nodeID := func(n int) string { return fmt.Sprintf("%s-node-%03d", prefix, n) }
	// Each artifact hash carries its kind: r(estored shared), o(wn), l(ive shared), s(tale shared).
	hash := func(kind string, n int) string { return fmt.Sprintf("%s%s%06d", prefix[5:], kind, n) }
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := admin.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for kind, n := range map[string]int{"r": sharedPool, "o": nodeCount * ownPerNode, "l": nodeCount, "s": nodeCount} {
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
SELECT $1 || lpad(i::text, 6, '0'), CASE WHEN i % 5 = 0 THEN 'clip' ELSE 'vod' END,
       (CASE WHEN i % 2 = 0 THEN $2 ELSE $3 END)::uuid, 'ready'
FROM generate_series(0, $4::int - 1) AS i`, prefix[5:]+kind, tenants[0], tenants[1], n)
	}

	seed := func(n int, hashes []string, dir string, originCount int, orphaned bool, age time.Duration) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role,
    inventory_reported_at_ms, last_seen_at, last_emitted_version)
SELECT h, $2::text, $3::text || h, 1048576, true, $4::boolean, CASE WHEN ord <= $5::int THEN 'origin' ELSE 'cache' END,
       1, NOW() - make_interval(secs => $6::double precision), CASE WHEN $4::boolean THEN 0 ELSE 1 END
FROM unnest($1::text[]) WITH ORDINALITY AS u(h, ord)`, hashes, nodeID(n), dir, orphaned, originCount, age.Seconds())
	}
	returning, live := make([][]string, nodeCount), make([][]string, nodeCount)
	for n := range nodeCount {
		for i := range ownPerNode { // first, so the origins are copies only this node has
			returning[n] = append(returning[n], hash("o", n*ownPerNode+i))
		}
		for i := range sharedPerNode {
			returning[n] = append(returning[n], hash("r", (n*10+i)%sharedPool))
		}
		seed(n, returning[n], "/data/return/", originsOfOwn, true, 20*time.Minute)
		var stale []string
		for i := range livePerNode {
			live[n] = append(live[n], hash("l", (n+i)%nodeCount))
		}
		for i := range stalePerNode {
			stale = append(stale, hash("s", (n+i)%nodeCount))
		}
		seed(n, live[n], "/data/live/", 0, false, 0)
		seed(n, stale, "/data/stale/", 0, false, 11*time.Minute)
	}
	// Every artifact has the same dir-prefixed path as its seeded copy, so a restored copy changes only its presence.
	// Access statistics differ per node, so the reports also contend on the shared artifacts' rows.
	snapshots := make([][]*ipcpb.StoredArtifact, nodeCount)
	for n := range nodeCount {
		add := func(hashes []string, dir string) {
			for _, h := range hashes {
				snapshots[n] = append(snapshots[n], &ipcpb.StoredArtifact{
					ClipHash: h, FilePath: dir + h, SizeBytes: 1048576, Format: "mp4", HasDtsh: true,
					ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD, Role: ipcpb.StoredArtifact_ROLE_CACHE,
					AccessCount: uint64(n + 1), LastAccessed: 1_700_000_000 + int64(n),
				})
			}
		}
		add(returning[n], "/data/return/")
		add(live[n], "/data/live/")
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	openPool := func(cfg database.Config) (*sql.DB, *latencyProxy) {
		proxy := startLatencyProxy(t, u.Host, roundTrip/2)
		cfg.ServiceName = "foghorn"
		cfg.URL = proxy.dsn(t, dsn)
		pool, perr := database.Connect(cfg, logging.NewLogger())
		if perr != nil {
			t.Fatalf("connect production-configured pool through the latency proxy: %v", perr)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool, proxy
	}
	foregroundCfg, backgroundCfg, inventoryCfg := database.BulkheadConfigs()
	foreground, foregroundProxy := openPool(foregroundCfg)
	background, _ := openPool(backgroundCfg)
	inventory, inventoryProxy := openPool(inventoryCfg)
	previousDB, previousBG, previousInv := db, bgDB, invDB
	SetDB(foreground)
	SetBackgroundDB(background)
	SetInventoryDB(inventory)
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetInventoryDB(previousInv) })

	var mu sync.Mutex
	durations, results := make(map[string][]float64), make(map[string]int)
	state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{Write: func(kind, result string, seconds float64) {
		mu.Lock()
		defer mu.Unlock()
		durations[kind] = append(durations[kind], seconds)
		results[kind+"/"+result]++
	}})
	t.Cleanup(func() { state.SetInventoryWriterMetrics(state.InventoryWriterMetrics{}) })
	// Presence attempts that failed or took twice a healthy batch's time name the step a slow batch spent its time in.
	var slowAttempts []string
	previousObserved := presenceAttemptObserved
	presenceAttemptObserved = func(kind string, nodes int, took time.Duration, attemptErr error) {
		if attemptErr == nil && took < 2*time.Second {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		slowAttempts = append(slowAttempts, fmt.Sprintf("%s %s over %d nodes took %s (%v)",
			time.Now().Format("15:04:05.000"), kind, nodes, took.Round(time.Millisecond), attemptErr))
	}
	t.Cleanup(func() { presenceAttemptObserved = previousObserved })

	stop := make(chan struct{})
	var loops sync.WaitGroup
	stopLoops := sync.OnceFunc(func() { close(stop); loops.Wait() })
	t.Cleanup(stopLoops)
	running := func() bool {
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}
	var maxInventory atomic.Int64
	loops.Go(func() {
		for running() {
			if n := int64(inventory.Stats().InUse); n > maxInventory.Load() {
				maxInventory.Store(n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	var preflightFailures int
	var preflights []float64
	var firstPreflightErr error
	for range preflighters {
		loops.Go(func() {
			for running() {
				readCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
				started := time.Now()
				_, rerr := foghorndb.New(foreground).GetPublisherAuthorityPreflight(readCtx, foghorndb.GetPublisherAuthorityPreflightParams{
					CredentialDigest: []byte(uuid.NewString()), NodeID: nodeID(0), TriggerUuid: uuid.NewString(),
				})
				cancel()
				mu.Lock()
				preflights = append(preflights, time.Since(started).Seconds())
				if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
					preflightFailures++
					if firstPreflightErr == nil {
						firstPreflightErr = rerr
					}
				}
				mu.Unlock()
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
	// Each cache fill locks one shared artifact FOR UPDATE, which excludes the reports' KEY SHARE on it.
	fillNode := prefix + "-fill"
	var fills int
	var fillErr error
	loops.Go(func() {
		repo := NewArtifactRepository()
		for i := 0; i < sharedPool && running(); i++ {
			h := hash("r", i)
			ferr := repo.AddCachedNodeWithPath(ctx, h, fillNode, "/data/fill/"+h, 1048576)
			mu.Lock()
			if ferr == nil {
				fills++
			} else if fillErr == nil {
				fillErr = ferr
			}
			mu.Unlock()
		}
	})

	for n := range nodeCount {
		registerPlatformNodes(t, nodeID(n))
	}
	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})
	shutdown := sync.OnceFunc(sm.Shutdown)
	t.Cleanup(shutdown)

	foregroundBefore := foreground.Stats()
	exec(`UPDATE foghorn.artifact_nodes SET last_seen_at = NOW() WHERE node_id LIKE $1 || '-node-%' AND file_path LIKE '/data/live/%'`, prefix)
	var seq int64
	var nextReport time.Time
	var worstAge, worstSteadyAge float64
	var present int
	started := time.Now()
	observe := func() {
		t.Helper()
		if !time.Now().Before(nextReport) {
			seq++
			nextReport = time.Now().Add(reportInterval)
			for n := range nodeCount {
				order := state.ArtifactReportOrder{Fence: fence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
				if serr := sm.SetNodeArtifacts(nodeID(n), snapshots[n], order); serr != nil {
					t.Fatalf("report seq %d not accepted: %v", seq, serr)
				}
			}
		}
		var age float64
		if qerr := admin.QueryRowContext(ctx, `
SELECT count(*) FILTER (WHERE file_path LIKE '/data/return/%'),
       COALESCE(EXTRACT(EPOCH FROM clock_timestamp()::timestamp - MIN(last_seen_at)), 0)::float8
FROM foghorn.artifact_nodes
WHERE node_id LIKE $1 || '-node-%' AND NOT is_orphaned AND file_path NOT LIKE '/data/stale/%'`, prefix).Scan(&present, &age); qerr != nil {
			t.Fatal(qerr)
		}
		worstAge = max(worstAge, age)
		worstSteadyAge = max(worstSteadyAge, age)
		time.Sleep(500 * time.Millisecond)
	}
	for present < restored && time.Since(started) < restoreLimit {
		observe()
	}
	restoreTook, restoredInTime := time.Since(started), present == restored
	if restoredInTime {
		worstSteadyAge = 0
		for steadyStart := time.Now(); time.Since(steadyStart) < steadyFor; {
			observe()
		}
	}
	stopLoops()
	// Results are read before shutdown, which may cut an operation short, so every failure in them is real.
	mu.Lock()
	for kind := range durations {
		durations[kind] = append([]float64(nil), durations[kind]...)
	}
	measured, outcomes, attempts := maps.Clone(durations), maps.Clone(results), slices.Clone(slowAttempts)
	mu.Unlock()
	shutdown()
	foregroundAfter, inventoryAfter := foreground.Stats(), inventory.Stats()

	quantiles := func(values []float64) string {
		if len(values) == 0 {
			return "none"
		}
		sorted := append([]float64(nil), values...)
		sort.Float64s(sorted)
		at := func(q float64) float64 { return sorted[int(q*float64(len(sorted)-1))] }
		return fmt.Sprintf("p50 %.2fs p95 %.2fs max %.2fs (n=%d)", at(0.5), at(0.95), sorted[len(sorted)-1], len(sorted))
	}
	t.Logf("restored %d of %d copies in %s (limit %s); results %v", present, restored, restoreTook.Round(100*time.Millisecond), restoreLimit, outcomes)
	for _, kind := range []string{state.InventoryWriteFull, state.InventoryWriteDiff, state.InventoryWriteRefresh, state.InventoryWriteWarm} {
		t.Logf("%s: %s", kind, quantiles(measured[kind]))
	}
	for _, attempt := range attempts {
		t.Logf("slow or failed presence attempt: %s", attempt)
	}
	t.Logf("oldest live copy: %.1fs overall, %.1fs in the last phase (%s of steady reports)", worstAge, worstSteadyAge, steadyFor)
	deadlocks, serializations := inventoryProxy.deadlocks.Load(), inventoryProxy.serializations.Load()
	t.Logf("conflict errors: inventory %d deadlocks, %d serialization; foreground %d deadlocks, %d serialization; %d cache fills",
		deadlocks, serializations, foregroundProxy.deadlocks.Load(), foregroundProxy.serializations.Load(), fills)
	foregroundWaits := foregroundAfter.WaitCount - foregroundBefore.WaitCount
	t.Logf("inventory connections max %d, waits %d (%s); foreground waits %d (%s); preflight %s",
		maxInventory.Load(), inventoryAfter.WaitCount, inventoryAfter.WaitDuration.Round(time.Millisecond),
		foregroundWaits, (foregroundAfter.WaitDuration - foregroundBefore.WaitDuration).Round(time.Millisecond), quantiles(preflights))

	if !restoredInTime {
		t.Errorf("restored %d of %d copies in %s, want all within %s", present, restored, restoreTook.Round(time.Second), restoreLimit)
	}
	// A refresh or warm-up shares its batch's deadline, which also covers the retries of parts that ran into
	// statement_timeout; it reports the time its own outcome took.
	for kind, limit := range map[string]time.Duration{
		state.InventoryWriteFull: state.InventoryWriteTimeout, state.InventoryWriteDiff: state.InventoryWriteTimeout,
		state.InventoryWriteRefresh: state.InventoryRefreshTimeout, state.InventoryWriteWarm: state.InventoryRefreshTimeout,
	} {
		for _, seconds := range measured[kind] {
			if seconds >= limit.Seconds() {
				t.Errorf("a %s took %.1fs, want less than its %s deadline", kind, seconds, limit)
				break
			}
		}
		if n := outcomes[kind+"/"+state.InventoryResultFailed]; n != 0 {
			t.Errorf("%d %s operations failed, want none", n, kind)
		}
	}
	if worstAge >= originWindow.Seconds() {
		t.Errorf("a live copy went %.1fs without a refresh, want less than the %s origin-liveness window", worstAge, originWindow)
	}
	if n := deadlocks + serializations; n > nodeCount {
		t.Errorf("the inventory pool saw %d deadlock or serialization errors, want at most one per node (%d)", n, nodeCount)
	}
	if got := maxInventory.Load(); got > 3 {
		t.Errorf("inventory work held %d connections, want <= 3", got)
	}
	if len(preflights) == 0 || preflightFailures > 0 {
		t.Errorf("%d of %d publisher preflights failed within %s, first error: %v", preflightFailures, len(preflights), mist.PublisherResponseTimeout, firstPreflightErr)
	}
	if foregroundWaits != 0 {
		t.Errorf("foreground callers waited for a connection %d times, want 0", foregroundWaits)
	}
	if fillErr != nil || fills == 0 {
		t.Errorf("%d cache fills on shared artifacts succeeded, first error: %v; want some and no error", fills, fillErr)
	}
	if !restoredInTime {
		return
	}

	// Every transition is recorded once in each outbox, under one event ID and its artifact's tenant.
	rows, err := admin.QueryContext(ctx, `
SELECT o.payload->>'transition', count(*), count(DISTINCT (o.artifact_id, o.payload->>'nodeId')), count(d.event_id)
FROM foghorn.artifact_event_outbox o
JOIN foghorn.artifacts a ON a.artifact_hash = o.artifact_id AND a.tenant_id = o.tenant_id
LEFT JOIN foghorn.domain_event_outbox d ON d.event_id = o.id AND d.aggregate_id = o.artifact_id AND d.tenant_id = o.tenant_id
WHERE o.event_kind = 'artifact_node_copy' AND o.payload->>'nodeId' LIKE $1 || '-%'
GROUP BY 1`, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	want := map[string]int{"GAINED": restored + fills, "LOST": nodeCount * stalePerNode}
	for rows.Next() {
		var transition string
		var events, copies, paired int
		if err := rows.Scan(&transition, &events, &copies, &paired); err != nil {
			t.Fatal(err)
		}
		if n := want[transition]; events != n || copies != n || paired != n {
			t.Errorf("%s events = %d for %d copies, %d with their domain event; want %d of each", transition, events, copies, paired, n)
		}
		delete(want, transition)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 {
		t.Errorf("no events recorded for %v", want)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := admin.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	total := restored + fills + nodeCount*stalePerNode
	if legacy, domain := count(`SELECT count(*) FROM foghorn.artifact_event_outbox WHERE artifact_id LIKE $1 || '%'`, prefix[5:]),
		count(`SELECT count(*) FROM foghorn.domain_event_outbox WHERE aggregate_id LIKE $1 || '%'`, prefix[5:]); legacy != total || domain != total {
		t.Errorf("outbox rows = %d legacy, %d domain, want %d of each", legacy, domain, total)
	}
	if n := count(`SELECT count(*) FROM foghorn.artifact_nodes an
JOIN foghorn.artifact_node_copy_version_counter v ON v.artifact_hash = an.artifact_hash AND v.node_id = an.node_id
WHERE an.node_id LIKE $1 || '-node-%' AND NOT an.is_orphaned AND an.last_emitted_version = v.value AND an.file_path LIKE '/data/return/%'`, prefix); n != restored {
		t.Errorf("%d restored copies record the version of their GAINED, want %d", n, restored)
	}
	if n := count(`SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id LIKE $1 || '-node-%' AND is_orphaned
AND last_emitted_version = 0 AND file_path LIKE '/data/stale/%'`, prefix); n != nodeCount*stalePerNode {
		t.Errorf("%d stale copies were orphaned, want %d", n, nodeCount*stalePerNode)
	}
	if n := count(`SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id LIKE $1 || '-node-%' AND role = 'origin'
AND is_complete AND NOT is_orphaned`, prefix); n != nodeCount*originsOfOwn {
		t.Errorf("%d complete origin copies after the return, want %d", n, nodeCount*originsOfOwn)
	}
}
