package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type scriptedLedgerLease struct {
	results  []bool
	calls    int
	releases int
	cancel   context.CancelFunc
	// stall delays each acquisition, as a lease call stuck on storage does.
	stall      time.Duration
	acquiredAt []time.Time
	releasedAt []time.Time
}

func (l *scriptedLedgerLease) TryAcquire(context.Context, string) (func(context.Context) error, bool, error) {
	time.Sleep(l.stall)
	l.calls++
	index := l.calls - 1
	acquired := index < len(l.results) && l.results[index]
	if !acquired {
		if l.cancel != nil {
			l.cancel()
		}
		return nil, false, nil
	}
	l.acquiredAt = append(l.acquiredAt, time.Now())
	return func(context.Context) error {
		l.releases++
		l.releasedAt = append(l.releasedAt, time.Now())
		return nil
	}, true, nil
}

const (
	ledgerTestTenantID = "33333333-3333-4333-8333-333333333333"
	ledgerTestStreamID = "44444444-4444-4444-8444-444444444444"
)

// windowsForSpan is the bucketing primitive every ledger rebuilder uses
// to split a source-time span across 5-minute windows. These fixtures
// cover the cases the contract calls out: boundary-crossing spans,
// degenerate spans, and zero-length cases.
func TestWindowsForSpan_SplitsAcrossBoundary(t *testing.T) {
	// 7-minute span starting at 12:03:00 and ending at 12:10:00.
	// 12:03 → 12:05  =  2 min in window starting 12:00
	// 12:05 → 12:10  =  5 min in window starting 12:05
	start := time.Date(2026, 5, 23, 12, 3, 0, 0, time.UTC).UnixMilli()
	end := time.Date(2026, 5, 23, 12, 10, 0, 0, time.UTC).UnixMilli()
	got := windowsForSpan(start, end)

	if len(got) != 2 {
		t.Fatalf("expected 2 windows for a span crossing one 5-min boundary, got %d: %v", len(got), got)
	}
	w12_00 := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC).UnixMilli()
	w12_05 := time.Date(2026, 5, 23, 12, 5, 0, 0, time.UTC).UnixMilli()
	if got[w12_00] != 2*60*1000 {
		t.Fatalf("expected 120000 ms in 12:00 window, got %d", got[w12_00])
	}
	if got[w12_05] != 5*60*1000 {
		t.Fatalf("expected 300000 ms in 12:05 window, got %d", got[w12_05])
	}
	// Sum across windows must equal total span — meter-contracts invariant.
	if got[w12_00]+got[w12_05] != end-start {
		t.Fatalf("overlap sum %d != span %d", got[w12_00]+got[w12_05], end-start)
	}
}

func TestWindowsForSpan_SpansManyWindows(t *testing.T) {
	// A 24-hour span starting at 00:00:00 should produce 24*12 = 288
	// windows, each 5 minutes long.
	start := time.Date(2026, 5, 23, 0, 0, 0, 0, time.UTC).UnixMilli()
	end := start + 24*60*60*1000
	got := windowsForSpan(start, end)

	expected := 24 * 12
	if len(got) != expected {
		t.Fatalf("expected %d windows for a 24-hour span, got %d", expected, len(got))
	}
	for w, ms := range got {
		if ms != 5*60*1000 {
			t.Fatalf("window %d has overlap %d ms, expected 300000", w, ms)
		}
	}
}

func TestWindowsForSpan_DegenerateAndZero(t *testing.T) {
	start := time.Date(2026, 5, 23, 12, 3, 0, 0, time.UTC).UnixMilli()

	// Zero-length span — no windows.
	if got := windowsForSpan(start, start); len(got) != 0 {
		t.Fatalf("zero-length span should produce no windows, got %v", got)
	}

	// Negative span — no windows.
	if got := windowsForSpan(start, start-1); len(got) != 0 {
		t.Fatalf("negative span should produce no windows, got %v", got)
	}

	// Span that fits entirely inside one window.
	end := start + 30*1000 // 30 seconds
	got := windowsForSpan(start, end)
	if len(got) != 1 {
		t.Fatalf("sub-window span should produce one window, got %d", len(got))
	}
	for _, ms := range got {
		if ms != 30*1000 {
			t.Fatalf("expected 30000 ms overlap, got %d", ms)
		}
	}
}

func TestWindowsForSpanRejectsUnboundedSourceFact(t *testing.T) {
	start := time.Date(2026, 5, 23, 0, 0, 0, 0, time.UTC).UnixMilli()
	end := start + LedgerMaxSpan.Milliseconds() + 1
	if got := windowsForSpan(start, end); len(got) != 0 {
		t.Fatalf("unbounded source fact produced %d ledger windows", len(got))
	}
}

func TestOnlyDeliveryLedgerReplaysHistoricalBackfillWindow(t *testing.T) {
	if got := initialLedgerLookback("delivery_usage_5m"); got != 90*24*time.Hour {
		t.Fatalf("delivery bootstrap lookback=%s, want 90d", got)
	}
	if got := initialLedgerLookback("viewer_usage_5m"); got != LedgerInitialLookback {
		t.Fatalf("viewer bootstrap lookback=%s, want normal %s lookback", got, LedgerInitialLookback)
	}
}

func TestDeliveryRebuilderBoundsEmissionBatchVolume(t *testing.T) {
	conn := newFakeClickhouseConn()
	h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	window := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	for i := 0; i < LedgerEmissionBatchSize+1; i++ {
		conn.addQueryRow("periscope.viewer_sessions_final",
			ledgerTestTenantID, "node-a", fmt.Sprintf("viewer-%d", i), fmt.Sprintf("event-%d", i), window.UnixMilli(),
			"cluster-a", ledgerTestStreamID, window.UnixMilli(), window.Add(5*time.Minute).UnixMilli(), uint64(0), uint64(1), "final")
	}
	if err := h.rebuildDeliveryUsage5m(context.Background(), window, window.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := conn.prepares["periscope.delivery_usage_5m"]; got != 2 {
		t.Fatalf("delivery insert batches=%d, want 2 for %d emissions with cap %d", got, LedgerEmissionBatchSize+1, LedgerEmissionBatchSize)
	}
}

func TestViewerRebuilderBoundsEmissionBatchVolume(t *testing.T) {
	conn := newFakeClickhouseConn()
	h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	window := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	for i := 0; i < LedgerEmissionBatchSize+1; i++ {
		conn.addQueryRow("periscope.viewer_sessions_final",
			ledgerTestTenantID, "node-a", fmt.Sprintf("viewer-%d", i), window.UnixMilli(), fmt.Sprintf("event-%d", i),
			"cluster-a", ledgerTestStreamID, window.UnixMilli(), window.Add(5*time.Minute).UnixMilli(),
			uint32(300), uint64(0), uint64(1))
	}
	if err := h.rebuildViewerUsage5m(context.Background(), window, window.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := conn.prepares["periscope.viewer_usage_5m"]; got != 2 {
		t.Fatalf("viewer insert batches=%d, want 2 for %d emissions with cap %d", got, LedgerEmissionBatchSize+1, LedgerEmissionBatchSize)
	}
}

func TestLedgerCatchupIsChunkedAndCheckpointed(t *testing.T) {
	conn := newFakeClickhouseConn()
	h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	scheduler := NewLedgerScheduler(h)
	end := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	start := end.Add(-DeliveryLedgerInitialLookback)
	var windows [][2]time.Time
	err := scheduler.runLedgerPass(context.Background(), "delivery_usage_5m", end, func(_ context.Context, from, to time.Time) error {
		windows = append(windows, [2]time.Time{from, to})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) != LedgerCatchupChunksPerPass {
		t.Fatalf("chunks=%d, want %d", len(windows), LedgerCatchupChunksPerPass)
	}
	for i, window := range windows {
		wantStart := start.Add(time.Duration(i) * DeliveryLedgerChunkSpan)
		if !window[0].Equal(wantStart) || window[1].Sub(window[0]) != DeliveryLedgerChunkSpan {
			t.Fatalf("chunk %d=%v, want start %v and span %s", i, window, wantStart, DeliveryLedgerChunkSpan)
		}
	}
	batch := conn.batches["periscope.ledger_rebuild_cursors_v2"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("final cursor checkpoint=%#v", batch)
	}
	row := batch.rows[0]
	wantCheckpoint := start.Add(time.Duration(LedgerCatchupChunksPerPass) * DeliveryLedgerChunkSpan).UnixMilli()
	if row[1] != wantCheckpoint || row[2].(int64) <= 0 || row[2] == wantCheckpoint {
		t.Fatalf("cursor watermark/version=%#v, want watermark %d and independent write version", row, wantCheckpoint)
	}
}

func TestLedgerRunLoopHonorsLeaderGate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lease := &scriptedLedgerLease{results: []bool{false}, cancel: cancel}
	conn := newFakeClickhouseConn()
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(conn, logging.NewLogger(), nil), lease)
	runs := 0
	scheduler.runLoop(ctx, "delivery_usage_5m", func(context.Context, time.Time, time.Time) error {
		runs++
		return nil
	})
	if lease.calls != 1 || runs != 0 {
		t.Fatalf("lease calls=%d rebuild runs=%d, want one denied election and no rebuild", lease.calls, runs)
	}
}

func TestLedgerRunLoopReacquiresLeasePerChunk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lease := &scriptedLedgerLease{results: []bool{true, false}, cancel: cancel}
	conn := newFakeClickhouseConn()
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(conn, logging.NewLogger(), nil), lease)
	runs := 0
	scheduler.runLoop(ctx, "delivery_usage_5m", func(context.Context, time.Time, time.Time) error {
		runs++
		return nil
	})
	if lease.calls != 2 || lease.releases != 1 || runs != 1 {
		t.Fatalf("lease calls=%d releases=%d rebuild runs=%d, want reacquire after one released chunk", lease.calls, lease.releases, runs)
	}
}

// A chunk's version floor follows the time its lease attempt began, not the
// time the lease call returned, so a holder stalled while acquiring cannot
// floor its rows above the replica that acquires the lease after it.
func TestLedgerRunLoopFloorsVersionsAtTheLeaseAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lease := &scriptedLedgerLease{results: []bool{true}, stall: 50 * time.Millisecond}
	conn := newFakeClickhouseConn()
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(conn, logging.NewLogger(), nil), lease)
	before := time.Now()
	var floorMS int64
	scheduler.runLoop(ctx, "viewer_usage_5m", func(runCtx context.Context, _, _ time.Time) error {
		floorMS = ledgerVersionFloorMS(runCtx)
		cancel()
		return nil
	})
	attempt := time.UnixMilli(floorMS).Add(LedgerVersionFloorLag)
	if attempt.Before(before.Truncate(time.Millisecond)) || !attempt.Before(before.Add(lease.stall)) {
		t.Fatalf("version floor follows %s, want the attempt start between %s and the end of the %s acquisition stall", attempt, before, lease.stall)
	}
}

func TestLedgerRunLoopBoundsHungChunk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lease := &scriptedLedgerLease{results: []bool{true}}
	conn := newFakeClickhouseConn()
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(conn, logging.NewLogger(), nil), lease)
	scheduler.chunkTimeout = 10 * time.Millisecond
	deadlineObserved := false
	scheduler.runLoop(ctx, "delivery_usage_5m", func(runCtx context.Context, _, _ time.Time) error {
		_, deadlineObserved = runCtx.Deadline()
		<-runCtx.Done()
		cancel()
		return runCtx.Err()
	})
	if !deadlineObserved {
		t.Fatal("ledger rebuild chunk ran without a deadline")
	}
	if lease.releases != 1 {
		t.Fatalf("lease releases=%d, want one release after timed-out chunk", lease.releases)
	}
}

func TestOverSpanFactsDoNotScanOrEmitTombstones(t *testing.T) {
	start := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC).UnixMilli()
	end := start + LedgerMaxSpan.Milliseconds() + 1

	t.Run("viewer", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		conn.addQueryRow("periscope.viewer_sessions_final",
			ledgerTestTenantID, "node-a", "viewer-long", start, "viewer-event", "cluster-a", ledgerTestStreamID,
			start, end, uint32(0), uint64(1), uint64(1))
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		if err := h.rebuildViewerUsage5m(context.Background(), time.UnixMilli(start), time.UnixMilli(end)); err != nil {
			t.Fatal(err)
		}
		if len(conn.queries) != 1 || conn.batches["periscope.viewer_usage_5m"] != nil || conn.batches["periscope.delivery_usage_5m"] != nil {
			t.Fatalf("over-span viewer touched tombstones or emitted rows: queries=%d batches=%v", len(conn.queries), conn.batches)
		}
	})

	t.Run("restream", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		conn.addQueryRow("periscope.restream_sessions_final",
			ledgerTestTenantID, "node-a", "restream-event", "restream", "restream-event", start, "cluster-a", ledgerTestStreamID,
			"youtube", "idle", start, end, uint64(0), uint64(1))
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		if err := h.rebuildDeliveryUsage5m(context.Background(), time.UnixMilli(start), time.UnixMilli(end)); err != nil {
			t.Fatal(err)
		}
		if len(conn.queries) != 2 || conn.batches["periscope.delivery_usage_5m"] != nil {
			t.Fatalf("over-span restream touched tombstones or emitted rows: queries=%d batches=%v", len(conn.queries), conn.batches)
		}
	})
}

func TestWindowsForSpan_AlignedBoundary(t *testing.T) {
	// Span starting exactly on a 5-min boundary and ending exactly on
	// the next — single window, full 5 minutes.
	start := time.Date(2026, 5, 23, 12, 5, 0, 0, time.UTC).UnixMilli()
	end := time.Date(2026, 5, 23, 12, 10, 0, 0, time.UTC).UnixMilli()
	got := windowsForSpan(start, end)

	if len(got) != 1 {
		t.Fatalf("boundary-aligned 5-min span should produce 1 window, got %d", len(got))
	}
	if got[start] != 5*60*1000 {
		t.Fatalf("expected full 5-min overlap in the start window, got %d", got[start])
	}
	// The 12:10 window itself must not appear (half-open).
	if _, ok := got[end]; ok {
		t.Fatalf("end boundary should be exclusive, got an entry at %d", end)
	}
}

func TestViewerUsageTombstonesOnlyRetractsStaleNonZeroWindows(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	currentWindow := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC).UnixMilli()
	staleWindow := time.Date(2026, 6, 3, 12, 5, 0, 0, time.UTC).UnixMilli()
	alreadyZeroWindow := time.Date(2026, 6, 3, 12, 10, 0, 0, time.UTC).UnixMilli()
	conn.addQueryRow("periscope.viewer_usage_5m", "tenant-a", "node-a", "session-a", "source-a", currentWindow, "cluster-a", "stream-a", uint32(60), uint64(100), uint64(200))
	conn.addQueryRow("periscope.viewer_usage_5m", "tenant-a", "node-a", "session-a", "source-a", staleWindow, "cluster-a", "stream-a", uint32(60), uint64(100), uint64(200))
	conn.addQueryRow("periscope.viewer_usage_5m", "tenant-a", "node-a", "session-a", "source-a", alreadyZeroWindow, "cluster-a", "stream-a", uint32(0), uint64(0), uint64(0))

	identity := viewerUsageIdentity{tenantID: "tenant-a", nodeID: "node-a", sessionID: "session-a", sourceEventID: "source-a"}
	tombstonesByIdentity, err := handler.viewerUsageTombstonesForProjectionWindow(context.Background(), time.UnixMilli(currentWindow), time.UnixMilli(staleWindow+1), map[viewerUsageIdentity]map[viewerUsageWindowKey]struct{}{
		identity: {{windowStartMS: currentWindow, clusterID: "cluster-a", streamID: "stream-a"}: {}},
	})
	if err != nil {
		t.Fatalf("viewerUsageTombstones: %v", err)
	}
	tombstones := tombstonesByIdentity[identity]
	if len(tombstones) != 1 {
		t.Fatalf("expected one tombstone, got %#v", tombstonesByIdentity)
	}
	got := tombstones[0]
	if got.windowStartMS != staleWindow || got.clusterID != "cluster-a" || got.streamID != "stream-a" {
		t.Fatalf("unexpected tombstone: %#v", got)
	}
}

func TestViewerUsageTombstonesBatchChangedSessions(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	window := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	conn.addQueryRow("periscope.viewer_usage_5m",
		ledgerTestTenantID, "node-a", "session-b", "source-b", window.UnixMilli(), "cluster-a", ledgerTestStreamID,
		uint32(60), uint64(0), uint64(200))
	// An earlier lifecycle of session-b under the same Mist session id is its
	// own usage: a change to the later lifecycle never retracts it.
	conn.addQueryRow("periscope.viewer_usage_5m",
		ledgerTestTenantID, "node-a", "session-b", "source-b-earlier", window.UnixMilli(), "cluster-a", ledgerTestStreamID,
		uint32(30), uint64(0), uint64(100))
	desired := map[viewerUsageIdentity]map[viewerUsageWindowKey]struct{}{
		{tenantID: ledgerTestTenantID, nodeID: "node-a", sessionID: "session-a", sourceEventID: "source-a"}: {},
		{tenantID: ledgerTestTenantID, nodeID: "node-a", sessionID: "session-b", sourceEventID: "source-b"}: {},
	}
	tombstones, err := handler.viewerUsageTombstonesForProjectionWindow(context.Background(), window, window.Add(time.Hour), desired)
	if err != nil {
		t.Fatal(err)
	}
	identity := viewerUsageIdentity{tenantID: ledgerTestTenantID, nodeID: "node-a", sessionID: "session-b", sourceEventID: "source-b"}
	if len(conn.queries) != 1 || len(tombstones[identity]) != 1 || len(tombstones) != 1 {
		t.Fatalf("changed lifecycles were not tombstoned in one query: queries=%d tombstones=%+v", len(conn.queries), tombstones)
	}
	if !strings.Contains(conn.queries[0].query, "GROUP BY ledger.tenant_id, ledger.node_id, ledger.session_id, ledger.source_event_id") {
		t.Fatalf("tombstone lookup must keep each lifecycle's windows apart: %s", conn.queries[0].query)
	}
}

// TestRebuildViewerUsage5mSplitsSessionAcrossWindows verifies the forward
// projection: a finalized viewer session is split across every 5-minute window
// it overlaps, with observed seconds and up/down bytes attributed in proportion
// to each window's overlap, carrying the session's source_event_id for dedup.
func TestRebuildViewerUsage5mSplitsSessionAcrossWindows(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	start := time.Date(2026, 6, 3, 12, 3, 0, 0, time.UTC).UnixMilli()
	end := time.Date(2026, 6, 3, 12, 10, 0, 0, time.UTC).UnixMilli()
	const upBytes, downBytes = uint64(7000), uint64(14000)

	// viewer_sessions_final scan order: tenant, node, session, source version,
	// source_event_id, cluster, stream, started_ms, ended_ms, duration_seconds,
	// up, down.
	sourceVersionMS := end + 90_000
	conn.addQueryRow("periscope.viewer_sessions_final",
		ledgerTestTenantID, "n1", "s1", sourceVersionMS, "evt-1", "c1", ledgerTestStreamID,
		start, end, uint32(420), upBytes, downBytes)

	leaseCtx := withLedgerLeaseAttempt(context.Background(), time.UnixMilli(start))
	if err := handler.rebuildViewerUsage5m(leaseCtx, time.UnixMilli(start), time.UnixMilli(end)); err != nil {
		t.Fatalf("rebuildViewerUsage5m: %v", err)
	}

	batch := conn.batches["periscope.viewer_usage_5m"]
	if batch == nil || len(batch.rows) != 2 {
		t.Fatalf("expected 2 viewer_usage_5m rows (one per overlapped window), got %#v", batch)
	}

	w1200 := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC).UnixMilli()
	w1205 := time.Date(2026, 6, 3, 12, 5, 0, 0, time.UTC).UnixMilli()
	byWindow := map[int64][]any{}
	for _, row := range batch.rows {
		byWindow[row[0].(time.Time).UnixMilli()] = row
	}

	totalSpan := float64(end - start)
	check := func(windowMS, overlapMS int64) {
		row, ok := byWindow[windowMS]
		if !ok {
			t.Fatalf("missing row for window %d", windowMS)
		}
		if row[1] != uuid.MustParse(ledgerTestTenantID) || row[2] != "c1" || row[3] != uuid.MustParse(ledgerTestStreamID) || row[9] != "evt-1" {
			t.Fatalf("identity/source_event mismatch in window %d: %#v", windowMS, row)
		}
		if row[10] != sourceVersionMS {
			t.Fatalf("window %d projection_version_ms=%v, want the source version %d", windowMS, row[10], sourceVersionMS)
		}
		if got := row[6].(uint32); got != uint32(overlapMS/1000) {
			t.Fatalf("window %d seconds_observed=%d, want %d", windowMS, got, overlapMS/1000)
		}
		fraction := float64(overlapMS) / totalSpan
		wantUp := uint64(float64(upBytes) * fraction)
		wantDown := uint64(float64(downBytes) * fraction)
		if row[7].(uint64) != wantUp || row[8].(uint64) != wantDown {
			t.Fatalf("window %d bytes=(%v,%v), want (%d,%d)", windowMS, row[7], row[8], wantUp, wantDown)
		}
	}
	check(w1200, 120000) // 12:03 → 12:05 = 2 min in the 12:00 window
	check(w1205, 300000) // 12:05 → 12:10 = 5 min in the 12:05 window

	if delivery := conn.batches["periscope.delivery_usage_5m"]; delivery != nil {
		t.Fatalf("viewer rebuilder must not write the delivery ledger: %#v", delivery)
	}
}

func TestRebuildDeliveryUsage5mProjectsRestreamAndReconcilesPlayback(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	start := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC).UnixMilli()
	end := start + 60_000
	restreamVersionMS, playbackVersionMS := end+1_000, end+2_000
	conn.addQueryRow("periscope.restream_sessions_final",
		ledgerTestTenantID, "edge-a", "restream-event", "restream", "restream-event", restreamVersionMS,
		"cluster-a", ledgerTestStreamID, "youtube", "idle", start, end, uint64(0), uint64(300))
	conn.addQueryRow("periscope.viewer_sessions_final", ledgerTestTenantID, "edge-a", "viewer-session", "viewer-event", playbackVersionMS,
		"cluster-a", ledgerTestStreamID, start, end, uint64(10), uint64(20), "final")

	leaseCtx := withLedgerLeaseAttempt(context.Background(), time.UnixMilli(start))
	if err := handler.rebuildDeliveryUsage5m(leaseCtx, time.UnixMilli(start), time.UnixMilli(end+1)); err != nil {
		t.Fatalf("rebuildDeliveryUsage5m: %v", err)
	}
	batch := conn.batches["periscope.delivery_usage_5m"]
	if batch == nil || len(batch.rows) != 2 {
		t.Fatalf("expected one restream and one reconciled playback ledger row, got %#v", batch)
	}
	byKind := make(map[string][]any)
	for _, row := range batch.rows {
		byKind[row[5].(string)] = row
	}
	if byKind["restream"] == nil || byKind["restream"][7] != "youtube" {
		t.Fatalf("restream kind/platform collapsed: %#v", batch.rows)
	}
	if byKind["playback"] == nil || byKind["playback"][6] != "viewer-session" || byKind["playback"][10] != uint64(20) {
		t.Fatalf("playback reconciliation missing or malformed: %#v", batch.rows)
	}
	if byKind["restream"][12] != restreamVersionMS || byKind["playback"][12] != playbackVersionMS {
		t.Fatalf("delivery rows must carry their source versions %d/%d: %#v", restreamVersionMS, playbackVersionMS, batch.rows)
	}
}

func TestDeliveryUsageTombstonesRetractMovedWindowsAndDimensions(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	currentWindow := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC).UnixMilli()
	staleWindow := time.Date(2026, 6, 3, 12, 5, 0, 0, time.UTC).UnixMilli()
	conn.addQueryRow("periscope.delivery_usage_5m", ledgerTestTenantID, "edge-a", "restream", "delivery-a", "delivery-a", currentWindow, "cluster-new", ledgerTestStreamID, "youtube", uint32(60), uint64(0), uint64(200))
	conn.addQueryRow("periscope.delivery_usage_5m", ledgerTestTenantID, "edge-a", "restream", "delivery-a", "delivery-a", staleWindow, "cluster-old", ledgerTestStreamID, "youtube", uint32(60), uint64(0), uint64(300))
	conn.addQueryRow("periscope.delivery_usage_5m", ledgerTestTenantID, "edge-a", "restream", "delivery-a", "delivery-a", staleWindow, "cluster-old", ledgerTestStreamID, "twitch", uint32(0), uint64(0), uint64(0))

	identity := deliveryUsageIdentity{tenantID: ledgerTestTenantID, nodeID: "edge-a", kind: "restream", deliveryID: "delivery-a", sourceEventID: "delivery-a"}
	tombstonesByIdentity, err := handler.deliveryUsageTombstonesForProjectionWindow(context.Background(), time.UnixMilli(currentWindow), time.UnixMilli(staleWindow+1), map[deliveryUsageIdentity]map[deliveryUsageWindowKey]struct{}{
		identity: {{windowStartMS: currentWindow, clusterID: "cluster-new", streamID: ledgerTestStreamID, platform: "youtube"}: {}},
	})
	if err != nil {
		t.Fatalf("deliveryUsageTombstones: %v", err)
	}
	tombstones := tombstonesByIdentity[identity]
	if len(tombstones) != 1 {
		t.Fatalf("expected one non-zero stale natural key, got %#v", tombstonesByIdentity)
	}
	got := tombstones[0]
	if got.windowStartMS != staleWindow || got.clusterID != "cluster-old" || got.platform != "youtube" {
		t.Fatalf("unexpected delivery tombstone: %#v", got)
	}
	if len(conn.queries) != 1 || !strings.Contains(conn.queries[0].query, "ledger.tenant_id IN (SELECT tenant_id FROM changed)") ||
		!strings.Contains(conn.queries[0].query, "ledger.delivery_id IN (SELECT delivery_id FROM changed)") ||
		strings.Contains(conn.queries[0].query, "ledger.window_start >=") {
		t.Fatalf("delivery tombstone lookup must cover every window of a changed delivery, pruned by tenant and delivery_id: %#v", conn.queries)
	}
}

// TestRebuildStorageGBSeconds5mIntegratesClosedWindow verifies the GB-seconds
// integration: bytes held constant over an interval are integrated into the
// 5-minute windows the interval spans, and only a window proven closed (a later
// snapshot at-or-after its end) is emitted.
func TestRebuildStorageGBSeconds5mIntegratesClosedWindow(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	w := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	const oneGiB = uint64(1024 * 1024 * 1024)

	// storage_snapshots scan order: tenant, cluster, scope, provider_tenant,
	// provider_cluster, backend, ts_ms, ingested_at_ms, total_bytes, file_count.
	// Snapshot at the window start holds 1 GiB; the next at the window end both
	// integrates the held value across the full 5 minutes and closes the window.
	conn.addQueryRow("periscope.storage_snapshots",
		ledgerTestTenantID, "c1", "origin", ledgerTestTenantID, "c1", "s3",
		w.UnixMilli(), w.UnixMilli(), oneGiB, uint32(4))
	conn.addQueryRow("periscope.storage_snapshots",
		ledgerTestTenantID, "c1", "origin", ledgerTestTenantID, "c1", "s3",
		w.Add(5*time.Minute).UnixMilli(), w.Add(5*time.Minute).UnixMilli(), 2*oneGiB, uint32(5))

	if err := handler.rebuildStorageGBSeconds5m(context.Background(), w, w.Add(5*time.Minute)); err != nil {
		t.Fatalf("rebuildStorageGBSeconds5m: %v", err)
	}

	batch := conn.batches["periscope.storage_gb_seconds_5m"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected exactly one closed window emitted, got %#v", batch)
	}
	row := batch.rows[0]
	if row[0].(time.Time).UnixMilli() != w.UnixMilli() {
		t.Fatalf("window_start=%v, want %v", row[0], w)
	}
	// 1 GiB held for 300 s = 300 GB-seconds.
	if gbs := row[7].(float64); gbs != 300.0 {
		t.Fatalf("gb_seconds=%v, want 300", gbs)
	}
	// file_count is the value in force during the integrated interval (4).
	if fc := row[8].(uint64); fc != 4 {
		t.Fatalf("file_count=%d, want 4", fc)
	}
}

// TestStorageProjectionDiverged covers the three branches of the divergence
// guard: no prior projection (no-op), an equal prior (no-op), and a differing
// prior (records a projection_divergences row).
func TestStorageProjectionDiverged(t *testing.T) {
	const (
		tenant, cluster, scope = "t1", "c1", "origin"
		pTenant, pCluster      = "t1", "c1"
		backend                = "s3"
	)
	w := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	call := func(conn *fakeClickhouseConn, gbSeconds float64, fileCount uint64) error {
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		return h.storageProjectionDiverged(context.Background(), w.UnixMilli(),
			w, tenant, cluster, scope, pTenant, pCluster, backend, gbSeconds, fileCount)
	}

	t.Run("no prior is noop", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		if err := call(conn, 300.0, 4); err != nil {
			t.Fatalf("storageProjectionDiverged: %v", err)
		}
		if conn.batches["periscope.projection_divergences"] != nil {
			t.Fatal("no prior projection must not record a divergence")
		}
	})

	t.Run("equal prior is noop", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		// divergence lookup scans (gb_seconds float64, file_count uint64).
		conn.addQueryRow("periscope.storage_gb_seconds_5m", float64(300.0), uint64(4), int64(1000))
		if err := call(conn, 300.0, 4); err != nil {
			t.Fatalf("storageProjectionDiverged: %v", err)
		}
		if conn.batches["periscope.projection_divergences"] != nil {
			t.Fatal("an unchanged prior must not record a divergence")
		}
	})

	t.Run("differing prior records divergence", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		conn.addQueryRow("periscope.storage_gb_seconds_5m", float64(250.0), uint64(4), int64(1000))
		if err := call(conn, 300.0, 4); err != nil {
			t.Fatalf("storageProjectionDiverged: %v", err)
		}
		batch := conn.batches["periscope.projection_divergences"]
		if batch == nil || len(batch.rows) != 1 {
			t.Fatalf("differing prior must record one divergence, got %#v", batch)
		}
		if batch.rows[0][1] != "storage_gb_seconds_5m" {
			t.Fatalf("divergence table_name=%v, want storage_gb_seconds_5m", batch.rows[0][1])
		}
	})
}

// TestRebuildProcessing5mPassesThroughAggregatedRow verifies the SELECT-to-
// INSERT column correspondence: the SQL does the grouping/sum, and the Go code
// must scan and re-append the identity columns and media_seconds in the same
// order. A drift between scan and append order would misfile billing identity.
func TestRebuildProcessing5mPassesThroughAggregatedRow(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	w := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	// processing_segments_final result scan order: window_start, tenant,
	// cluster, stream, process_type, output_codec, track_type, source_event_id,
	// media_seconds, source version.
	sourceVersionMS := w.Add(time.Minute).UnixMilli()
	conn.addQueryRow("periscope.processing_segments_final",
		w, ledgerTestTenantID, "c1", ledgerTestStreamID, "transcode", "h264", "video", "evt-1", float64(42.5), sourceVersionMS)

	if err := handler.rebuildProcessing5m(withLedgerLeaseAttempt(context.Background(), w), w, w.Add(5*time.Minute)); err != nil {
		t.Fatalf("rebuildProcessing5m: %v", err)
	}

	batch := conn.batches["periscope.processing_5m"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected one processing_5m row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[1] != uuid.MustParse(ledgerTestTenantID) || row[2] != "c1" || row[3] != uuid.MustParse(ledgerTestStreamID) {
		t.Fatalf("identity columns mismatch: %#v", row)
	}
	if row[4] != "transcode" || row[5] != "h264" || row[6] != "video" || row[7] != "evt-1" {
		t.Fatalf("classification columns mismatch: %#v", row)
	}
	if row[8].(float64) != 42.5 {
		t.Fatalf("media_seconds=%v, want 42.5", row[8])
	}
	if row[9] != sourceVersionMS {
		t.Fatalf("projection_version_ms=%v, want the source version %d", row[9], sourceVersionMS)
	}
}

// TestRebuildApiUsage5mInsertTargetsRollup pins the INSERT...SELECT contract.
// The aggregation is delegated to ClickHouse (uniqCombined states cannot be
// built in Go), so the unit test asserts the statement is issued against the
// expected source/target with the rollup grouping rather than the resulting
// rows (the fake cannot execute the SELECT).
func TestRebuildApiUsage5mInsertTargetsRollup(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	ws := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	if err := handler.rebuildApiUsage5m(context.Background(), ws, ws.Add(5*time.Minute)); err != nil {
		t.Fatalf("rebuildApiUsage5m: %v", err)
	}
	if len(conn.execs) != 1 {
		t.Fatalf("expected one INSERT...SELECT exec, got %d", len(conn.execs))
	}
	q := conn.execs[0].query
	for _, want := range []string{
		"INSERT INTO periscope.api_usage_5m",
		"FROM periscope.api_requests",
		"GROUP BY window_start, tenant_id, auth_type, operation_type, operation_name",
	} {
		if !strings.Contains(q, want) {
			t.Fatalf("api_usage_5m insert missing %q in:\n%s", want, q)
		}
	}
}

// TestLedgerRebuildCursor covers the cursor read/write that gates each
// rebuilder's replay span: a missing or non-positive cursor falls back to the
// default start; a stored positive cursor is returned; the writer records the
// processed-through watermark under the ledger name.
func TestLedgerRebuildCursor(t *testing.T) {
	defaultStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("missing cursor returns default", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		got, err := h.getLedgerRebuildCursor(context.Background(), "viewer_usage_5m", defaultStart)
		if err != nil {
			t.Fatalf("getLedgerRebuildCursor: %v", err)
		}
		if !got.Equal(defaultStart) {
			t.Fatalf("missing cursor = %v, want default %v", got, defaultStart)
		}
	})

	t.Run("non-positive cursor returns default", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		conn.addQueryRow("periscope.ledger_rebuild_cursors_v2", int64(0))
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		got, err := h.getLedgerRebuildCursor(context.Background(), "viewer_usage_5m", defaultStart)
		if err != nil {
			t.Fatalf("getLedgerRebuildCursor: %v", err)
		}
		if !got.Equal(defaultStart) {
			t.Fatalf("zero cursor = %v, want default %v", got, defaultStart)
		}
	})

	t.Run("stored cursor is returned", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		stored := time.Date(2026, 6, 3, 12, 5, 0, 0, time.UTC)
		conn.addQueryRow("periscope.ledger_rebuild_cursors_v2", stored.UnixMilli())
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		got, err := h.getLedgerRebuildCursor(context.Background(), "viewer_usage_5m", defaultStart)
		if err != nil {
			t.Fatalf("getLedgerRebuildCursor: %v", err)
		}
		if !got.Equal(stored) {
			t.Fatalf("stored cursor = %v, want %v", got, stored)
		}
	})

	t.Run("record writes watermark", func(t *testing.T) {
		conn := newFakeClickhouseConn()
		h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
		processed := time.Date(2026, 6, 3, 12, 5, 0, 0, time.UTC)
		if err := h.recordLedgerRebuildCursor(context.Background(), "viewer_usage_5m", processed); err != nil {
			t.Fatalf("recordLedgerRebuildCursor: %v", err)
		}
		batch := conn.batches["periscope.ledger_rebuild_cursors_v2"]
		if batch == nil || len(batch.rows) != 1 {
			t.Fatalf("expected one cursor row, got %#v", batch)
		}
		if batch.rows[0][0] != "viewer_usage_5m" || batch.rows[0][1].(int64) != processed.UnixMilli() || batch.rows[0][2].(int64) <= 0 || batch.rows[0][2].(int64) == processed.UnixMilli() {
			t.Fatalf("cursor row = %#v, want [viewer_usage_5m %d ...]", batch.rows[0], processed.UnixMilli())
		}
	})
}

func TestStreamRuntimeRebuilderResolvesZeroDurationFinalFromEventLog(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	start := time.Date(2026, 6, 5, 18, 56, 0, 0, time.UTC)
	end := start.Add(2 * time.Minute)

	conn.addQueryRow(
		"periscope.stream_sessions_final",
		tenantID,
		"edge-eu-1",
		"media-eu-1",
		streamID,
		"live+demo",
		"source-event-1",
		end.Add(time.Minute).UnixMilli(),
		end.UnixMilli(),
		end.UnixMilli(),
		int64(7),
	)
	conn.addQueryRow("periscope.stream_event_log", start.UnixMilli())

	if err := handler.rebuildStreamRuntime5m(withLedgerLeaseAttempt(context.Background(), end), end.Add(-5*time.Minute), end.Add(5*time.Minute)); err != nil {
		t.Fatalf("rebuildStreamRuntime5m: %v", err)
	}

	batch := conn.batches["periscope.stream_runtime_5m"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected one stream_runtime_5m row, got %#v", batch)
	}
	row := batch.rows[0]
	if row[2] != "media-eu-1" || row[3] != uuid.MustParse(streamID) {
		t.Fatalf("unexpected stream runtime identity row: %#v", row)
	}
	if got := row[4]; got != uint32(120) {
		t.Fatalf("active_seconds = %#v, want 120", got)
	}
	if got := row[7]; got != end.Add(time.Minute).UnixMilli() {
		t.Fatalf("projection_version_ms = %#v, want the final's source version %d", got, end.Add(time.Minute).UnixMilli())
	}
}

func TestStreamRuntimeRebuilderSkipsMissingStartAndContinues(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	end := time.Date(2026, 6, 5, 18, 58, 0, 0, time.UTC)
	validStart := end.Add(-2 * time.Minute)
	validStreamID := uuid.NewString()
	conn.addQueryRow(
		"periscope.stream_sessions_final",
		uuid.NewString(),
		"edge-eu-1",
		"media-eu-1",
		uuid.NewString(),
		"live+demo",
		"source-event-1",
		end.UnixMilli(),
		end.UnixMilli(),
		end.UnixMilli(),
		int64(7),
	)
	conn.addQueryRow(
		"periscope.stream_sessions_final",
		uuid.NewString(),
		"edge-eu-1",
		"media-eu-1",
		validStreamID,
		"live+valid",
		"source-event-valid",
		end.UnixMilli(),
		validStart.UnixMilli(),
		end.UnixMilli(),
		int64(3),
	)

	if err := handler.rebuildStreamRuntime5m(context.Background(), end.Add(-5*time.Minute), end.Add(5*time.Minute)); err != nil {
		t.Fatalf("rebuildStreamRuntime5m: %v", err)
	}
	batch := conn.batches["periscope.stream_runtime_5m"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected one stream_runtime_5m row for valid stream, got %#v", batch)
	}
	row := batch.rows[0]
	if row[3] != uuid.MustParse(validStreamID) {
		t.Fatalf("expected valid stream row, got %#v", row)
	}
}

func TestStreamRuntimeRebuilderEmitsLiveStateWindow(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	windowStart := time.Date(2026, 6, 5, 19, 0, 0, 0, time.UTC)
	windowEnd := windowStart.Add(5 * time.Minute)
	startedAt := windowStart.Add(-2 * time.Minute)

	conn.addQueryRow(
		"periscope.stream_state_current",
		tenantID,
		"edge-eu-1",
		"media-eu-1",
		streamID,
		"live+demo",
		startedAt,
		int64(5),
	)

	if err := handler.rebuildStreamRuntime5m(withLedgerLeaseAttempt(context.Background(), windowEnd), windowStart, windowEnd); err != nil {
		t.Fatalf("rebuildStreamRuntime5m: %v", err)
	}

	var liveSourceQuery string
	for _, q := range conn.queries {
		if q.table == "periscope.stream_state_current" {
			liveSourceQuery = q.query
			break
		}
	}
	if !strings.Contains(liveSourceQuery, "FROM periscope.stream_state_current AS s FINAL") {
		t.Fatalf("live source query must alias stream_state_current before FINAL; got:\n%s", liveSourceQuery)
	}
	if strings.Contains(liveSourceQuery, "stream_state_current FINAL AS") {
		t.Fatalf("live source query uses invalid ClickHouse FINAL alias order:\n%s", liveSourceQuery)
	}

	batch := conn.batches["periscope.stream_runtime_5m"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected one stream_runtime_5m row for live state, got %#v", batch)
	}
	row := batch.rows[0]
	if row[2] != "media-eu-1" || row[3] != uuid.MustParse(streamID) {
		t.Fatalf("unexpected stream runtime identity row: %#v", row)
	}
	if got := row[4]; got != uint32(300) {
		t.Fatalf("active_seconds = %#v, want 300", got)
	}
	wantKey := streamRuntimeSessionKey(tenantID, "edge-eu-1", streamID, startedAt.UnixMilli())
	if row[6] != wantKey {
		t.Fatalf("source_event_id = %#v, want %q", row[6], wantKey)
	}
	if row[7] != windowStart.UnixMilli()-1 {
		t.Fatalf("live projection_version_ms = %#v, want one below the chunk start %d", row[7], windowStart.UnixMilli()-1)
	}
}

func TestStreamRuntimeRebuilderKeysLiveSessionByTheFinalSessionStart(t *testing.T) {
	conn := newFakeClickhouseConn()
	handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

	tenantID := uuid.NewString()
	streamID := uuid.NewString()
	windowStart := time.Date(2026, 6, 5, 19, 0, 0, 0, time.UTC)
	windowEnd := windowStart.Add(5 * time.Minute)
	eventLogStart := windowStart.Add(-20 * time.Minute)
	mistReportedStart := eventLogStart.Add(time.Second)

	conn.addQueryRow("periscope.stream_state_current", tenantID, "edge-eu-1", "media-eu-1", streamID, "demo", mistReportedStart, int64(5))
	conn.addQueryRow("periscope.stream_event_log", eventLogStart.UnixMilli())

	if err := handler.rebuildStreamRuntime5m(context.Background(), windowStart, windowEnd); err != nil {
		t.Fatalf("rebuildStreamRuntime5m: %v", err)
	}
	batch := conn.batches["periscope.stream_runtime_5m"]
	if batch == nil || len(batch.rows) != 1 {
		t.Fatalf("expected one stream_runtime_5m row for live state, got %#v", batch)
	}
	wantKey := streamRuntimeSessionKey(tenantID, "edge-eu-1", streamID, eventLogStart.UnixMilli())
	if got := batch.rows[0][6]; got != wantKey {
		t.Fatalf("live source_event_id = %#v, want the final session key %q", got, wantKey)
	}
}

func TestStreamRuntimeRebuilderSkipsArtifactRuntimeWithoutStart(t *testing.T) {
	for _, streamName := range []string{"vod+artifact", "dvr+artifact", "processing+artifact"} {
		t.Run(streamName, func(t *testing.T) {
			conn := newFakeClickhouseConn()
			handler := NewAnalyticsHandler(conn, logging.NewLogger(), nil)

			end := time.Date(2026, 6, 5, 18, 58, 0, 0, time.UTC)
			conn.addQueryRow(
				"periscope.stream_sessions_final",
				uuid.NewString(),
				"edge-eu-1",
				"media-eu-1",
				uuid.NewString(),
				streamName,
				"source-event-1",
				end.UnixMilli(),
				end.UnixMilli(),
				end.UnixMilli(),
				int64(0),
			)

			if err := handler.rebuildStreamRuntime5m(context.Background(), end.Add(-5*time.Minute), end.Add(5*time.Minute)); err != nil {
				t.Fatalf("artifact runtime should be skipped without failing rebuild: %v", err)
			}
			if batch := conn.batches["periscope.stream_runtime_5m"]; batch != nil && len(batch.rows) > 0 {
				t.Fatalf("unexpected stream_runtime_5m rows for artifact runtime: %#v", batch.rows)
			}
		})
	}
}

// The cursor is shared in ClickHouse; a replica that does not hold the rebuild
// lease still reads it each pass and exports its true age.
func TestNonLeaderReportsSharedLedgerCursorAge(t *testing.T) {
	now := time.Date(2026, 12, 13, 20, 45, 0, 0, time.UTC)
	conn := newFakeClickhouseConn()
	conn.addQueryRow("periscope.ledger_rebuild_cursors_v2", now.Add(-4273*time.Second).UnixMilli())
	lag := NewLedgerCursorLag()
	lag.now = func() time.Time { return now }
	h := NewAnalyticsHandler(conn, logging.NewLogger(), &PeriscopeMetrics{LedgerCursorLag: lag})
	ctx, cancel := context.WithCancel(context.Background())
	NewLedgerScheduler(h, &scriptedLedgerLease{results: []bool{false}, cancel: cancel}).
		runLoop(ctx, "delivery_usage_5m", func(context.Context, time.Time, time.Time) error { return nil })
	if got := testutil.ToFloat64(lag); got != 4273 {
		t.Fatalf("non-leader cursor lag=%.0fs, want the shared cursor's 4273s age", got)
	}
	now = now.Add(5 * time.Minute)
	if got := testutil.ToFloat64(lag); got != 4573 {
		t.Fatalf("non-leader cursor lag five minutes after its read=%.0fs, want 4573s", got)
	}
}

// A leader stuck in a rebuild chunk stops reading the cursor. Its exported age
// must keep growing with the stall, or the youngest age across replicas would
// hide a cursor that no longer advances.
func TestLedgerCursorLagKeepsAgingWhileLeaderChunkHangs(t *testing.T) {
	now := time.Date(2026, 12, 13, 19, 45, 0, 0, time.UTC)
	conn := newFakeClickhouseConn()
	conn.addQueryRow("periscope.ledger_rebuild_cursors_v2", now.Add(-672*time.Second).UnixMilli())
	lag := NewLedgerCursorLag()
	lag.now = func() time.Time { return now }
	h := NewAnalyticsHandler(conn, logging.NewLogger(), &PeriscopeMetrics{LedgerCursorLag: lag})
	ctx, cancel := context.WithCancel(context.Background())
	var during float64
	NewLedgerScheduler(h, &scriptedLedgerLease{results: []bool{true}}).
		runLoop(ctx, "delivery_usage_5m", func(context.Context, time.Time, time.Time) error {
			now = now.Add(time.Hour)
			during = testutil.ToFloat64(lag)
			cancel()
			return context.Canceled
		})
	if during != 672+3600 {
		t.Fatalf("leader cursor lag one hour into a hung chunk=%.0fs, want %ds", during, 672+3600)
	}
}

// A replica whose pass failed after overrunning the rebuild interval must not
// take the lease again before its peers' next attempts: a pending tick would
// otherwise re-run it at once, and a replica that keeps failing would hold the
// lease indefinitely.
func TestFailedLedgerPassYieldsLeaseForAFullInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lease := &scriptedLedgerLease{results: []bool{true, true}}
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(newFakeClickhouseConn(), logging.NewLogger(), nil), lease)
	scheduler.interval = 40 * time.Millisecond
	runs := 0
	scheduler.runLoop(ctx, "delivery_usage_5m", func(context.Context, time.Time, time.Time) error {
		runs++
		if runs == 1 {
			time.Sleep(3 * scheduler.interval)
			return fmt.Errorf("clickhouse unreachable")
		}
		cancel()
		return nil
	})
	if len(lease.acquiredAt) != 2 || len(lease.releasedAt) < 1 {
		t.Fatalf("acquisitions=%d releases=%d, want a second attempt after the failed pass", len(lease.acquiredAt), len(lease.releasedAt))
	}
	if gap := lease.acquiredAt[1].Sub(lease.releasedAt[0]); gap < scheduler.interval*3/4 {
		t.Fatalf("lease re-acquired %s after the failed pass released it, want about one %s interval", gap, scheduler.interval)
	}
}

type recordedJobs struct {
	held       []string
	progressed []string
}

func (r *recordedJobs) Held(_ context.Context, job, holder string) error {
	r.held = append(r.held, job+"@"+holder)
	return nil
}

func (r *recordedJobs) Progressed(_ context.Context, job, holder string) error {
	r.progressed = append(r.progressed, job+"@"+holder)
	return nil
}

// A replica that wins a ledger lease records that it holds it and, once its
// chunk is checkpointed, that the ledger progressed, so every replica can
// export who leads the ledger and when it last advanced even when the leader
// cannot be scraped. A failed chunk records the hold but no progress.
func TestLedgerRunLoopRecordsTheHolderAndItsProgress(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lease := &scriptedLedgerLease{results: []bool{true, true}, cancel: cancel}
	conn := newFakeClickhouseConn()
	recorded := &recordedJobs{}
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(conn, logging.NewLogger(), nil), lease)
	scheduler.ReportElectedJobs(electedjob.NewReporter(recorded, "replica-a", nil))
	runs := 0
	scheduler.runLoop(ctx, "delivery_usage_5m", func(context.Context, time.Time, time.Time) error {
		runs++
		if runs == 2 {
			cancel()
			return errors.New("clickhouse unavailable")
		}
		return nil
	})
	want := "ledger:delivery_usage_5m@replica-a"
	if len(recorded.held) != 2 || recorded.held[0] != want {
		t.Fatalf("held records = %v, want two for %s", recorded.held, want)
	}
	if len(recorded.progressed) != 1 || recorded.progressed[0] != want {
		t.Fatalf("progress records = %v, want one for the checkpointed chunk", recorded.progressed)
	}
}

// Replicas take a ledger's lease in turn, and a replica whose pass follows the
// one that advanced the ledger in the same interval finds nothing to rebuild.
// That pass must leave the record alone: overwriting it would name the idle
// replica as the ledger's holder seconds after the working one checkpointed,
// at the same point of every interval, so the replica doing the work, cut off
// from monitoring or not, would never be exported as the holder.
func TestCaughtUpLedgerPassLeavesTheElectedJobRecord(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	lease := &scriptedLedgerLease{results: []bool{true}, cancel: cancel}
	conn := newFakeClickhouseConn()
	conn.addQueryRow("periscope.ledger_rebuild_cursors_v2", time.Now().UnixMilli())
	recorded := &recordedJobs{}
	scheduler := NewLedgerScheduler(NewAnalyticsHandler(conn, logging.NewLogger(), nil), lease)
	scheduler.interval = 10 * time.Millisecond
	scheduler.ReportElectedJobs(electedjob.NewReporter(recorded, "replica-b", nil))
	runs := 0
	scheduler.runLoop(ctx, "storage_gb_seconds_5m", func(context.Context, time.Time, time.Time) error {
		runs++
		return nil
	})
	if lease.calls < 1 || runs != 0 {
		t.Fatalf("lease attempts=%d rebuild runs=%d, want a leased pass that finds the ledger caught up", lease.calls, runs)
	}
	if len(recorded.held) != 0 || len(recorded.progressed) != 0 {
		t.Fatalf("caught-up pass recorded held=%v progressed=%v, want no record", recorded.held, recorded.progressed)
	}
}
