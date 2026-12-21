//go:build schema_verify

package control

import (
	"database/sql"
	"testing"
	"time"
)

// recording.chapter_failed tells the tenant a span of the recording is lost.
// A chapter finalized again whose new attempt fails keeps serving its
// previous version, so its failure is not reported as lost; a chapter that
// never had a version is.
func TestFailedRefinalizeOfPlayableChapterIsNotReportedLost_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	const hash = "dvrplayablechapterfailure0000001"
	insertReplayRecording(t, conn, replayRecording{hash: hash, status: "completed",
		mode: sql.NullString{String: ChapterModeFixedInterval, Valid: true}, start: start, end: start.Add(3 * time.Minute)})
	for i, c := range []struct{ id, playback, status string }{
		{"playablechapter", "playablechapterplayback000000001", "ready"},
		{"newchapter", "newchapterplayback00000000000001", "finalizing"},
	} {
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
			VALUES ($1, 'vod', $2::uuid, $3, 'dvr_chapter', $4, false)`, c.playback, domainTenant, c.status, c.id); err != nil {
			t.Fatal(err)
		}
		from := start.Add(time.Duration(i) * time.Minute).UnixMilli()
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state,
				playback_artifact_hash, finalize_attempts, finalize_node_id, finalize_started_at)
			VALUES ($1, $2, 'fixed_interval', $3::bigint, $3::bigint + 60000, 'finalizing', $4, 2, 'node-a', NOW())`, c.id, hash, from, c.playback); err != nil {
			t.Fatal(err)
		}
		failed, err := markChapterFailedAs(t.Context(), c.id, ChapterStateFailedSourceMissing, "source segments unavailable", "node-a", 2)
		if err != nil || !failed {
			t.Fatalf("fail chapter %s = %v, %v", c.id, failed, err)
		}
	}
	lost := 0
	for _, row := range domainRows(t, conn, "recording.chapter_failed") {
		if row.aggregateID == hash {
			lost++
		}
	}
	if lost != 1 {
		t.Fatalf("recording.chapter_failed events = %d, want 1 for the chapter without a playable version", lost)
	}
	if status, _ := readRecordingStatus(t, conn, "playablechapterplayback000000001"); status != "ready" {
		t.Fatalf("playable chapter's artifact after its failed attempt = %s, want ready", status)
	}
}
