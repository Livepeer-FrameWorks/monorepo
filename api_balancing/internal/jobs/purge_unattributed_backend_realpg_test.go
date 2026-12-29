//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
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

// A chapter that is deleted before anything of it is stored names only the
// cluster it was recorded in, which is one of the clusters the cell serves and
// not the cell's own ID. Both purges free such a row. One of a cluster that
// another cell serves stays, and so does one that records a storage cluster.
func TestPurgeAdoptsUnstoredArtifactsOfServedClusters_RealPG(t *testing.T) {
	control.AddServedCluster("media-eu-served")
	const local, peer, stored = "unstored-of-served-cluster", "unstored-of-peer-cluster", "stored-by-served-cluster"
	cleaner := func() *artifacts.Cleaner {
		return &artifacts.Cleaner{LocalCluster: "platform-eu", LocalBackendID: "backend-eu", S3: &fakeS3{}}
	}
	for name, purge := range map[string]func(*sql.DB) error{
		"retention": func(conn *sql.DB) error {
			NewPurgeDeletedJob(PurgeDeletedConfig{DB: conn, Logger: logging.NewLogger(), RetentionAge: 30 * 24 * time.Hour, Cleaner: cleaner()}).purgeArtifactBytesAndRows(t.Context())
			return nil
		},
		"erased account": func(conn *sql.DB) error {
			execAll(t, conn, `INSERT INTO foghorn.tenant_erasures (tenant_id, media_deleted_at) VALUES ('`+erasedJobsTenant+`', NOW())`)
			_, err := PurgeErasedTenantArtifacts(t.Context(), conn, cleaner(), logging.NewLogger(), erasedJobsTenant, []string{local})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startRealPGForCleanup(t)
			execAll(t, conn, `INSERT INTO foghorn.cell_storage_identity (backend_id, bucket, endpoint, region, prefix) VALUES ('backend-eu', 'media', 'https://s3.example', 'eu-central-1', '')`)
			for hash, clusters := range map[string]string{local: `'media-eu-served', NULL`, peer: `'media-us', NULL`, stored: `'media-eu-served', 'media-eu-served'`} {
				execAll(t, conn, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, origin_type, tenant_id, status, storage_location, sync_status, updated_at, deletion_cause, origin_cluster_id, storage_cluster_id)
					VALUES ('`+hash+`', 'vod', 'dvr_chapter', '`+erasedJobsTenant+`', 'deleted', 'pending', 'pending', NOW() - INTERVAL '40 days', 'other', `+clusters+`)`,
					`UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision WHERE artifact_hash = '`+hash+`'`)
			}
			if err := purge(conn); err != nil {
				t.Errorf("purge: %v", err)
			}
			if purgeRowExists(t, conn, local) {
				t.Error("the chapter of a cluster this cell serves was kept")
			}
			for _, hash := range []string{peer, stored} {
				var backend sql.NullString
				if err := conn.QueryRowContext(t.Context(), `SELECT backend_id FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&backend); err != nil || backend.Valid {
					t.Errorf("%s: backend %q, %v; want the row kept without one", hash, backend.String, err)
				}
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
