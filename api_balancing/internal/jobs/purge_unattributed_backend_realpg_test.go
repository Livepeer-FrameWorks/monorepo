//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A deleted artifact written before backend attribution existed has no
// recorded backend_id. One Foghorn database has one immutable store, recorded
// in cell_storage_identity and proven against Quartermaster at the cell's
// first boot, so a locally-owned unattributed row's bytes are on that store.
// The purge adopts that identity for such rows and frees their bytes, in both
// purge modes. Remote rows are not adopted, and a row recorded on another
// store is retained.
func TestPurgeAdoptsCellStoreForUnattributedLocalArtifacts_RealPG(t *testing.T) {
	for _, crossCluster := range []bool{false, true} {
		t.Run(map[bool]string{false: "local_only", true: "cross_cluster"}[crossCluster], func(t *testing.T) {
			conn := startRealPGForCleanup(t)
			ctx := context.Background()
			const tid = "11111111-1111-1111-1111-111111111111"
			if _, err := conn.Exec(`INSERT INTO foghorn.cell_storage_identity (backend_id, bucket, endpoint, region, prefix)
				VALUES ('backend-eu', 'media', 'https://s3.example', 'eu-central-1', '')`); err != nil {
				t.Fatal(err)
			}
			seedPurgeableDVR(t, conn, "hash-legacy-dvr", tid, "", "", false)
			seedPurgeableDVR(t, conn, "hash-legacy-local-cluster", tid, "platform-eu", "", false)
			seedPurgeableDVR(t, conn, "hash-legacy-durable-alias", tid, "alias-eu", "", true)
			seedPurgeableDVR(t, conn, "hash-null-remote", tid, "remote-x", "", false)
			seedPurgeableDVR(t, conn, "hash-foreign-store", tid, "platform-eu", "backend-us", false)

			fake := &fakeS3{}
			job := NewPurgeDeletedJob(PurgeDeletedConfig{
				DB:                      conn,
				Logger:                  logging.NewLogger(),
				RetentionAge:            30 * 24 * time.Hour,
				Cleaner:                 &artifacts.Cleaner{LocalCluster: "platform-eu", LocalBackendID: "backend-eu", S3: fake},
				AllowCrossClusterDelete: crossCluster,
			})
			job.purgeArtifactBytesAndRows(ctx)

			for _, hash := range []string{"hash-legacy-dvr", "hash-legacy-local-cluster", "hash-legacy-durable-alias"} {
				if purgeRowExists(t, conn, hash) {
					t.Errorf("%s: unattributed local row was retained, want its bytes freed and the row purged", hash)
				}
				if prefix := artifacts.BuildDVRS3Key(tid, "live-"+hash, hash); !slices.Contains(fake.deletePrefixCalls, prefix) {
					t.Errorf("%s: recording prefix %q was not deleted (deleted %v)", hash, prefix, fake.deletePrefixCalls)
				}
			}
			for _, hash := range []string{"hash-null-remote", "hash-foreign-store"} {
				if !purgeRowExists(t, conn, hash) {
					t.Errorf("%s must be retained but was purged", hash)
				}
			}
			var remoteBackend sql.NullString
			if err := conn.QueryRow(`SELECT backend_id FROM foghorn.artifacts WHERE artifact_hash = 'hash-null-remote'`).Scan(&remoteBackend); err != nil {
				t.Fatal(err)
			}
			if remoteBackend.Valid {
				t.Errorf("remote row was attributed to backend %q, want it left unattributed", remoteBackend.String)
			}
		})
	}
}

func seedPurgeableDVR(t *testing.T, conn *sql.DB, hash, tenantID, storageCluster, backendID string, durableLocal bool) {
	t.Helper()
	nullable := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	if _, err := conn.Exec(`
		INSERT INTO foghorn.artifacts
		  (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, sync_status, storage_location,
		   storage_cluster_id, origin_cluster_id, durable_backend_local, backend_id,
		   catalog_revision, catalog_synced_rev, updated_at, deletion_cause)
		VALUES ($1::text, 'dvr', $2::uuid, 'live-' || $1::text, 'deleted', 'synced', 's3',
		   $3, NULL, $4, $5,
		   1, 1, NOW() - INTERVAL '40 days', 'other')`, hash, tenantID, nullable(storageCluster), durableLocal, nullable(backendID)); err != nil {
		t.Fatalf("seed %s: %v", hash, err)
	}
	if _, err := conn.Exec(`UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision WHERE artifact_hash = $1`, hash); err != nil {
		t.Fatalf("ack catalog %s: %v", hash, err)
	}
}

func purgeRowExists(t *testing.T, conn *sql.DB, hash string) bool {
	t.Helper()
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", hash, err)
	}
	return n > 0
}
