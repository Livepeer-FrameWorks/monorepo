//go:build schema_verify

package handlers

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/kafka"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// streamReadVolume sizes the retained history of the volume test: a busy
// tenant with a year of 30-minute sessions on 50 streams and one always-live
// stream, beside smaller tenants. A session covers seven ledger windows, each
// written once live and once final, and the ledger keeps 90 days.
type streamReadVolume struct {
	days, sessionsPerDay                int
	otherTenants, otherSessionsPerDay   int
	ledgerDays, alwaysLiveDays, liveNow int
}

// tableReads is what one operation read from the queries that name a table.
type tableReads struct{ queries, rows, bytes, durationMS uint64 }

// What a session end, its ledger rebuild and the live rebuild read must not
// grow with the history a tenant retains. The end's identity lookup is the one
// exception: no time bounds a redelivered end, so it reads the tenant's finals
// once.
func TestStreamRuntimeReadsStayBounded_RealClickHouse(t *testing.T) {
	size := streamReadVolume{
		days: 365, sessionsPerDay: 1000, otherTenants: 20, otherSessionsPerDay: 100,
		ledgerDays: 90, alwaysLiveDays: 30, liveNow: 50,
	}
	if testing.Short() {
		size = streamReadVolume{
			days: 365, sessionsPerDay: 200, otherTenants: 3, otherSessionsPerDay: 40,
			ledgerDays: 90, alwaysLiveDays: 30, liveNow: 10,
		}
	}
	f := newStreamRuntimeFixture(t, "fw-stream-runtime-volume")
	exec := func(query string, args ...any) {
		t.Helper()
		if err := f.conn.Exec(f.ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	// The newest seeded session was projected two hours ago.
	seed := func(tenantID string, perDay int) {
		t.Helper()
		stepMS := 24 * 60 * 60 * 1000 / perDay
		exec(fmt.Sprintf(`INSERT INTO periscope.stream_sessions_final
			(tenant_id, node_id, stream_id, source_event_id, cluster_id, stream_name, source_started_at_ms, source_ended_at_ms,
			 edge_received_at_ms, projection_version_ms, closed_reason, payload_raw, ingest_session_id)
			SELECT toUUID('%[1]s'), 'edge-a', toUUID(concat('5eed0000-0000-4000-8000-', leftPad(toString(number %% 50), 12, '0'))),
				toString(generateUUIDv4()), 'media-a', 'live+volume', projected - 1805000, projected - 5000, projected - 5000,
				projected, 'final', randomPrintableASCII(400), toString(generateUUIDv4())
			FROM (SELECT number, toUnixTimestamp64Milli(now64(3)) - 7200000 - number * %[2]d AS projected FROM numbers(%[3]d))`,
			tenantID, stepMS, size.days*perDay))
		exec(fmt.Sprintf(`INSERT INTO periscope.stream_runtime_5m
			(window_start, tenant_id, cluster_id, stream_id, source_event_id, active_seconds, peak_viewers, projection_version_ms)
			SELECT window_start, tenant_id, cluster_id, stream_id, concat('stream-runtime:', toString(tenant_id), ':', toString(stream_id), ':ingest:', ingest_session_id),
				257, 1, arrayJoin([toUnixTimestamp(window_start) * 1000 - 1, projection_version_ms])
			FROM (
				SELECT tenant_id, cluster_id, stream_id, ingest_session_id, projection_version_ms,
					toStartOfFiveMinute(toDateTime(intDiv(source_started_at_ms, 1000))) + arrayJoin(range(7)) * 300 AS window_start
				FROM periscope.stream_sessions_final
				WHERE tenant_id = toUUID('%s') AND projection_version_ms >= toUnixTimestamp64Milli(now64(3) - INTERVAL %d DAY)
			)`, tenantID, size.ledgerDays))
	}
	seed(f.tenantID, size.sessionsPerDay)
	for range size.otherTenants {
		seed(uuid.NewString(), size.otherSessionsPerDay)
	}
	for _, table := range []string{"stream_sessions_final", "stream_runtime_5m"} {
		exec("OPTIMIZE TABLE periscope." + table + " FINAL")
	}
	count := func(table string) (tenant, total uint64) {
		t.Helper()
		if err := f.conn.QueryRow(f.ctx, "SELECT countIf(tenant_id = ?), count() FROM periscope."+table, f.tenantID).Scan(&tenant, &total); err != nil {
			t.Fatal(err)
		}
		return tenant, total
	}
	finals, allFinals := count("stream_sessions_final")
	ledger, allLedger := count("stream_runtime_5m")
	t.Logf("seeded stream_sessions_final: %d rows for the tenant of %d; stream_runtime_5m: %d of %d", finals, allFinals, ledger, allLedger)

	measure := func(name string, operation func(context.Context) error) (onFinals, onLedger tableReads) {
		t.Helper()
		comment := name + " " + uuid.NewString()
		// The query condition cache skips granules an earlier run of the same
		// lookup found empty. Production looks up a new id every time.
		if err := operation(database.WithClickHouseSettings(f.ctx, map[string]any{
			"log_comment": comment, "use_query_condition_cache": 0,
		})); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		exec("SYSTEM FLUSH LOGS")
		read := func(table string) (reads tableReads) {
			t.Helper()
			if err := f.conn.QueryRow(f.ctx, `SELECT count(), sum(read_rows), sum(read_bytes), sum(query_duration_ms) FROM system.query_log
				WHERE type = 'QueryFinish' AND query_kind = 'Select' AND log_comment = ? AND position(query, ?) > 0`,
				comment, "periscope."+table).Scan(&reads.queries, &reads.rows, &reads.bytes, &reads.durationMS); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s read %s: queries=%d read_rows=%d read_bytes=%d duration_ms=%d",
				name, table, reads.queries, reads.rows, reads.bytes, reads.durationMS)
			if reads.queries == 0 {
				t.Errorf("%s logged no query of %s", name, table)
			}
			return reads
		}
		onFinals = read("stream_sessions_final")
		if name == "ledger rebuild" {
			onLedger = read("stream_runtime_5m")
		}
		return onFinals, onLedger
	}

	// One session ends now, and its chunk is rebuilt.
	sessionID := uuid.NewString()
	endedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	f.streamID = uuid.NewString()
	f.streamStart(endedAt.Add(-10*time.Minute), sessionID)
	endID := uuid.NewString()
	payload, err := proto.Marshal(&ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: f.node, Timestamp: endedAt.Unix(), RequestId: endID, EventId: endID,
		TenantId: proto.String(f.tenantID), StreamId: proto.String(f.streamID), ClusterId: proto.String(f.cluster),
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: &ipcpb.StreamEndTrigger{StreamName: "live+" + f.internal}},
	})
	if err != nil {
		t.Fatal(err)
	}
	projectedFrom := time.Now().UTC()
	end := func(ctx context.Context) error {
		return f.h.HandleRawMistTriggerMessage(ctx, kafka.Message{Topic: "analytics.raw_mist_triggers", Key: []byte(endID), Value: payload})
	}
	oneLookup, _ := measure("one identity lookup", func(ctx context.Context) error {
		var matches uint64
		return f.conn.QueryRow(ctx, `SELECT count() FROM periscope.stream_sessions_final
			WHERE tenant_id = ? AND node_id = ? AND stream_id = ? AND source_event_id = ?`,
			f.tenantID, f.node, f.streamID, endID).Scan(&matches)
	})
	if oneLookup.rows < finals {
		t.Fatalf("one identity lookup read %d rows, want at least the tenant's %d", oneLookup.rows, finals)
	}
	for _, name := range []string{"first stream end", "repeated stream end"} {
		onFinals, _ := measure(name, end)
		// A repeated end also reads the granules that hold its payload.
		if limit := oneLookup.rows + oneLookup.rows/2; onFinals.rows > limit {
			t.Errorf("%s read %d rows of stream_sessions_final, want at most %d: one identity lookup reads %d", name, onFinals.rows, limit, oneLookup.rows)
		}
		time.Sleep(2 * time.Millisecond)
	}
	onFinals, onLedger := measure("ledger rebuild", func(ctx context.Context) error {
		return f.h.rebuildStreamRuntime5m(ctx, projectedFrom, time.Now().UTC())
	})
	if limit := allFinals / 4; onFinals.rows > limit {
		t.Errorf("ledger rebuild read %d rows of stream_sessions_final, want at most %d", onFinals.rows, limit)
	}
	if limit := ledger / 4; onLedger.rows > limit {
		t.Errorf("ledger rebuild read %d rows of stream_runtime_5m, want at most %d of the tenant's %d", onLedger.rows, limit, ledger)
	}

	// Many live sessions, one of them live for a month, and no new finals.
	now := time.Now().UTC().Truncate(time.Second)
	for i := range size.liveNow {
		f.streamID, f.internal = uuid.NewString(), fmt.Sprintf("volume-live-%d", i)
		started := now.Add(-time.Hour)
		if i == 0 {
			started = now.Add(-time.Duration(size.alwaysLiveDays) * 24 * time.Hour)
		}
		f.streamStart(started, uuid.NewString())
	}
	exec("OPTIMIZE TABLE periscope.stream_sessions_final FINAL")
	onFinals, _ = measure("live rebuild", func(ctx context.Context) error {
		return f.h.rebuildStreamRuntime5m(ctx, now.Add(-10*time.Minute).Truncate(5*time.Minute), now.Add(-10*time.Minute).Truncate(5*time.Minute).Add(5*time.Minute))
	})
	if limit := allFinals / 2; onFinals.rows > limit {
		t.Errorf("live rebuild of %d streams read %d rows of stream_sessions_final, want at most %d of %d", size.liveNow, onFinals.rows, limit, allFinals)
	}
}
