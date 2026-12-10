//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// A chapter finalization runs as processing+{chapter playback hash} on the node
// Foghorn assigned. That node's process reports stay attributable to the tenant
// after the attempt ends, whether it finalized, went back to 'closed' or failed,
// for a day; another node, another tenant and an attempt that ended earlier than
// that get no evidence.
func TestChapterFinalizeNodeHoldsJobAfterAttemptEnds_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := context.Background()
	const (
		tenant      = "11111111-1111-1111-1111-111111111111"
		otherTenant = "22222222-2222-2222-2222-222222222222"
		dvrHash     = "20261001023446f66c37951e680a3c"
	)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	held := func(node, tenantID, chapterHash string) bool {
		t.Helper()
		ok, err := ArtifactJobHeldOnNode(ctx, tenantID, "processing+"+chapterHash, node)
		if err != nil {
			t.Fatalf("job lookup: %v", err)
		}
		return ok
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'dvr', $2::uuid, 'recording')`, dvrHash, tenant)
	q := foghorndb.New(conn)

	for _, end := range []struct {
		name, chapterID, chapterHash string
		run                          func(chapterID string) (int64, error)
	}{
		{"finalized", "80eefe25dcd5f6a74fa1f31f92943119", "1c099a63412fb7f66aea2ad49a5d9754", func(id string) (int64, error) {
			return q.MarkDVRChapterFinalized(ctx, foghorndb.MarkDVRChapterFinalizedParams{ChapterID: id, ExpectedAttempt: 1, SegmentCount: 1})
		}},
		{"retried", "90eefe25dcd5f6a74fa1f31f92943119", "2c099a63412fb7f66aea2ad49a5d9754", func(id string) (int64, error) {
			return q.RetryDVRChapterFinalize(ctx, foghorndb.RetryDVRChapterFinalizeParams{ChapterID: id, ExpectedAttempt: 1, ExpectedNode: "edge-eu"})
		}},
		{"failed", "a0eefe25dcd5f6a74fa1f31f92943119", "3c099a63412fb7f66aea2ad49a5d9754", func(id string) (int64, error) {
			_, err := q.FailDVRChapter(ctx, foghorndb.FailDVRChapterParams{State: "failed_permanent", ChapterID: id, ExpectedAttempt: 1, ExpectedNode: "edge-eu"})
			return 1, err
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'vod', $2::uuid, 'processing')`, end.chapterHash, tenant)
			exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state, playback_artifact_hash, finalize_attempts, finalize_node_id, finalize_started_at)
				VALUES ($1, $2, 'fixed_interval', 0, 60000, 'finalizing', $3, 1, 'edge-eu', NOW())`, end.chapterID, dvrHash, end.chapterHash)
			if !held("edge-eu", tenant, end.chapterHash) {
				t.Fatal("the finalize node holds no job while the chapter is finalizing")
			}
			if n, err := end.run(end.chapterID); err != nil || n != 1 {
				t.Fatalf("end attempt: rows %d, %v", n, err)
			}
			if !held("edge-eu", tenant, end.chapterHash) {
				t.Fatalf("the finalize node lost its job evidence when the attempt %s", end.name)
			}
			if held("edge-us", tenant, end.chapterHash) {
				t.Fatal("a node that never finalized the chapter holds its job")
			}
			if held("edge-eu", otherTenant, end.chapterHash) {
				t.Fatal("the finalize node holds the chapter's job under another tenant")
			}
			exec(`UPDATE foghorn.dvr_chapters SET last_finalize_ended_at = NOW() - INTERVAL '25 hours' WHERE chapter_id = $1`, end.chapterID)
			if held("edge-eu", tenant, end.chapterHash) {
				t.Fatal("an attempt that ended more than a day ago still holds the job")
			}
		})
	}

	var node sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT finalize_node_id FROM foghorn.dvr_chapters WHERE chapter_id = '80eefe25dcd5f6a74fa1f31f92943119'`).Scan(&node); err != nil || node.Valid {
		t.Fatalf("a finalized chapter kept its active finalize node: %v %v", node, err)
	}
}
