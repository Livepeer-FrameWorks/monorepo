package cmd

import (
	"bytes"
	"crypto/md5" //nolint:gosec // Validates the Content-MD5 checksum sent to S3.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	if err = uploadAssetRestoreParts(t.Context(), assetRestoreFile{file: file, size: 10}, plan); err != nil || uploaded.Load() != 1 {
		t.Fatalf("resumed multipart restore did not upload one part: %d (%v)", uploaded.Load(), err)
	}
	var body strings.Builder
	result := &foghornpb.CompleteAssetRestoreResponse{ArtifactHash: "asset", Status: "published", SizeBytes: 5 << 30}
	if err = writeAssetRestore(&body, result, false); err != nil || !strings.Contains(body.String(), "5368709120") {
		t.Fatalf("restore report: %q, %v", body.String(), err)
	}
}

// A backup served over HTTP reaches storage through byte-range reads: the
// operator machine never holds a copy of the media.
func TestAssetRestoreURLSourceStreamsWithoutLocalCopy(t *testing.T) {
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	media := []byte("0123456789abcdefghij")
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "backup.mkv", time.Time{}, bytes.NewReader(media))
	}))
	t.Cleanup(backup.Close)
	var parts strings.Builder
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if entries, _ := os.ReadDir(scratch); len(entries) != 0 {
			t.Errorf("restore kept %d local files while uploading", len(entries))
		}
		body, _ := io.ReadAll(r.Body)
		digest := md5.Sum(body) //nolint:gosec // Validates the S3 transport checksum.
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) {
			t.Errorf("part %s sent a wrong Content-MD5", r.URL.Path)
		}
		parts.Write(body)
	}))
	t.Cleanup(storage.Close)

	source, cleanup, err := openAssetRestoreSource(t.Context(), backup.URL+"/backup.mkv")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if source.Size() != int64(len(media)) {
		t.Fatalf("source size %d, want %d", source.Size(), len(media))
	}
	digest, err := assetRestoreDigest(t.Context(), source)
	want := sha256.Sum256(media)
	if err != nil || digest != hex.EncodeToString(want[:]) {
		t.Fatalf("source digest %q (%v)", digest, err)
	}
	plan := &foghornpb.BeginAssetRestoreResponse{PartSizeBytes: 8, PartUrls: []string{storage.URL + "/1", storage.URL + "/2", storage.URL + "/3"}}
	if err = uploadAssetRestoreParts(t.Context(), source, plan); err != nil || parts.String() != string(media) {
		t.Fatalf("uploaded %q (%v)", parts.String(), err)
	}
}

// A server that ignores Range would hand the whole file to every read; the
// restore refuses it instead of copying the media to the operator machine.
func TestAssetRestoreURLSourceRequiresByteRanges(t *testing.T) {
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(backup.Close)
	if _, _, err := openAssetRestoreSource(t.Context(), backup.URL+"/backup.mkv"); err == nil || !strings.Contains(err.Error(), "byte ranges") {
		t.Fatalf("source without range support: %v", err)
	}
}
