//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const ledgerTenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

type ledgerFixture struct {
	t    *testing.T
	conn *sql.DB
}

func newLedgerFixture(t *testing.T) ledgerFixture {
	conn := startRealPGForCleanup(t)
	prev := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prev) })
	return ledgerFixture{t: t, conn: conn}
}

func (f ledgerFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.conn.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
}

// recording inserts a completed DVR with a ready chapter playback artifact and
// one chapter over [0, 60000) in the given state, whose artifact spans
// [0, 6000) through sequence 1 when maxSequence is set.
func (f ledgerFixture) recording(dvr, chapterState string, maxSequence any, reclaimStarted bool) {
	f.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
		VALUES ($1, 'dvr', $2, 'completed')`, dvr, ledgerTenant)
	f.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3)`, dvr+"-pb", ledgerTenant, dvr+"-ch")
	f.exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, has_gaps, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, frozen_at, reclaim_started_at)
		VALUES ($1, $2, 'fixed_interval', 60, 0, 60000, $3, 1, $4, $5, false, 0, 6000, $6, '{}',
		        NOW() - INTERVAL '1 hour', CASE WHEN $7 THEN NOW() - INTERVAL '1 hour' END)`,
		dvr+"-ch", dvr, chapterState, dvr+"-pb", dvr+"-pid", maxSequence, reclaimStarted)
}

// segment inserts a 3 s segment at sequence seq.
func (f ledgerFixture) segment(dvr, name string, seq int64, status string, dropReason any) {
	f.exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason)
		VALUES ($1, $2, $3::bigint, $3::bigint * 3000, $3::bigint * 3000 + 3000, 3000, 'dvr/' || $2, $4, $5)`, dvr, name, seq, status, dropReason)
}

func (f ledgerFixture) status(dvr, name string) string {
	f.t.Helper()
	var status, reason string
	if err := f.conn.QueryRowContext(f.t.Context(), `SELECT status, COALESCE(drop_reason, '') FROM foghorn.dvr_segments
		WHERE artifact_hash = $1 AND segment_name = $2`, dvr, name).Scan(&status, &reason); err != nil {
		f.t.Fatal(err)
	}
	if reason == "" {
		return status
	}
	return status + "/" + reason
}

func (f ledgerFixture) chapterState(dvr string) string {
	f.t.Helper()
	var state string
	if err := f.conn.QueryRowContext(f.t.Context(), `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = $1`,
		dvr+"-ch").Scan(&state); err != nil {
		f.t.Fatal(err)
	}
	return state
}

func (f ledgerFixture) want(dvr string, statuses map[string]string) {
	f.t.Helper()
	for name, want := range statuses {
		if got := f.status(dvr, name); got != want {
			f.t.Errorf("segment %s = %s, want %s", name, got, want)
		}
	}
}

// 'reclaimed' claims both copies of a segment are gone. Phase B records it
// only for a row whose local copy is known gone; a presumed loss
// (upload_unfinished) is first deleted on its node, whose acknowledgement
// records the local delete. A late upload of a reclaimed row stores it again
// and returns its reclaimed chapter to 'frozen'. Prod 2026-12: DVR
// 20261210153911076e9fc4489e7ff9 had all 77 rows reclaimed while edge-us-1
// held the files and 73 objects were in S3.
func TestReclaimedLedgerRowsDescribeDeletedCopies_RealPG(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := t.Context()
	const dvr = "ledger-dvr"
	f.recording(dvr, "frozen", int64(1), true)
	f.segment(dvr, "acked.ts", 0, "deleted_local", "chapter_reclaim")
	f.segment(dvr, "presumed.ts", 1, "lost_local", "upload_unfinished")
	f.segment(dvr, "expired.ts", 2, "lost_local", "retention_expired")
	f.segment(dvr, "reported.ts", 3, "lost_local", "missing_pre_upload")

	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: f.conn, Logger: logging.NewLogger()})
	if err := s.markSegmentsReclaimed(ctx, dvr, []string{"acked.ts", "presumed.ts", "expired.ts", "reported.ts"}); err != nil {
		t.Fatal(err)
	}
	f.want(dvr, map[string]string{
		"acked.ts":    "reclaimed/chapter_reclaim",
		"presumed.ts": "lost_local/upload_unfinished",
		"expired.ts":  "lost_local/retention_expired",
		"reported.ts": "reclaimed/missing_pre_upload",
	})

	// Phase A's order deletes the presumed loss on its node, which reports it.
	if _, err := foghorndb.New(f.conn).MarkDVRSegmentsDropped(ctx, foghorndb.MarkDVRSegmentsDroppedParams{
		TargetStatus: "deleted_local", DropReason: "chapter_reclaim", WasUploaded: true,
		ArtifactHash: dvr, SegmentNames: []string{"presumed.ts"}, ReportingNode: "node-1", TenantID: ledgerTenant,
	}); err != nil {
		t.Fatal(err)
	}
	f.want(dvr, map[string]string{"presumed.ts": "deleted_local/chapter_reclaim"})

	// A late upload of a reclaimed row stores it and reopens its chapter.
	f.exec(`UPDATE foghorn.dvr_chapters SET state = 'reclaimed' WHERE chapter_id = $1`, dvr+"-ch")
	marked, err := foghorndb.New(f.conn).MarkDVRSegmentsUploaded(ctx, foghorndb.MarkDVRSegmentsUploadedParams{
		ArtifactHash: dvr, SegmentNames: []string{"acked.ts"}, SegmentSizes: []int64{4096},
		ReportingNode: "node-1", TenantID: ledgerTenant,
	})
	if err != nil {
		t.Fatal(err)
	}
	if marked.MarkedSegments != 1 {
		t.Fatalf("a late upload of a reclaimed segment marked %d rows, want 1", marked.MarkedSegments)
	}
	f.want(dvr, map[string]string{"acked.ts": "uploaded"})
	if _, err := control.RefinalizeChaptersForStoredSegments(ctx, ledgerTenant, dvr, "", []string{"acked.ts"}); err != nil {
		t.Fatal(err)
	}
	if got := f.chapterState(dvr); got != "frozen" {
		t.Fatalf("chapter owning a segment stored after its reclaim is %s, want frozen so reclaim deletes it again", got)
	}
}

// Rows reclaimed before reclaim checked the chapter artifact, or without a
// local delete, are corrected from storage: an object that exists makes the
// row stored, a missing one returns it to lost_local with its reason. When
// every segment the chapter owns is stored again, the chapter is finalized
// again with all of them.
func TestReclaimedSegmentRepairRebuildsTheChapterFromStorage_RealPG(t *testing.T) {
	f := newLedgerFixture(t)
	const dvr = "repair-dvr"
	f.recording(dvr, "reclaimed", int64(1), true)
	f.segment(dvr, "0.ts", 0, "reclaimed", "upload_unfinished")
	f.segment(dvr, "1.ts", 1, "reclaimed", "upload_unfinished")
	f.segment(dvr, "2.ts", 2, "reclaimed", "upload_unfinished")
	f.segment(dvr, "3.ts", 3, "reclaimed", "upload_unfinished")
	objects := &fakeObjectChecker{objects: map[string]bool{"dvr/0.ts": true, "dvr/1.ts": true, "dvr/2.ts": true, "dvr/3.ts": true}}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: f.conn, Logger: logging.NewLogger(), S3Exists: objects})

	s.repairMisreclaimedSegments(t.Context())

	f.want(dvr, map[string]string{"0.ts": "uploaded", "1.ts": "uploaded", "2.ts": "uploaded", "3.ts": "uploaded"})
	if got := f.chapterState(dvr); got != "closed" {
		t.Fatalf("chapter whose every segment is stored again is %s, want closed for a full rebuild", got)
	}
}

// A held segment reclaim truly deleted keeps the chapter from being rebuilt:
// the rebuild would lose it. The segments the artifact lacks are corrected
// anyway, and a lacking one without an object stays awaited, so the node that
// may still hold it can upload it.
func TestReclaimedSegmentRepairKeepsAHeldDeletedSegment_RealPG(t *testing.T) {
	f := newLedgerFixture(t)
	const dvr = "repair-held-dvr"
	f.recording(dvr, "reclaimed", int64(1), true)
	f.segment(dvr, "0.ts", 0, "reclaimed", "chapter_reclaim")
	f.segment(dvr, "1.ts", 1, "reclaimed", "chapter_reclaim")
	f.segment(dvr, "2.ts", 2, "reclaimed", "upload_unfinished")
	f.segment(dvr, "3.ts", 3, "reclaimed", "upload_unfinished")
	f.segment(dvr, "4.ts", 4, "reclaimed", "chapter_reclaim")
	objects := &fakeObjectChecker{objects: map[string]bool{"dvr/2.ts": true}}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: f.conn, Logger: logging.NewLogger(), S3Exists: objects})

	s.repairMisreclaimedSegments(t.Context())

	f.want(dvr, map[string]string{
		"0.ts": "reclaimed/chapter_reclaim",
		"1.ts": "reclaimed/chapter_reclaim",
		"2.ts": "uploaded",
		"3.ts": "lost_local/upload_unfinished",
		"4.ts": "lost_local/chapter_reclaim",
	})
	if got := f.chapterState(dvr); got != "frozen" {
		t.Fatalf("chapter is %s, want frozen: it keeps its version and reclaim looks at it again", got)
	}
	if len(objects.looked) != 3 {
		t.Fatalf("looked up %v, want only the rows the artifact lacks or never deleted locally", objects.looked)
	}
}

// A recording of several weeks holds hundreds of thousands of segments and
// thousands of chapters. Its last segments are corrected within a few passes,
// and no statement comes near its time limit. Prod 2026-12: listing one long
// recording whole timed out on every pass, so the walk never left it.
func TestReclaimedSegmentRepairFinishesALongRecording_RealPG(t *testing.T) {
	f := newLedgerFixture(t)
	const dvr, segments, chapters = "repair-long-dvr", 60_000, 6_000
	f.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'dvr', $2, 'completed')`, dvr, ledgerTenant)
	f.exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts, has_gaps,
		 actual_media_start_ms, actual_media_end_ms, source_max_sequence, source_omitted_sequences, frozen_at, reclaim_started_at)
		SELECT 'long-ch-' || i, $1, 'fixed_interval', 30, i * 30000, (i + 1) * 30000, 'reclaimed', 1, false,
		       i * 30000, (i + 1) * 30000, (i + 1) * 10 - 1, '{}', NOW(), NOW()
		FROM generate_series(0::bigint, $2::bigint - 1) AS i`, dvr, chapters)
	f.exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason)
		SELECT $1, i || '.ts', i, i * 3000, i * 3000 + 3000, 3000, 'dvr/' || i || '.ts', 'reclaimed', 'chapter_reclaim'
		FROM generate_series(0::bigint, $2::bigint - 1) AS i`, dvr, segments)
	f.exec(`UPDATE foghorn.dvr_segments SET drop_reason = 'upload_unfinished' WHERE artifact_hash = $1 AND sequence >= $2`, dvr, segments-1)
	f.exec(`ANALYZE foghorn.dvr_segments`)
	f.exec(`ANALYZE foghorn.dvr_chapters`)
	objects := &fakeObjectChecker{}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: f.conn, Logger: logging.NewLogger(), S3Exists: objects})

	const last = "59999.ts"
	for pass := 1; f.status(dvr, last) != "lost_local/upload_unfinished"; pass++ {
		if pass > 20 {
			t.Fatalf("last segment is %s after 20 passes", f.status(dvr, last))
		}
		started := time.Now()
		s.repairMisreclaimedSegments(t.Context())
		if took := time.Since(started); took > 5*time.Second {
			t.Fatalf("pass %d took %s", pass, took)
		}
	}
	if !slices.Equal(objects.looked, []string{"dvr/" + last}) {
		t.Fatalf("looked up %v, want the presumed loss only", objects.looked)
	}
}

// A frozen chapter without source_max_sequence is finalized again while every
// segment it owns is stored, and kept as it is when one is not.
func TestUnprovenancedChapterFinalizedAgainOnlyWithItsWholeSource_RealPG(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.recording("legacy-ok", "frozen", nil, false)
	f.segment("legacy-ok", "0.ts", 0, "uploaded", nil)
	f.segment("legacy-ok", "1.ts", 1, "uploaded", nil)
	f.recording("legacy-gap", "frozen", nil, false)
	f.segment("legacy-gap", "0.ts", 0, "uploaded", nil)
	f.segment("legacy-gap", "1.ts", 1, "reclaimed", "chapter_reclaim")

	if got, err := control.RequeueUnprovenancedChapter(ctx, ledgerTenant, "legacy-ok", "legacy-ok-ch"); err != nil || len(got) != 1 {
		t.Fatalf("requeue = %v, %v; want the chapter finalized again", got, err)
	}
	if got := f.chapterState("legacy-ok"); got != "closed" {
		t.Fatalf("chapter with its whole source stored is %s, want closed", got)
	}
	if got, err := control.RequeueUnprovenancedChapter(ctx, ledgerTenant, "legacy-gap", "legacy-gap-ch"); err != nil || len(got) != 0 {
		t.Fatalf("requeue = %v, %v; want nothing: a rebuild would lose a reclaimed segment", got, err)
	}
	if got := f.chapterState("legacy-gap"); got != "frozen" {
		t.Fatalf("chapter missing a source segment is %s, want frozen", got)
	}
}
