package handlers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func setupDeleteHandlers(t *testing.T) *Handlers {
	t.Helper()
	oldLogger := logger
	logger = logging.NewLogger()
	t.Cleanup(func() { logger = oldLogger })

	// Ensure prometheusMonitor is nil so delete methods don't panic
	oldMonitor := prometheusMonitor
	prometheusMonitor = nil
	t.Cleanup(func() { prometheusMonitor = oldMonitor })

	// A delete keeps its hash refused for freezes for artifactDeletionWindow;
	// each test starts with no recorded deletions.
	oldDeletions := nodeArtifactDeletions
	nodeArtifactDeletions = newArtifactDeletions()
	t.Cleanup(func() { nodeArtifactDeletions = oldDeletions })

	return &Handlers{storagePath: t.TempDir()}
}

// --- DeleteClip ---

func TestDeleteClip_SingleFile(t *testing.T) {
	h := setupDeleteHandlers(t)
	clipsDir := filepath.Join(h.storagePath, "clips", "stream-a")
	if err := os.MkdirAll(clipsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	filePath := filepath.Join(clipsDir, hash+".mp4")
	if err := os.WriteFile(filePath, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteClip(hash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 4096 {
		t.Fatalf("expected 4096 bytes deleted, got %d", size)
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatal("expected file to be deleted")
	}
}

func TestDeleteClip_WithDtsh(t *testing.T) {
	h := setupDeleteHandlers(t)
	clipsDir := filepath.Join(h.storagePath, "clips", "stream-a")
	if err := os.MkdirAll(clipsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	if err := os.WriteFile(filepath.Join(clipsDir, hash+".mp4"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clipsDir, hash+".mp4.dtsh"), make([]byte, 256), 0o644); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteClip(hash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 2048+256 {
		t.Fatalf("expected %d bytes deleted, got %d", 2048+256, size)
	}
}

func TestDeleteClip_NotFound(t *testing.T) {
	h := setupDeleteHandlers(t)
	clipsDir := filepath.Join(h.storagePath, "clips")
	if err := os.MkdirAll(clipsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteClip("nonexistent-hash")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 0 {
		t.Fatalf("expected 0 bytes, got %d", size)
	}
}

func TestDeleteClip_EmptyHash(t *testing.T) {
	h := setupDeleteHandlers(t)
	_, err := h.DeleteClip("")
	if err == nil {
		t.Fatal("expected error for empty hash")
	}
}

// --- DeleteDVR ---

func TestDeleteDVR_FullDirectory(t *testing.T) {
	h := setupDeleteHandlers(t)
	dvrHash := "aabbccddeeff001122"
	prometheusMonitor = &PrometheusMonitor{
		artifactIndex:        map[string]*ClipInfo{dvrHash: {FilePath: "stale"}},
		artifactIndexTrusted: true,
		artifactScanHealthy:  true,
	}
	recordingDir := filepath.Join(h.storagePath, "dvr", "stream-1", dvrHash)
	segDir := filepath.Join(recordingDir, "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Manifest
	if err := os.WriteFile(filepath.Join(recordingDir, dvrHash+".m3u8"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	// Segments
	if err := os.WriteFile(filepath.Join(segDir, "chunk000.ts"), make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "chunk001.ts"), make([]byte, 3000), 0o644); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteDVR(dvrHash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expectedSize := uint64(512 + 5000 + 3000)
	if size != expectedSize {
		t.Fatalf("expected %d bytes deleted, got %d", expectedSize, size)
	}
	if _, err := os.Stat(recordingDir); !os.IsNotExist(err) {
		t.Fatal("expected recording directory to be removed")
	}
	artifacts, _, _, _ := captureArtifactSnapshot()
	for _, artifact := range artifacts {
		if artifact.GetClipHash() == dvrHash {
			t.Fatalf("deleted DVR remained in the next artifact snapshot: %+v", artifact)
		}
	}
}

func TestDeleteDVR_CleansEmptyParent(t *testing.T) {
	h := setupDeleteHandlers(t)
	dvrHash := "aabbccddeeff001122"
	streamDir := filepath.Join(h.storagePath, "dvr", "stream-1")
	recordingDir := filepath.Join(streamDir, dvrHash)
	if err := os.MkdirAll(recordingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(recordingDir, dvrHash+".m3u8"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := h.DeleteDVR(dvrHash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Stream directory should be cleaned up because it's empty
	if _, err := os.Stat(streamDir); !os.IsNotExist(err) {
		t.Fatal("expected empty stream directory to be cleaned up")
	}
}

func TestDeleteDVR_NotFound(t *testing.T) {
	h := setupDeleteHandlers(t)
	dvrDir := filepath.Join(h.storagePath, "dvr")
	if err := os.MkdirAll(dvrDir, 0o755); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteDVR("nonexistent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 0 {
		t.Fatalf("expected 0, got %d", size)
	}
}

func TestDeleteDVR_EmptyHash(t *testing.T) {
	h := setupDeleteHandlers(t)
	_, err := h.DeleteDVR("")
	if err == nil {
		t.Fatal("expected error for empty hash")
	}
}

// --- DeleteVOD ---

func TestDeleteVOD_SingleFile(t *testing.T) {
	h := setupDeleteHandlers(t)
	vodDir := filepath.Join(h.storagePath, "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	if err := os.WriteFile(filepath.Join(vodDir, hash+".mp4"), make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteVOD(hash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 8192 {
		t.Fatalf("expected 8192, got %d", size)
	}
}

func TestDeleteVOD_MultipleFormats(t *testing.T) {
	h := setupDeleteHandlers(t)
	vodDir := filepath.Join(h.storagePath, "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hash := "aabbccddeeff001122"
	if err := os.WriteFile(filepath.Join(vodDir, hash+".mp4"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vodDir, hash+".mkv"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vodDir, hash+".mp4.dtsh"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteVOD(hash)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 4096+2048+512 {
		t.Fatalf("expected %d, got %d", 4096+2048+512, size)
	}
}

func TestDeleteVOD_NotFound(t *testing.T) {
	h := setupDeleteHandlers(t)
	vodDir := filepath.Join(h.storagePath, "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}

	size, err := h.DeleteVOD("nonexistent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if size != 0 {
		t.Fatalf("expected 0, got %d", size)
	}
}

func TestDeleteVOD_EmptyHash(t *testing.T) {
	h := setupDeleteHandlers(t)
	_, err := h.DeleteVOD("")
	if err == nil {
		t.Fatal("expected error for empty hash")
	}
}

// A recording that never wrote its manifest, or lost it, still has segments.
func TestDeleteDVR_WithoutManifest(t *testing.T) {
	h := setupDeleteHandlers(t)
	segments := filepath.Join(h.storagePath, "dvr", "stream1", "dvr-no-manifest", "segments")
	if err := os.MkdirAll(segments, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segments, "1.ts"), []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DeleteDVR("dvr-no-manifest"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(segments)); !os.IsNotExist(err) {
		t.Fatalf("the recording was reported deleted and its directory stayed: %v", err)
	}
}

// The node reports an artifact deleted when the delete returns no error, so a
// file it could not remove is an error.
func TestDelete_ReportsAFileThatStayed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	for _, kind := range []string{"clip", "vod"} {
		h := setupDeleteHandlers(t)
		dir := filepath.Join(h.storagePath, kind+"s")
		if kind == "vod" {
			dir = filepath.Join(h.storagePath, "vod")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stuck.mp4"), []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		var err error
		if kind == "clip" {
			_, err = h.DeleteClip("stuck")
		} else {
			_, err = h.DeleteVOD("stuck")
		}
		if err == nil {
			t.Errorf("%s reported deleted while its file stayed", kind)
		}
	}
}

// A recording leaves the dvr tree before its files are removed. When a file
// stays, no call reports it deleted until the file is gone.
func TestDeleteDVR_ReportsAFileThatStayedAfterItLeftTheTree(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	h := setupDeleteHandlers(t)
	installTestTracker(t)
	segments := filepath.Join(h.storagePath, "dvr", "stream1", "dvr-stuck", "segments")
	if err := os.MkdirAll(segments, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segments, "1.ts"), []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(segments, 0o555); err != nil {
		t.Fatal(err)
	}
	find := func() []string {
		left, err := filepath.Glob(filepath.Join(h.storagePath, ".retired-dvr", "*", "dvr-stuck", "segments"))
		if err != nil {
			t.Fatal(err)
		}
		return left
	}
	t.Cleanup(func() {
		for _, dir := range find() {
			_ = os.Chmod(dir, 0o755)
		}
	})
	for call := range 2 {
		if _, err := h.deleteDVRImmediate("dvr-stuck"); err == nil {
			t.Errorf("call %d reports the recording deleted while its file stays", call+1)
		}
	}
	left := find()
	if len(left) != 1 {
		t.Fatalf("left = %v", left)
	}
	if err := os.Chmod(left[0], 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.deleteDVRImmediate("dvr-stuck"); err != nil || len(find()) != 0 {
		t.Errorf("err = %v, left = %v; want the rest removed", err, find())
	}
}
