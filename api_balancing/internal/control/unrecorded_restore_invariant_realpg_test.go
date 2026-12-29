//go:build schema_verify

package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
)

// latestCommittedUnrecordedRestores is the listing's rule written against
// every committed restore: a chapter's latest committed restore, after its
// last finalize, not yet recorded.
const latestCommittedUnrecordedRestores = `
SELECT c.chapter_id, o.attempt_id::text
FROM foghorn.operator_asset_restores o
JOIN foghorn.dvr_chapters c ON c.playback_artifact_hash = o.artifact_hash
JOIN foghorn.artifacts p ON p.artifact_hash = c.artifact_hash AND p.tenant_id = o.tenant_id
WHERE o.committed_at IS NOT NULL AND NOT o.provenance_recorded
  AND o.committed_at > COALESCE(c.finalize_started_at, 'epoch'::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM foghorn.operator_asset_restores l
                  WHERE l.tenant_id = o.tenant_id AND l.artifact_hash = o.artifact_hash AND l.committed_at > o.committed_at)
ORDER BY 1`

// Every writer of a restore's commit and of its recording keeps the restores
// of an artifact recorded up to some restore and unrecorded after it, so no
// committed restore is unrecorded while a later one is recorded, and the
// listing, which compares a restore with the unrecorded restores alone, names
// what the rule over every committed restore names. The writers are the
// restore commit (MarkOperatorRestoreCommitted under the artifact's lock, as
// the publish runs it) and the settle (SettleDVRSegmentRepairChapter, which
// records through RecordRestoreProvenance), for plain and segment-repair
// restores alike.
func TestNoRestoreIsUnrecordedBeforeARecordedOne_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevS3 := db, s3Client
	db, s3Client = conn, &mockS3Client{}
	t.Cleanup(func() { db, s3Client = prev, prevS3 })
	ctx := t.Context()
	seed := repairSeed{t: t, conn: conn}
	attempts := map[string]string{}
	commit := func(dvr, name string, segmentRepair bool) {
		t.Helper()
		attempt := uuid.NewString()
		attempts[attempt] = dvr + "/" + name
		seed.exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
			backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, restored_duration_ms)
			VALUES ($1::uuid, $2, $3, $4::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day', 60000)`,
			repairTenant, dvr+"-pb", strings.Repeat(name, 64)[:64], attempt)
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err = tx.ExecContext(ctx, `SELECT 1 FROM foghorn.artifacts WHERE artifact_hash = $1 FOR UPDATE`, dvr+"-pb"); err != nil {
			t.Fatal(err)
		}
		n, err := foghorndb.New(tx).MarkOperatorRestoreCommitted(ctx, foghorndb.MarkOperatorRestoreCommittedParams{
			TenantID: repairTenant, ArtifactHash: dvr + "-pb", AttemptID: attempt, ActorUserID: "op", SegmentRepair: segmentRepair,
		})
		if err != nil || n != 1 {
			t.Fatalf("commit %s/%s: %d rows, %v", dvr, name, n, err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	latest := func(dvr string) string {
		t.Helper()
		var attempt string
		if err := conn.QueryRowContext(ctx, `SELECT attempt_id::text FROM foghorn.operator_asset_restores
			WHERE artifact_hash = $1 AND committed_at IS NOT NULL ORDER BY committed_at DESC LIMIT 1`, dvr+"-pb").Scan(&attempt); err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	settle := func(dvr, segment string) {
		t.Helper()
		req := &foghornpb.SettleDVRSegmentRepairChapterRequest{
			TenantId: repairTenant, DvrHash: dvr, ChapterId: dvr + "-ch", RestoreAttemptId: latest(dvr),
			MediaStartMs: 0, MediaEndMs: 60000,
		}
		if segment != "" {
			req.SegmentNames = []string{segment}
		}
		if _, err := SettleDVRSegmentRepairChapter(ctx, req); err != nil {
			t.Fatalf("settle %s by %s: %v", dvr, attempts[req.RestoreAttemptId], err)
		}
	}
	// A settle names only the latest restore; one naming an earlier restore
	// is refused and records nothing.
	refuseEarlier := func(dvr, name string) {
		t.Helper()
		for attempt, label := range attempts {
			if label != dvr+"/"+name {
				continue
			}
			if _, err := SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{
				TenantId: repairTenant, DvrHash: dvr, ChapterId: dvr + "-ch", RestoreAttemptId: attempt, MediaStartMs: 0, MediaEndMs: 60000,
			}); err == nil {
				t.Fatalf("a settle of %s/%s, not the latest restore, was accepted", dvr, name)
			}
		}
	}
	rows := map[string]string{"1.ts": "uploaded", "2.ts": "uploaded", "3.ts": "uploaded"}
	for _, dvr := range []string{"inv-a", "inv-b", "inv-c", "inv-d", "inv-e", "inv-f"} {
		restoreChapterSeed(seed, dvr, 0, 6000, 1, rows)
	}
	time.Sleep(time.Millisecond)
	// Recorded, then a later plain restore: the later one is listed.
	commit("inv-a", "a", false)
	settle("inv-a", "")
	commit("inv-a", "b", false)
	// Two restores, the later recorded with a segment: none is listed.
	commit("inv-b", "a", false)
	commit("inv-b", "b", true)
	settle("inv-b", "1.ts")
	// Two unrecorded restores: only the later one is listed.
	commit("inv-c", "a", true)
	commit("inv-c", "b", false)
	// One restore, recorded: none is listed.
	commit("inv-d", "a", true)
	settle("inv-d", "2.ts")
	// A settle of the earlier restore is refused: the later one is listed.
	commit("inv-e", "a", false)
	commit("inv-e", "b", false)
	refuseEarlier("inv-e", "a")
	// Recorded twice, then a third restore: the third one is listed.
	commit("inv-f", "a", true)
	settle("inv-f", "1.ts")
	commit("inv-f", "b", false)
	settle("inv-f", "")
	commit("inv-f", "c", false)

	var broken []string
	brokenRows, err := conn.QueryContext(ctx, `SELECT e.attempt_id::text, l.attempt_id::text
		FROM foghorn.operator_asset_restores e
		JOIN foghorn.operator_asset_restores l ON l.tenant_id = e.tenant_id AND l.artifact_hash = e.artifact_hash
		WHERE e.committed_at IS NOT NULL AND NOT e.provenance_recorded AND l.provenance_recorded AND l.committed_at > e.committed_at`)
	if err != nil {
		t.Fatal(err)
	}
	for brokenRows.Next() {
		var earlier, later string
		if err = brokenRows.Scan(&earlier, &later); err != nil {
			t.Fatal(err)
		}
		broken = append(broken, attempts[earlier]+" unrecorded before recorded "+attempts[later])
	}
	if err = brokenRows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(broken) > 0 {
		t.Fatalf("restores unrecorded before a recorded one: %v", broken)
	}

	var rule []string
	ruleRows, err := conn.QueryContext(ctx, latestCommittedUnrecordedRestores)
	if err != nil {
		t.Fatal(err)
	}
	for ruleRows.Next() {
		var chapter, attempt string
		if err = ruleRows.Scan(&chapter, &attempt); err != nil {
			t.Fatal(err)
		}
		rule = append(rule, chapter+"="+attempts[attempt])
	}
	if err = ruleRows.Close(); err != nil {
		t.Fatal(err)
	}
	listed, err := foghorndb.New(conn).ListUnrecordedRestoreChapters(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range listed {
		var attempt string
		if err = conn.QueryRowContext(ctx, `SELECT attempt_id::text FROM foghorn.operator_asset_restores
			WHERE artifact_hash = $1 AND committed_at = $2`, r.PlaybackArtifactHash, r.RestoredAt).Scan(&attempt); err != nil {
			t.Fatalf("listed %s restored at %v: %v", r.ChapterID, r.RestoredAt, err)
		}
		got = append(got, r.ChapterID+"="+attempts[attempt])
	}
	slices.Sort(got)
	want := []string{"inv-a-ch=inv-a/b", "inv-c-ch=inv-c/b", "inv-e-ch=inv-e/b", "inv-f-ch=inv-f/c"}
	if !slices.Equal(rule, want) {
		t.Fatalf("the rule over every committed restore names %v, want %v", rule, want)
	}
	if !slices.Equal(got, want) || len(listed) != len(want) {
		t.Fatalf("the listing names %v (%d rows), the rule over every committed restore %v", got, len(listed), fmt.Sprint(rule))
	}
}
