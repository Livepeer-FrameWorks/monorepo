//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// publisherBurstResult is one pool size's outcome of the burst.
type publisherBurstResult struct {
	foreground                          int
	admitted, queueFull, timedOut, fail int
	p50, p99, slowest                   time.Duration
	segmentWrites, segmentFailures      int64
	waitCount                           int64
	waitDuration                        time.Duration
	firstFailure                        error
}

// TestPublisherBurstAgainstForegroundPool_RealYugabyte measures how many of 192 publishers that connect at once are
// admitted within the PUSH_REWRITE budget, with every database round trip costing about 110 ms, while 20 nodes report
// their inventory and 20 recordings record a segment every 2 s. Each publisher takes the admission lane (64 running,
// 128 waiting), reads the authority preflight and prepares its ingest session on the foreground pool, as admission
// does. It runs once with the production foreground pool of 15 connections and once with 25, and logs admitted,
// refused and timed-out publishers and the p99 admission time of each. It measures; it asserts only that every
// publisher was accounted for and that nothing failed other than by refusal or the budget.
func TestPublisherBurstAgainstForegroundPool_RealYugabyte(t *testing.T) {
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "publisher_burst", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	proxy := startLatencyProxy(t, u.Host, 55*time.Millisecond)
	slowDSN := proxy.dsn(t, dsn)

	var results []publisherBurstResult
	for _, foreground := range []int{15, 25} {
		t.Run(fmt.Sprintf("foreground_%d", foreground), func(t *testing.T) {
			results = append(results, runPublisherBurst(t, admin, slowDSN, foreground))
		})
	}
	for _, r := range results {
		t.Logf("foreground pool %d: admitted %d of %d, refused (queue full) %d, over the %s budget %d, other failures %d; admission p50 %s p99 %s slowest %s; segment records %d (%d failed); pool waits %d for %s",
			r.foreground, r.admitted, publisherBurstSize, r.queueFull, mist.PublisherResponseTimeout, r.timedOut, r.fail,
			r.p50.Round(time.Millisecond), r.p99.Round(time.Millisecond), r.slowest.Round(time.Millisecond),
			r.segmentWrites, r.segmentFailures, r.waitCount, r.waitDuration.Round(time.Millisecond))
	}
}

const publisherBurstSize = 192

func runPublisherBurst(t *testing.T, admin *sql.DB, slowDSN string, foreground int) publisherBurstResult {
	const (
		nodeCount         = 20
		artifactsPerNode  = 100
		recordingCount    = 20
		segmentInterval   = 2 * time.Second
		inventoryInterval = time.Second
		loadLead          = 5 * time.Second
		tenantID          = "66666666-6666-6666-6666-666666666666"
		connectionFence   = int64(4503599627370497)
	)
	ctx := context.Background()
	prefix := fmt.Sprintf("burst-%d-%s", foreground, uuid.NewString()[:8])

	foregroundCfg, backgroundCfg, inventoryCfg := database.BulkheadConfigs()
	foregroundCfg.MaxOpenConns, foregroundCfg.MaxIdleConns = foreground, foreground
	openPool := func(cfg database.Config) *sql.DB {
		cfg.ServiceName = "foghorn"
		cfg.URL = slowDSN
		pool, err := database.Connect(cfg, logging.NewLogger())
		if err != nil {
			t.Fatalf("connect pool through the latency proxy: %v", err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	foregroundPool, backgroundPool, inventoryPool := openPool(foregroundCfg), openPool(backgroundCfg), openPool(inventoryCfg)
	previousDB, previousBG, previousInv := db, bgDB, invDB
	SetDB(foregroundPool)
	SetBackgroundDB(backgroundPool)
	SetInventoryDB(inventoryPool)
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetInventoryDB(previousInv) })

	// Inventory: every node holds the same artifacts, as nodes of one cell hold the popular ones.
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
SELECT md5($3 || i), 'vod', $1::uuid, 'ready', 'stream-' || i
FROM generate_series(1, $2::int) AS i`, tenantID, artifactsPerNode, prefix); err != nil {
		t.Fatal(err)
	}
	// Recordings in progress, each dispatched to its own node.
	if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch)
SELECT md5($3 || 'dvr' || i), 'dvr', $1::uuid, 'recording', 'rec-' || i, jsonb_build_object('node_id', $3 || '-rec-' || i)
FROM generate_series(1, $2::int) AS i`, tenantID, recordingCount, prefix); err != nil {
		t.Fatal(err)
	}
	hashes := make([]string, 0, artifactsPerNode)
	rows, err := admin.QueryContext(ctx, `SELECT md5($2 || i) FROM generate_series(1, $1::int) AS i ORDER BY i`, artifactsPerNode, prefix)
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

	for n := range nodeCount {
		registerPlatformNodes(t, fmt.Sprintf("%s-node-%d", prefix, n))
	}
	sm := state.NewStreamStateManager()
	sm.ConfigurePolicies(state.PoliciesConfig{ArtifactRepo: NewArtifactRepository()})
	t.Cleanup(sm.Shutdown)

	stop := make(chan struct{})
	var load sync.WaitGroup
	var segmentWrites, segmentFailures atomic.Int64
	for n := range nodeCount {
		nodeID := fmt.Sprintf("%s-node-%d", prefix, n)
		load.Go(func() {
			ticker := time.NewTicker(inventoryInterval)
			defer ticker.Stop()
			for seq := int64(1); ; seq++ {
				artifacts := make([]*ipcpb.StoredArtifact, 0, len(hashes))
				for i, hash := range hashes {
					artifacts = append(artifacts, &ipcpb.StoredArtifact{
						ClipHash: hash, StreamName: fmt.Sprintf("stream-%d", i+1), FilePath: "/data/vod/" + hash + ".mp4",
						SizeBytes: 1048576, Format: "mp4", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD,
						Role: ipcpb.StoredArtifact_ROLE_CACHE, IsComplete: true,
					})
				}
				_ = sm.SetNodeArtifacts(nodeID, artifacts, state.ArtifactReportOrder{Fence: connectionFence, Seq: seq, ReportedAtMs: seq * 10_000})
				select {
				case <-stop:
					return
				case <-ticker.C:
				}
			}
		})
	}
	for r := range recordingCount {
		var hash string
		if err := admin.QueryRowContext(ctx, `SELECT md5($1 || 'dvr' || $2::int)`, prefix, r+1).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		load.Go(func() {
			ticker := time.NewTicker(segmentInterval)
			defer ticker.Stop()
			start := time.Now().UnixMilli()
			for seg := int64(0); ; seg++ {
				segCtx, cancel := context.WithTimeout(ctx, recordDVRSegmentTimeout)
				name := fmt.Sprintf("seg-%d.ts", seg)
				_, _, _, insertErr := InsertDVRSegment(segCtx, tenantID, hash, name, "dvr/"+hash+"/"+name, start+seg*6000, start+(seg+1)*6000, 6000, false)
				cancel()
				segmentWrites.Add(1)
				if insertErr != nil {
					segmentFailures.Add(1)
				}
				select {
				case <-stop:
					return
				case <-ticker.C:
				}
			}
		})
	}
	time.Sleep(loadLead)
	waitsBefore := foregroundPool.Stats()

	repository := NewPublisherAdmissionRepository(foregroundPool)
	logger := logging.NewLogger()
	type outcome struct {
		elapsed time.Duration
		err     error
		// expired is true when the publisher's budget ran out before it was answered.
		expired bool
	}
	outcomes := make([]outcome, publisherBurstSize)
	begin := make(chan struct{})
	var burst sync.WaitGroup
	for i := range publisherBurstSize {
		burst.Go(func() {
			<-begin
			started := time.Now()
			pubCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
			defer cancel()
			release, laneErr := acquirePublisherAdmission(pubCtx)
			if laneErr != nil {
				outcomes[i] = outcome{elapsed: time.Since(started), err: laneErr, expired: pubCtx.Err() != nil}
				return
			}
			defer release()
			nodeID := fmt.Sprintf("%s-pub-%d", prefix, i%nodeCount)
			trigger := uuid.NewString()
			_, preflightErr := foghorndb.New(foregroundPool).GetPublisherAuthorityPreflight(pubCtx, foghorndb.GetPublisherAuthorityPreflightParams{
				CredentialDigest: []byte(uuid.NewString()), NodeID: nodeID, TriggerUuid: trigger,
			})
			if preflightErr != nil && !errors.Is(preflightErr, sql.ErrNoRows) {
				outcomes[i] = outcome{elapsed: time.Since(started), err: preflightErr, expired: pubCtx.Err() != nil}
				return
			}
			prepared, prepareErr := repository.Prepare(pubCtx, IngestSessionRequest{
				TenantID: uuid.NewString(), StreamID: uuid.NewString(), NodeID: nodeID, InternalName: uuid.NewString(),
				ConnectorPID: int64(1000 + i), TriggerUUID: trigger, StartedAtMillis: time.Now().UnixMilli(), IngestClusterID: "cell-a",
				Authority: &IngestAuthoritySnapshot{CapacityMaxStreams: 1},
			}, logger)
			if prepareErr == nil && prepared.Outcome != IngestSessionActive {
				prepareErr = fmt.Errorf("prepare outcome %v", prepared.Outcome)
			}
			outcomes[i] = outcome{elapsed: time.Since(started), err: prepareErr, expired: pubCtx.Err() != nil}
		})
	}
	close(begin)
	burst.Wait()
	waitsAfter := foregroundPool.Stats()
	close(stop)
	load.Wait()

	result := publisherBurstResult{foreground: foreground, segmentWrites: segmentWrites.Load(), segmentFailures: segmentFailures.Load(),
		waitCount: waitsAfter.WaitCount - waitsBefore.WaitCount, waitDuration: waitsAfter.WaitDuration - waitsBefore.WaitDuration}
	var admittedTimes []time.Duration
	for _, o := range outcomes {
		switch {
		case o.err == nil && !o.expired && o.elapsed < mist.PublisherResponseTimeout:
			result.admitted++
			admittedTimes = append(admittedTimes, o.elapsed)
		case status.Code(o.err) == codes.ResourceExhausted:
			result.queueFull++
		case o.err == nil, o.expired, errors.Is(o.err, context.DeadlineExceeded):
			result.timedOut++
		default:
			result.fail++
			if result.firstFailure == nil {
				result.firstFailure = o.err
			}
		}
	}
	sort.Slice(admittedTimes, func(i, j int) bool { return admittedTimes[i] < admittedTimes[j] })
	if n := len(admittedTimes); n > 0 {
		result.p50 = admittedTimes[n/2]
		result.p99 = admittedTimes[min(n-1, n*99/100)]
		result.slowest = admittedTimes[n-1]
	}
	if total := result.admitted + result.queueFull + result.timedOut + result.fail; total != publisherBurstSize {
		t.Fatalf("accounted for %d of %d publishers", total, publisherBurstSize)
	}
	if result.fail > 0 {
		t.Errorf("%d publishers failed other than by refusal or the budget; first: %v", result.fail, result.firstFailure)
	}
	return result
}
