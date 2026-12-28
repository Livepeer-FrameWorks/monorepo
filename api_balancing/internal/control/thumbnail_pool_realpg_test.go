//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// TestThumbnailLoadLeavesAdmissionHeadroom_RealYugabyte publishes 90 live thumbnail sets a minute through the control
// handlers while 20 recordings record and upload 6 s segments, on production-sized pools with every round trip
// costing about 110 ms. Viewer and publisher admission reads must stay within their budgets, no segment may fail, and
// the published sets must be the active version of their streams.
func TestThumbnailLoadLeavesAdmissionHeadroom_RealYugabyte(t *testing.T) {
	const (
		streamCount    = 30
		recordingCount = 20
		settleFor      = 10 * time.Second
		measureFor     = 60 * time.Second
		tenantID       = "77777777-7777-7777-7777-777777777777"
	)
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "thumbnail_pool", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	slowDSN := startLatencyProxy(t, u.Host, 55*time.Millisecond).dsn(t, dsn)
	prefix := "thumbs-" + uuid.NewString()[:8]
	streams := make([]string, streamCount)
	for i := range streams {
		streams[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	streamIDs := make([]string, streamCount)
	for i, name := range streams {
		streamIDs[i] = liveTestStreamID(name)
	}
	setupLiveThumbnailNode(t, streams...)

	foregroundCfg, backgroundCfg, _ := database.BulkheadConfigs()
	openPool := func(cfg database.Config) *sql.DB {
		cfg.ServiceName, cfg.URL = "foghorn", slowDSN
		pool, connectErr := database.Connect(cfg, quietLogger())
		if connectErr != nil {
			t.Fatalf("connect pool through the latency proxy: %v", connectErr)
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	foreground, background := openPool(foregroundCfg), openPool(backgroundCfg)
	previousDB, previousBG, previousLive := db, bgDB, livePool
	SetDB(foreground)
	SetBackgroundDB(background)
	SetLiveDB(openPool(database.LivePoolConfig()))
	t.Cleanup(func() { SetDB(previousDB); SetBackgroundDB(previousBG); SetLiveDB(previousLive) })

	ctx := context.Background()
	recordings := make([]string, recordingCount)
	for i := range recordings {
		recordings[i] = fmt.Sprintf("%s-dvr-%d", prefix, i)
		if _, err := admin.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
VALUES ($1, 'dvr', $2::uuid, 'recording', $1)`, recordings[i], tenantID); err != nil {
			t.Fatal(err)
		}
	}

	repository := NewPublisherAdmissionRepository(foreground)
	viewer := func(ctx context.Context, conn foghorndb.DBTX) error {
		_, err := foghorndb.New(conn).GetLocalPlacementAuthorityPairByInternalName(ctx, foghorndb.GetLocalPlacementAuthorityPairByInternalNameParams{TenantID: tenantID, InternalName: streams[0]})
		return err
	}
	preflight := func(ctx context.Context, conn foghorndb.DBTX, trigger string) error {
		_, err := foghorndb.New(conn).GetPublisherAuthorityPreflight(ctx, foghorndb.GetPublisherAuthorityPreflightParams{
			CredentialDigest: []byte(uuid.NewString()), NodeID: "node-1", TriggerUuid: trigger,
		})
		return err
	}
	var publisherPID atomic.Int64
	publisher := func(ctx context.Context) error {
		trigger := uuid.NewString()
		if err := preflight(ctx, foreground, trigger); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		prepared, err := repository.Prepare(ctx, IngestSessionRequest{
			TenantID: uuid.NewString(), StreamID: uuid.NewString(), NodeID: "node-1", InternalName: uuid.NewString(),
			ConnectorPID: 1000 + publisherPID.Add(1), TriggerUUID: trigger, StartedAtMillis: time.Now().UnixMilli(), IngestClusterID: "cluster-a",
			Authority: &IngestAuthoritySnapshot{CapacityMaxStreams: 1},
		}, quietLogger())
		if err == nil && prepared.Outcome != IngestSessionActive {
			err = fmt.Errorf("prepare outcome %v", prepared.Outcome)
		}
		return err
	}

	// A connection's first use of a statement reads the catalog across the link. Production pools are warm.
	var warm sync.WaitGroup
	connections := make([]*sql.Conn, foregroundCfg.MaxOpenConns)
	for i := range connections {
		if connections[i], err = foreground.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		warm.Go(func() {
			_ = viewer(ctx, connections[i])
			_ = preflight(ctx, connections[i], uuid.NewString())
		})
	}
	warm.Wait()
	for _, connection := range connections {
		_ = connection.Close()
	}
	for range 2 * foregroundCfg.MaxOpenConns {
		warm.Go(func() {
			if warmErr := publisher(ctx); warmErr != nil {
				t.Errorf("warm publisher admission: %v", warmErr)
			}
		})
	}
	warm.Wait()

	var work sync.WaitGroup
	every := func(interval, runFor time.Duration, do func(n int64)) {
		work.Go(func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			deadline := time.Now().Add(runFor)
			for n := int64(0); time.Now().Before(deadline); n++ {
				work.Go(func() { do(n) })
				<-ticker.C
			}
		})
	}
	var requested, assigned atomic.Int64
	logger := logging.Logger(quietLogger())
	every(time.Minute/90, settleFor+measureFor, func(n int64) {
		requested.Add(1)
		if publishLiveThumbnails(streams[n%streamCount], logger) {
			assigned.Add(1)
		}
	})
	var segmentFailures atomic.Int64
	epoch := time.Now().UnixMilli()
	every(6*time.Second/recordingCount, settleFor+measureFor, func(n int64) {
		segCtx, cancel := context.WithTimeout(ctx, recordDVRSegmentTimeout)
		defer cancel()
		hash, start := recordings[n%recordingCount], epoch+(n/recordingCount)*6000
		name := fmt.Sprintf("seg-%d.ts", n)
		_, _, _, segErr := InsertDVRSegment(segCtx, tenantID, hash, name, "dvr/"+hash+"/"+name, start, start+6000, 6000, false)
		if segErr == nil {
			segErr = MarkDVRSegmentUploaded(segCtx, tenantID, hash, name, 1000)
		}
		if segErr == nil {
			_, _, segErr = DVRSegmentProgress(segCtx, tenantID, hash)
		}
		if segErr != nil {
			segmentFailures.Add(1)
			t.Logf("segment %s: %v", name, segErr)
		}
	})
	time.Sleep(settleFor)

	type admissions struct {
		mu     sync.Mutex
		times  []time.Duration
		failed int
		first  error
	}
	admit := func(into *admissions, budget time.Duration, do func(context.Context) error) func(int64) {
		return func(int64) {
			started := time.Now()
			admitCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			admitErr := do(admitCtx)
			into.mu.Lock()
			defer into.mu.Unlock()
			into.times = append(into.times, time.Since(started))
			if admitErr != nil && !errors.Is(admitErr, sql.ErrNoRows) {
				into.failed++
				if into.first == nil {
					into.first = admitErr
				}
			}
		}
	}
	before := foreground.Stats()
	var viewers, publishers admissions
	every(100*time.Millisecond, measureFor, admit(&viewers, time.Second, func(ctx context.Context) error { return viewer(ctx, foreground) }))
	every(500*time.Millisecond, measureFor, admit(&publishers, mist.PublisherResponseTimeout, publisher))
	work.Wait()
	after := foreground.Stats()

	for name, group := range map[string]*admissions{"viewer": &viewers, "publisher": &publishers} {
		slices.Sort(group.times)
		t.Logf("%s: %d admitted of %d, p99 %s", name, len(group.times)-group.failed, len(group.times), group.times[len(group.times)*99/100])
		if group.failed > 0 {
			t.Errorf("%d of %d %s requests ran out of their budget; first: %v", group.failed, len(group.times), name, group.first)
		}
	}
	if segmentFailures.Load() > 0 {
		t.Errorf("%d segment records failed", segmentFailures.Load())
	}
	var published, active int
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM foghorn.thumbnail_task_assignment WHERE asset_key = ANY($1) AND status = 'published' AND deterministic_projected_at IS NOT NULL`, pq.Array(streamIDs)).Scan(&published); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM foghorn.thumbnail_active_pointer WHERE asset_key = ANY($1)`, pq.Array(streamIDs)).Scan(&active); err != nil {
		t.Fatal(err)
	}
	t.Logf("thumbnails: %d requested, %d assigned, %d published and projected; foreground pool waits %d for %s",
		requested.Load(), assigned.Load(), published, after.WaitCount-before.WaitCount, after.WaitDuration-before.WaitDuration)
	if active != streamCount {
		t.Errorf("%d of %d streams have an active thumbnail", active, streamCount)
	}
}
