package jobs

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

var purgeListColumns = []string{"artifact_hash", "artifact_type", "tenant_id", "stream_internal_name", "format", "storage_cluster_id", "origin_cluster_id", "s3_key", "original_s3_key", "s3_url", "sync_object_key", "active_object_key", "active_dtsh_key", "durable_backend_local", "backend_id", "status"}

// A pass whose time is spent keeps its place; the next pass lists after it,
// and a pass that reaches the end of the candidates starts over next time.
func TestPurgeResumesWhereThePreviousPassStopped(t *testing.T) {
	fake := &fakeS3{}
	j, mock, closeDB := newPurgeJob(t, fake)
	defer closeDB()
	j.purgeAfterHash = "mid-hash"

	// The first row's delete spends the pass's time, so the second is not attempted.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j.cleaner.S3 = &cancelingThumbnailS3{fakeS3: fake, cancel: cancel}
	expectMarkFailedDeleted(mock)
	mock.ExpectQuery("FROM foghorn.artifacts a").WithArgs("720h0m0s", "backend-eu", "mid-hash", purgePageSize).
		WillReturnRows(sqlmock.NewRows(purgeListColumns).
			AddRow("next-hash", "dvr", "tenant-a", "stream-x", "", "", "", "", "", "", "", "", "", false, "backend-eu", "deleted").
			AddRow("later-hash", "dvr", "tenant-a", "stream-x", "", "", "", "", "", "", "", "", "", false, "backend-eu", "deleted"))
	j.purgeArtifactBytesAndRows(ctx)
	if j.purgeAfterHash != "next-hash" || len(fake.deletePrefixCalls) != 1 {
		t.Fatalf("stopped pass left the cursor at %q after deleting %v, want it after next-hash with one delete", j.purgeAfterHash, fake.deletePrefixCalls)
	}

	j.cleaner.S3 = fake
	fake.deletePrefixCalls = nil
	expectMarkFailedDeleted(mock)
	mock.ExpectQuery("FROM foghorn.artifacts a").WithArgs("720h0m0s", "backend-eu", "next-hash", purgePageSize).
		WillReturnRows(sqlmock.NewRows(purgeListColumns))
	j.purgeArtifactBytesAndRows(context.Background())
	if j.purgeAfterHash != "" {
		t.Fatalf("pass that reached the end left the cursor at %q, want the next pass to start over", j.purgeAfterHash)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
