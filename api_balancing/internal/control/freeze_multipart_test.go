package control

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/storage"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"google.golang.org/protobuf/proto"
)

const largeFreezeSize = int64(5_549_703_522)

func largeFreezeParts() []storage.UploadedPart {
	partSize, count, _ := storage.PlanServerMultipart(largeFreezeSize)
	parts := make([]storage.UploadedPart, count)
	for i := range parts {
		parts[i] = storage.UploadedPart{PartNumber: i + 1, ETag: "etag", SizeBytes: min(partSize, largeFreezeSize-int64(i)*partSize)}
	}
	return parts
}

func TestFinishMultipartFreeze(t *testing.T) {
	upload := multipartFreezeUpload{id: "upload-1", size: largeFreezeSize}
	lost := errors.New("connection reset")
	for _, tc := range []struct {
		name         string
		parts        func([]storage.UploadedPart) []storage.UploadedPart
		listErr      error
		completeErr  error
		sizes        []int64 // size each HEAD reports, 0 for no object; the last repeats
		invalid      bool
		retryable    bool
		wantComplete bool
	}{
		{name: "completes the listed parts", sizes: []int64{0, largeFreezeSize}, wantComplete: true},
		{name: "already completed", sizes: []int64{largeFreezeSize}},
		{name: "completion reply lost, object present", completeErr: lost, sizes: []int64{0, largeFreezeSize}, wantComplete: true},
		{name: "completion failed, object absent", completeErr: lost, sizes: []int64{0}, retryable: true, wantComplete: true},
		{name: "another replica completed it before the list", listErr: &types.NoSuchUpload{}, sizes: []int64{0, largeFreezeSize}},
		{name: "upload aborted", listErr: &types.NoSuchUpload{}, sizes: []int64{0}, invalid: true},
		{name: "list failed", listErr: lost, sizes: []int64{0}, retryable: true},
		{name: "object has another size", sizes: []int64{0, largeFreezeSize - 1}, invalid: true, wantComplete: true},
		{name: "object not visible after completion", sizes: []int64{0}, retryable: true, wantComplete: true},
		{name: "missing part", sizes: []int64{0}, invalid: true, parts: func(p []storage.UploadedPart) []storage.UploadedPart { return p[:len(p)-1] }},
		{name: "short part", sizes: []int64{0}, invalid: true, parts: func(p []storage.UploadedPart) []storage.UploadedPart { p[3].SizeBytes--; return p }},
		{name: "long last part", sizes: []int64{0}, invalid: true, parts: func(p []storage.UploadedPart) []storage.UploadedPart { p[len(p)-1].SizeBytes++; return p }},
		{name: "misnumbered part", sizes: []int64{0}, invalid: true, parts: func(p []storage.UploadedPart) []storage.UploadedPart { p[1].PartNumber = 1; return p }},
		{name: "part without an ETag", sizes: []int64{0}, invalid: true, parts: func(p []storage.UploadedPart) []storage.UploadedPart { p[0].ETag = ""; return p }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heads, completed := 0, false
			store := &mockS3Client{
				headObjectInfoFn: func(context.Context, string) (bool, int64, string, error) {
					size := tc.sizes[min(heads, len(tc.sizes)-1)]
					heads++
					return size > 0, size, "etag", nil
				},
				listPartsFn: func(string, string) ([]storage.UploadedPart, error) {
					parts := largeFreezeParts()
					if tc.parts != nil {
						parts = tc.parts(parts)
					}
					return parts, tc.listErr
				},
				completeMultipartFn: func(_, id string, parts []storage.CompletedPart) error {
					completed = true
					if id != upload.id || len(parts) != 83 {
						t.Errorf("completed %q with %d parts, want %q with 83", id, len(parts), upload.id)
					}
					return tc.completeErr
				},
			}
			err := finishMultipartFreeze(t.Context(), store, "key.att-1", upload)
			switch {
			case tc.invalid && !errors.Is(err, errMultipartFreezeInvalid),
				tc.retryable && (err == nil || errors.Is(err, errMultipartFreezeInvalid)),
				!tc.invalid && !tc.retryable && err != nil:
				t.Fatalf("err = %v; want invalid=%v retryable=%v", err, tc.invalid, tc.retryable)
			}
			if completed != tc.wantComplete {
				t.Fatalf("completed = %v, want %v", completed, tc.wantComplete)
			}
		})
	}
}

func setupLargeFreeze(t *testing.T, protocol int32) (sqlmock.Sqlmock, *mockS3Client) {
	t.Helper()
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	freezeSourceSizeFn = func(context.Context, string, string, string) (int64, error) { return largeFreezeSize, nil }
	prevMint := canMintOriginLocallyFn
	canMintOriginLocallyFn = func(context.Context, string, string) bool { return true }
	t.Cleanup(func() { canMintOriginLocallyFn = prevMint })
	state.DefaultManager().SetNodeInfo("node-1", "n", true, nil, nil, "", "", nil)
	state.DefaultManager().SetNodeConnectionInfo(context.Background(), "node-1", "n", "", "media-us-1", nil)
	t.Cleanup(SetupTestRegistry("node-1", &mockStream{}))
	registry.conns["node-1"].protocolVersion = protocol
	return mock, s3Mock
}

func prepareLargeFreeze() (FreezeAssignment, string, bool) {
	return PrepareLocalFreezeAssignment(context.Background(), "vod", "hash-1", "tenant-a", "", "mkv", "media-us-1", "node-1", 30*time.Minute)
}

func expectFreezeClaim(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE foghorn.artifacts\s+SET storage_location = 'freezing'`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.freeze_publication_ledger").WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectCommit()
}

func TestLargeFreezeUploadsPartsToItsCandidate(t *testing.T) {
	mock, s3Mock := setupLargeFreeze(t, MultipartFreezeProtocolMin)
	expectFreezeClaim(mock)
	mock.ExpectExec("UPDATE foghorn.freeze_publication_ledger").
		WithArgs("upload-1", largeFreezeSize, sqlmock.AnyArg(), sqlmock.AnyArg(), "tenant-a").
		WillReturnResult(sqlmock.NewResult(0, 1))
	a, reason, ok := prepareLargeFreeze()
	if !ok || a.DtshStagingURL == "" || a.Multipart == nil {
		t.Fatalf("assignment = %+v, reason %q; want parts", a, reason)
	}
	if a.Multipart.GetSizeBytes() != largeFreezeSize || a.Multipart.GetPartSizeBytes() != storage.ServerPartSize || len(a.Multipart.GetPartUrls()) != 83 {
		t.Fatalf("multipart plan = %d bytes, %d per part, %d URLs", a.Multipart.GetSizeBytes(), a.Multipart.GetPartSizeBytes(), len(a.Multipart.GetPartUrls()))
	}
	candidate := FreezePublishKey(a.CanonicalKey, a.AttemptID)
	if got := strings.Join(s3Mock.multipartCalls, "; "); got != "create "+candidate+"; sign "+candidate {
		t.Fatalf("store calls = %s", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A small object takes the same path as one part, and an object whose size the node has not reported waits.
func TestFreezeSizesOutsideTheLargeCase(t *testing.T) {
	mock, _ := setupLargeFreeze(t, MultipartFreezeProtocolMin)
	freezeSourceSizeFn = func(context.Context, string, string, string) (int64, error) { return 1, nil }
	expectFreezeClaim(mock)
	mock.ExpectExec("UPDATE foghorn.freeze_publication_ledger").
		WithArgs("upload-1", int64(1), sqlmock.AnyArg(), sqlmock.AnyArg(), "tenant-a").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if a, reason, ok := prepareLargeFreeze(); !ok || a.Multipart.GetSizeBytes() != 1 || len(a.Multipart.GetPartUrls()) != 1 {
		t.Fatalf("assignment = %+v, reason %q; want one part of one byte", a, reason)
	}
	for _, size := range []int64{0, storage.MaxServerParts*storage.MaxPartSize + 1} {
		freezeSourceSizeFn = func(context.Context, string, string, string) (int64, error) { return size, nil }
		if _, reason, ok := prepareLargeFreeze(); ok || reason != "unsupported_size" {
			t.Fatalf("%d bytes: ok = %v, reason = %q; want unsupported_size before any claim", size, ok, reason)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestLargeFreezeThatCannotBeRecordedIsAbortedAndReleased(t *testing.T) {
	mock, s3Mock := setupLargeFreeze(t, MultipartFreezeProtocolMin)
	expectFreezeClaim(mock)
	mock.ExpectExec("UPDATE foghorn.freeze_publication_ledger").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE foghorn.artifacts\s+SET sync_status = 'failed', storage_location = 'local'`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if _, reason, ok := prepareLargeFreeze(); ok || reason != "multipart_begin_failed" {
		t.Fatalf("ok = %v, reason = %q; want multipart_begin_failed", ok, reason)
	}
	last := s3Mock.multipartCalls[len(s3Mock.multipartCalls)-1]
	if !strings.HasPrefix(last, "abort ") || !strings.HasSuffix(last, " upload-1") {
		t.Fatalf("store calls = %v, want the upload aborted", s3Mock.multipartCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestLargeFreezeWaitsForAMultipartSidecar(t *testing.T) {
	mock, s3Mock := setupLargeFreeze(t, MultipartFreezeProtocolMin-1)
	if _, reason, ok := prepareLargeFreeze(); ok || reason != "sidecar_protocol_unsupported" {
		t.Fatalf("ok = %v, reason = %q; want sidecar_protocol_unsupported", ok, reason)
	}
	if len(s3Mock.multipartCalls) != 0 {
		t.Fatalf("store calls = %v, want none", s3Mock.multipartCalls)
	}
	err := SendLocalFreezeRequest("node-1", &ipcpb.FreezeRequest{RequestId: "a", Multipart: &ipcpb.MultipartFreeze{SizeBytes: 1}})
	if !errors.Is(err, ErrFreezeProtocolUnsupported) {
		t.Fatalf("dispatch err = %v, want ErrFreezeProtocolUnsupported", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartCompletionPublishesWithoutACopy(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	const key = "tenant-1/vods/hash-1/hash-1.mkv"
	candidate := FreezePublishKey(key, "req-1")
	completed := false
	s3Mock.headObjectInfoFn = func(_ context.Context, k string) (bool, int64, string, error) {
		if k == candidate && completed {
			return true, largeFreezeSize, "etag", nil
		}
		return false, 0, "", nil
	}
	s3Mock.listPartsFn = func(string, string) ([]storage.UploadedPart, error) { return largeFreezeParts(), nil }
	s3Mock.completeMultipartFn = func(string, string, []storage.CompletedPart) error { completed = true; return nil }

	expectMetadata(mock, "hash-1", "req-1", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", "", "in_progress", key)
	mock.ExpectQuery("FROM foghorn.freeze_publication_ledger").WithArgs(candidate, "req-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"upload_id", "expected_size_bytes"}).AddRow("upload-1", largeFreezeSize))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status = 'synced'").
		WithArgs("s3://bucket/"+candidate, candidate, false, nil, "", largeFreezeSize, "hash-1", "tenant-1", "req-1", "node-1", key).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectNodeCopyGained(mock, "hash-1", "node-1", largeFreezeSize)
	mock.ExpectExec("INSERT INTO foghorn.vod_metadata").WithArgs("hash-1", candidate, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	expectLedgerClear(mock)
	mock.ExpectCommit()

	if err := processSyncComplete(&ipcpb.SyncComplete{AssetHash: "hash-1", Status: "success", RequestId: "req-1"}, "node-1", logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	if !completed || len(s3Mock.promoteCalls) != 0 {
		t.Fatalf("completed = %v, copies = %v; want a completion and no copy", completed, s3Mock.promoteCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestLargestMultipartFreezeFitsOneControlMessage(t *testing.T) {
	// R2 issues 343-character upload ids; the rest is a presigned URL's path and signature.
	url := "https://71602460cfd3e5468bd355ff1f4bb607.r2.cloudflarestorage.com/frameworks-enam/prod/" + strings.Repeat("k", 250) +
		"?partNumber=1000&uploadId=" + strings.Repeat("A", 343) + "&" + strings.Repeat("s", 500)
	urls := make([]string, storage.MaxServerParts)
	for i := range urls {
		urls[i] = url
	}
	msg := &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_FreezeRequest{FreezeRequest: &ipcpb.FreezeRequest{Multipart: &ipcpb.MultipartFreeze{PartUrls: urls}}}}
	if size := proto.Size(msg); size > 2<<20 {
		t.Fatalf("message is %d bytes, want under half of gRPC's 4 MiB default", size)
	}
}

func TestFreezeRenewalIsThrottledPerAttempt(t *testing.T) {
	now := time.Now()
	first, second := t.Name()+"-a", t.Name()+"-b"
	for i, step := range []struct {
		id   string
		at   time.Time
		want bool
	}{
		{first, now, true}, {first, now.Add(59 * time.Second), false}, {second, now.Add(59 * time.Second), true}, {first, now.Add(60 * time.Second), true},
	} {
		if got := freezeRenewalDue(step.id, step.at); got != step.want {
			t.Fatalf("step %d: due = %v, want %v", i, got, step.want)
		}
	}
}
