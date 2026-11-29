//go:build schema_verify

package handlers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"frameworks/api_analytics_ingest/internal/database/periscopeingestdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// runtimeEnd is one STREAM_END delivery of a session, at an offset from its start.
type runtimeEnd struct {
	after    time.Duration
	cluster  string
	inferred bool
	viewers  int64
}

// stream returns a fixture for another stream on the same ClickHouse.
func (f *streamRuntimeFixture) stream(t *testing.T, name string) *streamRuntimeFixture {
	next := *f
	next.t, next.internal = t, name
	next.tenantID, next.streamID = uuid.NewString(), uuid.NewString()
	return &next
}

func (f *streamRuntimeFixture) end(start time.Time, endID string, end runtimeEnd) {
	f.t.Helper()
	at := start.Add(end.after)
	payload := &ipcpb.StreamEndTrigger{
		StreamName: "live+" + f.internal, TriggerUnixMillis: at.UnixMilli(), Inferred: end.inferred,
	}
	if !end.inferred {
		payload.TotalViewers = proto.Int64(end.viewers)
	}
	deliverStreamEnds(f.t, f.conn, f.h, false, streamEndProducer{decklogAt: at, trigger: &ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: f.node, Timestamp: at.Unix(), RequestId: endID, EventId: endID,
		TenantId: proto.String(f.tenantID), StreamId: proto.String(f.streamID), ClusterId: proto.String(end.cluster),
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: payload},
	}})
}

// rebuildProjectedSince ledgers the finals projected since from, in a chunk of their own.
func (f *streamRuntimeFixture) rebuildProjectedSince(from time.Time) {
	f.t.Helper()
	time.Sleep(2 * time.Millisecond)
	if err := f.h.rebuildStreamRuntime5m(f.ctx, from, time.Now().UTC()); err != nil {
		f.t.Fatalf("runtime rebuild: %v", err)
	}
}

type runtimeFinal struct {
	startMS, endMS  int64
	cluster, ingest string
}

func (f *streamRuntimeFixture) final(endID string) runtimeFinal {
	f.t.Helper()
	var out runtimeFinal
	if err := f.conn.QueryRow(f.ctx, `SELECT argMax(source_started_at_ms, projection_version_ms),
			argMax(source_ended_at_ms, projection_version_ms), argMax(cluster_id, projection_version_ms),
			argMax(ingest_session_id, projection_version_ms)
		FROM periscope.stream_sessions_final WHERE tenant_id = ? AND stream_id = ? AND source_event_id = ?`,
		f.tenantID, f.streamID, endID).Scan(&out.startMS, &out.endMS, &out.cluster, &out.ingest); err != nil {
		f.t.Fatalf("read final session: %v", err)
	}
	return out
}

// requireLedger checks the ledger holds wantSeconds for the stream, all of it in wantCluster.
func (f *streamRuntimeFixture) requireLedger(wantSeconds uint64, wantCluster string) {
	f.t.Helper()
	var seconds, elsewhere, keys uint64
	if err := f.conn.QueryRow(f.ctx, `SELECT sum(active_seconds), sumIf(active_seconds, cluster_id != ?),
			uniqExactIf(source_event_id, active_seconds > 0)
		FROM periscope.stream_runtime_5m_v WHERE tenant_id = ? AND stream_id = ?`,
		wantCluster, f.tenantID, f.streamID).Scan(&seconds, &elsewhere, &keys); err != nil {
		f.t.Fatalf("read stream runtime: %v", err)
	}
	if seconds != wantSeconds || elsewhere != 0 {
		f.t.Errorf("stream_runtime_5m_v holds %ds under %d session key(s), %ds of it outside %s; want %ds in %s",
			seconds, keys, elsewhere, wantCluster, wantSeconds, wantCluster)
	}
}

// requireBilled checks that the session's first billed value plus the
// corrections its divergences emit equals its final value, per cluster.
func (f *streamRuntimeFixture) requireBilled(endID, wantCluster string, wantSeconds float64) {
	f.t.Helper()
	billed := map[string]float64{}
	var cluster string
	var startMS, endMS int64
	if err := f.conn.QueryRow(f.ctx, `SELECT argMin(cluster_id, projection_version_ms),
			argMin(source_started_at_ms, projection_version_ms), argMin(source_ended_at_ms, projection_version_ms)
		FROM periscope.stream_sessions_final WHERE tenant_id = ? AND stream_id = ? AND source_event_id = ?`,
		f.tenantID, f.streamID, endID).Scan(&cluster, &startMS, &endMS); err != nil {
		f.t.Fatal(err)
	}
	billed[cluster] = float64(endMS-startMS) / 1000
	rows, err := f.conn.Query(f.ctx, `SELECT field, JSONExtractString(natural_key_json, 'cluster_id'), prior_value_json, new_value_json
		FROM periscope.projection_divergences
		WHERE table_name = 'stream_sessions_final' AND source_event_id = ?
		  AND JSONExtractString(natural_key_json, 'tenant_id') = ?`, endID, f.tenantID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var field, keyCluster, prior, next string
		if err := rows.Scan(&field, &keyCluster, &prior, &next); err != nil {
			f.t.Fatal(err)
		}
		if field == "runtime_seconds" {
			var before, after float64
			if json.Unmarshal([]byte(prior), &before) != nil || json.Unmarshal([]byte(next), &after) != nil {
				f.t.Fatalf("decode divergence %s -> %s", prior, next)
			}
			billed[keyCluster] += after - before
			continue
		}
		var before, after struct {
			ClusterID string  `json:"cluster_id"`
			Seconds   float64 `json:"runtime_seconds"`
		}
		if json.Unmarshal([]byte(prior), &before) != nil || json.Unmarshal([]byte(next), &after) != nil {
			f.t.Fatalf("decode divergence %s -> %s", prior, next)
		}
		billed[before.ClusterID] -= before.Seconds
		billed[after.ClusterID] += after.Seconds
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	for cluster, seconds := range billed {
		want := 0.0
		if cluster == wantCluster {
			want = wantSeconds
		}
		if seconds != want {
			f.t.Errorf("billed runtime of %s after corrections = %gs, want %gs", cluster, seconds, want)
		}
	}
}

// One session's end reaches Periscope more than once: Foghorn's inferred end
// and Mist's STREAM_END name one session under one id, with different end
// times and, from a Foghorn that stamps its own cluster on the inferred end,
// different clusters. Whatever the order, the session keeps its start and
// ingest session, Mist's end decides its cluster and end time over any
// inferred one, the later of two ends of one kind decides between them, and
// the ledger and the billed runtime hold the session once.
func TestStreamRuntimeRepeatedEndsConverge_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-ends")
	const node, platform = "media-a", "platform-a"
	inferred := func(after int, cluster string) runtimeEnd {
		return runtimeEnd{after: time.Duration(after) * time.Second, cluster: cluster, inferred: true}
	}
	mistEnd := func(after int, cluster string) runtimeEnd {
		return runtimeEnd{after: time.Duration(after) * time.Second, cluster: cluster, viewers: 3}
	}
	for _, tc := range []struct {
		name        string
		ends        []runtimeEnd
		lateReport  bool
		wantSeconds uint64
		wantCluster string
	}{
		{name: "inferred then Mist", ends: []runtimeEnd{inferred(110, node), mistEnd(143, node)}, wantSeconds: 143, wantCluster: node},
		{name: "inferred then Mist around a late report", ends: []runtimeEnd{inferred(110, node), mistEnd(143, node)}, lateReport: true, wantSeconds: 143, wantCluster: node},
		{name: "inferred in another cluster then Mist", ends: []runtimeEnd{inferred(110, platform), mistEnd(143, node)}, wantSeconds: 143, wantCluster: node},
		{name: "inferred then Mist in another cluster", ends: []runtimeEnd{inferred(110, node), mistEnd(143, platform)}, wantSeconds: 143, wantCluster: platform},
		{name: "inferred in another cluster then Mist around a late report", ends: []runtimeEnd{inferred(110, platform), mistEnd(143, node)}, lateReport: true, wantSeconds: 143, wantCluster: node},
		{name: "Mist then inferred in another cluster", ends: []runtimeEnd{mistEnd(143, node), inferred(110, platform)}, wantSeconds: 143, wantCluster: node},
		{name: "Mist between two inferred", ends: []runtimeEnd{inferred(110, platform), mistEnd(143, node), inferred(151, platform)}, wantSeconds: 143, wantCluster: node},
		{name: "two inferred, later last", ends: []runtimeEnd{inferred(110, node), inferred(151, node)}, wantSeconds: 151, wantCluster: node},
		{name: "two inferred, later first", ends: []runtimeEnd{inferred(151, node), inferred(110, node)}, wantSeconds: 151, wantCluster: node},
		{name: "two Mist ends, later last", ends: []runtimeEnd{mistEnd(5, node), mistEnd(143, node)}, wantSeconds: 143, wantCluster: node},
		{name: "two Mist ends, later first", ends: []runtimeEnd{mistEnd(143, node), mistEnd(5, node)}, wantSeconds: 143, wantCluster: node},
		{name: "Mist redelivered", ends: []runtimeEnd{mistEnd(143, node), mistEnd(143, node)}, wantSeconds: 143, wantCluster: node},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "ends-"+uuid.NewString()[:8])
			sessionID := uuid.NewString()
			endID := ingestsession.EndEventID(sessionID)
			start := f.startedAt.Add(168 * time.Second)
			f.streamStart(start, sessionID)
			f.lifecycle(start.Add(time.Second), sessionID)
			for i, end := range tc.ends {
				projectedFrom := time.Now().UTC()
				f.end(start, endID, end)
				if i == 0 && tc.lateReport {
					f.lifecycleAt(start.Add(end.after+time.Second), start.Add(time.Second), sessionID)
				}
				f.rebuildProjectedSince(projectedFrom)
			}
			want := runtimeFinal{
				startMS: start.UnixMilli(), endMS: start.Add(time.Duration(tc.wantSeconds) * time.Second).UnixMilli(),
				cluster: tc.wantCluster, ingest: sessionID,
			}
			if got := f.final(endID); got != want {
				t.Errorf("final session = %+v, want %+v", got, want)
			}
			f.requireLedger(tc.wantSeconds, tc.wantCluster)
			f.requireBilled(endID, tc.wantCluster, float64(tc.wantSeconds))
		})
	}
}

// A session's start never reaches back past the previous session on the node,
// even when the previous session's end was recorded under another cluster, and
// never begins at a report of the previous session that arrived after its end.
func TestStreamRuntimeNextSessionStartsAfterThePrevious_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-next")
	for _, tc := range []struct {
		name, previousCluster string
		lateReport            bool
	}{
		{name: "previous end in another cluster", previousCluster: "platform-a"},
		{name: "late report of the previous session", previousCluster: "media-a", lateReport: true},
		{name: "both", previousCluster: "platform-a", lateReport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "next-"+uuid.NewString()[:8])
			first, second := uuid.NewString(), uuid.NewString()
			firstStart := f.startedAt
			secondStart := firstStart.Add(10 * time.Minute)
			projectedFrom := time.Now().UTC()
			f.streamStart(firstStart, first)
			f.lifecycle(firstStart.Add(time.Second), first)
			f.end(firstStart, ingestsession.EndEventID(first), runtimeEnd{after: 2 * time.Minute, cluster: tc.previousCluster, inferred: true})
			if tc.lateReport {
				for _, late := range []time.Duration{121 * time.Second, 123 * time.Second, 125 * time.Second} {
					f.lifecycleAt(firstStart.Add(late), firstStart.Add(time.Second), first)
				}
			}
			f.streamStart(secondStart, second)
			f.lifecycle(secondStart.Add(time.Second), second)
			f.end(secondStart, ingestsession.EndEventID(second), runtimeEnd{after: 3 * time.Minute, cluster: f.cluster})
			f.rebuildProjectedSince(projectedFrom)

			if got := f.final(ingestsession.EndEventID(second)); got.startMS != secondStart.UnixMilli() || got.ingest != second {
				t.Errorf("second session start = %d under %q, want %d under %q", got.startMS, got.ingest, secondStart.UnixMilli(), second)
			}
			var seconds uint64
			if err := f.conn.QueryRow(f.ctx, `SELECT sum(active_seconds) FROM periscope.stream_runtime_5m_v
				WHERE tenant_id = ? AND stream_id = ?`, f.tenantID, f.streamID).Scan(&seconds); err != nil {
				t.Fatal(err)
			}
			if seconds != 300 {
				t.Errorf("stream_runtime_5m_v holds %ds for sessions of 120s and 180s, want 300s", seconds)
			}
		})
	}
}

// A live rebuild that sees the second of two reconnected sessions before the
// first one's stream_start keys its rows by the second. The final row, keyed
// by the first, zeroes them. A later session on the stream keeps its own rows.
func TestStreamRuntimeFinalClearsRowsKeyedByAReconnect_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-reconnect-key")
	first, second, next := uuid.NewString(), uuid.NewString(), uuid.NewString()
	endID := ingestsession.EndEventID(second)
	start := f.startedAt

	f.streamStart(start.Add(2*time.Minute), second)
	f.lifecycle(start.Add(2*time.Minute+time.Second), second)
	f.liveRebuild(start.Add(5 * time.Minute))
	f.streamStart(start, first)
	f.lifecycle(start.Add(time.Second), first)

	projectedFrom := time.Now().UTC()
	f.end(start, endID, runtimeEnd{after: 8 * time.Minute, cluster: f.cluster})
	f.rebuildProjectedSince(projectedFrom)
	if got := f.final(endID); got.ingest != first || got.startMS != start.UnixMilli() {
		t.Errorf("final = %+v, want the first session %s from %d", got, first, start.UnixMilli())
	}
	f.requireLedger(480, f.cluster)

	nextStart := start.Add(15 * time.Minute)
	f.streamStart(nextStart, next)
	f.lifecycle(nextStart.Add(time.Second), next)
	f.liveRebuild(nextStart.Add(5 * time.Minute))
	f.requireLedger(480+300, f.cluster)
	f.end(start, endID, runtimeEnd{after: 8 * time.Minute, cluster: f.cluster})
	f.rebuildProjectedSince(projectedFrom)
	var live uint64
	if err := f.conn.QueryRow(f.ctx, `SELECT sum(active_seconds) FROM periscope.stream_runtime_5m_v
		WHERE tenant_id = ? AND stream_id = ? AND endsWith(source_event_id, ?) AND window_start = ?`,
		f.tenantID, f.streamID, next, nextStart.Add(5*time.Minute)).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 300 {
		t.Errorf("the next live session holds %ds in its window after the previous end was redelivered, want 300s", live)
	}
}

// Helmsman retries a STREAM_END until Foghorn accepts it, so live rows can
// cover windows after the end it reports. The final zeroes them, and a stale
// rebuild that lands afterwards cannot bring them back.
func TestStreamRuntimeDelayedEndClearsLiveWindows_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-delayed-end")
	sessionID := uuid.NewString()
	endID := ingestsession.EndEventID(sessionID)
	f.streamStart(f.startedAt, sessionID)
	f.lifecycle(f.startedAt.Add(time.Second), sessionID)
	stale := withLedgerLeaseAttempt(f.ctx, time.Now())
	for _, window := range []time.Duration{0, 5 * time.Minute, 10 * time.Minute} {
		f.liveRebuild(f.startedAt.Add(window))
	}
	projectedFrom := time.Now().UTC()
	time.Sleep(2 * time.Millisecond)
	f.end(f.startedAt, endID, runtimeEnd{after: 7 * time.Minute, cluster: f.cluster})
	f.rebuildProjectedSince(projectedFrom)
	f.requireLedger(420, f.cluster)

	// The rows a replica that lost its lease had already computed.
	batch := f.runtimeBatch()
	key := streamRuntimeKey(f.tenantID, f.node, f.streamID, sessionID, f.startedAt.UnixMilli())
	window := f.startedAt.Add(10 * time.Minute)
	if _, err := appendStreamRuntimeSpan(batch, f.tenantID, f.cluster, f.streamID, key,
		window.UnixMilli(), window.Add(5*time.Minute).UnixMilli(), 2,
		max(window.UnixMilli(), ledgerVersionFloorMS(stale))-1); err != nil {
		t.Fatal(err)
	}
	if err := batch.Send(); err != nil {
		t.Fatal(err)
	}
	f.requireLedger(420, f.cluster)
}

// A replica that stalled on the chunk holding a session's first final can
// write that chunk's rows for the first time after another replica ledgered
// the session's correction in another cluster. The correction zeroes every
// window its earlier finals covered, so those rows stay zero, with source
// versions and with version floors alike.
func TestStreamRuntimeStaleFinalChunkStaysRetracted_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-stale-final")
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{{"source versions", 30 * time.Minute}, {"version floors", 8 * 24 * time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "stale-"+uuid.NewString()[:8])
			sessionID := uuid.NewString()
			endID := ingestsession.EndEventID(sessionID)
			chunk := time.Now().UTC().Add(-tc.age).Truncate(5 * time.Minute)
			start := chunk.Add(-30 * time.Minute)
			olderMS, newerMS := chunk.UnixMilli()+1000, chunk.Add(5*time.Minute).UnixMilli()+1000
			for _, final := range []struct {
				cluster   string
				seconds   int64
				versionMS int64
			}{{"platform-a", 700, olderMS}, {"media-a", 143, newerMS}} {
				if err := f.conn.Exec(f.ctx, `INSERT INTO periscope.stream_sessions_final
					(tenant_id, node_id, stream_id, source_event_id, cluster_id, stream_name,
					 source_started_at_ms, source_ended_at_ms, edge_received_at_ms, projection_version_ms, closed_reason, ingest_session_id)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 'final', ?)`,
					uuid.MustParse(f.tenantID), f.node, uuid.MustParse(f.streamID), endID, final.cluster, "live+"+f.internal,
					start.UnixMilli(), start.UnixMilli()+final.seconds*1000, final.versionMS, sessionID); err != nil {
					t.Fatal(err)
				}
			}
			attemptA := time.Now()
			attemptB := attemptA.Add(time.Second)
			if err := f.h.rebuildStreamRuntime5m(withLedgerLeaseAttempt(f.ctx, attemptB), chunk.Add(5*time.Minute), chunk.Add(10*time.Minute)); err != nil {
				t.Fatal(err)
			}
			f.requireLedger(143, "media-a")

			batch := f.runtimeBatch()
			floorA := ledgerVersionFloorMS(withLedgerLeaseAttempt(f.ctx, attemptA))
			key := streamRuntimeKey(f.tenantID, f.node, f.streamID, sessionID, start.UnixMilli())
			if _, err := appendStreamRuntimeSpan(batch, f.tenantID, "platform-a", f.streamID, key,
				start.UnixMilli(), start.UnixMilli()+700_000, 0, max(olderMS, floorA)); err != nil {
				t.Fatal(err)
			}
			if err := batch.Send(); err != nil {
				t.Fatal(err)
			}
			f.requireLedger(143, "media-a")

			// A rebuild of the older chunk reads the session's current final.
			if err := f.h.rebuildStreamRuntime5m(withLedgerLeaseAttempt(f.ctx, attemptB.Add(time.Second)), chunk, chunk.Add(5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			f.requireLedger(143, "media-a")
		})
	}
}

// The scheduler's live rows for a session whose end arrived already. A report
// published within seconds of the end is marked offline by the state backstop
// before the scheduler reaches a window after the end. A report published
// minutes later keeps the state live past that point, and adds no live time.
func TestStreamRuntimeSchedulerSkipsEndedSessions_RealClickHouse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report func(endedAt, now time.Time) time.Time
	}{
		{"report one second after the end", func(endedAt, _ time.Time) time.Time { return endedAt.Add(time.Second) }},
		{"report minutes after the end", func(_, now time.Time) time.Time { return now.Add(-10 * time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStreamRuntimeFixture(t, "fw-stream-runtime-scheduler")
			now := time.Now().UTC()
			// The scheduler's first chunk covers the two windows before its settled
			// end. The session ended in the first of them.
			chunkStart := now.Add(-LedgerSettlementLag).Truncate(5 * time.Minute).Add(-LedgerInitialLookback)
			start := chunkStart.Add(time.Minute).Truncate(time.Second)
			sessionID := uuid.NewString()
			f.streamStart(start, sessionID)
			f.lifecycle(start.Add(time.Second), sessionID)
			end := runtimeEnd{after: 110 * time.Second, cluster: f.cluster}
			projectedFrom := time.Now().UTC()
			f.end(start, ingestsession.EndEventID(sessionID), end)
			f.rebuildProjectedSince(projectedFrom)
			f.lifecycleAt(tc.report(start.Add(end.after), now), start.Add(time.Second), sessionID)

			if err := f.h.staleMarkStreamStateOffline(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.runScheduler()
			f.requireLedger(110, f.cluster)

			next := uuid.NewString()
			f.streamStart(time.Now().UTC(), next)
			f.lifecycle(time.Now().UTC(), next)
			var status, stateSession string
			if err := f.conn.QueryRow(f.ctx, `SELECT status, ingest_session_id FROM periscope.stream_state_current FINAL
				WHERE tenant_id = ? AND stream_id = ?`, f.tenantID, f.streamID).Scan(&status, &stateSession); err != nil {
				t.Fatal(err)
			}
			if status != "live" || stateSession != next {
				t.Errorf("state of a new session = %s %s, want live %s", status, stateSession, next)
			}
		})
	}
}

// A pulled source has no ingest session. A report of it that arrives after its
// end adds no live rows, while a source that restarted before the edge stamped
// the previous end does.
func TestStreamRuntimeLiveRowsOfPulledSource_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-pulled")
	for _, tc := range []struct {
		name          string
		mistStartedAt time.Duration
		wantSeconds   uint64
	}{
		{"late report of the ended source", time.Second, 420},
		{"source restarted just before the stamped end", 418 * time.Second, 420 + 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "pulled-"+uuid.NewString()[:8])
			f.lifecycle(f.startedAt, "")
			projectedFrom := time.Now().UTC()
			f.end(f.startedAt, uuid.NewString(), runtimeEnd{after: 420 * time.Second, cluster: f.cluster})
			f.rebuildProjectedSince(projectedFrom)
			f.lifecycleAt(f.startedAt.Add(422*time.Second), f.startedAt.Add(tc.mistStartedAt), "")
			f.liveRebuild(f.startedAt.Add(10 * time.Minute))
			f.requireLedger(tc.wantSeconds, f.cluster)
		})
	}
}

// A final that wrongly reached back into the previous session overwrote that
// session's ledger cell. Correcting it restores the previous session's value.
func TestStreamRuntimeCorrectionRestoresThePreviousSession_RealClickHouse(t *testing.T) {
	base := newStreamRuntimeFixture(t, "fw-stream-runtime-restore")
	for _, tc := range []struct {
		name string
		gap  time.Duration
	}{
		{"previous session minutes before", 10 * time.Minute},
		// The previous final is far older than the corrected session's start.
		{"previous session days before", 5 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base.stream(t, "restore-"+uuid.NewString()[:8])
			first, second := uuid.NewString(), uuid.NewString()
			secondStart := f.startedAt
			firstStart := secondStart.Add(-tc.gap)
			insert := func(sessionID, ingest string, start, end, projectedAt time.Time) {
				t.Helper()
				if err := f.conn.Exec(f.ctx, `INSERT INTO periscope.stream_sessions_final
					(tenant_id, node_id, stream_id, source_event_id, cluster_id, stream_name,
					 source_started_at_ms, source_ended_at_ms, edge_received_at_ms, projection_version_ms, closed_reason, ingest_session_id)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 'final', ?)`,
					uuid.MustParse(f.tenantID), f.node, uuid.MustParse(f.streamID), ingestsession.EndEventID(sessionID), f.cluster,
					"live+"+f.internal, start.UnixMilli(), end.UnixMilli(), projectedAt.UnixMilli(), ingest); err != nil {
					t.Fatal(err)
				}
			}
			rebuild := func(at time.Time) {
				t.Helper()
				chunk := at.Truncate(5 * time.Minute)
				if err := f.h.rebuildStreamRuntime5m(f.ctx, chunk, chunk.Add(5*time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			firstEnd, secondEnd := firstStart.Add(2*time.Minute), secondStart.Add(3*time.Minute)
			insert(first, first, firstStart, firstEnd, firstEnd)
			rebuild(firstEnd)
			wrongAt, correctedAt := secondEnd.Add(time.Minute), secondEnd.Add(10*time.Minute)
			insert(second, first, firstStart, secondEnd, wrongAt)
			rebuild(wrongAt)
			insert(second, second, secondStart, secondEnd, correctedAt)
			rebuild(correctedAt)
			f.requireLedger(120+180, f.cluster)
		})
	}
}

// Correcting a session's cluster also corrects the hourly and daily rollups.
func TestStreamRuntimeRollupsFollowCorrectedSession_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-rollups")
	sessionID := uuid.NewString()
	endID := ingestsession.EndEventID(sessionID)
	f.streamStart(f.startedAt, sessionID)
	f.lifecycle(f.startedAt.Add(time.Second), sessionID)
	for _, step := range []struct {
		end  runtimeEnd
		want map[string]uint64
	}{
		{runtimeEnd{after: 110 * time.Second, cluster: "platform-a", inferred: true}, map[string]uint64{"platform-a": 110}},
		{runtimeEnd{after: 143 * time.Second, cluster: "media-a"}, map[string]uint64{"platform-a": 0, "media-a": 143}},
	} {
		projectedFrom := time.Now().UTC()
		f.end(f.startedAt, endID, step.end)
		f.rebuildProjectedSince(projectedFrom)
		for _, view := range []string{"stream_runtime_hourly", "stream_runtime_daily"} {
			for _, command := range []string{"SYSTEM REFRESH VIEW periscope.", "SYSTEM WAIT VIEW periscope."} {
				if err := f.conn.Exec(f.ctx, command+view+"_mv"); err != nil {
					t.Fatalf("%s%s: %v", command, view, err)
				}
			}
			for cluster, want := range step.want {
				var got uint64
				if err := f.conn.QueryRow(f.ctx, `SELECT toUInt64(sum(runtime_seconds)) FROM periscope.`+view+`
					WHERE tenant_id = ? AND stream_id = ? AND cluster_id = ?`, f.tenantID, f.streamID, cluster).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("%s of %s = %ds after the end in %s, want %ds", view, cluster, got, step.end.cluster, want)
				}
			}
		}
	}
}

func (f *streamRuntimeFixture) runtimeBatch() *periscopeingestdb.Writer[periscopeingestdb.StreamRuntime5mRow] {
	f.t.Helper()
	batch, err := periscopeingestdb.PrepareStreamRuntime5m(f.ctx, f.h.clickhouse)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = batch.Close() })
	return batch
}

// The dashboard computes session end ids in ClickHouse; they equal Foghorn's.
func TestEndEventIDSQLMatchesGo_RealClickHouse(t *testing.T) {
	f := newStreamRuntimeFixture(t, "fw-ingest-session-end-id")
	for range 20 {
		sessionID := uuid.NewString()
		var got string
		if err := f.conn.QueryRow(f.ctx, "SELECT toString("+ingestsession.EndEventIDSQL("'"+sessionID+"'")+")").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := ingestsession.EndEventID(sessionID); got != want {
			t.Fatalf("EndEventIDSQL(%s) = %s, want %s", sessionID, got, want)
		}
	}
}

// runScheduler runs the ledger's scheduler loop until its boot pass has
// consumed every settled window.
func (f *streamRuntimeFixture) runScheduler() {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	settled := time.Now().UTC().Add(-LedgerSettlementLag).Truncate(5 * time.Minute)
	go func() {
		defer close(done)
		NewLedgerScheduler(f.h).runLoop(ctx, "stream_runtime_5m", f.h.rebuildStreamRuntime5m)
	}()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		cursor, err := f.h.getLedgerRebuildCursor(f.ctx, "stream_runtime_5m", time.Unix(0, 0))
		if err != nil {
			f.t.Fatal(err)
		}
		if !cursor.Before(settled) {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("scheduler cursor = %s after 30s, want %s", cursor, settled)
		}
	}
}
