//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/domainevents"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	eventsoutbox "github.com/Livepeer-FrameWorks/monorepo/pkg/events/outbox"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	eventspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
)

const (
	domainTenant = "7a1e0000-0000-4000-8000-000000000001"
	domainStream = "7a1e0000-0000-4000-8000-0000000000aa"
	// domainStreamPlayback is the stream's playback ID: admission hands it to the
	// mint, and the stream registry holds it for the later stream events.
	domainStreamPlayback = "pbdomainlive001"
)

type domainRow struct {
	eventID, eventType, aggregateType, aggregateID, scope, tenantID string
	payload                                                         []byte
}

func domainRows(t *testing.T, conn *sql.DB, eventType string) []domainRow {
	t.Helper()
	rows, err := conn.Query(`
		SELECT event_id::text, event_type, aggregate_type, aggregate_id, scope, COALESCE(tenant_id::text, ''), payload
		FROM foghorn.domain_event_outbox WHERE event_type = $1 ORDER BY enqueued_at, event_id`, eventType)
	if err != nil {
		t.Fatalf("read domain events: %v", err)
	}
	defer rows.Close()
	var out []domainRow
	for rows.Next() {
		var r domainRow
		if err := rows.Scan(&r.eventID, &r.eventType, &r.aggregateType, &r.aggregateID, &r.scope, &r.tenantID, &r.payload); err != nil {
			t.Fatalf("scan domain event: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func countDomainRows(t *testing.T, conn *sql.DB) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.domain_event_outbox`).Scan(&n); err != nil {
		t.Fatalf("count domain events: %v", err)
	}
	return n
}

func mintStreamSession(t *testing.T, node, stream string, pid int64, trigger string, startedMillis int64) (string, IngestSessionOutcome) {
	t.Helper()
	id, outcome, err := MintIngestSession(context.Background(), IngestSessionRequest{
		TenantID: domainTenant, NodeID: node, InternalName: stream, StreamID: domainStream, PlaybackID: domainStreamPlayback,
		Protocol: publicv1.IngestProtocol_INGEST_PROTOCOL_RTMP, ConnectorPID: pid, TriggerUUID: trigger,
		StartedAtMillis: startedMillis, IngestClusterID: "cell-a",
	}, logging.NewLogger())
	if err != nil {
		t.Fatalf("mint %s: %v", trigger, err)
	}
	return id, outcome
}

// The stream lifecycle of ingest sessions on real PostgreSQL: connected is
// emitted once per generation, live only by the owner node's first playable
// buffer, and idle by every path that ends a session.
func TestStreamLifecycleDomainEvents_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := context.Background()
	const stream = "live+domain"
	// Admission records the stream in the shared registry; stream.live and
	// stream.idle read the playback ID from there, not from the session row.
	prevRegistry := StreamRegistryInstance
	StreamRegistryInstance = NewStreamRegistry(nil, "cell-a", time.Minute)
	t.Cleanup(func() { StreamRegistryInstance = prevRegistry })
	StreamRegistryInstance.UpsertLocalSource(StreamEntry{
		StreamID: domainStream, TenantID: domainTenant, PlaybackID: domainStreamPlayback, InternalName: stream,
	})
	assertStreamPlayback := func(eventType string, row domainRow, want string) {
		t.Helper()
		_, msg, err := events.Decode(eventType, row.payload)
		if err != nil {
			t.Fatal(err)
		}
		got := msg.(interface{ GetPlaybackId() string }).GetPlaybackId()
		if got != want {
			t.Fatalf("%s playback ID = %q, want %q", eventType, got, want)
		}
	}
	assertEndReason := func(eventType string, row domainRow, want publicv1.StreamEndReason) {
		t.Helper()
		_, msg, err := events.Decode(eventType, row.payload)
		if err != nil {
			t.Fatal(err)
		}
		if got := msg.(interface {
			GetEndReason() publicv1.StreamEndReason
		}).GetEndReason(); got != want {
			t.Fatalf("%s end reason = %v, want %v", eventType, got, want)
		}
	}

	first, outcome := mintStreamSession(t, "node-owner", stream, 101, "trig-1", 1000)
	if outcome != IngestSessionActive {
		t.Fatalf("first mint outcome %v", outcome)
	}
	connected := domainRows(t, conn, "stream.connected")
	if len(connected) != 1 {
		t.Fatalf("a new generation emits one stream.connected, got %d", len(connected))
	}
	c := connected[0]
	if c.aggregateType != "streams" || c.aggregateID != domainStream || c.scope != "tenant" || c.tenantID != domainTenant {
		t.Fatalf("stream.connected row = %+v", c)
	}
	_, msg, err := events.Decode("stream.connected", c.payload)
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.(*publicv1.StreamConnected); got.GetStreamId() != domainStream || got.GetProtocol() != publicv1.IngestProtocol_INGEST_PROTOCOL_RTMP ||
		got.GetPlaybackId() != domainStreamPlayback || got.GetSessionId() != first {
		t.Fatalf("stream.connected payload = %+v", got)
	}

	// A resumed PUSH_REWRITE of the same trigger returns the same generation and emits nothing.
	again, outcome := mintStreamSession(t, "node-owner", stream, 101, "trig-1", 1500)
	if outcome != IngestSessionActive || again != first {
		t.Fatalf("resume returned %q/%v, want %q", again, outcome, first)
	}
	if n := len(domainRows(t, conn, "stream.connected")); n != 1 {
		t.Fatalf("a resume within the generation must not re-emit connected, got %d", n)
	}

	// A replica's playable buffer matches nothing.
	marked, err := MarkIngestSessionPlayable(ctx, domainTenant, "node-replica", stream, 2000)
	if err != nil || marked {
		t.Fatalf("replica buffer marked=%v err=%v", marked, err)
	}
	// A buffer older than the session start is a delayed trigger of an earlier session.
	marked, err = MarkIngestSessionPlayable(ctx, domainTenant, "node-owner", stream, 999)
	if err != nil || marked {
		t.Fatalf("pre-start buffer marked=%v err=%v", marked, err)
	}
	if n := len(domainRows(t, conn, "stream.live")); n != 0 {
		t.Fatalf("replica and stale buffers emit no stream.live, got %d", n)
	}
	// The owner's first FULL marks the session; a duplicate FULL does not.
	marked, err = MarkIngestSessionPlayable(ctx, domainTenant, "node-owner", stream, 2000)
	if err != nil || !marked {
		t.Fatalf("owner buffer marked=%v err=%v", marked, err)
	}
	marked, err = MarkIngestSessionPlayable(ctx, domainTenant, "node-owner", stream, 2100)
	if err != nil || marked {
		t.Fatalf("duplicate FULL marked=%v err=%v", marked, err)
	}
	live := domainRows(t, conn, "stream.live")
	if len(live) != 1 {
		t.Fatalf("a duplicate FULL emits stream.live once, got %d", len(live))
	}
	assertStreamPlayback("stream.live", live[0], domainStreamPlayback)

	// The session-end transaction emits idle.
	closed, err := FinalizeIngestSessionClose(ctx, domainTenant, "node-owner", 101, 3000, stream, logging.NewLogger())
	if err != nil || closed.EndedSessionID != first {
		t.Fatalf("close ended %q err=%v", closed.EndedSessionID, err)
	}
	idle := domainRows(t, conn, "stream.idle")
	if len(idle) != 1 {
		t.Fatalf("session close emits one stream.idle, got %d", len(idle))
	}
	assertStreamPlayback("stream.idle", idle[0], domainStreamPlayback)
	assertEndReason("stream.idle", idle[0], publicv1.StreamEndReason_STREAM_END_REASON_PUBLISHER_DISCONNECTED)

	if _, err := EndIngestSessionsForSourceAbsence(ctx, domainTenant, "node-owner", stream, 3400, logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	if rows := domainRows(t, conn, "stream.ended"); len(rows) != 0 {
		t.Fatal("publisher absence emitted stream.ended before buffer unload")
	}
	if _, err := EndIngestSessionsForStreamEnd(ctx, domainTenant, "node-owner", stream, 3500, logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	if _, err := EndIngestSessionsForStreamEnd(ctx, domainTenant, "node-owner", stream, 3600, logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	ended := domainRows(t, conn, "stream.ended")
	if len(ended) != 1 {
		t.Fatalf("buffer unload after publisher close must emit one stream.ended, got %d", len(ended))
	}
	assertEndReason("stream.ended", ended[0], publicv1.StreamEndReason_STREAM_END_REASON_PUBLISHER_DISCONNECTED)

	// A new generation connects again, and the STREAM_END reaper ending it emits idle.
	second, outcome := mintStreamSession(t, "node-owner", stream, 102, "trig-2", 4000)
	if outcome != IngestSessionActive || second == first {
		t.Fatalf("second mint %q/%v", second, outcome)
	}
	if n := len(domainRows(t, conn, "stream.connected")); n != 2 {
		t.Fatalf("a new generation emits connected, got %d total", n)
	}
	if marked, markErr := MarkIngestSessionPlayable(ctx, domainTenant, "node-owner", stream, 4500); markErr != nil || !marked {
		t.Fatalf("second generation playable: marked=%v err=%v", marked, markErr)
	}
	reaped, err := EndIngestSessionsForStreamEnd(ctx, domainTenant, "node-owner", stream, 5000, logging.NewLogger())
	if err != nil || reaped != 1 {
		t.Fatalf("reaper ended %d err=%v", reaped, err)
	}
	idle = domainRows(t, conn, "stream.idle")
	if len(idle) != 2 {
		t.Fatalf("the reaper end emits stream.idle, got %d total", len(idle))
	}
	assertStreamPlayback("stream.idle", idle[1], domainStreamPlayback)
	assertEndReason("stream.idle", idle[1], publicv1.StreamEndReason_STREAM_END_REASON_PUBLISHER_DISCONNECTED)

	// PID reuse on the same node supersedes the open generation: idle, then connected.
	third, _ := mintStreamSession(t, "node-owner", stream, 103, "trig-3", 6000)
	fourth, outcome := mintStreamSession(t, "node-owner", stream, 103, "trig-4", 7000)
	if outcome != IngestSessionActive || fourth == third {
		t.Fatalf("PID-reuse mint %q/%v", fourth, outcome)
	}
	if idle, conn3 := len(domainRows(t, conn, "stream.idle")), len(domainRows(t, conn, "stream.connected")); idle != 3 || conn3 != 4 {
		t.Fatalf("PID reuse emits idle+connected: idle=%d connected=%d", idle, conn3)
	}
	assertEndReason("stream.idle", domainRows(t, conn, "stream.idle")[2], publicv1.StreamEndReason_STREAM_END_REASON_REPLACED)
	var order []string
	rows, err := conn.Query(`SELECT event_type FROM foghorn.domain_event_outbox ORDER BY enqueued_at, event_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ty string
		if err := rows.Scan(&ty); err != nil {
			t.Fatal(err)
		}
		order = append(order, ty)
	}
	_ = rows.Close()
	want := []string{"stream.connected", "stream.live", "stream.idle", "stream.ended", "stream.connected", "stream.live", "stream.idle", "stream.ended", "stream.connected", "stream.idle", "stream.connected"}
	if len(order) != len(want) {
		t.Fatalf("stream event order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("stream event order = %v, want %v", order, want)
		}
	}

	// A session admitted without a public stream ID emits nothing on mint or end.
	before := countDomainRows(t, conn)
	if _, _, err := CreateIngestSession(ctx, domainTenant, "node-x", "live+nostream", 201, "trig-ns", 1000, nil, "cell-a", logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	if marked, err := MarkIngestSessionPlayable(ctx, domainTenant, "node-x", "live+nostream", 1500); err != nil || !marked {
		t.Fatalf("playable without stream ID: marked=%v err=%v", marked, err)
	}
	if reaped, err := EndIngestSessionsForStreamEnd(ctx, domainTenant, "node-x", "live+nostream", 2000, logging.NewLogger()); err != nil || reaped != 1 {
		t.Fatalf("reaper without stream ID ended %d err=%v", reaped, err)
	}
	if after := countDomainRows(t, conn); after != before {
		t.Fatalf("a session without a stream ID emitted %d events", after-before)
	}

	// A stream the registry cannot resolve (no Commodore to hydrate from) still
	// ends: stream.idle commits with an empty playback ID.
	const unresolved = "live+unresolved"
	if _, outcome := mintStreamSession(t, "node-u", unresolved, 301, "trig-u", 1000); outcome != IngestSessionActive {
		t.Fatalf("unresolved mint outcome %v", outcome)
	}
	if marked, err := MarkIngestSessionPlayable(ctx, domainTenant, "node-u", unresolved, 1500); err != nil || !marked {
		t.Fatalf("unresolved playable: marked=%v err=%v", marked, err)
	}
	idleBefore := len(domainRows(t, conn, "stream.idle"))
	if reaped, err := EndIngestSessionsForStreamEnd(ctx, domainTenant, "node-u", unresolved, 2000, logging.NewLogger()); err != nil || reaped != 1 {
		t.Fatalf("unresolved reaper ended %d err=%v", reaped, err)
	}
	idle = domainRows(t, conn, "stream.idle")
	if len(idle) != idleBefore+1 {
		t.Fatalf("an unresolvable stream must still emit stream.idle, got %d new", len(idle)-idleBefore)
	}
	assertStreamPlayback("stream.idle", idle[len(idle)-1], "")
}

// recording.started marks the first confirmed capture and recording.stopped the
// finalization claim that ends it. Each fires once per recording, stopped only
// after started, and a recording that never captured emits neither.
func TestRecordingLifecycleDomainEvents_RealPG(t *testing.T) { //nolint:funlen // One database follows every recording path.
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() { FinalizeRetrySeconds = prevRetry })
	ctx := t.Context()
	repo := &dvrRepositoryDB{}

	insertStarting := func(hash string) {
		t.Helper()
		if _, err := conn.Exec(`
			INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_id, status, dvr_start_dispatch)
			VALUES ($1, 'dvr', $2::uuid, $3::uuid, 'starting', '{"node_id":"owner"}')`, hash, domainTenant, domainStream); err != nil {
			t.Fatalf("insert recording: %v", err)
		}
	}
	rowsFor := func(eventType, hash string) []domainRow {
		t.Helper()
		var out []domainRow
		for _, row := range domainRows(t, conn, eventType) {
			if row.aggregateID == hash {
				out = append(out, row)
			}
		}
		return out
	}
	assertArtifact := func(eventType string, row domainRow, hash string) {
		t.Helper()
		_, msg, err := events.Decode(eventType, row.payload)
		if err != nil {
			t.Fatal(err)
		}
		art := msg.(interface{ GetArtifact() *publicv1.Artifact }).GetArtifact()
		if art.GetArtifactId() != hash || art.GetKind() != publicv1.ArtifactKind_ARTIFACT_KIND_RECORDING ||
			art.GetStreamId() != domainStream {
			t.Fatalf("%s artifact = %+v", eventType, art)
		}
	}

	const captured = "dvrreclifecycle00000000000000001"
	insertStarting(captured)
	// A startup heartbeat is not proof of capture: nothing is published.
	if _, _, err := repo.UpdateDVRProgressByHash(ctx, captured, "starting", 0, 0, "owner"); err != nil {
		t.Fatal(err)
	}
	if n := len(rowsFor("recording.started", captured)); n != 0 {
		t.Fatalf("a startup heartbeat emitted %d recording.started", n)
	}
	// The first confirmed segment publishes recording.started; later progress does not.
	if applied, _, err := repo.UpdateDVRProgressByHash(ctx, captured, "recording", 1024, 1, "owner"); err != nil || !applied {
		t.Fatalf("first capture applied=%v err=%v", applied, err)
	}
	if _, _, err := repo.UpdateDVRProgressByHash(ctx, captured, "recording", 2048, 2, "owner"); err != nil {
		t.Fatal(err)
	}
	started := rowsFor("recording.started", captured)
	if len(started) != 1 {
		t.Fatalf("recording.started rows = %d, want 1", len(started))
	}
	assertArtifact("recording.started", started[0], captured)
	var legacyID string
	if err := conn.QueryRow(`SELECT id::text FROM foghorn.artifact_event_outbox WHERE artifact_id = $1 AND payload->>'status' = 'STATUS_RECORDING'`, captured).Scan(&legacyID); err != nil {
		t.Fatalf("STATUS_RECORDING legacy row: %v", err)
	}
	if legacyID != started[0].eventID {
		t.Fatalf("legacy STATUS_RECORDING row %s must carry the recording.started id %s", legacyID, started[0].eventID)
	}

	// Finalization publishes recording.stopped once, then the terminal event (no segments: failed).
	if _, err := FinalizeDVR(ctx, captured, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
	stopped := rowsFor("recording.stopped", captured)
	if len(stopped) != 1 {
		t.Fatalf("recording.stopped rows = %d, want 1", len(stopped))
	}
	assertArtifact("recording.stopped", stopped[0], captured)
	if n := len(rowsFor("recording.failed", captured)); n != 1 {
		t.Fatalf("recording.failed rows = %d, want 1", n)
	}
	var order []string
	rows, err := conn.Query(`SELECT event_type FROM foghorn.domain_event_outbox WHERE aggregate_id = $1 ORDER BY aggregate_version`, captured)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ty string
		if err := rows.Scan(&ty); err != nil {
			t.Fatal(err)
		}
		order = append(order, ty)
	}
	_ = rows.Close()
	if len(order) != 3 || order[0] != "recording.started" || order[1] != "recording.stopped" || order[2] != "recording.failed" {
		t.Fatalf("recording event order = %v, want started, stopped, failed", order)
	}
	// A repeated finalize finds the recording terminal and publishes nothing.
	if _, err := FinalizeDVR(ctx, captured, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(rowsFor("recording.stopped", captured)); n != 1 {
		t.Fatalf("a repeated finalize emitted recording.stopped again: %d rows", n)
	}

	// Reclaiming a stale 'finalizing' row resumes a finalization whose stop was already published.
	const stale = "dvrreclifecycle00000000000000002"
	insertStarting(stale)
	if _, _, err := repo.UpdateDVRProgressByHash(ctx, stale, "recording", 1024, 1, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE foghorn.artifacts SET status = 'finalizing', updated_at = NOW() - INTERVAL '1 day' WHERE artifact_hash = $1`, stale); err != nil {
		t.Fatal(err)
	}
	if res, err := FinalizeDVR(ctx, stale, FinalizeOptions{}); err != nil || res.NoOp {
		t.Fatalf("stale reclaim result=%+v err=%v", res, err)
	}
	if n := len(rowsFor("recording.stopped", stale)); n != 0 {
		t.Fatalf("a stale reclaim emitted %d recording.stopped", n)
	}

	// A recording stopped before any capture publishes neither started nor stopped.
	const never = "dvrreclifecycle00000000000000003"
	insertStarting(never)
	if _, err := conn.Exec(`UPDATE foghorn.artifacts SET status = 'stopping' WHERE artifact_hash = $1`, never); err != nil {
		t.Fatal(err)
	}
	if _, err := FinalizeDVR(ctx, never, FinalizeOptions{}); err != nil {
		t.Fatal(err)
	}
	if s, st := len(rowsFor("recording.started", never)), len(rowsFor("recording.stopped", never)); s != 0 || st != 0 {
		t.Fatalf("a never-captured recording emitted started=%d stopped=%d", s, st)
	}
	if n := len(rowsFor("recording.failed", never)); n != 1 {
		t.Fatalf("a never-captured recording must still fail once, got %d", n)
	}
}

func insertFinalizingDVR(t *testing.T, conn *sql.DB, hash string) {
	t.Helper()
	if _, err := conn.Exec(`
		INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_id, status)
		VALUES ($1, 'dvr', $2::uuid, $3::uuid, 'finalizing')`, hash, domainTenant, domainStream); err != nil {
		t.Fatalf("insert dvr: %v", err)
	}
}

func artifactStatus(t *testing.T, conn *sql.DB, hash string) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(`SELECT status FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func legacyRowCount(t *testing.T, conn *sql.DB, artifactID string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.artifact_event_outbox WHERE artifact_id = $1`, artifactID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Artifact transitions commit with their domain event: a failure of either
// outbox write rolls the status write back, and a committed transition's legacy
// row carries the domain event's ID.
func TestArtifactTransitionDomainEvents_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := context.Background()
	ended := time.Unix(1_700_000_000, 0)

	// The domain outbox write fails: the terminal status write rolls back with it.
	insertFinalizingDVR(t, conn, "dvrdomainfail0000000000000000001")
	if _, err := conn.Exec(`ALTER TABLE foghorn.domain_event_outbox RENAME TO domain_event_outbox_offline`); err != nil {
		t.Fatal(err)
	}
	if _, err := setArtifactFailed(ctx, "dvrdomainfail0000000000000000001", "writer crashed", nil, ended, domainTenant, false); err == nil {
		t.Fatal("setArtifactFailed must fail when the domain event cannot be written")
	}
	if _, err := conn.Exec(`ALTER TABLE foghorn.domain_event_outbox_offline RENAME TO domain_event_outbox`); err != nil {
		t.Fatal(err)
	}
	if s := artifactStatus(t, conn, "dvrdomainfail0000000000000000001"); s != "finalizing" {
		t.Fatalf("a failed outbox insert must roll the status write back, status=%q", s)
	}
	if n := legacyRowCount(t, conn, "dvrdomainfail0000000000000000001"); n != 0 {
		t.Fatalf("no legacy row may survive the rollback, got %d", n)
	}

	// The legacy row write fails after the domain event was inserted: the status write and the
	// domain event both roll back.
	insertFinalizingDVR(t, conn, "dvrlegacyfail0000000000000000001")
	if _, err := conn.Exec(`ALTER TABLE foghorn.artifact_event_outbox RENAME TO artifact_event_outbox_offline`); err != nil {
		t.Fatal(err)
	}
	if _, err := setArtifactFailed(ctx, "dvrlegacyfail0000000000000000001", "writer crashed", nil, ended, domainTenant, false); err == nil {
		t.Fatal("setArtifactFailed must fail when the legacy row cannot be written")
	}
	if _, err := conn.Exec(`ALTER TABLE foghorn.artifact_event_outbox_offline RENAME TO artifact_event_outbox`); err != nil {
		t.Fatal(err)
	}
	if s := artifactStatus(t, conn, "dvrlegacyfail0000000000000000001"); s != "finalizing" {
		t.Fatalf("a rolled-back transition must leave the status unchanged, status=%q", s)
	}
	if n := countDomainRows(t, conn); n != 0 {
		t.Fatalf("a rolled-back status write must leave no artifact event, got %d", n)
	}

	// The committed transition: recording.failed plus its legacy row under one ID.
	const hash = "dvrdomainok000000000000000000001"
	insertFinalizingDVR(t, conn, hash)
	applied, err := setArtifactFailed(ctx, hash, "writer crashed", nil, ended, domainTenant, false)
	if err != nil || !applied {
		t.Fatalf("setArtifactFailed applied=%v err=%v", applied, err)
	}
	failed := domainRows(t, conn, "recording.failed")
	if len(failed) != 1 || failed[0].aggregateType != "artifacts" || failed[0].aggregateID != hash || failed[0].tenantID != domainTenant {
		t.Fatalf("recording.failed rows = %+v", failed)
	}
	_, msg, err := events.Decode("recording.failed", failed[0].payload)
	if err != nil {
		t.Fatal(err)
	}
	art := msg.(*publicv1.RecordingFailed).GetArtifact()
	if art.GetArtifactId() != hash || art.GetKind() != publicv1.ArtifactKind_ARTIFACT_KIND_RECORDING || art.GetStreamId() != domainStream {
		t.Fatalf("recording.failed artifact = %+v", art)
	}
	var legacyID, legacyKind string
	if err := conn.QueryRow(`SELECT id::text, event_kind FROM foghorn.artifact_event_outbox WHERE artifact_id = $1`, hash).Scan(&legacyID, &legacyKind); err != nil {
		t.Fatal(err)
	}
	if legacyKind != "dvr_lifecycle" || legacyID != failed[0].eventID {
		t.Fatalf("legacy row %s/%s must carry the domain event id %s", legacyKind, legacyID, failed[0].eventID)
	}
	// A repeated terminal write matches no 'finalizing' row and emits nothing.
	if applied, err := setArtifactFailed(ctx, hash, "writer crashed", nil, ended, domainTenant, false); err != nil || applied {
		t.Fatalf("repeat applied=%v err=%v", applied, err)
	}
	if n := len(domainRows(t, conn, "recording.failed")); n != 1 {
		t.Fatalf("a repeated terminal write emitted again: %d", n)
	}
}

// A chapter that fails terminally tells the tenant which span of its recording
// was lost: recording.chapter_failed on the parent recording, once per chapter,
// in the transaction that fails the chapter.
func TestRecordingChapterFailedDomainEvent_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := context.Background()

	const parent = "dvrchapterfail000000000000000001"
	insertFinalizingDVR(t, conn, parent)
	if _, err := conn.Exec(`UPDATE foghorn.artifacts SET status = 'completed' WHERE artifact_hash = $1`, parent); err != nil {
		t.Fatal(err)
	}
	insertChapter := func(chapterID, playbackHash, state string, startMs, endMs int64, attempts int32, node string) {
		t.Helper()
		if playbackHash != "" {
			if _, err := conn.Exec(`
				INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
				VALUES ($1, 'vod', $2::uuid, 'finalizing', 'dvr_chapter', $3, false)`, playbackHash, domainTenant, chapterID); err != nil {
				t.Fatalf("insert chapter artifact: %v", err)
			}
		}
		if _, err := conn.Exec(`
			INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state,
				playback_artifact_hash, finalize_attempts, finalize_node_id)
			VALUES ($1, $2, 'fixed_interval', $3, $4, $5, NULLIF($6, ''), $7, NULLIF($8, ''))`,
			chapterID, parent, startMs, endMs, state, playbackHash, attempts, node); err != nil {
			t.Fatalf("insert chapter: %v", err)
		}
	}
	decodeFailed := func(row domainRow) *publicv1.RecordingChapterFailed {
		t.Helper()
		_, msg, err := events.Decode("recording.chapter_failed", row.payload)
		if err != nil {
			t.Fatal(err)
		}
		return msg.(*publicv1.RecordingChapterFailed)
	}

	// Attempts exhausted: the queue fails a closed chapter internally.
	insertChapter("chapterfailperm01", "chapterfailpermplayback000000001", "closed", 1_800_000, 3_600_000, 5, "")
	if failed, err := markChapterFailedAs(ctx, "chapterfailperm01", ChapterStateFailedPermanent, "max attempts (5) exceeded", "", 5); err != nil || !failed {
		t.Fatalf("MarkChapterFailed failed=%v err=%v", failed, err)
	}
	rows := domainRows(t, conn, "recording.chapter_failed")
	if len(rows) != 1 {
		t.Fatalf("recording.chapter_failed rows = %d, want 1 for a permanently failed chapter", len(rows))
	}
	if rows[0].aggregateType != "artifacts" || rows[0].aggregateID != parent || rows[0].tenantID != domainTenant {
		t.Fatalf("recording.chapter_failed row = %+v, want the parent recording's aggregate", rows[0])
	}
	got := decodeFailed(rows[0])
	if art := got.GetArtifact(); art.GetArtifactId() != parent || art.GetKind() != publicv1.ArtifactKind_ARTIFACT_KIND_RECORDING || art.GetStreamId() != domainStream {
		t.Fatalf("recording.chapter_failed artifact = %+v", art)
	}
	if got.GetChapterId() != "chapterfailperm01" || got.GetStartMs() != 1_800_000 || got.GetEndMs() != 3_600_000 ||
		got.GetReason() != publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_PROCESSING_FAILED {
		t.Fatalf("recording.chapter_failed payload = %+v", got)
	}

	// A repeated terminal transition matches no row and emits nothing.
	if failed, err := markChapterFailedAs(ctx, "chapterfailperm01", ChapterStateFailedPermanent, "max attempts (5) exceeded", "", 5); err != nil || failed {
		t.Fatalf("repeat failed=%v err=%v", failed, err)
	}
	if n := len(domainRows(t, conn, "recording.chapter_failed")); n != 1 {
		t.Fatalf("a repeated terminal transition emitted again: %d rows", n)
	}

	// Source loss reported by the finalizing node, on a chapter that never got a
	// playback artifact, still reaches the tenant with its own reason.
	insertChapter("chapterfailsrc001", "", "finalizing", 3_600_000, 5_400_000, 1, "node-a")
	if failed, err := markChapterFailedAs(ctx, "chapterfailsrc001", ChapterStateFailedSourceMissing, "source segments unavailable", "node-a", 1); err != nil || !failed {
		t.Fatalf("MarkChapterFailed source missing failed=%v err=%v", failed, err)
	}
	rows = domainRows(t, conn, "recording.chapter_failed")
	if len(rows) != 2 {
		t.Fatalf("recording.chapter_failed rows = %d, want 2", len(rows))
	}
	if got := decodeFailed(rows[1]); got.GetChapterId() != "chapterfailsrc001" ||
		got.GetReason() != publicv1.MediaFailureReason_MEDIA_FAILURE_REASON_SOURCE_UNAVAILABLE {
		t.Fatalf("source-missing recording.chapter_failed payload = %+v", got)
	}
}

// A requested deletion records exactly one artifact_deleted, in the deletion's
// transaction and attributed to the requester; a repeated delete records none.
// Commodore records no copy (TestArtifactDeletionNamesRequesterAndRecordsNoEvent),
// so this row is the only artifact_deleted for the deletion.
func TestArtifactDeletedRecordedOncePerDeletion_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := context.Background()
	const hash = "dvrdeleteonce0000000000000000001"
	insertFinalizingDVR(t, conn, hash)

	deletedRows := func() []string {
		t.Helper()
		rows, err := conn.Query(`
			SELECT payload->>'userId' FROM foghorn.artifact_event_outbox
			WHERE event_kind = 'artifact_deleted' AND artifact_id = $1`, hash)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var users []string
		for rows.Next() {
			var user sql.NullString
			if err := rows.Scan(&user); err != nil {
				t.Fatal(err)
			}
			users = append(users, user.String)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return users
	}

	// The event write fails: the deletion rolls back with it.
	if _, err := conn.Exec(`ALTER TABLE foghorn.artifact_event_outbox RENAME TO artifact_event_outbox_offline`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SoftDeleteDVRAndChapters(ctx, hash, domainTenant, "user-7"); err == nil {
		t.Fatal("the deletion must fail when artifact_deleted cannot be written")
	}
	if _, err := conn.Exec(`ALTER TABLE foghorn.artifact_event_outbox_offline RENAME TO artifact_event_outbox`); err != nil {
		t.Fatal(err)
	}
	if s := artifactStatus(t, conn, hash); s != "finalizing" {
		t.Fatalf("a failed event write must roll the deletion back, status=%q", s)
	}

	_, transitioned, err := SoftDeleteDVRAndChapters(ctx, hash, domainTenant, "user-7")
	if err != nil || !transitioned {
		t.Fatalf("delete transitioned=%v err=%v", transitioned, err)
	}
	if users := deletedRows(); len(users) != 1 || users[0] != "user-7" {
		t.Fatalf("one deletion must record exactly one artifact_deleted by user-7, got %q", users)
	}
	if _, transitioned, err = SoftDeleteDVRAndChapters(ctx, hash, domainTenant, "user-7"); err != nil || transitioned {
		t.Fatalf("repeat delete transitioned=%v err=%v", transitioned, err)
	}
	if users := deletedRows(); len(users) != 1 {
		t.Fatalf("a repeated delete recorded another artifact_deleted: %q", users)
	}
}

// relayPublisher records every published event ID. While loseAck is set it
// returns an error after recording, as when Decklog produced the batch but its
// acknowledgement was lost. rejectID makes a batch containing that event fail.
type relayPublisher struct {
	mu       sync.Mutex
	ids      []string
	types    []string
	loseAck  bool
	rejectID string
}

func (p *relayPublisher) PublishDomainEvents(_ context.Context, batch *eventspb.DomainEventBatch) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ev := range batch.GetEvents() {
		if ev.GetId() == p.rejectID {
			return errors.New("decklog rejected the event")
		}
	}
	for _, ev := range batch.GetEvents() {
		if _, _, err := events.Validate(ev); err != nil {
			return err
		}
		p.ids = append(p.ids, ev.GetId())
		p.types = append(p.types, ev.GetType())
	}
	if p.loseAck {
		return errors.New("acknowledgement lost")
	}
	return nil
}

func makeDue(t *testing.T, conn *sql.DB) {
	t.Helper()
	if _, err := conn.Exec(`UPDATE foghorn.domain_event_outbox SET next_attempt_at = now() WHERE completed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
}

// Foghorn's relay redelivers an event under the ID stored at enqueue after a
// lost acknowledgement, and holds a stream's later event until its earlier one
// is delivered.
func TestFoghornDomainEventRelay_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := context.Background()
	const stream = "live+relay"

	mintStreamSession(t, "node-owner", stream, 301, "relay-1", 1000)
	if _, err := MarkIngestSessionPlayable(ctx, domainTenant, "node-owner", stream, 2000); err != nil {
		t.Fatal(err)
	}
	connected := domainRows(t, conn, "stream.connected")[0].eventID
	live := domainRows(t, conn, "stream.live")[0].eventID

	pub := &relayPublisher{loseAck: true, rejectID: connected}
	relay, err := eventsoutbox.NewRelay(conn, domainevents.Schema, pub, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	// The stream's first event is rejected; its later event is not even claimed.
	if _, err := relay.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.ids) != 0 {
		t.Fatalf("stream.live must wait for stream.connected, published %v", pub.ids)
	}

	// Decklog produces the head but the acknowledgement is lost; the redispatch carries the same ID.
	pub.rejectID = ""
	makeDue(t, conn)
	if _, err := relay.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pub.loseAck = false
	makeDue(t, conn)
	if _, err := relay.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.ids) != 2 || pub.ids[0] != connected || pub.ids[1] != connected {
		t.Fatalf("redispatch after a lost ack must repeat the stored id %s, published %v", connected, pub.ids)
	}
	if _, err := relay.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pub.ids) != 3 || pub.ids[2] != live {
		t.Fatalf("stream.live must follow its stream's connected event, published %v", pub.ids)
	}
	var pending int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.domain_event_outbox WHERE completed_at IS NULL`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("%d events left undelivered", pending)
	}
	// Foghorn emits only tenant-scoped types, and every row carries its tenant.
	var platform int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.domain_event_outbox WHERE scope <> 'tenant' OR tenant_id IS NULL`).Scan(&platform); err != nil {
		t.Fatal(err)
	}
	if platform != 0 {
		t.Fatalf("%d Foghorn events stored without a tenant", platform)
	}
}
