//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const repairTenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

type repairSeed struct {
	t    *testing.T
	conn *sql.DB
}

func (s repairSeed) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.conn.ExecContext(s.t.Context(), query, args...); err != nil {
		s.t.Fatalf("%v\n%s", err, query)
	}
}

func (s repairSeed) recording(dvr, tenant, status string) {
	s.t.Helper()
	s.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
		VALUES ($1::text, 'dvr', $2::uuid, $3::text, 'live')`, dvr, tenant, status)
}

// requeuableChapter seeds a frozen chapter at startMs whose published media
// holds segment seq, while segment seq+1, recorded after its finalize, is
// stored: the ledger supplies its media and it lacks a stored segment.
func (s repairSeed) requeuableChapter(dvr, tenant, chapter string, seq, startMs int64, playbackStatus string) {
	s.t.Helper()
	s.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ($1::text, 'vod', $2::uuid, $3::text, 'dvr_chapter', $4::text)`, chapter+"-pb", tenant, playbackStatus, chapter)
	s.exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes)
		VALUES ($1::text, $2::text, $3::bigint, $4::bigint, $4::bigint + 6000, 6000, 'k/' || $2::text, 'uploaded', 10),
		       ($1::text, $5::text, $3::bigint + 1, $4::bigint + 6000, $4::bigint + 12000, 6000, 'k/' || $5::text, 'uploaded', 10)`,
		dvr, fmt.Sprintf("%d.ts", seq), seq, startMs, fmt.Sprintf("%d.ts", seq+1))
	s.exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at)
		VALUES ($1::text, $2::text, 'fixed_interval', 60, $3::bigint, $3::bigint + 60000, 'frozen', 1, $4::text, $1::text, 1, false,
		        $3::bigint, $3::bigint + 6000, $5::bigint, '{}', NOW(), NOW() - INTERVAL '1 day')`,
		chapter, dvr, startMs, chapter+"-pb", seq)
}

func repairChapterState(t *testing.T, conn *sql.DB, chapter string) string {
	t.Helper()
	var state string
	if err := conn.QueryRowContext(t.Context(), `SELECT state FROM foghorn.dvr_chapters WHERE chapter_id = $1`, chapter).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// The periodic pass lists only chapters the requeue takes: 50 chapters whose
// playback artifact is not ready, sorted before a requeuable one, never fill
// its batch, so the requeuable one is finalized again. A recording that takes
// no more media (expired, aborted, or its tenant inactive) is neither listed
// nor requeued.
func TestPeriodicChapterRebuildListsWhatTheRequeueTakes_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	db = conn
	t.Cleanup(func() { db = prev })
	ctx := t.Context()
	seed := repairSeed{t: t, conn: conn}

	seed.recording("a-stuck", repairTenant, "completed")
	for i := int64(0); i < 50; i++ {
		seed.requeuableChapter("a-stuck", repairTenant, fmt.Sprintf("a-stuck-%02d", i), 2*i, i*60000, "processing")
	}
	seed.recording("b-good", repairTenant, "completed")
	seed.requeuableChapter("b-good", repairTenant, "b-good-ch", 0, 0, "ready")

	n, err := RebuildChaptersLackingStoredSegments(ctx, 50, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || repairChapterState(t, conn, "b-good-ch") != "closed" {
		t.Errorf("requeued %d, b-good-ch is %s: want the ready chapter requeued past the 50 that are not", n, repairChapterState(t, conn, "b-good-ch"))
	}

	const inactiveTenant = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	seed.exec(`INSERT INTO foghorn.tenant_authority_projection
		(tenant_id, authority_version, lifecycle, billing_decision, billing_model, valid_until)
		VALUES ($1::uuid, 1, 'inactive', 'inactive', 'postpaid', NOW() + INTERVAL '1 day')`, inactiveTenant)
	for _, c := range []struct{ dvr, tenant, status string }{
		{"c-expired", repairTenant, "expired"},
		{"c-aborted", repairTenant, "aborted"},
		{"c-inactive", inactiveTenant, "completed"},
	} {
		seed.recording(c.dvr, c.tenant, c.status)
		seed.requeuableChapter(c.dvr, c.tenant, c.dvr+"-ch", 0, 0, "ready")
	}
	if n, err = RebuildChaptersLackingStoredSegments(ctx, 50, logging.NewLogger()); err != nil || n != 0 {
		t.Errorf("periodic pass requeued %d (err %v) of recordings that take no more media", n, err)
	}
	for _, c := range []struct{ dvr, tenant string }{{"c-expired", repairTenant}, {"c-aborted", repairTenant}, {"c-inactive", inactiveTenant}} {
		requeued, refErr := RefinalizeChaptersForStoredSegments(ctx, c.tenant, c.dvr, "", nil)
		if refErr != nil || len(requeued) != 0 || repairChapterState(t, conn, c.dvr+"-ch") != "frozen" {
			t.Errorf("%s: requeued %v (err %v), want none", c.dvr, requeued, refErr)
		}
	}
}

// A plan reports a chapter whose published media the ledger cannot supply as
// rebuilt from that media even before any stored row is lacking, so a
// segment placed now, without a row or on a lost_local row, is spliced in.
// It reads anchors for a candidate without a row when the ledger has no gap,
// and looks up storage for many files at once, at most 16.
func TestSegmentRepairPlan_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db = conn
	var inFlight, peak atomic.Int32
	var mu sync.Mutex
	s3Client = &mockS3Client{headObjectInfoFn: func(context.Context, string) (bool, int64, string, error) {
		n := inFlight.Add(1)
		mu.Lock()
		if n > peak.Load() {
			peak.Store(n)
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return false, 0, "", nil
	}}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	ctx := t.Context()
	seed := repairSeed{t: t, conn: conn}

	// 0.ts, 1.ts and 3.ts are held by the reclaimed chapter, their copies gone;
	// 2.ts has no row (absent) or a lost_local row (lost).
	for _, lost := range []bool{false, true} {
		dvr := "reclaimed-absent"
		if lost {
			dvr = "reclaimed-lost"
		}
		seed.recording(dvr, repairTenant, "completed")
		seed.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
			VALUES ($1::text, 'vod', $2::uuid, 'ready', 'dvr_chapter', $3::text)`, dvr+"-pb", repairTenant, dvr+"-ch")
		seed.exec(`INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes)
			VALUES ($1::text, '0.ts', 0, 0, 6000, 6000, 'k/0.ts', 'reclaimed', 10),
			       ($1::text, '1.ts', 1, 6000, 12000, 6000, 'k/1.ts', 'reclaimed', 10),
			       ($1::text, '3.ts', 3, 18000, 24000, 6000, 'k/3.ts', 'reclaimed', 10)`, dvr)
		if lost {
			seed.exec(`INSERT INTO foghorn.dvr_segments
				(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, drop_reason, dropped_at)
				VALUES ($1::text, '2.ts', 2, 12000, 18000, 6000, 'k/2.ts', 'lost_local', 'missing_at_startup', NOW())`, dvr)
		}
		seed.exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
			 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
			 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at, reclaim_started_at)
			VALUES ($1::text, $2::text, 'fixed_interval', 60, 0, 60000, 'reclaimed', 1, $3::text, $1::text, 3, true, 0, 24000, 3, '{2}',
			        NOW(), NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 hour')`, dvr+"-ch", dvr, dvr+"-pb")
		plan, err := PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{
			TenantId: repairTenant, DvrHash: dvr, Files: []*foghornpb.DVRSegmentRepairFile{{SegmentName: "2.ts", SizeBytes: 10}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.GetChapters()) != 1 || !plan.GetChapters()[0].GetRebuiltFromPublished() || plan.GetChapters()[0].GetLedgerShortfall() == "" {
			t.Errorf("%s: chapters %+v, want the reclaimed chapter rebuilt from its published media with the reason", dvr, plan.GetChapters())
		}
	}

	// Two stored rows and no gap: the copy without a row still gets anchors.
	seed.recording("nogap", repairTenant, "completed")
	seed.exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes)
		VALUES ('nogap', '0.ts', 0, 0, 6000, 6000, 'k/0.ts', 'uploaded', 10),
		       ('nogap', '1.ts', 1, 6000, 12000, 6000, 'k/1.ts', 'uploaded', 10)`)
	files := make([]*foghornpb.DVRSegmentRepairFile, 0, 40)
	for i := 0; i < 40; i++ {
		files = append(files, &foghornpb.DVRSegmentRepairFile{SegmentName: fmt.Sprintf("x%02d.ts", i), SizeBytes: 10})
	}
	peak.Store(0)
	plan, err := PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{TenantId: repairTenant, DvrHash: "nogap", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.GetGaps()) != 0 || len(plan.GetAnchors()) == 0 {
		t.Errorf("gaps %v anchors %v: want anchors for the copies without a row", plan.GetGaps(), plan.GetAnchors())
	}
	if p := peak.Load(); p < 2 || p > dvrUploadHeadWorkers {
		t.Errorf("storage lookups ran %d at once, want between 2 and %d", p, dvrUploadHeadWorkers)
	}
}

// Settling deletes stored segments only when the rebuilt media was published
// by the named restore, a segment repair published it, and it is still the
// chapter's latest restore:
//   - after an unrelated restore, the splice's restore, the unrelated one or
//     none is refused, the plan names no restore to settle with, and the
//     objects stay;
//   - a restore committed between the first check and the deletion makes the
//     settle refuse under the playback artifact's lock, and the objects stay;
//   - a settle by the latest segment-repair restore marks the rows reclaimed
//     and queues the objects for the staging cleanup worker in the same
//     transaction, so a delete that fails or a stop before it leaves no
//     object behind; the chapter leaves the splice listing and the plan.
func TestSegmentRepairSettleNamesItsRestore_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3, prevHook := db, s3Client, settleChecked
	db = conn
	mock := &mockS3Client{}
	s3Client = mock
	t.Cleanup(func() { db, s3Client, settleChecked = prev, prevS3, prevHook })
	ctx := t.Context()
	seed := repairSeed{t: t, conn: conn}

	seed.recording("settle", repairTenant, "completed")
	seed.exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ('settle-pb', 'vod', $1::uuid, 'ready', 'dvr_chapter', 'settle-ch')`, repairTenant)
	seed.exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status, size_bytes, uploaded_at)
		VALUES ('settle', '0.ts', 0, 0, 6000, 6000, 'k/0.ts', 'uploaded', 10, NOW() - INTERVAL '4 hours'),
		       ('settle', '1.ts', 1, 6000, 12000, 6000, 'k/1.ts', 'uploaded', 10, NOW() - INTERVAL '2 hours')`)
	seed.exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, segment_count, has_gaps, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, frozen_at, finalize_started_at)
		VALUES ('settle-ch', 'settle', 'fixed_interval', 60, 0, 60000, 'frozen', 1, 'settle-pb', 'settle-ch', 1, false, 0, 6000, 0, '{}',
		        NOW(), NOW() - INTERVAL '3 hours')`)
	seed.exec(`INSERT INTO foghorn.operator_dvr_segment_repairs
		(repair_id, tenant_id, artifact_hash, actor_user_id, source, segment_names, segment_sequences, filled_ms)
		VALUES ('dddddddd-0000-0000-0000-000000000001', $1::uuid, 'settle', 'op', 'folder', '{1.ts}', '{1}', 6000)`, repairTenant)
	restore := func(attempt, sha string, ago time.Duration, segmentRepair bool) {
		t.Helper()
		seed.exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
			backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms, segment_repair)
			VALUES ($1::uuid, 'settle-pb', $2::text, $3::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day',
			        NOW() - $4::bigint * INTERVAL '1 second', 12000, $5::boolean)`, repairTenant, sha, attempt, int64(ago.Seconds()), segmentRepair)
	}
	const (
		spliceRestore    = "cccccccc-0000-0000-0000-000000000001"
		unrelatedRestore = "cccccccc-0000-0000-0000-000000000002"
		rebuiltRestore   = "cccccccc-0000-0000-0000-000000000003"
		racingRestore    = "cccccccc-0000-0000-0000-000000000004"
		finalRestore     = "cccccccc-0000-0000-0000-000000000005"
	)
	restore(spliceRestore, "splice", time.Hour, true)
	restore(unrelatedRestore, "older-backup", 30*time.Minute, false)

	settle := func(attempt string) error {
		_, err := SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
			TenantId: repairTenant, DvrHash: "settle", ChapterId: "settle-ch", SegmentNames: []string{"1.ts"}, RestoreAttemptId: attempt,
		})
		return err
	}
	untouched := func(what string) {
		t.Helper()
		var st string
		if err := conn.QueryRowContext(ctx, `SELECT status FROM foghorn.dvr_segments WHERE artifact_hash = 'settle' AND segment_name = '1.ts'`).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if len(mock.deleteCalls) != 0 || st != "uploaded" {
			t.Fatalf("%s: deleted %v, 1.ts is %s; want the object and row kept", what, mock.deleteCalls, st)
		}
	}
	planned := func() (string, map[string]bool) {
		t.Helper()
		plan, err := PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{
			TenantId: repairTenant, DvrHash: "settle", Files: []*foghornpb.DVRSegmentRepairFile{{SegmentName: "1.ts", SizeBytes: 10}},
		})
		if err != nil {
			t.Fatal(err)
		}
		repaired := map[string]bool{}
		var attempt string
		for _, c := range plan.GetChapters() {
			if c.GetChapterId() == "settle-ch" {
				attempt = c.GetRestoreAttemptId()
				for _, l := range c.GetLacking() {
					repaired[l.GetSegmentName()] = l.GetRepaired()
				}
			}
		}
		return attempt, repaired
	}

	if attempt, _ := planned(); attempt != "" {
		t.Errorf("plan names restore %q to settle with, want none: the latest restore was not published by a segment repair", attempt)
	}
	if err := settle(""); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("settle without a restore: %v, want InvalidArgument", err)
	}
	untouched("settle without a restore")
	for _, attempt := range []string{spliceRestore, unrelatedRestore} {
		if err := settle(attempt); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("settle by %s after an unrelated restore: %v, want FailedPrecondition", attempt, err)
		}
		untouched("settle by " + attempt)
	}

	restore(rebuiltRestore, "rebuilt", 20*time.Minute, true)
	settleChecked = func() { restore(racingRestore, "racing", 0, false) }
	if err := settle(rebuiltRestore); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settle while a restore committed after its first check: %v, want FailedPrecondition", err)
	}
	settleChecked = nil
	untouched("settle raced by a restore")

	restore(finalRestore, "final", -time.Minute, true)
	// The plain restores before it published media no record describes, so
	// the settle records only what it names: 1.ts it filled, and 0.ts, which
	// the CLI's probe of the published file finds there. Without 0.ts named,
	// the chapter would lack its stored 0.ts and await a splice.
	if attempt, repaired := planned(); attempt != finalRestore || len(repaired) != 2 || !repaired["1.ts"] || repaired["0.ts"] {
		t.Errorf("plan: restore %q, lacking repaired %v; want %s and only 1.ts repaired", attempt, repaired, finalRestore)
	}
	if _, err := SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
		TenantId: repairTenant, DvrHash: "settle", ChapterId: "settle-ch", SegmentNames: []string{"1.ts"}, CoveredSegmentNames: []string{"0.ts"},
		RestoreAttemptId: finalRestore,
	}); err != nil {
		t.Fatalf("settle by the latest segment-repair restore: %v", err)
	}
	var queued int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM foghorn.staging_cleanup_queue WHERE object_key = 'k/1.ts' AND backend_id IS NOT NULL`).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 || len(mock.deleteCalls) != 0 {
		t.Fatalf("queued %d, deleted inline %v: want k/1.ts queued for the cleanup worker, which retries a failed delete", queued, mock.deleteCalls)
	}
	// The chapter's provenance holds the settled segment, as the reclaim
	// sweep's repair pass and clip dispatch read it: otherwise the repair pass
	// judges the reclaimed row unheld and marks it lost.
	var held bool
	if err := conn.QueryRowContext(ctx, `SELECT s.sequence <= COALESCE(c.source_max_sequence, s.sequence)
			AND s.sequence <> ALL(c.source_omitted_sequences)
			AND s.media_start_ms >= c.actual_media_start_ms AND s.media_end_ms <= c.actual_media_end_ms
		FROM foghorn.dvr_segments s JOIN foghorn.dvr_chapters c ON c.artifact_hash = s.artifact_hash AND c.chapter_id = 'settle-ch'
		WHERE s.artifact_hash = 'settle' AND s.segment_name = '1.ts'`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Errorf("after the settle: the chapter's provenance does not hold 1.ts")
	}
	if splice, err := ListDVRChaptersAwaitingSplice(ctx, repairTenant, "settle"); err != nil || len(splice) != 0 {
		t.Fatalf("after the settle: awaiting splice %+v (err %v), want none", splice, err)
	}
	if attempt, repaired := planned(); attempt != "" || len(repaired) != 0 {
		t.Fatalf("after the settle: plan names restore %q and lacking %v, want neither", attempt, repaired)
	}
}

// No repair step brings back media of an account that is being erased or is
// closed or suspended: each refuses before it reads or writes the ledger.
func TestSegmentRepairRefusesAnErasedAccount_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db, s3Client = conn, &mockS3Client{}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	seed := repairSeed{t: t, conn: conn}
	const dvr = "erased-repair"
	seed.recording(dvr, repairTenant, "completed")
	seed.exec(`INSERT INTO foghorn.tenant_erasures (tenant_id) VALUES ($1::uuid)`, repairTenant)
	steps := map[string]func() error{
		"plan": func() error {
			_, err := PlanDVRSegmentRepair(t.Context(), &foghornpb.PlanDVRSegmentRepairRequest{TenantId: repairTenant, DvrHash: dvr})
			return err
		},
		"commit": func() error {
			_, err := CommitDVRSegmentRepair(t.Context(), &foghornpb.CommitDVRSegmentRepairRequest{TenantId: repairTenant, DvrHash: dvr}, "operator")
			return err
		},
		"settle": func() error {
			_, err := SettleDVRSegmentRepairChapter(t.Context(), &foghornpb.SettleDVRSegmentRepairChapterRequest{TenantId: repairTenant, DvrHash: dvr, ChapterId: "c1"})
			return err
		},
	}
	for name, step := range steps {
		if err := step(); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s of an erased account: %v, want FailedPrecondition", name, err)
		}
	}
}

// Each from-edge plan removes at most 100 node reports older than 7 days,
// oldest first, and never a newer one.
func TestEdgeRequestExpiryRemovesABoundedBatchOfOldRequests_RealPG(t *testing.T) {
	conn := startRealPG(t)
	seed := repairSeed{t: t, conn: conn}
	seed.exec(`INSERT INTO foghorn.dvr_segment_repair_edge_requests (request_id, tenant_id, artifact_hash, node_id, created_at)
		SELECT gen_random_uuid(), $1::uuid, 'expiry', 'edge-1', NOW() - INTERVAL '8 days' - n * INTERVAL '1 minute'
		FROM generate_series(1, 150) AS n`, repairTenant)
	seed.exec(`INSERT INTO foghorn.dvr_segment_repair_edge_requests (request_id, tenant_id, artifact_hash, node_id)
		VALUES (gen_random_uuid(), $1::uuid, 'expiry', 'edge-1')`, repairTenant)
	q := foghorndb.New(conn)
	for _, want := range []int64{100, 50, 0} {
		got, err := q.DeleteExpiredDVRSegmentRepairEdgeRequests(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("removed %d requests, want %d", got, want)
		}
	}
	var left int
	if err := conn.QueryRowContext(t.Context(), `SELECT count(*) FROM foghorn.dvr_segment_repair_edge_requests WHERE artifact_hash = 'expiry'`).Scan(&left); err != nil || left != 1 {
		t.Fatalf("%d requests left (%v), want the new one", left, err)
	}
}
