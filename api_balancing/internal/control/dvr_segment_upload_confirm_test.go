package control

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// storedDVRSegmentObjects makes every looked-up object exist with size bytes.
func storedDVRSegmentObjects(size int64) func(context.Context, string) (bool, int64, string, error) {
	return func(context.Context, string) (bool, int64, string, error) {
		return true, size, "etag", nil
	}
}

// An 'uploaded' row is what eviction and reclaim delete a node's only copy on,
// so Foghorn records it only for an object storage holds with the size the
// node reported. A node that reports an upload storage does not hold, or holds
// truncated, leaves the row awaited; a failed lookup asks for the report again.
func TestDVRSegmentUploadedOnlyForTheObjectStorageHolds(t *testing.T) {
	cases := []struct {
		name    string
		head    func(context.Context, string) (bool, int64, string, error)
		marked  bool
		wantErr bool
	}{
		{name: "the object with the reported size", head: storedDVRSegmentObjects(4096), marked: true},
		{name: "no object", head: func(context.Context, string) (bool, int64, string, error) { return false, 0, "", nil }},
		{name: "a truncated object", head: storedDVRSegmentObjects(1000)},
		{name: "a failed lookup", head: func(context.Context, string) (bool, int64, string, error) {
			return false, 0, "", errors.New("s3 unavailable")
		}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock, s3, _ := setupArtifactTestDeps(t)
			mock.MatchExpectationsInOrder(false)
			s3.headObjectInfoFn = tc.head
			mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-c").
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
			expectSegmentHolders(mock, "dvr-c", []string{"seg-1.ts"}, "node-1")
			if tc.marked {
				expectSegmentMarkedUploaded(mock, "dvr-c", "seg-1.ts", "node-1")
			}

			err := processMarkDVRSegmentUploaded(&ipcpb.MarkDVRSegmentUploaded{
				DvrHash: "dvr-c", SegmentName: "seg-1.ts", SizeBytes: 4096,
			}, "node-1", logging.NewLogger())
			if (err != nil) != tc.wantErr {
				t.Fatalf("report error = %v, want error %v", err, tc.wantErr)
			}
			waitDVRUploadFollowups(t)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("marked=%v: %v", tc.marked, err)
			}
			s3.mu.Lock()
			heads := append([]string(nil), s3.headCalls...)
			s3.mu.Unlock()
			if len(heads) != 1 || heads[0] != "dvr/segments/seg-1.ts" {
				t.Fatalf("looked up %v, want the row's key dvr/segments/seg-1.ts", heads)
			}
		})
	}
}

// storeDVRSegmentObjects makes the test's object store hold the objects named
// by key with their sizes, in place of the suite's default store.
func storeDVRSegmentObjects(t *testing.T, sizes map[string]int64) {
	t.Helper()
	previous := s3Client
	s3Client = &mockS3Client{
		descBucket: "cell-bucket", descEndpoint: "https://cell.s3", descRegion: "eu-central", descPrefix: "prod",
		headObjectInfoFn: func(_ context.Context, key string) (bool, int64, string, error) {
			size, ok := sizes[key]
			return ok, size, "etag", nil
		},
	}
	t.Cleanup(func() { s3Client = previous })
}

// noStoredDVRSegmentObject makes every looked-up object absent.
func noStoredDVRSegmentObject(context.Context, string) (bool, int64, string, error) {
	return false, 0, "", nil
}

// A node reports a segment lost before upload when its file is gone and its
// ledger row never became 'uploaded'. The upload can still have reached
// storage, its report lost or not yet applied, and then the segment is not
// lost: recording a proof of loss would finalize its chapter without media
// storage holds. Foghorn records such a segment uploaded instead, and a failed
// lookup asks for the report again.
func TestDVRSegmentReportedLostBeforeUploadIsStoredWhenStorageHoldsIt(t *testing.T) {
	t.Run("storage holds the object", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		mock.MatchExpectationsInOrder(false)
		s3.headObjectInfoFn = storedDVRSegmentObjects(4096)
		for range 2 {
			mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-l").
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
			expectSegmentHolders(mock, "dvr-l", []string{"seg-1.ts"}, "node-1")
		}
		expectSegmentMarkedUploaded(mock, "dvr-l", "seg-1.ts", "node-1")

		if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
			DvrHash: "dvr-l", SegmentName: "seg-1.ts", Reason: "missing_pre_upload", WasUploaded: false,
		}, "node-1", logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		waitDVRUploadFollowups(t)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("the stored segment was not recorded uploaded: %v", err)
		}
	})

	t.Run("the lookup fails", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		s3.headObjectInfoFn = func(context.Context, string) (bool, int64, string, error) {
			return false, 0, "", errors.New("s3 unavailable")
		}
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-l").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-l", []string{"seg-1.ts"}, "node-1")
		// No UPDATE: the loss is not recorded while storage is unknown.

		if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
			DvrHash: "dvr-l", SegmentName: "seg-1.ts", Reason: "missing_pre_upload", WasUploaded: false,
		}, "node-1", logging.NewLogger()); err == nil {
			t.Fatal("a report whose storage lookup failed must be delivered again")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
