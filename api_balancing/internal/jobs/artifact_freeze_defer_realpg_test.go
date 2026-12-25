//go:build schema_verify

package jobs

import (
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// A refused freeze recorded with DeferArtifactFreeze leaves the age-ordered pending batch, so the next
// pass lists the newer artifact behind it, and it waits out its backoff before the failed retry lists it.
// A stored artifact is never moved back to failed.
func TestDeferredFreezeLetsNewerArtifactsFreeze_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	const tenant = "11111111-1111-4111-8111-111111111111"
	ctx := t.Context()
	for _, a := range []struct{ hash, syncStatus, created string }{
		{"stuck", "pending", "2 days"},
		{"newer", "pending", "1 hour"},
		{"stored", "synced", "3 days"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO foghorn.artifacts
   (artifact_hash,artifact_type,tenant_id,status,sync_status,storage_location,origin_cluster_id,created_at,updated_at)
   VALUES ($1,'clip',$2::uuid,'ready',$3,'local','platform-eu',NOW()-$4::interval,NOW()-$4::interval)`, a.hash, tenant, a.syncStatus, a.created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO foghorn.artifact_nodes (artifact_hash,node_id,role,is_complete,is_orphaned)
   VALUES ($1,'byoc-node','origin',true,false)`, a.hash); err != nil {
			t.Fatal(err)
		}
	}
	q := foghorndb.New(db)
	first, err := q.ListPendingArtifactsForFreeze(ctx, 1)
	if err != nil || len(first) != 1 || first[0].ArtifactHash != "stuck" {
		t.Fatalf("first pending batch = %v (%v), want the oldest artifact", first, err)
	}
	n, err := q.DeferArtifactFreeze(ctx, foghorndb.DeferArtifactFreezeParams{SyncError: "freeze not assigned: copies_outside_origin_cluster", ArtifactHash: "stuck", TenantID: tenant})
	if err != nil || n != 1 {
		t.Fatalf("defer stuck = %d (%v), want 1 row", n, err)
	}
	next, err := q.ListPendingArtifactsForFreeze(ctx, 1)
	if err != nil || len(next) != 1 || next[0].ArtifactHash != "newer" {
		t.Fatalf("pending batch after the refusal = %v (%v), want the newer artifact", next, err)
	}
	failed, err := q.ListFailedArtifactsForFreezeRetry(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range failed {
		if row.ArtifactHash == "stuck" {
			t.Fatal("a refusal recorded now is retried before its backoff")
		}
	}
	var syncStatus, syncError string
	var failures int
	if err := db.QueryRowContext(ctx, `SELECT sync_status, sync_error, failure_count FROM foghorn.artifacts WHERE artifact_hash='stuck'`).Scan(&syncStatus, &syncError, &failures); err != nil {
		t.Fatal(err)
	}
	if syncStatus != "failed" || syncError != "freeze not assigned: copies_outside_origin_cluster" || failures != 1 {
		t.Fatalf("stuck = (%s, %q, %d), want (failed, the refusal, 1)", syncStatus, syncError, failures)
	}
	if n, err := q.DeferArtifactFreeze(ctx, foghorndb.DeferArtifactFreezeParams{SyncError: "x", ArtifactHash: "stored", TenantID: tenant}); err != nil || n != 0 {
		t.Fatalf("defer stored = %d (%v), want 0 rows", n, err)
	}
	if n, err := q.DeferArtifactFreeze(ctx, foghorndb.DeferArtifactFreezeParams{SyncError: "x", ArtifactHash: "newer", TenantID: "22222222-2222-4222-8222-222222222222"}); err != nil || n != 0 {
		t.Fatalf("defer under another tenant = %d (%v), want 0 rows", n, err)
	}
}
