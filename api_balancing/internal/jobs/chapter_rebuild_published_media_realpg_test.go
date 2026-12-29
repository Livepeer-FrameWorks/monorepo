//go:build schema_verify

package jobs

import (
	"slices"
	"testing"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A segment stored into a chapter whose media is published gives the chapter
// a new version only while the ledger supplies every segment that media
// holds. Once reclaim took segments, or rows of the published media are gone
// from the ledger, a version built from the ledger would serve less than the
// published one; the chapter keeps its published media and its version.
func TestChapterRebuildNeverLosesPublishedMedia_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prev := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prev) })
	ctx := t.Context()

	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	// The published version holds four 3 s segments, 0-3 (12 s); the ledger
	// rows of those the case names in rows remain with the given status. The
	// arriving segment 'late.ts' covers 12-15 s, inside the chapter.
	seed := func(dvr, state string, rows map[string]string, spanStartMs, spanEndMs int64) {
		t.Helper()
		playback := dvr + "-pb"
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
			VALUES ($1, 'dvr', $2, 'completed')`, dvr, tenant)
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, duration_ms)
			VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3, 12000)`, playback, tenant, dvr+"-ch")
		for i, name := range []string{"0.ts", "1.ts", "2.ts", "3.ts"} {
			status, ok := rows[name]
			if !ok {
				continue
			}
			exec(`INSERT INTO foghorn.dvr_segments
				(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
				VALUES ($1, $2::text, $3::bigint, $4::bigint, $4::bigint + 3000, 3000, 'dvr/' || $2::text, $5::text)`, dvr, name, i, int64(i)*3000, status)
		}
		fence := "NULL"
		if state == "reclaimed" {
			fence = "NOW() - interval '1 hour'"
		}
		exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
			 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
			 source_max_sequence, source_omitted_sequences, frozen_at, reclaim_started_at)
			VALUES ($1, $2, 'fixed_interval', 60, 0, 60000, $3, 1,
			        $4, $1, 4, false, $5::bigint, $6::bigint, 3, '{}', NOW(), `+fence+`)`, dvr+"-ch", dvr, state, playback, spanStartMs, spanEndMs)
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes, uploaded_at)
			VALUES ($1, 'late.ts', 4, 12000, 15000, 3000, 'dvr/late.ts', 'uploaded', 1000, NOW())`, dvr)
	}
	rebuild := func(dvr string) (requeued []string, state string, publishedMs int64) {
		t.Helper()
		got, err := control.RefinalizeChaptersForStoredSegments(ctx, tenant, dvr, "", []string{"late.ts"})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range got {
			requeued = append(requeued, c.ChapterID)
		}
		if err := conn.QueryRowContext(ctx, `SELECT c.state, a.duration_ms FROM foghorn.dvr_chapters c
			JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash WHERE c.chapter_id = $1`, dvr+"-ch").
			Scan(&state, &publishedMs); err != nil {
			t.Fatal(err)
		}
		return requeued, state, publishedMs
	}
	// ledgerMs is the media the chapter's next version would hold: every
	// stored row of its range.
	ledgerMs := func(dvr string) int64 {
		t.Helper()
		var ms int64
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(duration_ms), 0) FROM foghorn.dvr_segments
			WHERE artifact_hash = $1 AND status IN ('uploaded', 'deleted_local') AND media_start_ms < 60000`, dvr).Scan(&ms); err != nil {
			t.Fatal(err)
		}
		return ms
	}

	sweep := &ChapterReclaimSweep{db: conn, logger: logging.NewLogger()}
	all := map[string]string{"0.ts": "uploaded", "1.ts": "uploaded", "2.ts": "uploaded", "3.ts": "uploaded"}
	// The built file's media may start a few ms after its first segment and
	// end a few ms before its last; the ledger still supplies all of it.
	for _, c := range []struct {
		dvr                string
		spanStart, spanEnd int64
	}{{"supplied", 0, 12000}, {"supplied-narrow", 7, 11991}} {
		seed(c.dvr, "frozen", all, c.spanStart, c.spanEnd)
		if ids, state, _ := rebuild(c.dvr); !slices.Equal(ids, []string{c.dvr + "-ch"}) || state != "closed" {
			t.Errorf("%s: chapter whose ledger supplies its published media: requeued %v state %s, want it finalized again", c.dvr, ids, state)
		}
	}

	cases := []struct {
		dvr, state string
		rows       map[string]string
	}{
		{"reclaimed-taken", "reclaimed", map[string]string{"0.ts": "reclaimed", "1.ts": "reclaimed", "2.ts": "reclaimed", "3.ts": "reclaimed"}},
		{"frozen-rows-gone", "frozen", map[string]string{"0.ts": "uploaded", "3.ts": "uploaded"}},
		{"reclaimed-rows-gone", "reclaimed", map[string]string{}},
		{"finalized-rows-gone", "finalized", map[string]string{"1.ts": "uploaded"}},
	}
	for _, c := range cases {
		seed(c.dvr, c.state, c.rows, 0, 12000)
		ids, state, published := rebuild(c.dvr)
		if len(ids) != 0 || state == "closed" {
			t.Errorf("%s: requeued %v (state %s): the next version would hold %d ms of the ledger, the published one holds %d ms",
				c.dvr, ids, state, ledgerMs(c.dvr), published)
		}
		if published != 12000 {
			t.Errorf("%s: published duration %d ms, want 12000", c.dvr, published)
		}
		// Reclaim never deletes the segment the published media lacks.
		candidates, err := sweep.listReclaimCandidates(ctx, c.dvr, 0, 60000, []string{"uploaded"})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range candidates {
			if row.SegmentName == "late.ts" && segmentInChapterArtifact(row) {
				t.Errorf("%s: reclaim counts late.ts as held by the published media, so it would delete it", c.dvr)
			}
		}
	}
}
