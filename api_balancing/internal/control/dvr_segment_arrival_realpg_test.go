//go:build schema_verify

package control

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Every arrival of segment media goes through StoreArrivedDVRSegmentsTx: an
// absent row is inserted when it overlaps no row, a lost_local row takes the
// media when the timing matches it, a row that already holds media does not
// change, and a closed recording takes nothing. A stored end past the
// recording's end moves ended_at, and retention_until with it only while that
// was the recording's own retention.
func TestStoreArrivedDVRSegments_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	db = conn
	t.Cleanup(func() { db = prev })
	ctx := t.Context()

	const (
		tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		other  = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
		base   = int64(1_800_000_000_000)
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	// Rows: 0.ts [0,3) s uploaded, 1.ts [3,6) lost_local, 2.ts [9,12) uploaded;
	// the ledger lacks [6,9). The recording ended at 12 s.
	seed := func(dvr, status, retention string) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, started_at, ended_at,
			dvr_retention_days, retention_until)
			VALUES ($1, 'dvr', $2::uuid, $3::text, TIMESTAMP 'epoch' + $4::bigint * INTERVAL '1 millisecond',
			        TIMESTAMP 'epoch' + ($4::bigint + 12000) * INTERVAL '1 millisecond', 7, `+retention+`)`, dvr, tenant, status, base)
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason, size_bytes)
			VALUES ($1, '0.ts', 0, $2::bigint, $2::bigint + 3000, 3000, 'k/0.ts', 'uploaded', NULL, 10),
			       ($1, '1.ts', 1, $2::bigint + 3000, $2::bigint + 6000, 3000, 'k/1.ts', 'lost_local', 'missing_at_startup', NULL),
			       ($1, '2.ts', 2, $2::bigint + 9000, $2::bigint + 12000, 3000, 'k/2.ts', 'uploaded', NULL, 10)`, dvr, base)
	}
	seg := func(name string, startS, endS int64, stored bool) ArrivedDVRSegment {
		return ArrivedDVRSegment{SegmentName: name, MediaStartMs: base + startS*1000, MediaEndMs: base + endS*1000,
			DurationMs: (endS - startS) * 1000, SizeBytes: 20, S3Key: "k/" + name, Stored: stored, NodeID: "node-1"}
	}
	store := func(tenantID, dvr string, segments ...ArrivedDVRSegment) ArrivedDVRSegmentsResult {
		t.Helper()
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := StoreArrivedDVRSegmentsTx(ctx, tx, tenantID, dvr, segments)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return res
	}
	row := func(dvr, name string) (status string, seq int64, key string, size sql.NullInt64) {
		t.Helper()
		if err := conn.QueryRowContext(ctx, `SELECT status, sequence, s3_key, size_bytes FROM foghorn.dvr_segments
			WHERE artifact_hash = $1 AND segment_name = $2`, dvr, name).Scan(&status, &seq, &key, &size); err != nil {
			t.Fatalf("%s/%s: %v", dvr, name, err)
		}
		return
	}
	ends := func(dvr string) (endedMs int64, retentionMs sql.NullInt64) {
		t.Helper()
		if err := conn.QueryRowContext(ctx, `SELECT FLOOR(EXTRACT(EPOCH FROM ended_at) * 1000)::bigint,
			FLOOR(EXTRACT(EPOCH FROM retention_until) * 1000)::bigint FROM foghorn.artifacts WHERE artifact_hash = $1`, dvr).
			Scan(&endedMs, &retentionMs); err != nil {
			t.Fatal(err)
		}
		return
	}
	const day = int64(24 * 3600 * 1000)

	seed("arrive", "completed", "TIMESTAMP 'epoch' + ($4::bigint + 12000) * INTERVAL '1 millisecond' + INTERVAL '7 days'")
	res := store(tenant, "arrive",
		seg("gap.ts", 6, 9, true),     // fills the gap
		seg("1.ts", 3, 6, true),       // the lost row's media
		seg("0.ts", 0, 3, true),       // already stored
		seg("overlap.ts", 1, 4, true), // overlaps 0.ts and 1.ts
		seg("tail.ts", 12, 15, true),  // past the recording's end
	)
	if !slices.Equal(res.Inserted, []string{"gap.ts", "tail.ts"}) || !slices.Equal(res.Restored, []string{"1.ts"}) ||
		!slices.Equal(res.Stored, []string{"1.ts", "gap.ts", "tail.ts"}) {
		t.Fatalf("inserted %v restored %v stored %v, want [gap.ts tail.ts] [1.ts] [1.ts gap.ts tail.ts]", res.Inserted, res.Restored, res.Stored)
	}
	if err := res.Refused["overlap.ts"]; !errors.Is(err, ErrDVRSegmentTimingConflict) || len(res.Refused) != 1 {
		t.Fatalf("refused %v, want only overlap.ts as a timing conflict", res.Refused)
	}
	if res.Sequences["0.ts"] != 0 || res.Sequences["1.ts"] != 1 || res.Sequences["gap.ts"] != 3 || res.Sequences["tail.ts"] != 4 {
		t.Fatalf("sequences %v, want 0.ts 0, 1.ts 1, gap.ts 3, tail.ts 4", res.Sequences)
	}
	if status, seq, key, size := row("arrive", "1.ts"); status != "uploaded" || seq != 1 || key != "k/1.ts" || size.Int64 != 20 {
		t.Fatalf("restored lost row status=%s seq=%d key=%s size=%v, want uploaded 1 k/1.ts 20", status, seq, key, size)
	}
	if status, _, _, size := row("arrive", "0.ts"); status != "uploaded" || size.Int64 != 10 {
		t.Fatalf("row that held media changed: status=%s size=%v", status, size)
	}
	if ended, retention := ends("arrive"); ended != base+15000 || retention.Int64 != base+15000+7*day {
		t.Fatalf("ended_at %d retention %v, want %d and 7 days after", ended, retention, base+15000)
	}
	again := store(tenant, "arrive", seg("gap.ts", 6, 9, true), seg("1.ts", 3, 6, true), seg("tail.ts", 12, 15, true))
	if len(again.Inserted)+len(again.Restored)+len(again.Stored)+len(again.Refused) != 0 {
		t.Fatalf("second arrival of the same media changed %+v", again)
	}

	// A lost row whose media lasts other than the row refuses it; without a
	// stored object the row awaits its upload.
	seed("lost", "completed", "NULL")
	res = store(tenant, "lost", seg("1.ts", 3, 7, true))
	if !errors.Is(res.Refused["1.ts"], ErrDVRSegmentTimingConflict) {
		t.Fatalf("lost row with other timing: refused %v", res.Refused)
	}
	res = store(tenant, "lost", seg("1.ts", 3, 6, false), seg("tail.ts", 12, 15, false))
	if !slices.Equal(res.Restored, []string{"1.ts"}) || len(res.Stored) != 0 {
		t.Fatalf("unstored arrival restored %v stored %v, want [1.ts] and nothing stored", res.Restored, res.Stored)
	}
	if status, _, _, _ := row("lost", "1.ts"); status != "pending" {
		t.Fatalf("unstored lost row status %s, want pending", status)
	}
	if ended, retention := ends("lost"); ended != base+12000 || retention.Valid {
		t.Fatalf("unstored arrival moved ended_at %d retention %v", ended, retention)
	}

	// A held retention stays when the end moves.
	seed("held", "completed", "TIMESTAMP '2099-01-01'")
	store(tenant, "held", seg("tail.ts", 12, 15, true))
	if ended, retention := ends("held"); ended != base+15000 || retention.Int64 != 4070908800000 {
		t.Fatalf("held retention: ended_at %d retention %v, want the end moved and the retention kept", ended, retention)
	}

	// Closed recordings, and recordings of another tenant, take nothing.
	seed("deleted", "deleted", "NULL")
	seed("inactive", "completed", "NULL")
	exec(`INSERT INTO foghorn.tenant_authority_projection
		(tenant_id, authority_version, lifecycle, billing_decision, billing_model, valid_until)
		VALUES ($1, 1, 'inactive', 'inactive', 'unspecified', NOW() + INTERVAL '1 day')`, other)
	exec(`UPDATE foghorn.artifacts SET tenant_id = $1 WHERE artifact_hash = 'inactive'`, other)
	for _, c := range []struct{ tenant, dvr string }{{tenant, "deleted"}, {other, "inactive"}, {other, "arrive"}} {
		res = store(c.tenant, c.dvr, seg("gap.ts", 6, 9, true), seg("1.ts", 3, 6, true))
		if !errors.Is(res.Refused["gap.ts"], ErrDVRRecordingClosed) || !errors.Is(res.Refused["1.ts"], ErrDVRRecordingClosed) ||
			len(res.Inserted)+len(res.Restored) != 0 {
			t.Fatalf("%s/%s: %+v, want every segment refused as closed", c.tenant, c.dvr, res)
		}
	}
	for _, dvr := range []string{"deleted", "inactive"} {
		var rows int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM foghorn.dvr_segments WHERE artifact_hash = $1`, dvr).Scan(&rows); err != nil || rows != 3 {
			t.Fatalf("%s: %d rows (err %v), want the 3 seeded", dvr, rows, err)
		}
		if status, _, _, _ := row(dvr, "1.ts"); status != "lost_local" {
			t.Fatalf("%s: lost row became %s", dvr, status)
		}
	}
}

// Media stored past a recording's end gets a chapter: the last chapter's end
// moves through it and the chapter is finalized again with it. The periodic
// pass finalizes again a chapter whose rebuild after the arrival was lost, and
// a second pass finds nothing.
func TestArrivedDVRSegmentsGetAChapter_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	db = conn
	t.Cleanup(func() { db = prev })
	ctx := t.Context()

	const (
		tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		base   = int64(1_800_000_000_000)
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	seed := func(dvr string) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, started_at, ended_at,
			dvr_chapter_mode, dvr_chapter_interval, dvr_chapter_backfill_complete)
			VALUES ($1, 'dvr', $2::uuid, 'completed', TIMESTAMP 'epoch' + $3::bigint * INTERVAL '1 millisecond',
			        TIMESTAMP 'epoch' + ($3::bigint + 6000) * INTERVAL '1 millisecond', 'fixed_interval', 60, true)`, dvr, tenant, base)
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
			VALUES ($1, 'vod', $2::uuid, 'ready', 'dvr_chapter', $3::text)`, dvr+"-pb", tenant, dvr+"-ch")
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes)
			VALUES ($1, '0.ts', 0, $2::bigint, $2::bigint + 3000, 3000, 'k/0.ts', 'uploaded', 10),
			       ($1, '1.ts', 1, $2::bigint + 3000, $2::bigint + 6000, 3000, 'k/1.ts', 'uploaded', 10)`, dvr, base)
		exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
			 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
			 source_max_sequence, source_omitted_sequences, frozen_at)
			VALUES ($1, $2::text, 'fixed_interval', 60, $3::bigint, $3::bigint + 6000, 'frozen', 1, $4::text, $1, 2, false, $3::bigint, $3::bigint + 6000, 1, '{}', NOW())`,
			dvr+"-ch", dvr, base, dvr+"-pb")
	}
	chapter := func(dvr string) (state string, endMs int64) {
		t.Helper()
		if err := conn.QueryRowContext(ctx, `SELECT state, end_ms FROM foghorn.dvr_chapters WHERE chapter_id = $1`, dvr+"-ch").
			Scan(&state, &endMs); err != nil {
			t.Fatal(err)
		}
		return
	}
	arrive := func(dvr string) []string {
		t.Helper()
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := StoreArrivedDVRSegmentsTx(ctx, tx, tenant, dvr, []ArrivedDVRSegment{{
			SegmentName: "2.ts", MediaStartMs: base + 6000, MediaEndMs: base + 9000, DurationMs: 3000,
			SizeBytes: 10, S3Key: "k/2.ts", Stored: true,
		}})
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return res.Stored
	}

	seed("late")
	stored := arrive("late")
	rebuilt, err := RebuildChaptersForArrivedDVRSegments(ctx, tenant, "late", stored)
	if err != nil {
		t.Fatal(err)
	}
	if state, end := chapter("late"); len(rebuilt.Requeued) != 1 || state != "closed" || end != base+9000 {
		t.Fatalf("late segment: requeued %v, chapter %s ending %d, want the chapter extended to %d and finalized again",
			rebuilt.Requeued, state, end, base+9000)
	}

	// The rebuild after the arrival never ran: the periodic pass does it once.
	seed("lost-trigger")
	arrive("lost-trigger")
	exec(`UPDATE foghorn.dvr_chapters SET end_ms = end_ms + 3000 WHERE chapter_id = 'lost-trigger-ch'`)
	if n, err := RebuildChaptersLackingStoredSegments(ctx, 10, logging.NewLogger()); err != nil || n != 1 {
		t.Fatalf("periodic pass requeued %d err %v, want 1", n, err)
	}
	if state, _ := chapter("lost-trigger"); state != "closed" {
		t.Fatalf("periodic pass left the chapter %s, want closed", state)
	}
	if n, err := RebuildChaptersLackingStoredSegments(ctx, 10, logging.NewLogger()); err != nil || n != 0 {
		t.Fatalf("second periodic pass requeued %d err %v, want 0", n, err)
	}
}

// The chapters an operator must splice are listed with the reason, and the
// requeue leaves them alone: a chapter whose held head segment reclaim took
// while later segments came back to storage (prod 7c193dc5), and a chapter
// whose published media an operator restore replaced after its last finalize,
// whose database span then describes the version before it. A chapter the
// ledger supplies is requeued and not listed.
func TestDVRChaptersAwaitingSplice_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	db = conn
	t.Cleanup(func() { db = prev })
	ctx := t.Context()

	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	// The published version holds 0.ts [0,6) s (segment_count 1, source_max 0);
	// 1.ts..3.ts [6,24) s came back to storage after it was built.
	seed := func(dvr, headStatus string) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
			VALUES ($1, 'dvr', $2::uuid, 'completed')`, dvr, tenant)
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
			VALUES ($1, 'vod', $2::uuid, 'ready', 'dvr_chapter', $3::text)`, dvr+"-pb", tenant, dvr+"-ch")
		exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes)
			VALUES ($1, '0.ts', 0, 0, 6000, 6000, 'k/0.ts', $2::text, 10),
			       ($1, '1.ts', 1, 6000, 12000, 6000, 'k/1.ts', 'uploaded', 10),
			       ($1, '2.ts', 2, 12000, 18000, 6000, 'k/2.ts', 'uploaded', 10),
			       ($1, '3.ts', 3, 18000, 24000, 6000, 'k/3.ts', 'uploaded', 10)`, dvr, headStatus)
		fence := "NULL"
		if headStatus == "reclaimed" {
			fence = "NOW() - INTERVAL '1 hour'"
		}
		exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
			 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
			 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at, reclaim_started_at)
			VALUES ($1::text, $2::text, 'fixed_interval', 60, 0, 60000, 'frozen', 1, $3::text, $1::text, 1, false, 0, 6000, 0, '{}', NOW(),
			        NOW() - INTERVAL '2 days', `+fence+`)`, dvr+"-ch", dvr, dvr+"-pb")
	}
	seed("head-reclaimed", "reclaimed")
	seed("restored", "uploaded")
	exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
		backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms)
		VALUES ($1::uuid, 'restored-pb', 'sha', 'bbbbbbbb-0000-0000-0000-000000000001', 100, 'b', 'old', 'new', 'op',
		        NOW() + INTERVAL '1 day', NOW() - INTERVAL '1 day', 18000)`, tenant)
	seed("supplied", "uploaded")

	for _, c := range []struct {
		dvr, reason string
		lacking     []string
	}{
		{"head-reclaimed", "1 segments its published media holds are no longer in storage", []string{"1.ts", "2.ts", "3.ts"}},
		{"restored", "an operator restore replaced its published media at", []string{"0.ts", "1.ts", "2.ts", "3.ts"}},
	} {
		splice, err := ListDVRChaptersAwaitingSplice(ctx, tenant, c.dvr)
		if err != nil {
			t.Fatal(err)
		}
		if len(splice) != 1 || !strings.HasPrefix(splice[0].Reason, c.reason) || !slices.Equal(splice[0].Lacking, c.lacking) {
			t.Fatalf("%s: awaiting splice %+v, want the chapter with %q and %v", c.dvr, splice, c.reason, c.lacking)
		}
		if c.dvr == "restored" && !strings.Contains(splice[0].Reason, "(18000 ms)") {
			t.Fatalf("restored: reason %q does not name the duration the restore published", splice[0].Reason)
		}
		requeued, err := RefinalizeChaptersForStoredSegments(ctx, tenant, c.dvr, "", []string{"1.ts"})
		if err != nil || len(requeued) != 0 {
			t.Fatalf("%s: requeued %v err %v, want the chapter left for the splice", c.dvr, requeued, err)
		}
	}
	if splice, err := ListDVRChaptersAwaitingSplice(ctx, tenant, "supplied"); err != nil || len(splice) != 0 {
		t.Fatalf("supplied: awaiting splice %+v err %v, want none", splice, err)
	}
	if requeued, err := RefinalizeChaptersForStoredSegments(ctx, tenant, "supplied", "", []string{"1.ts"}); err != nil || len(requeued) != 1 {
		t.Fatalf("supplied: requeued %v err %v, want the chapter", requeued, err)
	}
}
