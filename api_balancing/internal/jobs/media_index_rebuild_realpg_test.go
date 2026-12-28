//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Only stored assets of this cell whose index is older than their own cluster writes are rebuilt, a few at
// a time and a few times per version, and their jobs can be claimed although the asset is published.
func TestMediaIndexRebuild_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx, q, logger := context.Background(), foghorndb.New(conn), logging.NewLogger()
	const tenant = "7a1e0000-0000-4000-8000-000000000921"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	required := MediaIndexRequirements{
		ClusterIDs: []string{"eu", "eu", "us"}, Formats: []string{"mkv", "mp4", "mkv"}, Versions: []int64{9, 5, 8},
	}
	asset := func(hash, kind, format, cluster string, version any, change string) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, internal_name, artifact_type, tenant_id, status, sync_status, storage_location, format, origin_cluster_id, sync_object_key, active_object_key, active_dtsh_key, dtsh_synced, dtsh_version, durable_backend_local, backend_id, size_bytes, created_at)
			VALUES ($1::text, $1::text || '-name', $2, $3::uuid, 'ready', 'synced', 's3', $4, $5, 'k/' || $1::text, 'k/' || $1::text, 'i/' || $1::text, true, $6, true, 'backend-1', 100, NOW() - INTERVAL '2 days')`,
			hash, kind, tenant, format, cluster, version)
		if change != "" {
			exec(`UPDATE foghorn.artifacts SET `+change+` WHERE artifact_hash = $1`, hash)
		}
	}
	asset("outdated-mkv", "vod", "MKV", "eu", 2, "")
	asset("outdated-mp4", "clip", "mp4", "eu", 0, "")
	asset("unknown-version", "vod", "mkv", "eu", nil, "")
	asset("current-in-us", "vod", "mkv", "us", 8, "")
	asset("same-version-in-eu", "vod", "mkv", "eu", 8, "")
	asset("current", "vod", "mkv", "eu", 9, "")
	asset("no-rule", "vod", "flac", "eu", 1, "")
	asset("other-cluster", "vod", "mkv", "ap", 1, "")
	asset("federated", "vod", "mkv", "eu", 2, "federated_pointer = true")
	asset("foreign-storage", "vod", "mkv", "eu", 2, "durable_backend_local = false")
	asset("unsaved", "vod", "mkv", "eu", 2, "sync_status = 'pending'")
	asset("unpublished", "vod", "mkv", "eu", 2, "status = 'processing'")
	asset("recording", "dvr", "mkv", "eu", 2, "")

	list := func(forRebuild bool) []string {
		t.Helper()
		rows, err := q.ListOutdatedMediaIndexes(ctx, foghorndb.ListOutdatedMediaIndexesParams{
			ForRebuild: forRebuild, MinAgeSeconds: 3600, RetryAfterSeconds: 3600, MaxFailures: mediaIndexMaxFailures, BatchLimit: 100,
			ClusterIds: required.ClusterIDs, Formats: required.Formats, Versions: required.Versions,
		})
		if err != nil {
			t.Fatal(err)
		}
		var hashes []string
		for _, row := range rows {
			hashes = append(hashes, row.ArtifactHash)
		}
		slices.Sort(hashes)
		return hashes
	}
	outdated := []string{"outdated-mkv", "outdated-mp4", "same-version-in-eu", "unknown-version"}
	if got := list(false); !slices.Equal(got, outdated) {
		t.Fatalf("outdated = %v, want %v", got, outdated)
	}
	if n, err := QueueMediaIndexRebuilds(ctx, conn, MediaIndexRequirements{}, logger); err != nil || n != 0 {
		t.Fatalf("without requirements: queued %d, %v", n, err)
	}

	counts, err := q.CountMediaIndexes(ctx, foghorndb.CountMediaIndexesParams{ClusterIds: required.ClusterIDs, Formats: required.Formats, Versions: required.Versions})
	if err != nil || len(counts) != 2 {
		t.Fatalf("counts = %+v, %v", counts, err)
	}
	if mkv := counts[0]; mkv.Format != "mkv" || mkv.CurrentCount != 2 || mkv.OutdatedCount != 2 || mkv.UnknownCount != 1 || mkv.RebuildingCount != 0 {
		t.Fatalf("mkv counts = %+v", mkv)
	}

	// Two at a time, and none while two are active.
	if n, queueErr := QueueMediaIndexRebuilds(ctx, conn, required, logger); queueErr != nil || n != mediaIndexMaxActive {
		t.Fatalf("queued %d, %v; want %d", n, queueErr, mediaIndexMaxActive)
	}
	if n, queueErr := QueueMediaIndexRebuilds(ctx, conn, required, logger); queueErr != nil || n != 0 {
		t.Fatalf("queued %d more while the limit was reached, %v", n, queueErr)
	}
	claimed, err := q.ClaimQueuedProcessingJobs(ctx, 20)
	if err != nil || len(claimed) != mediaIndexMaxActive {
		t.Fatalf("claimed %d index jobs of published assets, %v", len(claimed), err)
	}
	for _, job := range claimed {
		if job.JobType != "index" || !job.InternalName.Valid || !job.SourceParams.Valid {
			t.Fatalf("claimed job = %+v", job)
		}
	}
	if got := list(true); len(got) != len(outdated)-mediaIndexMaxActive {
		t.Fatalf("rebuildable while two are active = %v", got)
	}

	// A recent attempt waits, spent failures stop, and neither counts against another version.
	exec(`DELETE FROM foghorn.processing_jobs`)
	attempt := func(version, status, age string) {
		t.Helper()
		exec(`INSERT INTO foghorn.processing_jobs (tenant_id, artifact_hash, job_type, status, source_params, created_at)
			VALUES ($1::uuid, 'outdated-mkv', 'index', $2, jsonb_build_object('index_version', $3::text), NOW() - $4::interval)`, tenant, status, version, age)
	}
	rebuildable := func() bool { t.Helper(); return slices.Contains(list(true), "outdated-mkv") }
	for range mediaIndexMaxFailures {
		attempt("8", "failed", "1 minute")
	}
	if !rebuildable() {
		t.Fatal("failed rebuilds to an earlier version block this one")
	}
	attempt("9", "failed", "1 minute")
	if rebuildable() {
		t.Fatal("a rebuild is retried right after it failed")
	}
	exec(`UPDATE foghorn.processing_jobs SET created_at = NOW() - INTERVAL '2 hours'`)
	if !rebuildable() {
		t.Fatal("a failed rebuild is never retried")
	}
	for range mediaIndexMaxFailures - 1 {
		attempt("9", "failed", "2 hours")
	}
	if rebuildable() {
		t.Fatal("a rebuild is retried after its failures are used up")
	}
	if got := list(false); !slices.Equal(got, outdated) {
		t.Fatalf("an index that could not be rebuilt is no longer reported: %v", got)
	}

	// The completed job names the asset, only for its own tenant and node.
	const job = "7a1e0000-0000-4000-8000-00000000092a"
	exec(`INSERT INTO foghorn.processing_jobs (job_id, tenant_id, artifact_hash, job_type, status, processing_node_id) VALUES ($1::uuid, $2::uuid, 'outdated-mp4', 'index', 'completed', 'node-1')`, job, tenant)
	read := func(tenantID, node string) error {
		_, readErr := q.GetIndexJobArtifact(ctx, foghorndb.GetIndexJobArtifactParams{JobID: job, TenantID: tenantID, NodeID: sql.NullString{String: node, Valid: true}})
		return readErr
	}
	if read(tenant, "node-1") != nil || read(tenant, "node-2") != sql.ErrNoRows || read("7a1e0000-0000-4000-8000-000000000922", "node-1") != sql.ErrNoRows {
		t.Fatal("a completed index job is not bound to its tenant and node")
	}
}
