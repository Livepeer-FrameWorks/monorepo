package control

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
)

// The session lookup is scoped to the tenant, the stream and the reporting
// node; a tenant that is not a UUID owns no session and costs no query, and a
// failed read is an error rather than "no session".
func TestIngestSessionHeldOnNodeScopesToTenantStreamAndNode(t *testing.T) {
	mock := withMockDB(t)
	const tenant = "5f0c1e2a-8a39-4f0e-9a43-3f1d2a7c9b10"
	mock.ExpectQuery("foghorn.ingest_sessions").WithArgs(tenant, "stream", "node").
		WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(true))
	if held, err := IngestSessionHeldOnNode(context.Background(), tenant, "stream", "node"); err != nil || !held {
		t.Fatalf("held = %v, %v", held, err)
	}
	if held, err := IngestSessionHeldOnNode(context.Background(), "not-a-uuid", "stream", "node"); err != nil || held {
		t.Fatalf("non-UUID tenant: held = %v, %v", held, err)
	}
	mock.ExpectQuery("foghorn.ingest_sessions").WillReturnError(errors.New("database down"))
	if _, err := IngestSessionHeldOnNode(context.Background(), tenant, "stream", "node"); err == nil {
		t.Fatal("a failed session read answered as no session")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// processing+ names look up the job by artifact hash and dvr+ names the
// recording by internal name, scoped to the tenant and the node; other kinds
// and non-UUID tenants cost no query, and a failed read is an error.
func TestArtifactJobHeldOnNodeScopesToTenantArtifactAndNode(t *testing.T) {
	mock := withMockDB(t)
	const tenant = "5f0c1e2a-8a39-4f0e-9a43-3f1d2a7c9b10"
	mock.ExpectQuery("foghorn.processing_jobs").WithArgs(tenant, "hash", "node").
		WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(true))
	if held, err := ArtifactJobHeldOnNode(context.Background(), tenant, "processing+hash", "node"); err != nil || !held {
		t.Fatalf("processing: held = %v, %v", held, err)
	}
	mock.ExpectQuery("foghorn.artifacts").WithArgs(tenant, "dvr-name", "node").
		WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(true))
	if held, err := ArtifactJobHeldOnNode(context.Background(), tenant, "dvr+dvr-name", "node"); err != nil || !held {
		t.Fatalf("dvr: held = %v, %v", held, err)
	}
	for _, name := range []string{"vod+hash", "live+stream", "stream", "processing+"} {
		if held, err := ArtifactJobHeldOnNode(context.Background(), tenant, name, "node"); err != nil || held {
			t.Fatalf("%s: held = %v, %v", name, held, err)
		}
	}
	if held, err := ArtifactJobHeldOnNode(context.Background(), "not-a-uuid", "processing+hash", "node"); err != nil || held {
		t.Fatalf("non-UUID tenant: held = %v, %v", held, err)
	}
	mock.ExpectQuery("foghorn.processing_jobs").WillReturnError(errors.New("database down"))
	if _, err := ArtifactJobHeldOnNode(context.Background(), tenant, "processing+hash", "node"); err == nil {
		t.Fatal("a failed job read answered as no job")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Running media needs the official cluster or a grant; a platform-shared
// serving cell without a grant does not qualify.
func TestClusterRunAccessibleForTenantEnvelope(t *testing.T) {
	peers := []*clusterpeerpb.TenantClusterPeer{{ClusterId: "granted"}}
	for cluster, want := range map[string]bool{"official": true, "granted": true, "other-tenant-private": false, "": false} {
		if got := ClusterRunAccessibleForTenantEnvelope(cluster, "tenant", "official", peers); got != want {
			t.Fatalf("%q: got %v want %v", cluster, got, want)
		}
	}
	if ClusterRunAccessibleForTenantEnvelope("official", "", "official", peers) {
		t.Fatal("an empty tenant was granted")
	}
}
