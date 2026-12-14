//go:build schema_verify

package jobs

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A chapter that exhausted its finalize attempts is never picked by the queue
// again. An operator reset returns it, and its failed playback artifact, to the
// state the queue dispatches from; the queue then runs it under a fresh attempt
// budget while finalize_attempts keeps counting, and the next claim finalizes.
func TestOperatorResetRequeuesFailedChapter_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prev := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prev) })
	ctx := t.Context()

	const (
		tenant      = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		otherTenant = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
		dvr         = "reset-dvr"
		deletedDVR  = "reset-dvr-deleted"
		playback    = "reset-chapter-playback"
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
		VALUES ($1, 'dvr', $3, 'completed'), ($2, 'dvr', $3, 'deleted')`, dvr, deletedDVR, tenant)
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, error_message)
		VALUES ($1, 'vod', $2, 'failed', 'dvr_chapter', 'reset-perm', 'max attempts (5) exceeded')`, playback, tenant)
	// The recording origin is offline and the chapter's segment is still local
	// to it, so a dispatch that passes the attempt budget waits for the origin
	// instead of sending a job.
	exec(`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, last_seen_at) VALUES ($1, 'origin-offline', NOW())`, dvr)
	nowMs := time.Now().UnixMilli()
	exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
		VALUES ($1, '1.ts', 1, $2::bigint, $2::bigint + 6000, 6000, 'dvr/1.ts', 'pending')`, dvr, nowMs-60000)
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, last_failure_reason)
		VALUES ('reset-perm', $1, 'fixed_interval', 60, $2::bigint, $2::bigint + 60000, 'failed_permanent', 5,
		        $3, 'max attempts (5) exceeded'),
		       ('reset-src', $1, 'fixed_interval', 60, $2::bigint - 60000, $2::bigint, 'failed_source_missing', 1,
		        NULL, 'chapter range has no segments'),
		       ('reset-done', $1, 'fixed_interval', 60, $2::bigint - 120000, $2::bigint - 60000, 'finalized', 1,
		        NULL, NULL),
		       ('reset-deleted', $4, 'fixed_interval', 60, 0, 60000, 'failed_permanent', 5, NULL, NULL)`,
		dvr, nowMs-60000, playback, deletedDVR)

	queued := func() []control.DVRChapterRow {
		t.Helper()
		rows, err := control.ListChaptersNeedingFinalization(ctx, 50, chapterFinalizationMinTimeout, chapterFinalizationMaxTimeout)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	queuedIDs := func() []string {
		var ids []string
		for _, row := range queued() {
			ids = append(ids, row.ChapterID)
		}
		slices.Sort(ids)
		return ids
	}
	if ids := queuedIDs(); len(ids) != 0 {
		t.Fatalf("queue before reset = %v, want no failed chapter", ids)
	}

	reset := func(tenantID, dvrHash, chapterID string) []string {
		t.Helper()
		got, err := control.ResetFailedDVRChapters(ctx, tenantID, dvrHash, chapterID)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range got {
			ids = append(ids, c.ChapterID)
		}
		slices.Sort(ids)
		return ids
	}
	if ids := reset(otherTenant, dvr, ""); len(ids) != 0 {
		t.Fatalf("another tenant reset %v", ids)
	}
	if ids := reset(tenant, deletedDVR, ""); len(ids) != 0 {
		t.Fatalf("reset of a deleted recording reset %v", ids)
	}
	if ids := reset(tenant, dvr, "reset-perm"); !slices.Equal(ids, []string{"reset-perm"}) {
		t.Fatalf("single-chapter reset = %v, want [reset-perm]", ids)
	}
	if ids := reset(tenant, dvr, ""); !slices.Equal(ids, []string{"reset-src"}) {
		t.Fatalf("recording reset = %v, want only the remaining failed chapter [reset-src]", ids)
	}
	if ids := queuedIDs(); !slices.Equal(ids, []string{"reset-perm", "reset-src"}) {
		t.Fatalf("queue after reset = %v, want [reset-perm reset-src]", ids)
	}

	var state string
	var attempts, atReset int32
	var node sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT state, finalize_attempts, finalize_attempts_at_reset, finalize_node_id
		FROM foghorn.dvr_chapters WHERE chapter_id = 'reset-perm'`).Scan(&state, &attempts, &atReset, &node); err != nil {
		t.Fatal(err)
	}
	if state != "closed" || attempts != 5 || atReset != 5 || node.Valid {
		t.Fatalf("reset chapter state=%s attempts=%d at_reset=%d node=%v, want closed 5 5 NULL", state, attempts, atReset, node)
	}
	var artifactStatus string
	var artifactError sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT status, error_message FROM foghorn.artifacts WHERE artifact_hash = $1`,
		playback).Scan(&artifactStatus, &artifactError); err != nil {
		t.Fatal(err)
	}
	if artifactStatus != "finalizing" || artifactError.Valid {
		t.Fatalf("playback artifact status=%s error=%v, want finalizing without error", artifactStatus, artifactError)
	}
	if err := conn.QueryRowContext(ctx, `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = 'reset-done'`).Scan(&state); err != nil || state != "finalized" {
		t.Fatalf("finalized chapter state=%s err=%v, want it untouched", state, err)
	}

	q := &ChapterFinalizationQueue{db: conn, logger: logging.NewLogger()}
	for _, c := range queued() {
		if c.ChapterID != "reset-perm" {
			continue
		}
		if err := q.dispatchChapter(ctx, c); err != nil {
			t.Fatalf("dispatch reset chapter: %v", err)
		}
	}
	if err := conn.QueryRowContext(ctx, `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = 'reset-perm'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "closed" {
		t.Fatalf("reset chapter after dispatch = %s, want closed awaiting its origin, not failed again on the old attempt count", state)
	}

	attempt, ok, err := control.MarkChapterFinalizing(ctx, "reset-perm", playback, tenant, "origin-offline", "", 0, nil, chapterFinalizationMinTimeout)
	if err != nil || !ok || attempt != 6 {
		t.Fatalf("claim after reset attempt=%d ok=%v err=%v, want attempt 6", attempt, ok, err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	finalized, err := control.MarkChapterFinalizedTx(ctx, tx, "reset-perm", attempt, 1, false, nowMs-60000, nowMs-54000)
	if err != nil || finalized != 1 {
		_ = tx.Rollback()
		t.Fatalf("finalize after reset rows=%d err=%v, want 1", finalized, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
