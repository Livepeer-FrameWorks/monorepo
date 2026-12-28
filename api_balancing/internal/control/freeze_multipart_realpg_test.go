//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// The upload id binds once to its own attempt and owner, cleanup keeps it when the object was already
// queued without it, and only the live attempt's progress holds off stale recovery.
func TestMultipartFreezeState_RealPG(t *testing.T) {
	conn := startRealPG(t)
	ctx, q := context.Background(), foghorndb.New(conn)
	const (
		tenant, other = "7a1e0000-0000-4000-8000-000000000901", "7a1e0000-0000-4000-8000-000000000902"
		hash, node    = "multipartfreeze00000000000000001", "node-1"
		attempt       = "attempt-1"
		candidate     = "vod/t/h/h.mkv.att-attempt-1"
		size          = int64(5_549_703_522)
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status, storage_location, sync_request_id, sync_node_id, sync_object_key, durable_backend_local, backend_id, last_sync_attempt)
		VALUES ($1, 'vod', $2::uuid, 'ready', 'in_progress', 'freezing', $3, $4, 'vod/t/h/h.mkv', true, 'backend-1', NOW() - INTERVAL '40 minutes')`, hash, tenant, attempt, node)
	exec(`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, size_bytes, is_complete, is_orphaned) VALUES ($1, $2, $3, true, false)`, hash, node, size)
	exec(`INSERT INTO foghorn.freeze_publication_ledger (object_key, artifact_hash, tenant_id, request_id, guarded, backend_id)
		VALUES ($1, $2, $3, $4, true, 'backend-1')`, candidate, hash, tenant, attempt)

	if got, err := q.GetFreezeSourceSize(ctx, foghorndb.GetFreezeSourceSizeParams{ArtifactHash: hash, NodeID: node, TenantID: tenant}); err != nil || got != size {
		t.Fatalf("source size = %d, %v; want %d", got, err, size)
	}
	if _, err := q.GetFreezeSourceSize(ctx, foghorndb.GetFreezeSourceSizeParams{ArtifactHash: hash, NodeID: node, TenantID: other}); err != sql.ErrNoRows {
		t.Fatalf("another tenant's size read: %v, want no rows", err)
	}

	for _, step := range []struct {
		name, tenant, attempt, upload string
		want                          int64
	}{
		{"another tenant", other, attempt, "up-x", 0},
		{"another attempt", tenant, "attempt-2", "up-x", 0},
		{"the attempt", tenant, attempt, "up-1", 1},
		{"a second id for the attempt", tenant, attempt, "up-2", 0},
	} {
		got, err := q.SetFreezeMultipartUpload(ctx, foghorndb.SetFreezeMultipartUploadParams{
			UploadID: step.upload, ExpectedSizeBytes: size, CandidateKey: candidate, RequestID: step.attempt, TenantID: step.tenant,
		})
		if err != nil || got != step.want {
			t.Fatalf("%s: %d rows, %v; want %d", step.name, got, err, step.want)
		}
	}
	if got, err := loadMultipartFreeze(ctx, conn, candidate, attempt, tenant); err != nil || got != (multipartFreezeUpload{id: "up-1", size: size}) {
		t.Fatalf("loaded = %+v, %v", got, err)
	}
	if got, err := loadMultipartFreeze(ctx, conn, candidate, attempt, other); err != nil || got.id != "" {
		t.Fatalf("another tenant loaded %+v, %v", got, err)
	}

	renew := func(tenantID, attemptID, nodeID string) int64 {
		t.Helper()
		n, err := q.RenewFreezeAttempt(ctx, foghorndb.RenewFreezeAttemptParams{ArtifactHash: hash, TenantID: tenantID, RequestID: attemptID, NodeID: nodeID})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if renew(other, attempt, node) != 0 || renew(tenant, "attempt-2", node) != 0 || renew(tenant, attempt, "node-2") != 0 {
		t.Fatal("a foreign tenant, attempt or node renewed the freeze")
	}
	if renew(tenant, attempt, node) != 1 || renew(tenant, attempt, node) != 0 {
		t.Fatal("the attempt must renew once and then not again within a minute")
	}
	if rows, err := q.ResetStaleFreezeAttempts(ctx, foghorndb.ResetStaleFreezeAttemptsParams{StaleSeconds: 1800, RowLimit: 10}); err != nil || len(rows) != 0 {
		t.Fatalf("stale recovery reset a renewed attempt: %+v, %v", rows, err)
	}
	exec(`UPDATE foghorn.artifacts SET last_sync_attempt = NOW() - INTERVAL '31 minutes' WHERE artifact_hash = $1`, hash)
	if rows, err := q.ResetStaleFreezeAttempts(ctx, foghorndb.ResetStaleFreezeAttemptsParams{StaleSeconds: 1800, RowLimit: 10}); err != nil || len(rows) != 1 {
		t.Fatalf("stale recovery reset %d stalled attempts, %v; want 1", len(rows), err)
	}
	if renew(tenant, attempt, node) != 0 {
		t.Fatal("a late report renewed an attempt that recovery had released")
	}

	// Recovery and the deletion trigger queue the key without the id that only the ledger holds.
	exec(`INSERT INTO foghorn.staging_cleanup_queue (object_key, backend_id) VALUES ($1, 'backend-1')`, candidate)
	for _, uploadID := range []string{"up-1", "", "up-other"} {
		if err := q.EnqueueStagingCleanup(ctx, foghorndb.EnqueueStagingCleanupParams{ObjectKey: candidate, BackendID: "backend-1", UploadID: uploadID}); err != nil {
			t.Fatal(err)
		}
		var got sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT upload_id FROM foghorn.staging_cleanup_queue WHERE object_key = $1`, candidate).Scan(&got); err != nil || got.String != "up-1" {
			t.Fatalf("queued upload id after %q = %q, %v; want up-1", uploadID, got.String, err)
		}
	}
	claimed, err := q.ClaimStagingCleanupItems(ctx, foghorndb.ClaimStagingCleanupItemsParams{LeaseSeconds: 60, LeaseToken: "t", ClaimBucket: -1, ClaimBuckets: 16, BatchLimit: 10})
	if err != nil || len(claimed) != 1 || claimed[0].UploadID != "up-1" {
		t.Fatalf("claimed = %+v, %v; want the upload id", claimed, err)
	}
}
