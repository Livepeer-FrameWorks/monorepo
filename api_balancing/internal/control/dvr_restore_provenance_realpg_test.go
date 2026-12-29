//go:build schema_verify

package control

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// restoreChapterSeed seeds a frozen chapter <dvr>-ch over [0, 60000) whose
// last finalize, four hours ago, read sequences 0 to maxSeq over
// [0, spanEndMs) and counted segmentCount segments, and 6 s rows at
// sequence*6000 in the given statuses (uploaded five hours ago).
func restoreChapterSeed(seed repairSeed, dvr string, maxSeq, spanEndMs int64, segmentCount int, rows map[string]string) {
	seed.t.Helper()
	seed.recording(dvr, repairTenant, "completed")
	seed.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ($1, 'vod', $2::uuid, 'ready', 'dvr_chapter', $3)`, dvr+"-pb", repairTenant, dvr+"-ch")
	seed.exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at)
		VALUES ($1::text, $2, 'fixed_interval', 60, 0, 60000, 'frozen', 1, $3, $1::text, $4::integer, false, 0, $5::bigint, $6::bigint, '{}',
		        NOW() - INTERVAL '4 hours', NOW() - INTERVAL '4 hours')`, dvr+"-ch", dvr, dvr+"-pb", segmentCount, spanEndMs, maxSeq)
	for name, st := range rows {
		var seq int64
		for i := range len(name) - 3 {
			seq = seq*10 + int64(name[i]-'0')
		}
		var reason any
		if st != "uploaded" {
			reason = "chapter_reclaim"
		}
		seed.exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason, size_bytes, uploaded_at)
			VALUES ($1::text, $2::text, $3::bigint, $3::bigint * 6000, $3::bigint * 6000 + 6000, 6000, 'k/' || $1::text || '/' || $2::text, $4, $5, 10,
			        NOW() - INTERVAL '5 hours')`, dvr, name, seq, st, reason)
	}
}

func (s repairSeed) restore(dvr, attempt string, agoMinutes int64, segmentRepair bool) {
	s.t.Helper()
	s.exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
		backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms, segment_repair)
		VALUES ($1::uuid, $2, $3::text, $3::text::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day',
		        NOW() - $4::bigint * INTERVAL '1 minute', 60000, $5::boolean)`, repairTenant, dvr+"-pb", attempt, agoMinutes, segmentRepair)
}

// A recorded operator restore never opens the automatic requeue: the
// chapter's segment_count describes the version before it, so media in the
// restored file without ledger rows is invisible to the requeue's count. Here
// the version before held five segments, all stored; the restored file holds
// ten segments' worth, of which the ledger knows those five, and a sixth
// stored row is lacking. A version built from the ledger would replace ten
// segments of media with six.
func TestRecordedRestoreNeverOpensTheRequeue_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db, s3Client = conn, &mockS3Client{}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	ctx := t.Context()
	seed := repairSeed{t: t, conn: conn}
	// Each query gets its own recording: the periodic pass requeues through
	// the requeue query, so a chapter it took would leave nothing to judge.
	for _, c := range []struct {
		dvr, plain string
		requeue    func(dvr string) (int, error)
	}{
		{"requeue-listed", "cccccccc-0000-0000-0000-0000000000a1", func(string) (int, error) {
			return RebuildChaptersLackingStoredSegments(ctx, 50, logging.NewLogger())
		}},
		{"requeue-stored", "cccccccc-0000-0000-0000-0000000000a2", func(dvr string) (int, error) {
			requeued, err := RefinalizeChaptersForStoredSegments(ctx, repairTenant, dvr, "", nil)
			return len(requeued), err
		}},
	} {
		restoreChapterSeed(seed, c.dvr, 4, 30000, 5, map[string]string{
			"0.ts": "uploaded", "1.ts": "uploaded", "2.ts": "uploaded", "3.ts": "uploaded", "4.ts": "uploaded", "5.ts": "uploaded",
		})
		seed.restore(c.dvr, c.plain, 60, false)
		if _, err := SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
			TenantId: repairTenant, DvrHash: c.dvr, ChapterId: c.dvr + "-ch", RestoreAttemptId: c.plain,
			CoveredSegmentNames: []string{"0.ts", "1.ts", "2.ts", "3.ts", "4.ts"}, MediaStartMs: 0, MediaEndMs: 60000,
		}); err != nil {
			t.Fatalf("%s: record the restore: %v", c.dvr, err)
		}
		if n, err := c.requeue(c.dvr); err != nil || n != 0 {
			t.Errorf("%s: requeued %d chapters (err %v), want none: a ledger version would hold 6 segments, the restored file 10", c.dvr, n, err)
		}
		if st := repairChapterState(t, conn, c.dvr+"-ch"); st != "frozen" {
			t.Errorf("%s: chapter is %s, want frozen", c.dvr, st)
		}
	}
}

// Settling a restore records the restores before it too. After a plain
// restore and a segment repair's restore that filled 5.ts, a second repair's
// settle filling 6.ts keeps 5.ts held: the plain restore's media was replaced
// by the first repair's, which recorded what it holds.
func TestSettleRecordsTheRestoresBeforeIt_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db, s3Client = conn, &mockS3Client{}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	ctx := t.Context()
	seed := repairSeed{t: t, conn: conn}
	const (
		dvr     = "restore-chain"
		plain   = "cccccccc-0000-0000-0000-0000000000b1"
		repair1 = "cccccccc-0000-0000-0000-0000000000b2"
		repair2 = "cccccccc-0000-0000-0000-0000000000b3"
	)
	restoreChapterSeed(seed, dvr, 4, 30000, 5, map[string]string{
		"0.ts": "reclaimed", "1.ts": "reclaimed", "2.ts": "reclaimed", "3.ts": "reclaimed", "4.ts": "reclaimed",
		"5.ts": "uploaded", "6.ts": "uploaded",
	})
	seed.restore(dvr, plain, 180, false)
	seed.restore(dvr, repair1, 120, true)
	settle := func(attempt, name string, covered []string) {
		t.Helper()
		if _, err := SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
			TenantId: repairTenant, DvrHash: dvr, ChapterId: dvr + "-ch", RestoreAttemptId: attempt,
			SegmentNames: []string{name}, CoveredSegmentNames: covered, RemainingGaps: 1,
		}); err != nil {
			t.Fatalf("settle %s by %s: %v", name, attempt, err)
		}
	}
	settle(repair1, "5.ts", []string{"0.ts", "1.ts", "2.ts", "3.ts", "4.ts"})
	seed.restore(dvr, repair2, 60, true)
	settle(repair2, "6.ts", nil)

	var held bool
	if err := conn.QueryRowContext(ctx, `SELECT s.sequence <= COALESCE(c.source_max_sequence, s.sequence)
			AND s.sequence <> ALL(c.source_omitted_sequences)
			AND s.media_start_ms >= c.actual_media_start_ms AND s.media_end_ms <= c.actual_media_end_ms
		FROM foghorn.dvr_segments s JOIN foghorn.dvr_chapters c ON c.chapter_id = $1
		WHERE s.artifact_hash = $2 AND s.segment_name = '5.ts'`, dvr+"-ch", dvr).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Errorf("after the second repair's settle the chapter no longer holds 5.ts, which the first repair filled")
	}
}

// A plan lists every ledger row of a chapter an unrecorded restore replaced,
// and offers the stored copy of each row that has one, for the CLI to compare
// its content with the restored file; rows without a stored copy have none.
func TestPlanOffersTheStoredCopiesOfARestoredChapter_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db, s3Client = conn, &mockS3Client{}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	seed := repairSeed{t: t, conn: conn}
	const dvr = "restore-copies"
	restoreChapterSeed(seed, dvr, 3, 24000, 4, map[string]string{
		"0.ts": "uploaded", "1.ts": "deleted_local", "2.ts": "reclaimed", "3.ts": "lost_local",
	})
	seed.restore(dvr, "cccccccc-0000-0000-0000-0000000000c1", 60, false)
	plan, err := PlanDVRSegmentRepair(t.Context(), &foghornpb.PlanDVRSegmentRepairRequest{TenantId: repairTenant, DvrHash: dvr})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.GetChapters()) != 1 || plan.GetChapters()[0].GetUnrecordedRestoreAttemptId() == "" {
		t.Fatalf("chapters %+v, want the restored chapter", plan.GetChapters())
	}
	got := map[string]string{}
	for _, r := range plan.GetChapters()[0].GetLedger() {
		got[r.GetSegmentName()] = r.GetDownloadUrl()
	}
	want := map[string]string{
		"0.ts": "https://s3.test/get/k/" + dvr + "/0.ts", "1.ts": "https://s3.test/get/k/" + dvr + "/1.ts", "2.ts": "", "3.ts": "",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("ledger copies %v, want %v", got, want)
	}
}

// The operator listing names each chapter whose latest committed restore,
// after its last finalize, no settle recorded, once, with that restore. A
// restore before the finalize, or one a settle recorded, is not listed.
func TestUnrecordedRestoreListingNamesTheLatestUnrecordedRestore_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db, s3Client = conn, &mockS3Client{}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	seed := repairSeed{t: t, conn: conn}
	for _, dvr := range []string{"list-before", "list-latest", "list-recorded", "list-other"} {
		restoreChapterSeed(seed, dvr, 0, 6000, 1, map[string]string{"0.ts": "reclaimed"})
	}
	// The chapters were finalized 4 hours ago.
	seed.restore("list-before", "dddddddd-0000-0000-0000-0000000000d1", 300, false)
	seed.restore("list-latest", "dddddddd-0000-0000-0000-0000000000d2", 120, false)
	seed.restore("list-latest", "dddddddd-0000-0000-0000-0000000000d3", 60, false)
	seed.restore("list-recorded", "dddddddd-0000-0000-0000-0000000000d4", 30, false)
	seed.exec(`UPDATE foghorn.operator_asset_restores SET provenance_recorded = TRUE WHERE attempt_id = 'dddddddd-0000-0000-0000-0000000000d4'`)
	seed.restore("list-other", "dddddddd-0000-0000-0000-0000000000d5", 90, false)
	resp, err := ListUnrecordedRestoreChapters(t.Context(), &foghornpb.ListUnrecordedRestoreChaptersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range resp.GetChapters() {
		got = append(got, fmt.Sprintf("%s@%d", c.GetChapterId(), time.Since(c.GetRestoredAt().AsTime()).Round(time.Minute)/time.Minute))
	}
	if want := []string{"list-latest-ch@60", "list-other-ch@90"}; !slices.Equal(got, want) || resp.GetTruncated() {
		t.Fatalf("listed %v (truncated %v), want %v", got, resp.GetTruncated(), want)
	}
	resp, err = ListUnrecordedRestoreChapters(t.Context(), &foghornpb.ListUnrecordedRestoreChaptersRequest{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetChapters()) != 1 || !resp.GetTruncated() {
		t.Fatalf("limit 1: %d chapters, truncated %v; want 1 and truncated", len(resp.GetChapters()), resp.GetTruncated())
	}
}
