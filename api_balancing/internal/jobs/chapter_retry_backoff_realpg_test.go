//go:build schema_verify

package jobs

import (
	"slices"
	"testing"

	"frameworks/api_balancing/internal/control"
)

// A chapter whose finalize attempt failed is not dispatched again at once: it
// waits retry backoff after its last attempt ended, doubling per failure since
// its last reset, so a node that fails every chapter for a while does not burn
// their attempt budgets within minutes (prod edge-eu-1 2026-12-17: an operator
// reset of ~50 chapters on an overloaded edge ran five attempts per chapter
// in 15-22 minutes and failed every chapter permanently). A fresh chapter and
// one just reset are dispatched at once.
func TestFailedChapterAttemptWaitsRetryBackoff_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prev := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prev) })
	ctx := t.Context()

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
		VALUES ('backoff-dvr', 'dvr', 'aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa', 'completed')`)
	chapter := func(id string, attempts, atReset int, reason string, endedMinutesAgo int) {
		t.Helper()
		exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state,
			 finalize_attempts, finalize_attempts_at_reset, last_failure_reason, last_finalize_ended_at)
			VALUES ($1, 'backoff-dvr', 'fixed_interval', 60, $2::bigint, $2::bigint + 60000, 'closed',
			        $3, $4, NULLIF($5, ''),
			        CASE WHEN $6::int < 0 THEN NULL ELSE NOW() - make_interval(mins => $6::int) END)`,
			id, int64(len(id))*60000, attempts, atReset, reason, endedMinutesAgo)
	}
	const failure = "chapter finalize readiness failed: processing stream did not boot"
	chapter("fresh", 0, 0, "", -1)
	chapter("just-reset", 5, 5, "", 30)
	chapter("first-failure-now", 1, 0, failure, 0)
	chapter("first-failure-waited", 1, 0, failure, int(chapterFinalizationRetryBackoff.Minutes())+1)
	chapter("second-failure-waiting", 2, 0, failure, int(chapterFinalizationRetryBackoff.Minutes())+1)
	chapter("second-failure-waited", 3, 1, failure, int(2*chapterFinalizationRetryBackoff.Minutes())+1)
	chapter("after-reset-failure-now", 6, 5, failure, 0)
	chapter("capped-backoff-waited", 12, 0, failure, int(chapterFinalizationRetryBackoffMax.Minutes())+1)

	rows, err := listChaptersToFinalize(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ChapterID)
	}
	slices.Sort(ids)
	want := []string{"capped-backoff-waited", "first-failure-waited", "fresh", "just-reset", "second-failure-waited"}
	if !slices.Equal(ids, want) {
		t.Fatalf("chapters the queue dispatches = %v, want %v (a failed attempt waits its retry backoff)", ids, want)
	}
}
