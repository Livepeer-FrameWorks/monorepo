//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// A stored index is replaced only by a newer one, from a node that holds the media or completed this
// tenant's index job for it, and stays in use until its replacement is published.
func TestMediaIndexReplacement_RealPG(t *testing.T) {
	conn := startRealPG(t)
	ctx, q := context.Background(), foghorndb.New(conn)
	const (
		tenant, other = "7a1e0000-0000-4000-8000-000000000911", "7a1e0000-0000-4000-8000-000000000912"
		hash          = "mediaindexversion000000000000001"
		holder, cold  = "node-holder", "node-cold"
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status, storage_location, sync_object_key, active_object_key, active_dtsh_key, dtsh_synced, durable_backend_local, backend_id)
		VALUES ($1, 'vod', $2::uuid, 'ready', 'synced', 's3', 'vod/t/i/i.mkv', 'vod/t/i/i.mkv.att-a', 'index-old', true, true, 'backend-1')`, hash, tenant)
	exec(`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, size_bytes, is_complete, is_orphaned) VALUES ($1, $2, 10, true, false)`, hash, holder)

	version := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	claim := func(request, node, tenantID string, v sql.NullInt64) bool {
		t.Helper()
		_, err := q.ClaimDtshAttempt(ctx, foghorndb.ClaimDtshAttemptParams{
			ArtifactHash: hash, DtshSyncRequestID: sql.NullString{String: request, Valid: true},
			DtshSyncNodeID: sql.NullString{String: node, Valid: true}, TenantID: tenantID, IndexVersion: v,
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("claim %s on %s: %v", request, node, err)
		}
		return err == nil
	}
	complete := func(request, node, key string, v sql.NullInt64) bool {
		t.Helper()
		n, err := q.CompleteIncrementalDtshSync(ctx, foghorndb.CompleteIncrementalDtshSyncParams{
			ArtifactHash: hash, DtshSyncRequestID: sql.NullString{String: request, Valid: true},
			DtshSyncNodeID: sql.NullString{String: node, Valid: true}, TenantID: tenant, ActiveDtshKey: key, IndexVersion: v,
		})
		if err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	stored := func(key string, v sql.NullInt64) {
		t.Helper()
		var gotKey string
		var synced bool
		var got sql.NullInt64
		if err := conn.QueryRowContext(ctx, `SELECT active_dtsh_key, dtsh_synced, dtsh_version FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&gotKey, &synced, &got); err != nil {
			t.Fatal(err)
		}
		if gotKey != key || !synced || got != v {
			t.Fatalf("stored index = %s synced=%t version=%v; want %s in use with version %v", gotKey, synced, got, key, v)
		}
	}

	if claim("no-version", holder, tenant, sql.NullInt64{}) {
		t.Fatal("an upload without a version replaced a stored index")
	}
	if claim("foreign", holder, other, version(9)) {
		t.Fatal("another tenant claimed the index")
	}
	if claim("cold", cold, tenant, version(9)) {
		t.Fatal("a node with only read access claimed the index")
	}
	// The stored version is unknown, so any known version replaces it.
	if !claim("first", holder, tenant, version(2)) {
		t.Fatal("a node holding the media could not replace an index of unknown version")
	}
	stored("index-old", sql.NullInt64{})
	if complete("first", cold, "index-foreign", version(2)) {
		t.Fatal("another node completed the attempt")
	}
	if _, err := q.FailDtshAttempt(ctx, foghorndb.FailDtshAttemptParams{
		ArtifactHash: hash, DtshSyncRequestID: sql.NullString{String: "first", Valid: true},
		DtshSyncNodeID: sql.NullString{String: holder, Valid: true}, TenantID: tenant, ErrorMessage: "upload failed",
	}); err != nil {
		t.Fatal(err)
	}
	stored("index-old", sql.NullInt64{})

	exec(`UPDATE foghorn.artifacts SET dtsh_last_attempt = NOW() - INTERVAL '1 hour' WHERE artifact_hash = $1`, hash)
	if !claim("second", holder, tenant, version(2)) || !complete("second", holder, "index-v2", version(2)) {
		t.Fatal("a failed replacement could not be retried")
	}
	stored("index-v2", version(2))
	for _, v := range []int64{0, 1, 2} {
		if claim("older", holder, tenant, version(v)) {
			t.Fatalf("index version %d replaced version 2", v)
		}
	}

	// A node without the media needs this tenant's own completed index job, and only recently.
	const insertJob = `INSERT INTO foghorn.processing_jobs (tenant_id, artifact_hash, job_type, status, processing_node_id, completed_at) VALUES ($1::uuid, $2, $3, $4, $5, NOW() - $6::interval)`
	for _, job := range []struct{ tenant, jobType, status, node, age string }{
		{other, "index", "completed", cold, "0 seconds"},
		{tenant, "thumbnail", "completed", cold, "0 seconds"},
		{tenant, "index", "processing", cold, "0 seconds"},
		{tenant, "index", "completed", "node-else", "0 seconds"},
		{tenant, "index", "completed", cold, "2 hours"},
	} {
		exec(insertJob, job.tenant, hash, job.jobType, job.status, job.node, job.age)
		if claim("cold", cold, tenant, version(9)) {
			t.Fatalf("a node without the media claimed the index after job %+v", job)
		}
	}
	exec(insertJob, tenant, hash, "index", "completed", cold, "0 seconds")
	if !claim("cold", cold, tenant, version(9)) {
		t.Fatal("the node that completed the index job could not upload its index")
	}
	stored("index-v2", version(2))
	if !complete("cold", cold, "index-v9", version(9)) {
		t.Fatal("the node that completed the index job could not publish its index")
	}
	stored("index-v9", version(9))
}
