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
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// burstStream records when each RecordDVRSegment and RestoreLocalSegmentIndex reply was sent.
type burstStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	mu       sync.Mutex
	at       map[string]time.Time
	records  map[string]*ipcpb.RecordDVRSegmentResponse
	restores map[string]*ipcpb.RestoreLocalSegmentIndexResponse
}

func (s *burstStream) Send(msg *ipcpb.ControlMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := msg.GetRecordDvrSegmentResponse(); r != nil {
		s.records[r.GetRequestId()] = r
		s.at[r.GetRequestId()] = time.Now()
	}
	if r := msg.GetRestoreLocalSegmentIndexResponse(); r != nil {
		s.restores[r.GetRequestId()] = r
		s.at[r.GetRequestId()] = time.Now()
	}
	return nil
}

// TestDVRSegmentReconnectBurstFromARemoteLeader_RealYugabyte replays what an edge sends when it reconnects to a
// Foghorn whose database leader is about 110 ms away (Foghorn-us, prod 2026-12-11): the segment records of six live
// recordings, 60 each, all at once; four restart reconciliation lookups of 500 segment names; and, half a second
// in, the STREAM_END of one recording's source, which claims its stop obligation. Meanwhile publisher preflights
// read on the foreground pool. Each record must be accepted within the 30 s Helmsman waits for its reply with one
// ledger row and sequence per segment, each lookup must return every tracked name within the same 30 s, the stop
// claim must commit inside its budget, and no foreground read may take over a second.
func TestDVRSegmentReconnectBurstFromARemoteLeader_RealYugabyte(t *testing.T) {
	admin, dsn, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "dvr_reconnect_burst", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	const (
		recordings        = 6
		segmentsPerRecord = 60
		archives          = 2
		archiveSegments   = 1000
		lookupNames       = 500
		oneWayLatency     = 55 * time.Millisecond
		helmsmanWait      = 30 * time.Second
		maxForegroundRead = time.Second
		tenantID          = "66666666-6666-4666-8666-666666666666"
	)
	ctx := context.Background()
	prefix := uuid.NewString()[:8]
	nodeID := "burst-edge-" + prefix
	recordingHash := func(i int) string { return fmt.Sprintf("rb%sr%02d", prefix, i) }
	archiveHash := func(i int) string { return fmt.Sprintf("rb%sa%02d", prefix, i) }
	streamName := func(i int) string { return fmt.Sprintf("live+burst-%s-%d", prefix, i) }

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
	previousDB, previousBG, previousS3, previousRegistry := db, bgDB, s3Client, registry
	SetDB(foregroundPool)
	SetBackgroundDB(backgroundPool)
	s3Client = &mockS3Client{}
	// The edge's control stream is not connected here, so the claimed stop's send finds no node.
	registry = &Registry{conns: map[string]*conn{}, log: logging.NewLogger()}
	// Progress is written through to the recording's row, as in production.
	sm := state.ResetDefaultManagerForTests()
	sm.ConfigurePolicies(state.PoliciesConfig{
		WritePolicies: map[state.EntityType]state.WritePolicy{state.EntityDVR: {Enabled: true, Mode: state.WriteThrough}},
		DVRRepo:       NewDVRRepository(),
	})

	exec := func(query string, args ...any) {
		t.Helper()
		if _, execErr := admin.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatalf("%v\n%s", execErr, query)
		}
	}
	for i := range recordings {
		exec(`INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch)
			VALUES ($1, 'dvr', $2, 'recording', $3, jsonb_build_object('node_id', $4::text, 'source_node_id', $4::text))`,
			recordingHash(i), tenantID, streamName(i), nodeID)
	}
	start := time.Now().Add(-time.Hour).UnixMilli()
	for i := range archives {
		exec(`INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch)
			VALUES ($1, 'dvr', $2, 'completed', $3, jsonb_build_object('node_id', $4::text))`,
			archiveHash(i), tenantID, streamName(100+i), nodeID)
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			SELECT $1, 'seg-' || s || '.ts', s, $2::bigint + s * 6000, $2::bigint + (s + 1) * 6000, 6000, 'dvr/' || s, 'uploaded'
			FROM generate_series(0, $3::int - 1) AS s`, archiveHash(i), start, archiveSegments)
	}

	t.Cleanup(func() {
		// Handlers still running use the package's pools until they time out.
		time.Sleep(time.Second)
		SetDB(previousDB)
		SetBackgroundDB(previousBG)
		s3Client = previousS3
		registry = previousRegistry
		state.ResetDefaultManagerForTests()
		_ = foregroundPool.Close()
		_ = backgroundPool.Close()
	})

	// A running Foghorn holds open connections that have already read the publisher tables' catalog; the burst
	// starts on warm pools.
	preflight := func(readCtx context.Context, q foghorndb.DBTX) error {
		_, readErr := foghorndb.New(q).GetPublisherAuthorityPreflight(readCtx, foghorndb.GetPublisherAuthorityPreflightParams{
			CredentialDigest: []byte(uuid.NewString()), NodeID: nodeID, TriggerUuid: uuid.NewString(),
		})
		if errors.Is(readErr, sql.ErrNoRows) {
			return nil
		}
		return readErr
	}
	var warm sync.WaitGroup
	for _, pool := range []struct {
		db    *sql.DB
		conns int
	}{{foregroundPool, foregroundCfg.MaxOpenConns}, {backgroundPool, backgroundCfg.MaxOpenConns}} {
		conns := make(chan *sql.Conn, pool.conns)
		for range pool.conns {
			warm.Go(func() {
				c, connErr := pool.db.Conn(ctx)
				if connErr == nil && preflight(ctx, c) == nil {
					conns <- c
				}
			})
		}
		warm.Wait()
		close(conns)
		for c := range conns {
			_ = c.Close()
		}
	}

	stream := &burstStream{
		at:       make(map[string]time.Time),
		records:  make(map[string]*ipcpb.RecordDVRSegmentResponse),
		restores: make(map[string]*ipcpb.RestoreLocalSegmentIndexResponse),
	}
	logger := logging.NewLogger()
	sentAt := make(map[string]time.Time)
	var sentMu sync.Mutex
	send := func(id string) {
		sentMu.Lock()
		sentAt[id] = time.Now()
		sentMu.Unlock()
	}

	stop := make(chan struct{})
	var reads sync.WaitGroup
	var foregroundTotal, foregroundSlow, foregroundFailed int
	var slowest time.Duration
	reads.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			readCtx, cancel := context.WithTimeout(ctx, mist.PublisherResponseTimeout)
			began := time.Now()
			readErr := preflight(readCtx, foregroundPool)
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
	})

	var burst sync.WaitGroup
	began := time.Now()
	for i := range recordings {
		for s := range segmentsPerRecord {
			id := fmt.Sprintf("rec-%d-%d", i, s)
			mediaStart := start + int64(s)*6000
			burst.Go(func() {
				send(id)
				processRecordDVRSegment(&ipcpb.RecordDVRSegmentRequest{
					RequestId: id, DvrHash: recordingHash(i), SegmentName: fmt.Sprintf("seg-%d.ts", s),
					MediaStartMs: mediaStart, MediaEndMs: mediaStart + 6000, DurationMs: 6000,
				}, nodeID, stream, logger)
			})
		}
	}
	for i := range archives {
		for half := range archiveSegments / lookupNames {
			id := fmt.Sprintf("restore-%d-%d", i, half)
			names := make([]string, 0, lookupNames)
			for s := half * lookupNames; s < (half+1)*lookupNames; s++ {
				names = append(names, fmt.Sprintf("seg-%d.ts", s))
			}
			burst.Go(func() {
				send(id)
				processRestoreLocalSegmentIndexRequest(&ipcpb.RestoreLocalSegmentIndexRequest{
					RequestId: id, DvrHash: archiveHash(i), SegmentNames: names, NodeId: nodeID,
				}, nodeID, stream, logger)
			})
		}
	}
	var claimErr error
	var claimTook time.Duration
	burst.Go(func() {
		time.Sleep(500 * time.Millisecond)
		claimBegan := time.Now()
		claimErr = StopDVRForEndedSource(streamName(0), tenantID, nodeID, logger)
		claimTook = time.Since(claimBegan)
	})
	burst.Wait()
	elapsed := time.Since(began)
	close(stop)
	reads.Wait()

	stream.mu.Lock()
	defer stream.mu.Unlock()
	var accepted, late, refused int
	var firstRefusal string
	var slowestReply time.Duration
	for id, sent := range sentAt {
		reply := stream.at[id].Sub(sent)
		if rec, isRecord := stream.records[id]; isRecord {
			if !rec.GetAccepted() {
				refused++
				if firstRefusal == "" {
					firstRefusal = rec.GetReason()
				}
				continue
			}
			accepted++
		}
		slowestReply = max(slowestReply, reply)
		if reply > helmsmanWait {
			late++
		}
	}
	var lookupsComplete int
	for _, r := range stream.restores {
		if len(r.GetSegments()) == lookupNames {
			lookupsComplete++
		}
	}
	type ledger struct{ rows, sequences, maxSeq int }
	ledgers := make([]ledger, recordings)
	for i := range recordings {
		if scanErr := admin.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT sequence), COALESCE(max(sequence), -1)
			FROM foghorn.dvr_segments WHERE artifact_hash = $1`, recordingHash(i)).
			Scan(&ledgers[i].rows, &ledgers[i].sequences, &ledgers[i].maxSeq); scanErr != nil {
			t.Fatal(scanErr)
		}
	}
	var claimedStatus string
	if scanErr := admin.QueryRowContext(ctx, `SELECT COALESCE(dvr_start_dispatch->>'state', '') FROM foghorn.artifacts WHERE artifact_hash = $1`,
		recordingHash(0)).Scan(&claimedStatus); scanErr != nil {
		t.Fatal(scanErr)
	}
	stats := foregroundPool.Stats()
	t.Logf("burst settled after %s: %d of %d records accepted (%d refused, first %q), %d of %d lookups complete, slowest reply %s, %d replies past %s; stop claim took %s (err %v, state %q); foreground: %d reads, %d over %s, %d failed, slowest %s, %d pool waits totalling %s",
		elapsed.Round(time.Millisecond), accepted, recordings*segmentsPerRecord, refused, firstRefusal,
		lookupsComplete, archives*archiveSegments/lookupNames, slowestReply.Round(time.Millisecond), late, helmsmanWait,
		claimTook.Round(time.Millisecond), claimErr, claimedStatus,
		foregroundTotal, foregroundSlow, maxForegroundRead, foregroundFailed, slowest.Round(time.Millisecond),
		stats.WaitCount, stats.WaitDuration.Round(time.Millisecond))

	if accepted != recordings*segmentsPerRecord || late > 0 {
		t.Errorf("segment records: %d of %d accepted, %d replies later than Helmsman waits (%s)", accepted, recordings*segmentsPerRecord, late, helmsmanWait)
	}
	for i, l := range ledgers {
		if l.rows != segmentsPerRecord || l.sequences != segmentsPerRecord || l.maxSeq != segmentsPerRecord-1 {
			t.Errorf("recording %d ledger: %d rows, %d distinct sequences, max sequence %d; want %d rows numbered 0..%d",
				i, l.rows, l.sequences, l.maxSeq, segmentsPerRecord, segmentsPerRecord-1)
		}
	}
	if lookupsComplete != archives*archiveSegments/lookupNames {
		t.Errorf("restart reconciliation: %d of %d lookups returned all %d tracked names", lookupsComplete, archives*archiveSegments/lookupNames, lookupNames)
	}
	if claimErr != nil || claimedStatus != "stop_pending" {
		t.Errorf("STREAM_END stop claim during the burst: err %v after %s, dispatch state %q", claimErr, claimTook.Round(time.Millisecond), claimedStatus)
	}
	if foregroundTotal == 0 || foregroundFailed > 0 || foregroundSlow > 0 {
		t.Errorf("publisher reads during the burst: %d of %d took over %s, %d failed, slowest %s",
			foregroundSlow, foregroundTotal, maxForegroundRead, foregroundFailed, slowest.Round(time.Millisecond))
	}
}
