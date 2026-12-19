//go:build schema_verify

package jobs

import (
	"slices"
	"testing"

	"frameworks/api_balancing/internal/control"
)

// A finalize a node refused because its processing slots were full spends no
// attempt: the chapter is back in 'closed' with its finalize budget as it was,
// dispatchable again at once when it had not failed before, and still waiting
// out the backoff of an earlier real failure when it had. The attempt number
// itself advanced and keeps fencing reports of the refused attempt.
func TestCapacityRefusedChapterFinalizeSpendsNoAttempt_RealPG(t *testing.T) {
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
	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
		VALUES ('refuse-dvr', 'dvr', $1, 'completed')`, tenant)
	const failure = "chapter finalize readiness failed: processing stream did not boot"
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state,
		 finalize_attempts, finalize_attempts_at_reset, last_failure_reason, last_finalize_ended_at)
		VALUES ('refuse-fresh', 'refuse-dvr', 'fixed_interval', 60, 0, 60000, 'closed', 0, 0, NULL, NULL),
		       ('refuse-failed', 'refuse-dvr', 'fixed_interval', 60, 60000, 120000, 'closed', 1, 0, $1, NOW())`, failure)

	refuse := func(chapterID string) int32 {
		t.Helper()
		attempt, ok, err := control.MarkChapterFinalizing(ctx, chapterID, "", tenant, "edge-eu-1", "", 0, nil, chapterFinalizationMinTimeout)
		if err != nil || !ok {
			t.Fatalf("claim %s: ok=%v err=%v", chapterID, ok, err)
		}
		changed, err := control.RefuseChapterFinalizeForCapacity(ctx, chapterID, "edge-eu-1", attempt)
		if err != nil || !changed {
			t.Fatalf("refuse %s: changed=%v err=%v", chapterID, changed, err)
		}
		return attempt
	}
	freshAttempt := refuse("refuse-fresh")
	refuse("refuse-failed")
	// A second refusal of the same chapter still spends nothing.
	freshAttempt = refuse("refuse-fresh")

	read := func(chapterID string) (state string, attempts, atReset int32, reason string) {
		t.Helper()
		var r *string
		if err := conn.QueryRowContext(ctx, `SELECT state, finalize_attempts, finalize_attempts_at_reset, last_failure_reason
			FROM foghorn.dvr_chapters WHERE chapter_id = $1`, chapterID).Scan(&state, &attempts, &atReset, &r); err != nil {
			t.Fatal(err)
		}
		if r != nil {
			reason = *r
		}
		return state, attempts, atReset, reason
	}
	if state, attempts, atReset, reason := read("refuse-fresh"); state != "closed" || attempts != 2 || attempts-atReset != 0 || reason != "" {
		t.Fatalf("refused fresh chapter state=%s attempts=%d at_reset=%d reason=%q, want closed with 2 attempts, none counted", state, attempts, atReset, reason)
	}
	if state, attempts, atReset, reason := read("refuse-failed"); state != "closed" || attempts != 2 || attempts-atReset != 1 || reason != failure {
		t.Fatalf("refused failed chapter state=%s attempts=%d at_reset=%d reason=%q, want closed with only its earlier failure counted and kept", state, attempts, atReset, reason)
	}

	rows, err := listChaptersToFinalize(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ChapterID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"refuse-fresh"}) {
		t.Fatalf("chapters the queue dispatches = %v, want only [refuse-fresh]: the other still waits out its earlier failure", ids)
	}

	// A late report of the refused attempt is fenced: the chapter is no longer
	// finalizing under it.
	if changed, err := control.RetryChapterFinalize(ctx, "refuse-fresh", "late", "edge-eu-1", freshAttempt); err != nil || changed {
		t.Fatalf("late report of the refused attempt changed=%v err=%v, want fenced", changed, err)
	}
}
