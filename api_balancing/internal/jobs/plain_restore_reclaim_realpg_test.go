//go:build schema_verify

package jobs

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
)

// plainRestoreFixture seeds a frozen chapter over [0, 60000) whose last
// finalize read sequences 0-5 over [0, 36000), the given rows (6 s segments
// at sequence*6000, objects under dvr/<name>), and a plain operator restore
// committed after that finalize that published restoredMs of media.
func plainRestoreFixture(t *testing.T, conn *sql.DB, dvr string, restoredMs int64, rows map[string]string) string {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
		VALUES ($1, 'dvr', $2, 'completed', 'live')`, dvr, ledgerTenant)
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3)`, dvr+"-pb", ledgerTenant, dvr+"-ch")
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at)
		VALUES ($1::text, $2, 'fixed_interval', 60, 0, 60000, 'frozen', 1, $3, $1::text, 6, false, 0, 36000, 5, '{}',
		        NOW() - INTERVAL '3 hours', NOW() - INTERVAL '3 hours')`, dvr+"-ch", dvr, dvr+"-pb")
	for seq, name := range []string{"0.ts", "1.ts", "2.ts", "3.ts", "4.ts", "5.ts"} {
		status, ok := rows[name]
		if !ok {
			continue
		}
		var reason any
		if status != "uploaded" {
			reason = "chapter_reclaim"
		}
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason,
			 size_bytes, uploaded_at)
			VALUES ($1::text, $2::text, $3::bigint, $3::bigint * 6000, $3::bigint * 6000 + 6000, 6000, 'dvr/' || $1::text || '/' || $2::text,
			        $4, $5, 10, NOW() - INTERVAL '4 hours')`, dvr, name, seq, status, reason)
	}
	attempt := "eeeeeeee-0000-0000-0000-" + dvr[len(dvr)-12:]
	exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
		backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms)
		VALUES ($1::uuid, $2, 'backup', $3::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day',
		        NOW() - INTERVAL '1 hour', $4::bigint)`, ledgerTenant, dvr+"-pb", attempt, restoredMs)
	return attempt
}

func segmentStatus(t *testing.T, conn *sql.DB, dvr, name string) string {
	t.Helper()
	var st string
	if err := conn.QueryRowContext(t.Context(), `SELECT status FROM foghorn.dvr_segments WHERE artifact_hash = $1 AND segment_name = $2`,
		dvr, name).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// A plain operator restore cannot say which segments its file holds. Until a
// settle records them, the chapter's provenance describes the version before
// it: the reclaim sweep treats no segment as held, deletes no copy, never
// marks the chapter reclaimed on the old provenance, and the splice listing
// counts every stored segment as lacking. Here the restored file is half as
// long as the version before, so segments 3-5, which the old provenance calls
// held, may exist nowhere else.
func TestPlainRestoreLeavesNoSegmentHeld_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prevDB := control.GetDB()
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(prevDB) })
	ctx := t.Context()
	const dvr = "plain-000000000001"
	all := map[string]string{"0.ts": "deleted_local", "1.ts": "deleted_local", "2.ts": "deleted_local",
		"3.ts": "deleted_local", "4.ts": "deleted_local", "5.ts": "deleted_local"}
	plainRestoreFixture(t, conn, dvr, 18000, all)

	listed, err := control.ListChaptersNeedingReclaim(ctx, 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(listed, func(c control.DVRChapterRow) bool { return c.ChapterID == dvr+"-ch" }) {
		t.Errorf("the reclaim sweep lists the chapter whose media a plain restore replaced")
	}
	deleted, ordered := reclaimOnce(t, conn, dvr, int64(5))
	if len(deleted) != 0 || len(ordered) != 0 {
		t.Errorf("the reclaim sweep deleted objects %v and ordered local deletes %v after a plain restore", deleted, ordered)
	}
	var state string
	if err = conn.QueryRowContext(ctx, `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = $1`, dvr+"-ch").Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "frozen" {
		t.Errorf("chapter is %s after the reclaim sweep, want frozen: its provenance describes the version before the restore", state)
	}
	for name := range all {
		if st := segmentStatus(t, conn, dvr, name); st != "deleted_local" {
			t.Errorf("%s is %s, want its stored copy kept", name, st)
		}
	}
	splice, err := control.ListDVRChaptersAwaitingSplice(ctx, ledgerTenant, dvr)
	if err != nil {
		t.Fatal(err)
	}
	if len(splice) != 1 || len(splice[0].Lacking) != len(all) {
		t.Errorf("awaiting splice %+v, want the chapter lacking all %d stored segments", splice, len(all))
	}
}
