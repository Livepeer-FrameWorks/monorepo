//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	"github.com/lib/pq"
)

// TestArtifactReportsLeaveForegroundPoolHeadroom_RealYugabyte drives overlapping whole-node artifact reports through
// StreamStateManager.SetNodeArtifacts, wired to the real control artifact repository on Foghorn's production pool,
// while the node's report watermark row is held by a slow in-flight report. Background inventory persistence must
// keep to a small bounded share of the pool, a publisher admission preflight on the same pool must answer within the
// PUSH_REWRITE response budget, once the slow report commits the node's durable inventory must converge to the
// latest report, and reports must leave DVR segment progress intact.
func TestArtifactReportsLeaveForegroundPoolHeadroom_RealYugabyte(t *testing.T) {
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "artifact_report_pool", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	const (
		artifactCount = 200
		reportCount   = 45
		// Helmsman reports every 10s; the cadence is compressed 200x.
		reportInterval     = 50 * time.Millisecond
		nodeClockInterval  = 10_000
		holdAfterReports   = 6 * time.Second
		backgroundConnsMax = 4
		connectionFence    = int64(4503599627370497)
		tenantID           = "11111111-1111-1111-1111-111111111111"
	)
	ctx := context.Background()
	nodeID := "artifact-pool-" + uuid.NewString()[:8]

	cfg := database.DefaultConfig()
	cfg.ServiceName = "foghorn"
	cfg.URL = dsn
	pool, err := database.Connect(cfg, logging.NewLogger())
	if err != nil {
		t.Fatalf("connect production-configured pool: %v", err)
	}
	previous := db
	SetDB(pool)
	t.Cleanup(func() { SetDB(previous) })

	// The node's steady-state inventory: every artifact row exists and the node already holds a present copy.
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
SELECT md5('artifact-pool-' || i), 'vod', $1::uuid, 'ready', 'stream-' || i
FROM generate_series(1, $2::int) AS i`, tenantID, artifactCount); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role, inventory_reported_at_ms)
SELECT md5('artifact-pool-' || i), $1, '/data/vod/' || md5('artifact-pool-' || i) || '.mp4', 1048576, true, false, 'origin', 1
FROM generate_series(1, $2::int) AS i`, nodeID, artifactCount); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.node_artifact_report_watermark (node_id, connection_fence, seq) VALUES ($1, $2, 1)`, nodeID, connectionFence); err != nil {
		t.Fatal(err)
	}
	const seededSegmentCount, seededSegmentBytes = int64(7), int64(7340032)
	if _, err := admin.ExecContext(ctx, `
UPDATE foghorn.artifact_nodes SET segment_count = $2, segment_bytes = $3
WHERE artifact_hash = md5('artifact-pool-1') AND node_id = $1`, nodeID, seededSegmentCount, seededSegmentBytes); err != nil {
		t.Fatal(err)
	}

	hashes := make([]string, 0, artifactCount)
	rows, err := admin.QueryContext(ctx, `SELECT md5('artifact-pool-' || i) FROM generate_series(1, $1::int) AS i ORDER BY i`, artifactCount)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, hash)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	// Each report is the node's complete inventory, as Helmsman sends it; access_count carries the report's seq so the
	// rows show which report they were last written by.
	reportAt := func(seq int64) ([]*ipcpb.StoredArtifact, state.ArtifactReportOrder) {
		artifacts := make([]*ipcpb.StoredArtifact, 0, len(hashes))
		for i, hash := range hashes {
			artifacts = append(artifacts, &ipcpb.StoredArtifact{
				ClipHash: hash, StreamName: fmt.Sprintf("stream-%d", i+1), FilePath: "/data/vod/" + hash + ".mp4",
				SizeBytes: 1048576, Format: "mp4", AccessCount: uint64(seq), ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD,
				Role: ipcpb.StoredArtifact_ROLE_ORIGIN, IsComplete: true,
			})
		}
		return artifacts, state.ArtifactReportOrder{Fence: connectionFence, Seq: seq, ReportedAtMs: seq * nodeClockInterval}
	}

	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})

	// A slow in-flight report (seq 2) has advanced the node's watermark and has not committed yet.
	held, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(ctx, `UPDATE foghorn.node_artifact_report_watermark SET seq = 2 WHERE node_id = $1`, nodeID); err != nil {
		_ = held.Rollback()
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = held.Rollback()
		}
	})

	var foregroundInFlight atomic.Int64
	var maxBackground atomic.Int64
	stopSampling := make(chan struct{})
	var samplerDone sync.WaitGroup
	samplerDone.Add(1)
	go func() {
		defer samplerDone.Done()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSampling:
				return
			case <-ticker.C:
				background := int64(pool.Stats().InUse) - foregroundInFlight.Load()
				for {
					current := maxBackground.Load()
					if background <= current || maxBackground.CompareAndSwap(current, background) {
						break
					}
				}
			}
		}
	}()

	type foregroundResult struct {
		elapsed time.Duration
		err     error
	}
	var foregroundMu sync.Mutex
	var foreground []foregroundResult
	stopForeground := make(chan struct{})
	var foregroundDone sync.WaitGroup
	foregroundDone.Add(1)
	go func() {
		defer foregroundDone.Done()
		for {
			select {
			case <-stopForeground:
				return
			default:
			}
			readCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
			foregroundInFlight.Add(1)
			started := time.Now()
			_, readErr := foghorndb.New(pool).GetPublisherAuthorityPreflight(readCtx, foghorndb.GetPublisherAuthorityPreflightParams{
				CredentialDigest: []byte(uuid.NewString()), NodeID: nodeID, TriggerUuid: uuid.NewString(),
			})
			elapsed := time.Since(started)
			foregroundInFlight.Add(-1)
			cancel()
			if errors.Is(readErr, sql.ErrNoRows) {
				readErr = nil
			}
			foregroundMu.Lock()
			foreground = append(foreground, foregroundResult{elapsed: elapsed, err: readErr})
			foregroundMu.Unlock()
			time.Sleep(100 * time.Millisecond)
		}
	}()

	const firstSeq = int64(3)
	latestSeq := firstSeq + reportCount - 1
	submitStarted := time.Now()
	for seq := firstSeq; seq <= latestSeq; seq++ {
		artifacts, order := reportAt(seq)
		if err := sm.SetNodeArtifacts(nodeID, artifacts, order); err != nil {
			t.Fatalf("report seq %d not accepted: %v", seq, err)
		}
		time.Sleep(reportInterval)
	}
	t.Logf("submitted %d overlapping reports of %d artifacts in %s", reportCount, artifactCount, time.Since(submitStarted).Round(time.Millisecond))
	time.Sleep(holdAfterReports)

	close(stopForeground)
	foregroundDone.Wait()
	close(stopSampling)
	samplerDone.Wait()
	statsAtRelease := pool.Stats()

	if err := held.Commit(); err != nil {
		t.Fatalf("release held watermark transaction: %v", err)
	}
	released = true

	// (a) Background inventory persistence keeps a bounded share of the pool.
	if got := maxBackground.Load(); got > backgroundConnsMax {
		t.Errorf("background artifact inventory work held %d of %d pool connections while one report was in flight (want <= %d); pool at release: open=%d in_use=%d wait_count=%d wait_duration=%s",
			got, cfg.MaxOpenConns, backgroundConnsMax, statsAtRelease.OpenConnections, statsAtRelease.InUse, statsAtRelease.WaitCount, statsAtRelease.WaitDuration)
	}

	// (b) The publisher admission preflight answers within the PUSH_REWRITE response budget.
	foregroundMu.Lock()
	var failed int
	var slowest time.Duration
	var firstErr error
	for _, r := range foreground {
		if r.elapsed > slowest {
			slowest = r.elapsed
		}
		if r.err != nil {
			failed++
			if firstErr == nil {
				firstErr = r.err
			}
		}
	}
	total := len(foreground)
	foregroundMu.Unlock()
	if total == 0 {
		t.Error("no publisher preflight read ran during the overlap window")
	}
	if failed > 0 || slowest >= mist.PublisherResponseTimeout {
		t.Errorf("publisher authority preflight on the shared pool: %d of %d reads failed within %s, slowest %s, first error: %v",
			failed, total, mist.PublisherResponseTimeout, slowest.Round(time.Millisecond), firstErr)
	}

	// (c) Once the slow report commits, and while the node keeps reporting at its normal cadence, the durable
	// inventory reaches every copy of the latest report: the watermark advances to it, no copy is orphaned, each
	// copy's inventory capture time covers it, and the artifacts carry its access statistics. An unchanged snapshot
	// is refreshed at most once per presence-refresh interval, so this waits for one refresh.
	_, latestOrder := reportAt(latestSeq)
	var watermarkSeq, current, statsRows int64
	seq := latestSeq
	deadline := time.Now().Add(90 * time.Second)
	for {
		seq++
		artifacts, order := reportAt(seq)
		if err := sm.SetNodeArtifacts(nodeID, artifacts, order); err != nil {
			t.Fatalf("report seq %d not accepted: %v", seq, err)
		}
		if err := admin.QueryRowContext(ctx, `SELECT seq FROM foghorn.node_artifact_report_watermark WHERE node_id = $1`, nodeID).Scan(&watermarkSeq); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.artifact_nodes
WHERE node_id = $1 AND NOT COALESCE(is_orphaned, false) AND inventory_reported_at_ms >= $2`,
			nodeID, latestOrder.ReportedAtMs).Scan(&current); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.artifacts WHERE artifact_hash = ANY($1) AND access_count >= $2`,
			pqStringArray(hashes), latestSeq).Scan(&statsRows); err != nil {
			t.Fatal(err)
		}
		if watermarkSeq >= latestSeq && current == artifactCount && statsRows == artifactCount {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("durable inventory did not converge to the latest report: watermark seq=%d (want >= %d), copies covering it=%d, artifacts with its stats=%d (want %d)",
				watermarkSeq, latestSeq, current, statsRows, artifactCount)
			break
		}
		time.Sleep(time.Second)
	}
	t.Logf("converged in %s after release; watermark seq=%d copies=%d", time.Since(submitStarted).Round(time.Millisecond), watermarkSeq, current)

	// (d) Inventory reports carry no DVR segment progress and leave the stored progress intact.
	var segmentCount, segmentBytes int64
	if err := admin.QueryRowContext(ctx, `SELECT segment_count, segment_bytes FROM foghorn.artifact_nodes WHERE artifact_hash = $1 AND node_id = $2`,
		hashes[0], nodeID).Scan(&segmentCount, &segmentBytes); err != nil {
		t.Fatal(err)
	}
	if segmentCount != seededSegmentCount || segmentBytes != seededSegmentBytes {
		t.Errorf("inventory report overwrote DVR segment progress: segment_count=%d segment_bytes=%d (want %d, %d)",
			segmentCount, segmentBytes, seededSegmentCount, seededSegmentBytes)
	}

	sm.Shutdown()
	SetDB(previous)
	_ = pool.Close()
}

func pqStringArray(values []string) any {
	return pq.Array(values)
}

// TestArtifactReportsAtFleetScaleStayBounded_RealYugabyte reconnects 100 nodes to one Foghorn replica at once. Every
// node holds the same 200 artifacts, so their reports contend on the same parent rows, and every node reports in
// lockstep. Background inventory persistence must stay inside its fixed worker budget whatever the node count, the
// publisher preflight must answer within its budget throughout, and every node's copies must become present.
func TestArtifactReportsAtFleetScaleStayBounded_RealYugabyte(t *testing.T) {
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "artifact_report_fleet", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	const (
		nodeCount          = 100
		artifactCount      = 200
		rounds             = 6
		roundInterval      = time.Second
		backgroundConnsMax = 4
		connectionFence    = int64(4503599627370497)
		tenantID           = "22222222-2222-2222-2222-222222222222"
		convergeWithin     = 5 * time.Minute
	)
	ctx := context.Background()
	prefix := "fleet-" + uuid.NewString()[:8]

	cfg := database.DefaultConfig()
	cfg.ServiceName = "foghorn"
	cfg.URL = dsn
	pool, err := database.Connect(cfg, logging.NewLogger())
	if err != nil {
		t.Fatalf("connect production-configured pool: %v", err)
	}
	previous := db
	SetDB(pool)
	t.Cleanup(func() { SetDB(previous) })

	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
SELECT md5($3 || i), 'vod', $1::uuid, 'ready', 'stream-' || i
FROM generate_series(1, $2::int) AS i`, tenantID, artifactCount, prefix); err != nil {
		t.Fatal(err)
	}
	hashes := make([]string, 0, artifactCount)
	rows, err := admin.QueryContext(ctx, `SELECT md5($2 || i) FROM generate_series(1, $1::int) AS i ORDER BY i`, artifactCount, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, hash)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	nodes := make([]string, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		nodes = append(nodes, fmt.Sprintf("%s-node-%03d", prefix, i))
	}
	report := func(seq int64) []*ipcpb.StoredArtifact {
		artifacts := make([]*ipcpb.StoredArtifact, 0, len(hashes))
		for i, hash := range hashes {
			artifacts = append(artifacts, &ipcpb.StoredArtifact{
				ClipHash: hash, StreamName: fmt.Sprintf("stream-%d", i+1), FilePath: "/data/vod/" + hash + ".mp4",
				SizeBytes: 1048576, Format: "mp4", AccessCount: uint64(seq), ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD,
				IsComplete: true,
			})
		}
		return artifacts
	}

	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})

	var foregroundInFlight, maxBackground atomic.Int64
	var foregroundMu sync.Mutex
	var foregroundFailed, foregroundTotal int
	var slowest time.Duration
	var firstErr error
	stop := make(chan struct{})
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				background := int64(pool.Stats().InUse) - foregroundInFlight.Load()
				for {
					current := maxBackground.Load()
					if background <= current || maxBackground.CompareAndSwap(current, background) {
						break
					}
				}
			}
		}
	}()
	go func() {
		defer loops.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			readCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
			foregroundInFlight.Add(1)
			started := time.Now()
			_, readErr := foghorndb.New(pool).GetPublisherAuthorityPreflight(readCtx, foghorndb.GetPublisherAuthorityPreflightParams{
				CredentialDigest: []byte(uuid.NewString()), NodeID: nodes[0], TriggerUuid: uuid.NewString(),
			})
			elapsed := time.Since(started)
			foregroundInFlight.Add(-1)
			cancel()
			if errors.Is(readErr, sql.ErrNoRows) {
				readErr = nil
			}
			foregroundMu.Lock()
			foregroundTotal++
			if elapsed > slowest {
				slowest = elapsed
			}
			if readErr != nil {
				foregroundFailed++
				if firstErr == nil {
					firstErr = readErr
				}
			}
			foregroundMu.Unlock()
			time.Sleep(50 * time.Millisecond)
		}
	}()

	started := time.Now()
	var present int64
	for seq := int64(1); ; seq++ {
		var reporters sync.WaitGroup
		for _, nodeID := range nodes {
			reporters.Add(1)
			go func(nodeID string) {
				defer reporters.Done()
				order := state.ArtifactReportOrder{Fence: connectionFence, Seq: seq, ReportedAtMs: time.Now().UnixMilli()}
				if err := sm.SetNodeArtifacts(nodeID, report(seq), order); err != nil {
					t.Errorf("node %s report seq %d not accepted: %v", nodeID, seq, err)
				}
			}(nodeID)
		}
		reporters.Wait()
		if err := admin.QueryRowContext(ctx, `
SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id LIKE $1 || '-node-%' AND NOT COALESCE(is_orphaned, false)`,
			prefix).Scan(&present); err != nil {
			t.Fatal(err)
		}
		if seq >= rounds && present == nodeCount*artifactCount {
			break
		}
		if time.Since(started) > convergeWithin {
			t.Errorf("fleet inventory did not converge within %s: %d of %d copies present", convergeWithin, present, nodeCount*artifactCount)
			break
		}
		time.Sleep(roundInterval)
	}
	t.Logf("%d nodes x %d shared artifacts converged in %s; max background connections %d",
		nodeCount, artifactCount, time.Since(started).Round(time.Millisecond), maxBackground.Load())
	close(stop)
	loops.Wait()

	if got := maxBackground.Load(); got > backgroundConnsMax {
		t.Errorf("background artifact inventory work held %d of %d pool connections with %d reporting nodes (want <= %d)",
			got, cfg.MaxOpenConns, nodeCount, backgroundConnsMax)
	}
	if foregroundTotal == 0 {
		t.Error("no publisher preflight read ran during the fleet reports")
	}
	if foregroundFailed > 0 || slowest >= mist.PublisherResponseTimeout {
		t.Errorf("publisher authority preflight during fleet reports: %d of %d reads failed within %s, slowest %s, first error: %v",
			foregroundFailed, foregroundTotal, mist.PublisherResponseTimeout, slowest.Round(time.Millisecond), firstErr)
	}

	sm.Shutdown()
	SetDB(previous)
	_ = pool.Close()
}
