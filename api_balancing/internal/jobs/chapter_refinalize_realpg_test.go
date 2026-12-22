//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A chapter finalized while one of its segments was still only on the
// recording node keeps serving that version, and is finalized again once the
// segment reaches storage: the requeue returns it to closed with its playback
// artifact still ready, the next build holds the segment, and the chapter
// settles without gaps. Reclaim never deletes the left-out segment meanwhile.
func TestChapterFinalizedAgainOnceALeftOutSegmentIsStored_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prev := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prev) })
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(_ context.Context, key string) (string, error) { return "https://s3.example/" + key, nil }
	ctx := t.Context()

	const (
		tenant   = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		dvr      = "refinalize-dvr"
		playback = "refinalize-playback"
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
		VALUES ($1, 'dvr', $2, 'completed')`, dvr, tenant)
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', 'refinalize-ch')`, playback, tenant)
	exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason)
		VALUES ($1, '0.ts', 0, 0, 3000, 3000, 'dvr/0.ts', 'uploaded', NULL),
		       ($1, '1.ts', 1, 3000, 6000, 3000, 'dvr/1.ts', 'lost_local', 'upload_unfinished'),
		       ($1, '2.ts', 2, 6000, 9000, 3000, 'dvr/2.ts', 'uploaded', NULL)`, dvr)
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, has_gaps, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, frozen_at)
		VALUES ('refinalize-ch', $1, 'fixed_interval', 60, 0, 60000, 'frozen', 1,
		        $2, 'refinalize-pid', true, 0, 9000, 2, '{1}', NOW())`, dvr, playback)

	refinalize := func(names ...string) []string {
		t.Helper()
		got, err := control.RefinalizeChaptersForStoredSegments(ctx, tenant, dvr, "", names)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range got {
			ids = append(ids, c.ChapterID)
		}
		return ids
	}
	if ids := refinalize("0.ts"); len(ids) != 0 {
		t.Fatalf("a stored segment the artifact holds requeued %v", ids)
	}

	// Reclaim keeps the left-out segment's source while it can still arrive.
	s := &ChapterReclaimSweep{db: conn, logger: logging.NewLogger()}
	chapter := control.DVRChapterRow{ChapterID: "refinalize-ch", ArtifactHash: dvr, StartMs: 0, EndMs: 60000, State: "frozen",
		SourceMaxSequence: sql.NullInt64{Int64: 1 << 40, Valid: true}}
	if settled, err := s.chapterSourceSettled(ctx, chapter); err != nil || settled {
		t.Fatalf("source settled=%v err=%v while a left-out segment can still arrive, want false", settled, err)
	}
	unsettled, err := s.listReclaimCandidates(ctx, dvr, 0, 60000, []string{"uploaded", "lost_local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range unsettled {
		if want := row.SegmentName != "1.ts"; segmentInChapterArtifact(row) != want {
			t.Fatalf("segmentInChapterArtifact(%s) = %v, want %v", row.SegmentName, !want, want)
		}
	}

	// The upload report of a segment presumed lost when FinalizeDVR's upload
	// window closed stores it.
	if marked, _, err := control.MarkDVRSegmentsUploaded(ctx, tenant, dvr, "node-1", []string{"1.ts"}, []int64{1000}); err != nil || marked != 1 {
		t.Fatalf("upload report of the presumed-lost segment marked %d err %v, want 1", marked, err)
	}
	if ids := refinalize("1.ts"); !slices.Equal(ids, []string{"refinalize-ch"}) {
		t.Fatalf("requeue after the left-out segment stored = %v, want [refinalize-ch]", ids)
	}
	var state, artifactStatus string
	if err := conn.QueryRowContext(ctx, `SELECT c.state, a.status FROM foghorn.dvr_chapters c
		JOIN foghorn.artifacts a ON a.artifact_hash = c.playback_artifact_hash WHERE c.chapter_id = 'refinalize-ch'`).
		Scan(&state, &artifactStatus); err != nil {
		t.Fatal(err)
	}
	if state != "closed" || artifactStatus != "ready" {
		t.Fatalf("requeued chapter state=%s artifact=%s, want closed with its artifact still ready", state, artifactStatus)
	}
	pid, err := foghorndb.New(conn).LatestPlayableDVRChapterID(ctx, dvr)
	if err != nil || !pid.Valid || pid.String != "refinalize-pid" {
		t.Fatalf("playback of the stopped recording = %v err %v, want refinalize-pid kept while it finalizes again", pid, err)
	}
	if ids := refinalize("1.ts"); len(ids) != 0 {
		t.Fatalf("a second report of the same upload requeued %v again", ids)
	}

	segments, err := control.ListDVRSegmentsOwnedByChapter(ctx, dvr, 0, 60000)
	if err != nil {
		t.Fatal(err)
	}
	q := &ChapterFinalizationQueue{db: conn, logger: logging.NewLogger()}
	refs, omitted, missing, err := q.buildSegmentRefs(segments, "")
	if err != nil || missing != 0 || len(omitted) != 0 || len(refs) != 3 {
		t.Fatalf("rebuild refs=%d omitted=%v missing=%d err=%v, want all three segments", len(refs), omitted, missing, err)
	}

	attempt, ok, err := control.MarkChapterFinalizing(ctx, "refinalize-ch", playback, tenant, "node-1", "", 2, omitted, chapterFinalizationMinTimeout)
	if err != nil || !ok || attempt != 2 {
		t.Fatalf("claim attempt=%d ok=%v err=%v, want attempt 2", attempt, ok, err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := control.MarkChapterFinalizedTx(ctx, tx, "refinalize-ch", attempt, 3, false, 0, 9000); err != nil || n != 1 {
		_ = tx.Rollback()
		t.Fatalf("finalize rows=%d err=%v, want 1", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var hasGaps bool
	var omittedAfter []byte
	if err := conn.QueryRowContext(ctx, `SELECT has_gaps, source_omitted_sequences::text FROM foghorn.dvr_chapters
		WHERE chapter_id = 'refinalize-ch'`).Scan(&hasGaps, &omittedAfter); err != nil {
		t.Fatal(err)
	}
	if hasGaps || string(omittedAfter) != "{}" {
		t.Fatalf("finalized again has_gaps=%v omitted=%s, want no gaps", hasGaps, omittedAfter)
	}

	// The new .mkv replaces the old one, so the old .dtsh no longer indexes it.
	exec(`UPDATE foghorn.artifacts SET dtsh_synced = true, dtsh_version = 7, active_dtsh_key = 'old.dtsh'
		WHERE artifact_hash = $1`, playback)
	if n, err := foghorndb.New(conn).FinalizeChapterPlaybackArtifact(ctx, foghorndb.FinalizeChapterPlaybackArtifactParams{
		SizeBytes: 1000, ArtifactHash: playback,
	}); err != nil || n != 1 {
		t.Fatalf("finalize playback artifact again rows=%d err=%v, want 1", n, err)
	}
	var dtshSynced bool
	var dtshKey sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT status, dtsh_synced, active_dtsh_key FROM foghorn.artifacts WHERE artifact_hash = $1`,
		playback).Scan(&artifactStatus, &dtshSynced, &dtshKey); err != nil {
		t.Fatal(err)
	}
	if artifactStatus != "ready" || dtshSynced || dtshKey.Valid {
		t.Fatalf("artifact finalized again status=%s dtsh_synced=%v dtsh_key=%v, want ready with its .dtsh to sync again", artifactStatus, dtshSynced, dtshKey)
	}
}

// A chapter whose reclaim started before its left-out segment reached storage
// is finalized again once its reclaim fence is stale, while every segment its
// artifact holds is still uploaded. Once reclaim took a held segment off its
// node, the storage object may be gone with the row not yet reclaimed, so the
// chapter keeps its version and reclaim goes on.
func TestChapterWithStaleReclaimFenceFinalizedAgain_RealPG(t *testing.T) {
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
	seed := func(dvr, fenceAge, heldStatus string) {
		t.Helper()
		playback := dvr + "-pb"
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
			VALUES ($1, 'dvr', $2, 'completed')`, dvr, tenant)
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
			VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3)`, playback, tenant, dvr+"-ch")
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, '0.ts', 0, 0, 3000, 3000, 'dvr/0.ts', $2),
			       ($1, '1.ts', 1, 3000, 6000, 3000, 'dvr/1.ts', 'uploaded')`, dvr, heldStatus)
		exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
			 playback_artifact_hash, playback_id, has_gaps, actual_media_start_ms, actual_media_end_ms,
			 source_max_sequence, source_omitted_sequences, frozen_at, reclaim_started_at)
			VALUES ($1, $2, 'fixed_interval', 60, 0, 60000, 'frozen', 1,
			        $3, $1, true, 0, 3000, 0, '{}', NOW(), NOW() - $4::interval)`, dvr+"-ch", dvr, playback, fenceAge)
	}
	requeue := func(dvr string) (ids []string, fenceCleared bool) {
		t.Helper()
		got, err := control.RefinalizeChaptersForStoredSegments(ctx, tenant, dvr, "", []string{"1.ts"})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range got {
			ids = append(ids, c.ChapterID)
		}
		var fence sql.NullTime
		if err := conn.QueryRowContext(ctx, `SELECT reclaim_started_at FROM foghorn.dvr_chapters WHERE chapter_id = $1`,
			dvr+"-ch").Scan(&fence); err != nil {
			t.Fatal(err)
		}
		return ids, !fence.Valid
	}

	seed("fence-fresh", "1 minute", "uploaded")
	if ids, _ := requeue("fence-fresh"); len(ids) != 0 {
		t.Fatalf("a chapter whose reclaim pass may still run requeued %v", ids)
	}
	seed("fence-stale", "10 minutes", "uploaded")
	if ids, cleared := requeue("fence-stale"); !slices.Equal(ids, []string{"fence-stale-ch"}) || !cleared {
		t.Fatalf("stale fence requeue = %v fence cleared=%v, want the chapter requeued with its fence cleared", ids, cleared)
	}
	seed("fence-stale-taken", "10 minutes", "deleted_local")
	if ids, _ := requeue("fence-stale-taken"); len(ids) != 0 {
		t.Fatalf("a chapter whose reclaim took a held segment off its node requeued %v", ids)
	}
}
