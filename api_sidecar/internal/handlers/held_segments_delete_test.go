package handlers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/dvrprotect"
)

// Holds only stop this node's own space reclaim. A DVRDeleteRequest is a decision to remove the recording's data —
// Foghorn sends it for a tenant's delete (grpc DeleteDVR) and, through the orphan cleanup, for every recording it
// marked deleted: retention end and account erasure — so it removes the whole recording directory, held files, hold
// file and segment clock journal included, and confirms only once nothing is left.
func TestDVRDeleteRemovesARecordingWithHeldSegments(t *testing.T) {
	reasons := []struct {
		name   string
		delete func(h *Handlers, dvrHash string) (uint64, error)
	}{
		{"tenant delete", func(h *Handlers, dvrHash string) (uint64, error) { return h.DeleteDVR(dvrHash) }},
		{"retention end, orphan cleanup re-send", func(h *Handlers, dvrHash string) (uint64, error) { return h.DeleteDVR(dvrHash) }},
		// An erasure delete that arrived while destructive cleanup was paused is drained from the deferred store.
		{"account erasure, deferred drain", func(h *Handlers, dvrHash string) (uint64, error) { return h.deleteDVRImmediate(dvrHash) }},
	}
	holdStates := []struct {
		name  string
		write func(t *testing.T, recordingDir, held string)
	}{
		{"held segments", func(t *testing.T, recordingDir, held string) {
			if err := dvrprotect.Protect(recordingDir, map[string]string{held: dvrprotect.ReasonUntracked}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"unreadable hold file", func(t *testing.T, recordingDir, _ string) {
			if err := os.WriteFile(filepath.Join(recordingDir, dvrprotect.FileName), []byte("{torn"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, reason := range reasons {
		for _, hs := range holdStates {
			t.Run(reason.name+"/"+hs.name, func(t *testing.T) {
				h := setupDeleteHandlers(t)
				dvrHash := "2026120206175357c0bb07fafc447d"
				recordingDir := filepath.Join(h.storagePath, "dvr", "stream-1", dvrHash)
				if err := os.MkdirAll(filepath.Join(recordingDir, "segments"), 0o755); err != nil {
					t.Fatal(err)
				}
				held := "a199e84da0914d6e8249075318eb2da5_30_123.ts"
				for path, body := range map[string]string{
					filepath.Join(recordingDir, dvrHash+".m3u8"):    "#EXTM3U\n",
					filepath.Join(recordingDir, ".segment-clocks"):  held + "\t1\t6000\n",
					filepath.Join(recordingDir, "segments", held):   "ts-bytes",
					filepath.Join(recordingDir, "segments", "x.ts"): "ts-bytes",
				} {
					if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				hs.write(t, recordingDir, held)

				if _, err := reason.delete(h, dvrHash); err != nil {
					t.Fatalf("delete = %v, want the recording removed", err)
				}
				if _, err := os.Lstat(recordingDir); !os.IsNotExist(err) {
					left, _ := filepath.Glob(filepath.Join(recordingDir, "*"))
					t.Fatalf("%s left the recording directory with %v; held segment files only stop space reclaim", reason.name, left)
				}
			})
		}
	}
}

// A recording directory whose playlist is gone still holds the recording's media and is deleted.
func TestDVRDeleteRemovesARecordingDirectoryWithoutItsPlaylist(t *testing.T) {
	h := setupDeleteHandlers(t)
	dvrHash := "202612020201097d940366c2a2ae45"
	recordingDir := filepath.Join(h.storagePath, "dvr", "stream-1", dvrHash)
	if err := os.MkdirAll(filepath.Join(recordingDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recordingDir, "segments", "ee_04_632.ts"), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DeleteDVR(dvrHash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(recordingDir); !os.IsNotExist(err) {
		t.Fatal("DeleteDVR confirmed while the recording's segment files were left on disk")
	}
}

// A removal that moved the recording out of the dvr tree but could not finish leaves it in the retired area; the
// recording's delete stays unconfirmed until that is gone too.
func TestDVRDeleteConfirmsOnlyOnceTheRetiredRecordingIsGone(t *testing.T) {
	h := setupDeleteHandlers(t)
	dvrHash := "2026120206175357c0bb07fafc447d"
	stuck := filepath.Join(h.storagePath, ".retired-dvr", "holder", dvrHash, "segments")
	if err := os.MkdirAll(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "a_00_1.ts"), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root removes read-only directories")
	}
	if _, err := h.DeleteDVR(dvrHash); err == nil {
		t.Fatal("DeleteDVR confirmed while the recording's retired files were left on disk")
	}
	if err := os.Chmod(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DeleteDVR(dvrHash); err != nil {
		t.Fatalf("DeleteDVR after the retired files became removable = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(h.storagePath, ".retired-dvr", "holder")); !os.IsNotExist(err) {
		t.Fatalf("retired recording left on disk: %v", err)
	}
}
