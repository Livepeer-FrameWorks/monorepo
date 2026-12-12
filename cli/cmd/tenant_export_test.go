package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

func TestTenantExportDestination(t *testing.T) {
	for _, tc := range []struct{ input, host, path string }{
		{"./dir:with-colon", "", "./dir:with-colon"},
		{"backup", "", "backup"},
		{"user@storage:/data/my backup", "user@storage", "/data/my backup"},
	} {
		host, path, err := parseTenantExportDestination(tc.input)
		if err != nil || host != tc.host || path != tc.path {
			t.Fatalf("destination %q: %q, %q, %v", tc.input, host, path, err)
		}
	}
	for _, invalid := range []string{"", "-o:bad", "host:", "user@host\n:bad"} {
		if _, _, err := parseTenantExportDestination(invalid); err == nil {
			t.Fatalf("accepted invalid destination %q", invalid)
		}
	}
}

func TestTenantExportReceiverResumesAndWritesManifest(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("requires Python 3")
	}
	const tenant, data, secret = "11111111-1234-1234-1234-111111111111", "abcdefgh", "presigned-request-secret"
	directory := t.TempDir()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("signature") != secret || r.Header.Get("If-Match") != `"revision"` || r.Header.Get("Range") != "bytes=3-" {
			t.Error("destination did not request the expected object revision and range")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("ETag", `"revision"`)
		w.Header().Set("Content-Range", "bytes 3-7/8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(data[3:]))
	}))
	t.Cleanup(server.Close)
	worker, startErr := startTenantExportReceiver(t.Context(), "", directory, tenant)
	if startErr != nil {
		t.Fatal(startErr)
	}
	defer worker.Close()
	item := &foghornpb.TenantMediaExportObject{
		Key: "vod/" + tenant + "/asset/asset.mkv.att-revision", SizeBytes: int64(len(data)),
		Etag: `"revision"`, DownloadUrl: server.URL + "?signature=" + secret,
	}
	catalog := map[string]*commodorepb.TenantMediaCatalogEntry{
		"asset": {ArtifactHash: "asset", ArtifactType: "chapter", DvrHash: "recording", ChapterId: "chapter", PlaybackId: "playback"},
	}
	file := tenantExportFileFor("backend", item, catalog)
	if err := os.WriteFile(filepath.Join(directory, file.Path+".part"), []byte(data[:3]), 0600); err != nil {
		t.Fatal(err)
	}
	page := &foghornpb.ListTenantMediaExportResponse{BackendId: "backend", Objects: []*foghornpb.TenantMediaExportObject{item}}
	report := &tenantExportManifest{Version: 1, TenantID: tenant}
	if err := copyTenantExportPage(worker, report, page, make(map[string]string), catalog); err != nil {
		t.Fatal(err)
	}
	if err := copyTenantExportPage(worker, &tenantExportManifest{}, page, make(map[string]string), catalog); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("verified destination copy was fetched again (%d requests)", requests.Load())
	}
	if report.Objects[0].PlaybackID != "playback" || report.Objects[0].DVR != "recording" || report.Objects[0].Chapter != "chapter" {
		t.Fatalf("missing catalog mapping: %+v", report.Objects[0])
	}
	if _, err := worker.send(tenantExportReceiverRequest{Manifest: report}); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(data))
	sums, err := os.ReadFile(filepath.Join(directory, "SHA256SUMS"))
	if err != nil || string(sums) != hex.EncodeToString(digest[:])+"  "+file.Path+"\n" {
		t.Fatalf("checksum file: %q, %v", sums, err)
	}
	manifest, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
	if err != nil || bytes.Contains(manifest, []byte(secret)) || !bytes.Contains(manifest, []byte(`"playback_id": "playback"`)) {
		t.Fatalf("unexpected manifest: %q, %v", manifest, err)
	}
	var summary strings.Builder
	if err := writeTenantExportSummary(&summary, report, "backup", true); err != nil || !strings.Contains(summary.String(), `"objects":1`) {
		t.Fatalf("summary: %q, %v", summary.String(), err)
	}
}
