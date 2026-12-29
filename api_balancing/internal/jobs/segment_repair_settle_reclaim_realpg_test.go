//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// settleS3Stub names the storage prefix a settle reads; the rest of a
// settle's storage work goes through the staging cleanup queue.
type settleS3Stub struct{ controlS3Stub }

func (settleS3Stub) BuildDVRS3Key(tenant, stream, hash string) string {
	return fmt.Sprintf("dvr/%s/%s/%s", tenant, stream, hash)
}

type settleReclaimDeleter struct {
	mu   sync.Mutex
	keys []string
}

func (d *settleReclaimDeleter) DeleteKeys(_ context.Context, keys []string) map[string]error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.keys = append(d.keys, keys...)
	return nil
}

// reclaimOnce runs the reclaim sweep over one frozen chapter and returns the
// object keys it deleted and the local deletes it ordered.
func reclaimOnce(t *testing.T, conn *sql.DB, dvr string, maxSeq any) (deleted, ordered []string) {
	t.Helper()
	deleter := &settleReclaimDeleter{}
	sweep := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: conn, Logger: logging.NewLogger(), S3Delete: deleter})
	sweep.sendReclaim = func(_ string, req *ipcpb.ReclaimDVRSegment) error {
		ordered = append(ordered, req.GetSegmentNames()...)
		return nil
	}
	sweep.requeueUnprovenanced = func(context.Context, string, string, string) ([]control.ResetChapter, error) {
		return nil, nil
	}
	chapter := control.DVRChapterRow{ChapterID: dvr + "-ch", ArtifactHash: dvr, StartMs: 0, EndMs: 60000, State: "frozen"}
	if seq, ok := maxSeq.(int64); ok {
		chapter.SourceMaxSequence = sql.NullInt64{Int64: seq, Valid: true}
	}
	if err := sweep.reclaimChapter(t.Context(), chapter); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	return deleter.keys, ordered
}

// A settle records in the chapter's provenance that its published media holds
// the settled segments, and nothing else: every other segment of the chapter
// its media lacked before the settle stays lacking, so the reclaim sweep never
// deletes the stored or awaited copy of a segment no published media holds.
// After each settle the reclaim sweep runs over the chapter, and the segment
// the settle did not name keeps its object and stays lacking.
func TestSegmentRepairSettleKeepsWhatTheMediaLacks_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prevDB := control.GetDB()
	control.SetDB(conn)
	useControlS3Client(t, settleS3Stub{})
	t.Cleanup(func() { control.SetDB(prevDB) })
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}

	const (
		// Attempt ids are unique across recordings: each case appends its index.
		plainRestore  = "cccccccc-0000-0000-0000-0000000000a"
		repairRestore = "cccccccc-0000-0000-0000-0000000000b"
	)
	type row struct {
		name   string
		seq    int64
		status string
		reason any
	}
	cases := []struct {
		dvr string
		// The chapter's provenance before the settle: source_max_sequence
		// (nil when unset) and the media span [0, spanEndMs).
		maxSeq    any
		spanEndMs int64
		// plain is whether a plain operator restore replaced the media after
		// the last finalize and before the segment repair's restore.
		plain   bool
		settled row
		kept    row
	}{
		// 3.ts lies below the old source_max_sequence but outside the old span;
		// settling 4.ts beyond it widens the span past it.
		{"below-max", int64(5), 12000, false, row{"4.ts", 4, "uploaded", nil}, row{"3.ts", 3, "deleted_local", "chapter_reclaim"}},
		{"no-max", nil, 12000, false, row{"4.ts", 4, "uploaded", nil}, row{"3.ts", 3, "deleted_local", "chapter_reclaim"}},
		// A plain restore published media the old provenance does not
		// describe; it still calls 4.ts held. The repair restore fills 3.ts.
		{"plain-first", int64(5), 36000, true, row{"3.ts", 3, "uploaded", nil}, row{"4.ts", 4, "deleted_local", "chapter_reclaim"}},
		// The kept segment is awaited: its node may still upload it.
		{"awaited", int64(5), 12000, false, row{"4.ts", 4, "uploaded", nil}, row{"3.ts", 3, "lost_local", control.DVRSegmentDropUploadUnfinished}},
	}
	for i, c := range cases {
		t.Run(c.dvr, func(t *testing.T) {
			plainRestore, repairRestore := fmt.Sprintf("%s%d", plainRestore, i), fmt.Sprintf("%s%d", repairRestore, i)
			exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
				VALUES ($1, 'dvr', $2, 'completed', 'live')`, c.dvr, ledgerTenant)
			exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
				VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3)`, c.dvr+"-pb", ledgerTenant, c.dvr+"-ch")
			exec(`INSERT INTO foghorn.dvr_chapters
				(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
				 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
				 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at)
				VALUES ($1::text, $2, 'fixed_interval', 60, 0, 60000, 'frozen', 1, $3, $1::text, 2, true, 0, $4::bigint, $5::bigint, '{}',
				        NOW() - INTERVAL '3 hours', NOW() - INTERVAL '3 hours')`,
				c.dvr+"-ch", c.dvr, c.dvr+"-pb", c.spanEndMs, c.maxSeq)
			for _, r := range []row{{"0.ts", 0, "reclaimed", "chapter_reclaim"}, {"1.ts", 1, "reclaimed", "chapter_reclaim"}, c.settled, c.kept} {
				exec(`INSERT INTO foghorn.dvr_segments
					(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason,
					 size_bytes, uploaded_at)
					VALUES ($1::text, $2::text, $3::bigint, $3::bigint * 6000, $3::bigint * 6000 + 6000, 6000, $1::text || '/' || $2::text,
					        $4, $5, 10, NOW() - INTERVAL '2 hours')`, c.dvr, r.name, r.seq, r.status, r.reason)
			}
			restore := func(attempt string, agoMinutes int64, segmentRepair bool) {
				exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
					backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms, segment_repair)
					VALUES ($1::uuid, $2, $3::text, $3::text::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day',
					        NOW() - $4::bigint * INTERVAL '1 minute', 18000, $5::boolean)`,
					ledgerTenant, c.dvr+"-pb", attempt, agoMinutes, segmentRepair)
			}
			if c.plain {
				restore(plainRestore, 60, false)
			}
			restore(repairRestore, 30, true)

			if _, err := control.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
				TenantId: ledgerTenant, DvrHash: c.dvr, ChapterId: c.dvr + "-ch", SegmentNames: []string{c.settled.name},
				RestoreAttemptId: repairRestore, RemainingGaps: 1,
			}); err != nil {
				t.Fatalf("settle %s: %v", c.settled.name, err)
			}

			var lacking bool
			if err := conn.QueryRowContext(ctx, `SELECT s.sequence = ANY(c.source_omitted_sequences)
					OR s.sequence > COALESCE(c.source_max_sequence, s.sequence)
					OR s.media_start_ms < COALESCE(c.actual_media_start_ms, s.media_start_ms)
					OR s.media_end_ms > COALESCE(c.actual_media_end_ms, s.media_end_ms)
				FROM foghorn.dvr_segments s JOIN foghorn.dvr_chapters c ON c.chapter_id = $2
				WHERE s.artifact_hash = $1 AND s.segment_name = $3`, c.dvr, c.dvr+"-ch", c.kept.name).Scan(&lacking); err != nil {
				t.Fatal(err)
			}
			if !lacking {
				t.Errorf("after settling %s the chapter's provenance holds %s, which its published media lacks", c.settled.name, c.kept.name)
			}

			deleted, ordered := reclaimOnce(t, conn, c.dvr, c.maxSeq)
			if slices.Contains(deleted, c.dvr+"/"+c.kept.name) || slices.Contains(ordered, c.kept.name) {
				t.Errorf("the reclaim sweep deleted %s (objects %v, local deletes %v), which no published media holds",
					c.kept.name, deleted, ordered)
			}
			var st string
			if err := conn.QueryRowContext(ctx, `SELECT status FROM foghorn.dvr_segments WHERE artifact_hash = $1 AND segment_name = $2`,
				c.dvr, c.kept.name).Scan(&st); err != nil {
				t.Fatal(err)
			}
			if st == "reclaimed" || st == "orphan_unreachable" {
				t.Errorf("%s is %s after the reclaim sweep, want its copies kept", c.kept.name, st)
			}
		})
	}
}

// A settle names a row without a stored copy as held only when its copies are
// gone for good (reclaimed): a pending, failed or lost row the CLI's probe
// found covered by the media's timestamps stays lacking, so when its segment
// arrives later the reclaim sweep keeps the copy no comparison has judged.
func TestSegmentRepairSettleKeepsACoveredRowThatArrivesLater_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	prevDB := control.GetDB()
	control.SetDB(conn)
	useControlS3Client(t, settleS3Stub{})
	t.Cleanup(func() { control.SetDB(prevDB) })
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	for i, status := range []string{"pending", "failed_upload", "lost_local"} {
		t.Run(status, func(t *testing.T) {
			dvr := "late-" + status
			restore := fmt.Sprintf("dddddddd-0000-0000-0000-00000000000%d", i)
			exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
				VALUES ($1, 'dvr', $2, 'completed', 'live')`, dvr, ledgerTenant)
			exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
				VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3)`, dvr+"-pb", ledgerTenant, dvr+"-ch")
			exec(`INSERT INTO foghorn.dvr_chapters
				(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
				 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
				 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at)
				VALUES ($1::text, $2, 'fixed_interval', 60, 0, 60000, 'frozen', 1, $3, $1::text, 2, true, 0, 12000, 5, '{}',
				        NOW() - INTERVAL '3 hours', NOW() - INTERVAL '3 hours')`, dvr+"-ch", dvr, dvr+"-pb")
			for _, r := range []struct {
				name   string
				seq    int64
				status string
				reason any
			}{{"0.ts", 0, "reclaimed", "chapter_reclaim"}, {"1.ts", 1, "reclaimed", "chapter_reclaim"}, {"2.ts", 2, "reclaimed", "chapter_reclaim"},
				{"3.ts", 3, status, nil}, {"4.ts", 4, "uploaded", nil}} {
				exec(`INSERT INTO foghorn.dvr_segments
					(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason,
					 size_bytes, uploaded_at)
					VALUES ($1::text, $2::text, $3::bigint, $3::bigint * 6000, $3::bigint * 6000 + 6000, 6000, $1::text || '/' || $2::text,
					        $4, $5, 10, NOW() - INTERVAL '2 hours')`, dvr, r.name, r.seq, r.status, r.reason)
			}
			exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
				backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms, segment_repair)
				VALUES ($1::uuid, $2, $3::text, $3::text::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day',
				        NOW() - INTERVAL '30 minutes', 30000, true)`, ledgerTenant, dvr+"-pb", restore)
			if _, err := control.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
				TenantId: ledgerTenant, DvrHash: dvr, ChapterId: dvr + "-ch", SegmentNames: []string{"4.ts"},
				CoveredSegmentNames: []string{"2.ts", "3.ts"}, RestoreAttemptId: restore,
			}); err != nil {
				t.Fatalf("settle: %v", err)
			}
			// The segment arrives after the settle.
			exec(`UPDATE foghorn.dvr_segments SET status = 'uploaded', drop_reason = NULL, uploaded_at = NOW()
				WHERE artifact_hash = $1 AND segment_name = '3.ts'`, dvr)
			deleted, ordered := reclaimOnce(t, conn, dvr, int64(5))
			if slices.Contains(deleted, dvr+"/3.ts") || slices.Contains(ordered, "3.ts") {
				t.Fatalf("the reclaim sweep deleted 3.ts (objects %v, local deletes %v), which the settle named only by timestamps while it was %s",
					deleted, ordered, status)
			}
			var st string
			if err := conn.QueryRowContext(ctx, `SELECT status FROM foghorn.dvr_segments WHERE artifact_hash = $1 AND segment_name = '3.ts'`, dvr).Scan(&st); err != nil {
				t.Fatal(err)
			}
			if st != "uploaded" {
				t.Fatalf("3.ts is %s after the reclaim sweep, want its copy kept", st)
			}
		})
	}
}
