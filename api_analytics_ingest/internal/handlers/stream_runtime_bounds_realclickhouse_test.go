//go:build schema_verify

package handlers

import (
	"math"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/google/uuid"
)

// insertFinal writes a final as if projected at versionMS.
func (f *streamRuntimeFixture) insertFinal(endEventID, cluster, ingest string, startMS, endMS, versionMS int64) {
	f.t.Helper()
	if err := f.conn.Exec(f.ctx, `INSERT INTO periscope.stream_sessions_final
		(tenant_id, node_id, stream_id, source_event_id, cluster_id, stream_name,
		 source_started_at_ms, source_ended_at_ms, edge_received_at_ms, projection_version_ms, closed_reason, ingest_session_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 'final', ?)`,
		uuid.MustParse(f.tenantID), f.node, uuid.MustParse(f.streamID), endEventID, cluster, "live+"+f.internal,
		startMS, endMS, versionMS, ingest); err != nil {
		f.t.Fatal(err)
	}
}

func (f *streamRuntimeFixture) insertLedger(cluster, key string, windowMS int64, seconds uint32, versionMS int64) {
	f.t.Helper()
	if err := f.conn.Exec(f.ctx, `INSERT INTO periscope.stream_runtime_5m
		(window_start, tenant_id, cluster_id, stream_id, source_event_id, active_seconds, peak_viewers, projection_version_ms)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?)`,
		time.UnixMilli(windowMS).UTC(), uuid.MustParse(f.tenantID), cluster, uuid.MustParse(f.streamID), key, seconds, versionMS); err != nil {
		f.t.Fatal(err)
	}
}

func (f *streamRuntimeFixture) tenantStream() tenantStream {
	return tenantStream{f.tenantID, f.streamID}
}

// Every bounded read holds the row at its limit and not the one before it.
func TestStreamRuntimeReadLimits_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-limits")
	const beforeMS = int64(1)
	start := f.startedAt
	read := streamReadBatches(map[tenantStream]int64{f.tenantStream(): start.UnixMilli()}, time.Now())[0]
	if want := start.Add(-streamClockSkew - LedgerRebuildChunkSpan).UnixMilli(); read.fromMS != want {
		t.Fatalf("read starts at %d, want %d", read.fromMS, want)
	}
	upper := start.UnixMilli()

	f.insertFinal("at the limit", f.cluster, "", 1000, 2000, read.fromMS)
	f.insertFinal("before the limit", f.cluster, "", 1000, 2000, read.fromMS-beforeMS)
	f.insertFinal("before the upper limit", f.cluster, "", 1000, 2000, upper-beforeMS)
	f.insertFinal("at the upper limit", f.cluster, "", 1000, 2000, upper)
	finals, err := f.h.streamRuntimeFinals(f.ctx, read, upper)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, final := range finals[f.tenantStream()] {
		got[final.endEventID] = true
	}
	if len(got) != 2 || !got["at the limit"] || !got["before the upper limit"] {
		t.Errorf("finals read = %v, want those at the limit and before the upper limit", got)
	}

	f.insertLedger(f.cluster, "at the limit", 0, 1, read.fromMS)
	f.insertLedger(f.cluster, "before the limit", 0, 1, read.fromMS-beforeMS)
	// The newest version decides a cell whichever side the older one is on.
	f.insertLedger(f.cluster, "zeroed after the limit", 0, 9, read.fromMS-beforeMS)
	f.insertLedger(f.cluster, "zeroed after the limit", 0, 0, read.fromMS)
	cells, err := f.h.streamRuntimeLedgerCells(f.ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if got := cells[f.tenantStream()]; len(got) != 1 || got[0].key != "at the limit" {
		t.Errorf("ledger cells read = %v, want the one at the limit", got)
	}

	fromSecond := time.UnixMilli(read.fromMS).UTC()
	atLimit, before := uuid.NewString(), uuid.NewString()
	for id, at := range map[string]time.Time{atLimit: fromSecond, before: fromSecond.Add(-time.Second)} {
		if err := f.conn.Exec(f.ctx, `INSERT INTO periscope.stream_event_log
			(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, event_data)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'stream_end', '{}')`,
			uuid.MustParse(id), at, uuid.MustParse(f.tenantID), uuid.MustParse(f.streamID), f.internal, f.node, f.cluster); err != nil {
			t.Fatal(err)
		}
	}
	var ends []string
	if err := f.h.eachStreamEndEvent(f.ctx, read, func(_ tenantStream, id string) { ends = append(ends, id) }); err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 || ends[0] != atLimit {
		t.Errorf("end events read = %v, want %s", ends, atLimit)
	}

	if finals, err := f.h.streamRuntimeFinals(f.ctx, streamReadBatch{streams: read.streams}, math.MaxInt64); err != nil || len(finals[f.tenantStream()]) != 4 {
		t.Errorf("an unbounded read returns %d finals (%v), want all 4", len(finals[f.tenantStream()]), err)
	}
}

// A chunk holds a version of every session it changes, so a session's current
// final is never older than the chunk. The final at the chunk's start counts,
// one before it belongs to the previous chunk, and a newer one past the
// chunk's end decides.
func TestStreamRuntimeChunkReadsTheCurrentFinal_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-chunk")
	chunk := base.startedAt.Add(20 * time.Minute)
	for _, tc := range []struct {
		name     string
		versions map[time.Duration]int64 // offset from the chunk start -> runtime in seconds
		want     uint64
	}{
		{"at the chunk start", map[time.Duration]int64{0: 60}, 60},
		{"before the chunk start", map[time.Duration]int64{-time.Millisecond: 60}, 0},
		{"newer in the chunk", map[time.Duration]int64{-time.Millisecond: 60, 0: 90}, 90},
		{"newer past the chunk", map[time.Duration]int64{0: 60, 6 * time.Minute: 120}, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "chunk-"+uuid.NewString()[:8])
			sessionID := uuid.NewString()
			for offset, seconds := range tc.versions {
				f.insertFinal(ingestsession.EndEventID(sessionID), f.cluster, sessionID,
					f.startedAt.UnixMilli(), f.startedAt.UnixMilli()+seconds*1000, chunk.Add(offset).UnixMilli())
			}
			if err := f.h.rebuildStreamRuntime5m(f.ctx, chunk, chunk.Add(5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			f.requireLedger(tc.want, f.cluster)
		})
	}
}

// An earlier final can be as old as the limit for its session: here it was
// projected 25 hours before the session's start. Its cells are zeroed.
func TestStreamRuntimeRetractsFromTheOldestPossibleFinal_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-oldest")
	sessionID := uuid.NewString()
	endID := ingestsession.EndEventID(sessionID)
	oldest := f.startedAt.Add(-streamReadMargin)
	oldStart := oldest.Add(-10 * time.Minute)
	f.insertFinal(endID, "platform-a", "", oldStart.UnixMilli(), oldest.UnixMilli(), oldest.UnixMilli())
	if err := f.h.rebuildStreamRuntime5m(withLedgerLeaseAttempt(f.ctx, oldest), oldest, oldest.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.requireLedger(600, "platform-a")

	corrected := f.startedAt.Add(20 * time.Minute)
	f.insertFinal(endID, f.cluster, sessionID, f.startedAt.UnixMilli(), f.startedAt.UnixMilli()+143_000, corrected.UnixMilli())
	if err := f.h.rebuildStreamRuntime5m(withLedgerLeaseAttempt(f.ctx, corrected), corrected, corrected.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.requireLedger(143, f.cluster)
}

// Two ends can share one ingest session and so one key. A catch-up ledgers the
// first at a version floor far newer than its final, inside the second one's
// read, while that final is outside it. Its rows are kept: before a cell is
// zeroed, the finals that could cover it are read.
func TestStreamRuntimeKeepsRowsOfOlderFinalSharingTheKey_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-shared-key")
	sessionID := uuid.NewString()
	firstStart := f.startedAt.Add(-4 * 24 * time.Hour)
	firstProjected := firstStart.Add(10 * time.Minute)
	f.insertFinal(uuid.NewString(), f.cluster, sessionID, firstStart.UnixMilli(), firstStart.UnixMilli()+120_000, firstProjected.UnixMilli())
	if err := f.h.rebuildStreamRuntime5m(withLedgerLeaseAttempt(f.ctx, time.Now()), firstProjected, firstProjected.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.requireLedger(120, f.cluster)

	second := f.startedAt.Add(20 * time.Minute)
	f.insertFinal(ingestsession.EndEventID(sessionID), f.cluster, sessionID, f.startedAt.UnixMilli(), f.startedAt.UnixMilli()+180_000, second.UnixMilli())
	if err := f.h.rebuildStreamRuntime5m(withLedgerLeaseAttempt(f.ctx, time.Now()), second, second.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.requireLedger(120+180, f.cluster)
}

// A session that ended is found from its end event or its final alone, both
// at their oldest possible time for its recorded start and not before it.
func TestEndedLiveSessionLimits_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-ended")
	started := base.startedAt
	limit := started.Add(-streamReadMargin)
	for _, tc := range []struct {
		name  string
		event bool
		at    time.Time
		want  bool
	}{
		{"end event at the limit", true, limit, true},
		{"end event before the limit", true, limit.Add(-time.Second), false},
		{"final at the limit", false, limit, true},
		{"final before the limit", false, limit.Add(-time.Millisecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "ended-"+uuid.NewString()[:8])
			sessionID := uuid.NewString()
			endID := ingestsession.EndEventID(sessionID)
			if tc.event {
				if err := f.conn.Exec(f.ctx, `INSERT INTO periscope.stream_event_log
					(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, event_data)
					VALUES (?, ?, ?, ?, ?, ?, ?, 'stream_end', '{}')`,
					uuid.MustParse(endID), tc.at, uuid.MustParse(f.tenantID), uuid.MustParse(f.streamID), f.internal, f.node, f.cluster); err != nil {
					t.Fatal(err)
				}
			} else {
				f.insertFinal(endID, f.cluster, sessionID, started.UnixMilli(), started.UnixMilli()+1000, tc.at.UnixMilli())
			}
			session := liveStreamSession{
				tenantID: f.tenantID, streamID: f.streamID, nodeID: f.node, ingestSessionID: sessionID, startedAtMS: started.UnixMilli(),
			}
			ended, err := f.h.endedLiveSessions(f.ctx, []liveStreamSession{session})
			if err != nil {
				t.Fatal(err)
			}
			if _, got := ended[session]; got != tc.want {
				t.Errorf("session ended = %v, want %v", got, tc.want)
			}
		})
	}
}
