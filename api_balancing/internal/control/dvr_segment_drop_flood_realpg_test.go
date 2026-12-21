//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// floodStream hands every durable delivery ack to onAck, as Helmsman's receive loop does.
type floodStream struct {
	*registerOnceStream
	onAck func(*ipcpb.DurableDeliveryAck)
}

func (s *floodStream) Send(msg *ipcpb.ControlMessage) error {
	if ack := msg.GetDurableDeliveryAck(); ack != nil {
		s.onAck(ack)
	}
	return nil
}

// TestDVRSegmentDropFloodLeavesPublishersHeadroom_RealYugabyte delivers the drop reports of a large chapter
// reclaim at once, with every database round trip costing about 110 ms. Each segment is reported under three
// delivery ids, as a Helmsman asked to reclaim the same segments three times reports them, and a refused
// report is sent again 10 s later. Publisher admission makes at least three sequential database calls inside
// its 4 s budget, so each foreground read must answer within 1 s throughout, and every report must be
// acknowledged with its segment recorded as deleted.
func TestDVRSegmentDropFloodLeavesPublishersHeadroom_RealYugabyte(t *testing.T) {
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "dvr_drop_flood", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	const (
		segmentCount      = 600
		reportsPerSegment = 3
		oneWayLatency     = 55 * time.Millisecond
		resendDelay       = 10 * time.Second
		convergeWithin    = 45 * time.Second
		maxForegroundRead = time.Second
		nodeID            = "flood-edge"
		tenantID          = "55555555-5555-5555-5555-555555555555"
	)
	ctx := context.Background()
	hash := "flood-" + uuid.NewString()[:8]

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	slowDSN := startLatencyProxy(t, u.Host, oneWayLatency).dsn(t, dsn)
	foregroundCfg, backgroundCfg, _ := database.BulkheadConfigs()
	openPool := func(cfg database.Config) *sql.DB {
		cfg.ServiceName = "foghorn"
		cfg.URL = slowDSN
		pool, openErr := database.Connect(cfg, logging.NewLogger())
		if openErr != nil {
			t.Fatalf("connect production-configured pool through the latency proxy: %v", openErr)
		}
		return pool
	}
	foregroundPool, backgroundPool := openPool(foregroundCfg), openPool(backgroundCfg)
	previousDB, previousBG := db, bgDB
	previousDeliveries := durableDeliveries
	durableDeliveries = newDurableDeliveryTracker()
	SetDB(foregroundPool)
	SetBackgroundDB(backgroundPool)

	if _, err := admin.ExecContext(ctx, `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, origin_cluster_id, dvr_start_dispatch)
		VALUES ($1, 'dvr', $2, 'completed', 'live-stream', 'cluster-us', jsonb_build_object('node_id', $3::text))`,
		hash, tenantID, nodeID); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-2 * time.Hour).UnixMilli()
	if _, err := admin.ExecContext(ctx, `INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, node_id)
		SELECT $1, 'seg-' || i || '.ts', i, $2::bigint + i * 6000, $2::bigint + (i + 1) * 6000, 6000, 'dvr/' || i, 'uploaded', $4::text
		FROM generate_series(1, $3::int) AS i`, hash, start, segmentCount, nodeID); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var loops, deliveries sync.WaitGroup
	var mu sync.Mutex
	acked, refused := make(map[string]bool), 0
	var firstRefusal string
	done := make(chan struct{})
	stopped := false
	const total = segmentCount * reportsPerSegment

	var deliver func(id string)
	stream := &floodStream{registerOnceStream: &registerOnceStream{}}
	stream.onAck = func(ack *ipcpb.DurableDeliveryAck) {
		mu.Lock()
		defer mu.Unlock()
		id := ack.GetDeliveryId()
		if ack.GetSuccess() {
			if !acked[id] {
				acked[id] = true
				if len(acked) == total {
					close(done)
				}
			}
			return
		}
		refused++
		if firstRefusal == "" {
			firstRefusal = ack.GetError()
		}
		if stopped {
			return
		}
		deliveries.Add(1)
		go func() {
			defer deliveries.Done()
			select {
			case <-stop:
			case <-time.After(resendDelay):
				deliver(id)
			}
		}()
	}
	names := make(map[string]string, total)
	for r := range reportsPerSegment {
		for i := 1; i <= segmentCount; i++ {
			names[fmt.Sprintf("row-%d-%d", r, i)] = fmt.Sprintf("seg-%d.ts", i)
		}
	}
	deliver = func(id string) {
		report := &ipcpb.DVRSegmentDropped{
			DvrHash: hash, SegmentName: names[id], Reason: "chapter_reclaim", WasUploaded: true,
		}
		dispatchDurableDelivery(newControlWork(t.Context(), func() string { return "node" }), stream, nodeID, id, func() error {
			return processDVRSegmentDropped(report, nodeID, logging.NewLogger())
		})
	}

	var foregroundTotal, foregroundSlow, foregroundFailed int
	var slowest time.Duration
	loops.Add(1)
	go func() {
		defer loops.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			readCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
			began := time.Now()
			_, readErr := foghorndb.New(foregroundPool).GetPublisherAuthorityPreflight(readCtx, foghorndb.GetPublisherAuthorityPreflightParams{
				CredentialDigest: []byte(uuid.NewString()), NodeID: nodeID, TriggerUuid: uuid.NewString(),
			})
			elapsed := time.Since(began)
			cancel()
			foregroundTotal++
			slowest = max(slowest, elapsed)
			if elapsed > maxForegroundRead {
				foregroundSlow++
			}
			if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
				foregroundFailed++
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()

	began := time.Now()
	for id := range names {
		deliver(id)
	}
	select {
	case <-done:
	case <-time.After(convergeWithin):
	}
	elapsed := time.Since(began)
	mu.Lock()
	stopped = true
	ackedCount, refusedCount, refusal := len(acked), refused, firstRefusal
	mu.Unlock()
	close(stop)
	loops.Wait()
	deliveries.Wait()

	var deleted int
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM foghorn.dvr_segments
		WHERE artifact_hash = $1 AND status = 'deleted_local'`, hash).Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	stats := foregroundPool.Stats()
	t.Logf("after %s: %d of %d reports acknowledged, %d refusals (first: %q), %d of %d segments deleted_local; foreground: %d reads, %d over %s, %d failed, slowest %s, %d pool waits totalling %s",
		elapsed.Round(time.Millisecond), ackedCount, total, refusedCount, refusal, deleted, segmentCount,
		foregroundTotal, foregroundSlow, maxForegroundRead, foregroundFailed, slowest.Round(time.Millisecond),
		stats.WaitCount, stats.WaitDuration.Round(time.Millisecond))

	if ackedCount != total || deleted != segmentCount {
		t.Errorf("drop reports did not converge within %s: %d of %d acknowledged, %d of %d segments deleted_local",
			convergeWithin, ackedCount, total, deleted, segmentCount)
	}
	if foregroundTotal == 0 || foregroundFailed > 0 || foregroundSlow > 0 {
		t.Errorf("publisher reads during the flood: %d of %d took over %s, %d failed, slowest %s",
			foregroundSlow, foregroundTotal, maxForegroundRead, foregroundFailed, slowest.Round(time.Millisecond))
	}

	// Handlers still running use the package's pools until they time out.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		durableDeliveries.mu.Lock()
		running := len(durableDeliveries.inflight)
		durableDeliveries.mu.Unlock()
		if running == 0 {
			break
		}
	}
	SetDB(previousDB)
	SetBackgroundDB(previousBG)
	durableDeliveries = previousDeliveries
	_ = foregroundPool.Close()
	_ = backgroundPool.Close()
}
