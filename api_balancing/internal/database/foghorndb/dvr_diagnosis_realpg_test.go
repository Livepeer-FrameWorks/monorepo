//go:build schema_verify

package foghorndb

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestDVRDiagnosis_RealPG(t *testing.T) {
	verifyDVRDiagnosis(t, startFoghornCatalogPostgres(t))
}

func verifyDVRDiagnosis(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	const hash = "diagdvr0000000000000000000000001"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status, retention_until,
			dvr_chapter_mode, dvr_chapter_interval, dvr_start_dispatch)
		VALUES ($1, 'dvr', '00000000-0000-0000-0000-00000000000b', 'recording', 'failed', NOW() + INTERVAL '1 day',
			'fixed_interval', 3600, '{"state":"pending","node_id":"node-1"}'::jsonb)`, hash)
	// A clip sharing no hash must not be read as a DVR.
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id) VALUES ('diagclip000000000000000000000001', 'clip', '00000000-0000-0000-0000-00000000000b')`)

	// Segments: [0,2000) [1500,4000) overlap, then a hole to 5000, then [5000,6000), hole to 8000, [8000,9000).
	for i, seg := range []struct {
		start, end int64
		status     string
	}{{0, 2000, "uploaded"}, {1500, 4000, "uploaded"}, {5000, 6000, "lost_local"}, {8000, 9000, "pending"}} {
		exec(`INSERT INTO foghorn.dvr_segments (artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, size_bytes, s3_key, status)
			VALUES ($1, $2, $3, $4, $5, $6, 100, 'k', $7)`, hash, "seg"+string(rune('a'+i)), int64(i+1), seg.start, seg.end, seg.end-seg.start, seg.status)
	}
	exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts, last_failure_reason, created_at)
		VALUES ('diag-ch-1', $1, 'fixed_interval', 3600, 0, 3600000, 'failed_permanent', 4, 'source missing', NOW() - INTERVAL '3 hours')`, hash)
	// A chapter finalized again keeps serving its frozen version, whose index is stored.
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status, dtsh_synced, dtsh_version, dtsh_status, origin_type)
		VALUES ('diagchpb000000000000000000000002', 'vod', '00000000-0000-0000-0000-00000000000b', 'ready', 'synced', true, 3, 'synced', 'dvr_chapter')`)
	exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts, finalize_node_id, finalize_started_at, created_at, playback_artifact_hash)
		VALUES ('diag-ch-2', $1, 'fixed_interval', 3600, 3600000, 7200000, 'finalizing', 2, 'node-1', NOW(), NOW() - INTERVAL '2 hours', 'diagchpb000000000000000000000002')`, hash)
	exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, created_at)
		VALUES ('diag-ch-3', $1, 'fixed_interval', 3600, 7200000, 10800000, 'closed', NOW() - INTERVAL '1 hour')`, hash)
	exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, is_current, created_at)
		VALUES ('diag-ch-4', $1, 'fixed_interval', 3600, 10800000, 14400000, 'open', true, NOW())`, hash)

	q := New(db)
	if _, err := q.GetDVRDiagnosisRecording(ctx, "diagclip000000000000000000000001"); err != sql.ErrNoRows {
		t.Fatalf("clip read as DVR: %v", err)
	}
	rec, err := q.GetDVRDiagnosisRecording(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if rec.TenantID != "00000000-0000-0000-0000-00000000000b" || rec.SyncStatus != "failed" || rec.StartDispatchState != "pending" ||
		!rec.RetentionUntil.Valid || rec.ChapterMode != "fixed_interval" || rec.ChapterIntervalSeconds != 3600 || rec.EndedAt.Valid {
		t.Fatalf("recording = %+v", rec)
	}

	summary, err := q.GetDVRDiagnosisSegmentSummary(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Count != 4 || summary.FirstMediaStartMs != 0 || summary.LastMediaEndMs != 9000 || summary.TotalDurationMs != 6500 || summary.TotalSizeBytes != 400 {
		t.Fatalf("summary = %+v", summary)
	}
	counts, err := q.ListDVRDiagnosisSegmentStatusCounts(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) != 3 || counts[0] != (DVRDiagnosisStatusCount{"lost_local", 1}) || counts[2] != (DVRDiagnosisStatusCount{"uploaded", 2}) {
		t.Fatalf("status counts = %+v", counts)
	}

	gaps, total, err := q.ListDVRDiagnosisSegmentGaps(ctx, hash, 100)
	if err != nil {
		t.Fatal(err)
	}
	want := []DVRDiagnosisGap{{StartMs: 4000, EndMs: 5000, NextSequence: 3}, {StartMs: 6000, EndMs: 8000, NextSequence: 4}}
	if total != 2 || len(gaps) != 2 || gaps[0] != want[0] || gaps[1] != want[1] {
		t.Fatalf("gaps = %+v total %d", gaps, total)
	}
	capped, total, err := q.ListDVRDiagnosisSegmentGaps(ctx, hash, 1)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(capped) != 1 || capped[0] != want[0] {
		t.Fatalf("capped gaps = %+v total %d", capped, total)
	}

	chapters, err := q.ListDVRDiagnosisChapters(ctx, hash, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(chapters) != 3 || chapters[0].ChapterID != "diag-ch-2" || chapters[2].ChapterID != "diag-ch-4" || !chapters[2].IsCurrent {
		t.Fatalf("chapters (latest 3, ascending) = %+v", chapters)
	}
	if c := chapters[0]; c.PlaybackSyncStatus != "synced" || !c.PlaybackDtshSynced.Valid || !c.PlaybackDtshSynced.Bool || !c.PlaybackDtshVersion.Valid || c.PlaybackDtshVersion.Int64 != 3 || c.PlaybackDtshStatus != "synced" {
		t.Fatalf("finalized chapter's index state = %+v", c)
	}
	if c := chapters[1]; c.PlaybackSyncStatus != "" || c.PlaybackDtshSynced.Valid || c.PlaybackDtshVersion.Valid {
		t.Fatalf("chapter without an artifact reports index state %+v", c)
	}
	pending, err := q.ListDVRDiagnosisPendingFinalize(ctx, hash, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].ChapterID != "diag-ch-2" || pending[0].FinalizeNodeID != "node-1" || pending[0].FinalizeAttempts != 2 ||
		!pending[0].FinalizeStartedAt.Valid || pending[1].ChapterID != "diag-ch-3" {
		t.Fatalf("pending = %+v", pending)
	}
	if left, err := q.ListDVRDiagnosisLeftOutSegments(ctx, hash, 100); err != nil || len(left) != 0 {
		t.Fatalf("a recording without finalized chapters reports left-out segments %+v (%v)", left, err)
	}

	// Three finalized chapters of 60 s whose 24 s segments meet at their edges.
	// The middle one holds 48 s of media in its window and lacks nothing; the
	// last one, reclaimed as undelete rebuilds it, was frozen after sequence 4,
	// so sequence 5 inside its window is left out; sequence 6 lies in a chapter
	// still finalizing.
	const edges = "diagdvr0000000000000000000000002"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'dvr', '00000000-0000-0000-0000-00000000000b', 'completed')`, edges)
	for seq, start := range []int64{268242, 292242, 316242, 340242, 364242, 388242, 424242} {
		exec(`INSERT INTO foghorn.dvr_segments (artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, size_bytes, s3_key, status)
			VALUES ($1, $2, $3, $4, $5, 24000, 100, 'k', 'reclaimed')`, edges, "edge"+string(rune('a'+seq)), int64(seq), start, start+24000)
	}
	for _, ch := range []struct {
		id, state   string
		start       int64
		actualStart int64
		actualEnd   int64
		maxSeq      int64
	}{
		{"edge-prev", "frozen", 240000, 268242, 316242, 1},
		{"edge-short", "frozen", 300000, 316242, 364242, 3},
		{"edge-last", "reclaimed", 360000, 364242, 388242, 4},
		{"edge-busy", "finalizing", 420000, 424242, 424242, 5},
	} {
		exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state,
				actual_media_start_ms, actual_media_end_ms, source_max_sequence)
			VALUES ($1, $2, 'fixed_interval', 60, $3, $4, $5, $6, $7, $8)`,
			ch.id, edges, ch.start, ch.start+60000, ch.state, ch.actualStart, ch.actualEnd, ch.maxSeq)
	}
	left, err := q.ListDVRDiagnosisLeftOutSegments(ctx, edges, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0] != (DVRDiagnosisLeftOutSegment{ChapterID: "edge-last", Sequence: 5, SegmentName: "edgef", MediaStartMs: 388242, MediaEndMs: 412242, Status: "reclaimed", ChapterLeftOut: 1}) {
		t.Fatalf("left-out segments = %+v, want only sequence 5 of edge-last", left)
	}

	// The limit holds per chapter: a later chapter lacking more segments than
	// the limit does not hide an earlier one lacking a single segment, and each
	// carries its own total.
	const limits = "diagdvr0000000000000000000000003"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'dvr', '00000000-0000-0000-0000-00000000000b', 'completed')`, limits)
	for seq, start := range []int64{0, 10000, 60000, 70000, 80000, 90000} {
		exec(`INSERT INTO foghorn.dvr_segments (artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, size_bytes, s3_key, status)
			VALUES ($1, $2, $3, $4, $5, 10000, 100, 'k', 'uploaded')`, limits, "limit"+string(rune('a'+seq)), int64(seq), start, start+10000)
	}
	exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state,
			actual_media_start_ms, actual_media_end_ms, source_max_sequence)
		VALUES ('limit-early', $1, 'fixed_interval', 60, 0, 60000, 'frozen', 0, 10000, 0),
		       ('limit-late', $1, 'fixed_interval', 60, 60000, 120000, 'frozen', 60000, 70000, 2)`, limits)
	perChapter, err := q.ListDVRDiagnosisLeftOutSegments(ctx, limits, 2)
	if err != nil {
		t.Fatal(err)
	}
	wantPerChapter := []DVRDiagnosisLeftOutSegment{
		{ChapterID: "limit-early", Sequence: 1, SegmentName: "limitb", MediaStartMs: 10000, MediaEndMs: 20000, Status: "uploaded", ChapterLeftOut: 1},
		{ChapterID: "limit-late", Sequence: 3, SegmentName: "limitd", MediaStartMs: 70000, MediaEndMs: 80000, Status: "uploaded", ChapterLeftOut: 3},
		{ChapterID: "limit-late", Sequence: 4, SegmentName: "limite", MediaStartMs: 80000, MediaEndMs: 90000, Status: "uploaded", ChapterLeftOut: 3},
	}
	if len(perChapter) != len(wantPerChapter) {
		t.Fatalf("left-out segments with a limit of 2 per chapter = %+v, want %+v", perChapter, wantPerChapter)
	}
	for i := range wantPerChapter {
		if perChapter[i] != wantPerChapter[i] {
			t.Fatalf("left-out segments with a limit of 2 per chapter = %+v, want %+v", perChapter, wantPerChapter)
		}
	}
}
