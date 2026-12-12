package cmd

import (
	"crypto/md5" //nolint:gosec // Validates the Content-MD5 checksum sent to S3.
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

func TestAssetRestoreUploadSkipsVerifiedParts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "media")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var uploaded atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploaded.Add(1)
		body, readErr := io.ReadAll(r.Body)
		digest := md5.Sum(body) //nolint:gosec // Validates the S3 transport checksum.
		if readErr != nil || r.URL.Path != "/second" || string(body) != "56789" || r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) {
			t.Errorf("unexpected part PUT: %s (%v)", r.URL.Path, readErr)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(storage.Close)
	plan := &foghornpb.BeginAssetRestoreResponse{PartSizeBytes: 5, PartUrls: []string{storage.URL + "/first", storage.URL + "/second"}, UploadedParts: []int32{1}}
	if err = uploadAssetRestoreParts(t.Context(), file, 10, plan); err != nil || uploaded.Load() != 1 {
		t.Fatalf("resumed multipart restore did not upload one part: %d (%v)", uploaded.Load(), err)
	}
	var body strings.Builder
	result := &foghornpb.CompleteAssetRestoreResponse{ArtifactHash: "asset", Status: "published", SizeBytes: 5 << 30}
	if err = writeAssetRestore(&body, result, false); err != nil || !strings.Contains(body.String(), "5368709120") {
		t.Fatalf("restore report: %q, %v", body.String(), err)
	}
}
