//go:build schema_verify

package jobs

import (
	"database/sql"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// seedUnchapteredRecording stores a recording whose one chapter, in the given
// state, was dispatched with the segments through sequence 1 covering
// [0, 9000): in-0 and in-2. gap-fill [3000, 6000) reached the ledger after the
// dispatch and tail [9000, 12000) is the lost tail the dispatch trimmed.
func seedUnchapteredRecording(t *testing.T, conn *sql.DB, hash, chapterState string) {
	t.Helper()
	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
		VALUES ($1, 'dvr', $2, 'completed_partial')`, hash, tenant)
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 actual_media_start_ms, actual_media_end_ms, source_max_sequence, finalize_node_id)
		VALUES ($1::text || '-chapter', $1::text, 'fixed_interval', 86400, 0, 20000, $2::text, 1,
		        CASE WHEN $2::text = 'frozen' THEN 0 END, CASE WHEN $2::text = 'frozen' THEN 9000 END, 1,
		        CASE WHEN $2::text = 'finalizing' THEN 'node-1' END)`, hash, chapterState)
	for _, seg := range []struct {
		name       string
		seq        int64
		start, end int64
		status     string
	}{
		{"in-0.ts", 0, 0, 3000, "uploaded"},
		{"in-2.ts", 1, 6000, 9000, "uploaded"},
		{"gap-fill.ts", 2, 3000, 6000, "uploaded"},
		{"tail.ts", 3, 9000, 12000, "pending"},
	} {
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, $2::text, $3, $4::bigint, $5::bigint, $5::bigint - $4::bigint, 'dvr/' || $2::text, $6)`,
			hash, seg.name, seg.seq, seg.start, seg.end, seg.status)
	}
}

// The reclaim listing names only the segments the frozen chapter's artifact
// holds; a segment recorded after the dispatch and the trimmed tail stay.
func TestChapterReclaimListsOnlyTheChapterArtifactsSegments_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const hash = "reclaim-unchaptered"
	seedUnchapteredRecording(t, conn, hash, "frozen")
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: conn, Logger: logging.NewLogger()})
	segments, err := s.listSegmentsAwaitingLocalDelete(t.Context(), hash, 0, 20000)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, segment := range segments {
		got = append(got, segment.name)
	}
	if want := []string{"in-0.ts", "in-2.ts"}; !slices.Equal(got, want) {
		t.Fatalf("reclaim lists %v, want only the chapter artifact's segments %v", got, want)
	}
}

// A chapter finalized without media its ledger holds records has_gaps, even
// when Helmsman saw no hole between the segments it was sent.
func TestChapterFinalizedWithoutLedgerMediaRecordsGaps_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const hash = "finalize-unchaptered"
	seedUnchapteredRecording(t, conn, hash, "finalizing")
	prev := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prev) })

	tx, err := conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	n, err := control.MarkChapterFinalizedTx(t.Context(), tx, hash+"-chapter", 1, 2, false, 0, 9000)
	if err != nil || n != 1 {
		_ = tx.Rollback()
		t.Fatalf("MarkChapterFinalizedTx = %d, %v", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var hasGaps bool
	if err := conn.QueryRowContext(t.Context(),
		`SELECT has_gaps FROM foghorn.dvr_chapters WHERE chapter_id = $1`, hash+"-chapter").Scan(&hasGaps); err != nil {
		t.Fatal(err)
	}
	if !hasGaps {
		t.Fatal("a chapter finalized without its gap-fill and tail segments must record has_gaps")
	}
}
