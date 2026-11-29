//go:build schema_verify

package grpc

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerch"
	"github.com/google/uuid"
)

// The dashboard's runtime summary reads the event log of the streams that are
// live, not of every stream the tenant or other tenants had in the log's 90
// days. A session logs its start, its end and ten reports between them.
func TestStreamRuntimeSummaryReadsLiveStreamsOnly_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-stream-runtime-summary-volume").SQL
	ctx := context.Background()
	days, sessionsPerDay, otherTenants, otherPerDay := 90, 1000, 20, 100
	if testing.Short() {
		sessionsPerDay, otherTenants, otherPerDay = 200, 3, 40
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatalf("%v\n%s", execErr, query)
		}
	}
	seed := func(tenantID string, perDay int) {
		t.Helper()
		exec(fmt.Sprintf(`INSERT INTO periscope.stream_event_log
			(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, status, event_data)
			SELECT generateUUIDv4(), ended - (11 - event) * 160, toUUID('%[1]s'),
				toUUID(concat('5eed0000-0000-4000-8000-', leftPad(toString(number %% 50), 12, '0'))), 'volume', 'edge-a', 'media-a',
				multiIf(event = 0, 'stream_start', event = 11, 'stream_end', 'stream_lifecycle'), if(event = 11, NULL, 'live'), '{}'
			FROM (
				SELECT number, now() - 7200 - number * %[2]d AS ended, arrayJoin(range(12)) AS event FROM numbers(%[3]d)
			)`, tenantID, 86400/perDay, (days-1)*perDay))
	}
	tenantID := uuid.NewString()
	seed(tenantID, sessionsPerDay)
	for range otherTenants {
		seed(uuid.NewString(), otherPerDay)
	}
	exec("OPTIMIZE TABLE periscope.stream_event_log FINAL")
	var tenantRows, allRows uint64
	if err = db.QueryRowContext(ctx, "SELECT countIf(tenant_id = toUUID(?)), count() FROM periscope.stream_event_log", tenantID).Scan(&tenantRows, &allRows); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded stream_event_log: %d rows for the tenant of %d", tenantRows, allRows)

	now := time.Now().UTC().Truncate(time.Second)
	// A new stream, and one with a fiftieth of the tenant's sessions behind it.
	for _, streamID := range []string{uuid.NewString(), "5eed0000-0000-4000-8000-000000000000"} {
		exec(`INSERT INTO periscope.stream_state_current
			(tenant_id, stream_id, internal_name, node_id, cluster_id, status, buffer_state, current_viewers, total_inputs,
			 uploaded_bytes, downloaded_bytes, viewer_seconds, started_at, updated_at, ingest_session_id)
			VALUES (?, ?, 'live', 'edge-a', 'media-a', 'live', 'FULL', 1, 1, 0, 0, 0, ?, ?, ?)`,
			tenantID, streamID, now.Add(-10*time.Minute), now, uuid.NewString())
	}
	comment := "runtime summary " + uuid.NewString()
	measured := database.WithClickHouseSettings(ctx, map[string]any{
		"log_comment": comment, "use_query_condition_cache": 0,
	})
	server := NewPeriscopeServer(db, logging.NewLogger())
	hours, _, _, err := server.queryStreamRuntimeSummary(measured, tenantID, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got := hours * 3600; math.Abs(got-1200) > 10 {
		t.Errorf("runtime of two streams live for 10 minutes = %.0fs, want 1200s", got)
	}
	exec("SYSTEM FLUSH LOGS")
	var queries, readRows, readBytes, durationMS uint64
	if err := db.QueryRowContext(ctx, `SELECT count(), sum(read_rows), sum(read_bytes), sum(query_duration_ms) FROM system.query_log
		WHERE type = 'QueryFinish' AND query_kind = 'Select' AND log_comment = ?`, comment).Scan(&queries, &readRows, &readBytes, &durationMS); err != nil {
		t.Fatal(err)
	}
	t.Logf("runtime summary: queries=%d read_rows=%d read_bytes=%d duration_ms=%d", queries, readRows, readBytes, durationMS)
	if queries != 1 {
		t.Fatalf("query log holds %d summary queries, want 1", queries)
	}
	if limit := tenantRows / 2; readRows > limit {
		t.Errorf("runtime summary read %d rows, want at most %d of the tenant's %d event rows", readRows, limit, tenantRows)
	}
}

// The summary finds a session's end from 25 hours before the start recorded
// for its live state on.
func TestStreamRuntimeSummaryEndedSessionLimit_RealClickHouse(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	db := dockerch.StartCurrent(t, root, "fw-stream-runtime-summary-limit").SQL
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	started := now.Add(-time.Minute)
	server := NewPeriscopeServer(db, logging.NewLogger())
	for _, tc := range []struct {
		name        string
		endedAt     time.Time
		wantSeconds float64
	}{
		{"at the limit", started.Add(-25 * time.Hour), 0},
		{"before the limit", started.Add(-25*time.Hour - time.Second), 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenantID, streamID, sessionID := uuid.NewString(), uuid.NewString(), uuid.NewString()
			if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_event_log
				(event_id, timestamp, tenant_id, stream_id, internal_name, node_id, cluster_id, event_type, event_data)
				VALUES (?, ?, ?, ?, 'limit', 'edge-a', 'media-a', 'stream_end', '{}')`,
				ingestsession.EndEventID(sessionID), tc.endedAt, tenantID, streamID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO periscope.stream_state_current
				(tenant_id, stream_id, internal_name, node_id, cluster_id, status, buffer_state, current_viewers, total_inputs,
				 uploaded_bytes, downloaded_bytes, viewer_seconds, started_at, updated_at, ingest_session_id)
				VALUES (?, ?, 'limit', 'edge-a', 'media-a', 'live', 'FULL', 1, 1, 0, 0, 0, ?, ?, ?)`,
				tenantID, streamID, started, now, sessionID); err != nil {
				t.Fatal(err)
			}
			hours, _, _, err := server.queryStreamRuntimeSummary(ctx, tenantID, now.Add(-time.Hour), now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if got := hours * 3600; math.Abs(got-tc.wantSeconds) > 5 {
				t.Errorf("runtime = %.0fs, want %.0fs", got, tc.wantSeconds)
			}
		})
	}
}
