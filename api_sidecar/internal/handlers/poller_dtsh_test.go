package handlers

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidLocalDtshRemovesInvalidSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact.mkv.dtsh")
	if err := os.WriteFile(path, []byte("not a dtsh"), 0o644); err != nil {
		t.Fatalf("write invalid dtsh: %v", err)
	}

	if validLocalDtsh(path) {
		t.Fatal("validLocalDtsh returned true for invalid sidecar")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid sidecar still exists, stat err=%v", err)
	}
}

// An index older than its media file describes bytes the file no longer holds,
// so the inventory does not report it as the media's index.
func TestValidLocalDtshForMediaRejectsAnIndexOlderThanItsMedia(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "artifact.mkv")
	if err := os.WriteFile(media, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(media, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(media+".dtsh", validDTSHBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if !validLocalDtshForMedia(media) {
		t.Fatal("an index written after its media was rejected")
	}
	older := old.Add(-time.Hour)
	if err := os.Chtimes(media+".dtsh", older, older); err != nil {
		t.Fatal(err)
	}
	if validLocalDtshForMedia(media) {
		t.Fatal("an index older than its media was reported")
	}
}
