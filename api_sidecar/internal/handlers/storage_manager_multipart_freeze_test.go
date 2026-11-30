package handlers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/storage"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type partsUpload struct {
	urls           []string
	path           string
	size, partSize int64
}

type multipartPresignedClient struct {
	fakePresignedClient
	parts    []partsUpload
	partsErr error
}

func (f *multipartPresignedClient) UploadFileParts(_ context.Context, urls []string, path string, size, partSize int64, onProgress storage.ProgressCallback) error {
	f.parts = append(f.parts, partsUpload{urls, path, size, partSize})
	if f.partsErr != nil {
		return f.partsErr
	}
	onProgress(partSize)
	onProgress(size)
	return nil
}

type syncReport struct {
	requestID, status, message string
	size                       uint64
	localMissing               bool
}

func multipartFreezeFixture(t *testing.T) (*StorageManager, *multipartPresignedClient, string, *[]syncReport, *[]uint64) {
	t.Helper()
	sm := newTestStorageManager(t)
	client := &multipartPresignedClient{}
	sm.presignedClient = client
	path := filepath.Join(sm.basePath, "large.mkv")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	var reports []syncReport
	sm.sendSyncComplete = func(requestID, _, status string, size uint64, message string, _, localMissing bool, _ *int64) error {
		reports = append(reports, syncReport{requestID, status, message, size, localMissing})
		return nil
	}
	var progress []uint64
	sm.sendFreezeProgress = func(_, _ string, _ uint32, uploaded uint64) error {
		progress = append(progress, uploaded)
		return nil
	}
	return sm, client, path, &reports, &progress
}

func assertPartsUploaded(t *testing.T, client *multipartPresignedClient, path string) {
	t.Helper()
	if len(client.parts) != 1 {
		t.Fatalf("multipart uploads = %+v, want one", client.parts)
	}
	got := client.parts[0]
	if got.path != path || got.size != 10 || got.partSize != 6 || strings.Join(got.urls, ",") != "https://s3.test/p1,https://s3.test/p2" {
		t.Fatalf("multipart upload = %+v, want the plan Foghorn sent", got)
	}
	if client.uploadFileCalls != 0 {
		t.Fatalf("%d whole-file PUTs ran alongside the multipart upload", client.uploadFileCalls)
	}
}

func testMultipart() *ipcpb.MultipartFreeze {
	return &ipcpb.MultipartFreeze{SizeBytes: 10, PartSizeBytes: 6, PartUrls: []string{"https://s3.test/p1", "https://s3.test/p2"}}
}

func TestFreezeAssetUploadsPartsWhenFoghornGrantsMultipart(t *testing.T) {
	sm, client, path, reports, progress := multipartFreezeFixture(t)
	sm.requestFreezePermission = func(context.Context, string, string, uint64) (*ipcpb.FreezePermissionResponse, error) {
		return &ipcpb.FreezePermissionResponse{RequestId: "req", AttemptId: "attempt", Approved: true, Multipart: testMultipart()}, nil
	}
	if err := sm.freezeAsset(t.Context(), FreezeCandidate{AssetType: AssetTypeVOD, AssetHash: "hash", FilePath: path, SizeBytes: 10}); err != nil {
		t.Fatal(err)
	}
	assertPartsUploaded(t, client, path)
	if len(*reports) != 1 || (*reports)[0] != (syncReport{requestID: "attempt", status: "success", size: 10}) {
		t.Fatalf("reports = %+v, want one success for the attempt", *reports)
	}
	if len(*progress) != 2 || (*progress)[0] != 6 || (*progress)[1] != 10 {
		t.Fatalf("progress = %v, want one report per finished part", *progress)
	}
}

func TestHandleFreezeRequestUploadsPartsWhenFoghornPushesMultipart(t *testing.T) {
	sm, client, path, reports, _ := multipartFreezeFixture(t)
	sm.HandleFreezeRequest(&ipcpb.FreezeRequest{RequestId: "attempt", AssetType: "vod", AssetHash: "hash", LocalPath: path, Multipart: testMultipart()})
	assertPartsUploaded(t, client, path)
	if len(*reports) != 1 || (*reports)[0].status != "success" || (*reports)[0].requestID != "attempt" {
		t.Fatalf("reports = %+v, want one success for the attempt", *reports)
	}
}

func TestMultipartFreezeFailureIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		localMissing bool
	}{
		"a part failed":    {errors.New("upload part 2 of 2: refused"), false},
		"the file is gone": {&os.PathError{Op: "open", Path: "large.mkv", Err: os.ErrNotExist}, true},
	} {
		t.Run(name, func(t *testing.T) {
			sm, client, path, reports, _ := multipartFreezeFixture(t)
			client.partsErr = tc.err
			sm.HandleFreezeRequest(&ipcpb.FreezeRequest{RequestId: "attempt", AssetType: "vod", AssetHash: "hash", LocalPath: path, Multipart: testMultipart()})
			if len(*reports) != 1 || (*reports)[0].status != "failed" || (*reports)[0].localMissing != tc.localMissing {
				t.Fatalf("reports = %+v, want one failure with localMissing=%v", *reports, tc.localMissing)
			}
		})
	}
}

func TestFreezeWithoutAnUploadIsReportedAsFailed(t *testing.T) {
	sm, client, path, reports, _ := multipartFreezeFixture(t)
	sm.HandleFreezeRequest(&ipcpb.FreezeRequest{RequestId: "attempt", AssetType: "vod", AssetHash: "hash", LocalPath: path})
	if len(client.parts) != 0 || client.uploadFileCalls != 0 {
		t.Fatalf("parts = %+v, PUTs = %d; want no upload", client.parts, client.uploadFileCalls)
	}
	if len(*reports) != 1 || (*reports)[0].status != "failed" || (*reports)[0].localMissing {
		t.Fatalf("reports = %+v, want one failure so Foghorn releases the attempt", *reports)
	}
}
