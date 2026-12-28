//go:build schema_verify

package jobs

import (
	"context"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// More rows that can never be purged than one listing page holds, all older
// than a purgeable row, do not keep that row from being purged: the purge
// pages past them in the same pass.
func TestPurgePagesPastRowsItCannotPurge_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx := context.Background()
	const tid = "11111111-1111-1111-1111-111111111111"
	if _, err := conn.Exec(`
		INSERT INTO foghorn.artifacts
		  (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, sync_status, storage_location,
		   storage_cluster_id, durable_backend_local, backend_id, catalog_revision, catalog_synced_rev, updated_at, deletion_cause)
		SELECT 'stuck-' || lpad(n::text, 5, '0'), 'dvr', $1::uuid, 'live', 'deleted', 'synced', 's3',
		       'platform-eu', false, 'backend-us', 1, 1, NOW() - INTERVAL '45 days', 'other'
		FROM generate_series(1, 1001) AS n`, tid); err != nil {
		t.Fatal(err)
	}
	// Sorts after the stuck rows by both age and hash.
	const ready = "zz-ready-to-purge"
	seedPurgeableDVR(t, conn, ready, tid, "platform-eu", "backend-eu", false)
	if _, err := conn.Exec(`UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision`); err != nil {
		t.Fatal(err)
	}

	fake := &fakeS3{}
	job := NewPurgeDeletedJob(PurgeDeletedConfig{
		DB:                      conn,
		Logger:                  logging.NewLogger(),
		RetentionAge:            30 * 24 * time.Hour,
		Cleaner:                 &artifacts.Cleaner{LocalCluster: "platform-eu", LocalBackendID: "backend-eu", S3: fake},
		AllowCrossClusterDelete: true,
	})
	job.purgeArtifactBytesAndRows(ctx)

	if purgeRowExists(t, conn, ready) {
		t.Fatal("purgeable row behind 1001 unpurgeable rows was not purged")
	}
	if prefix := artifacts.BuildDVRS3Key(tid, "live-"+ready, ready); !slices.Contains(fake.deletePrefixCalls, prefix) {
		t.Fatalf("recording prefix %q was not deleted", prefix)
	}
	var stuck int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.artifacts WHERE artifact_hash LIKE 'stuck-%'`).Scan(&stuck); err != nil {
		t.Fatal(err)
	}
	if stuck != 1001 {
		t.Fatalf("%d unpurgeable rows remain, want all 1001 retained", stuck)
	}
}
