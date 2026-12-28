package handlers

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/dvrprotect"
	"frameworks/api_sidecar/internal/leases"
)

// A DVR delete (a tenant's delete or the retention job's, sent by Foghorn as DVRDeleteRequest) keeps a recording
// directory whose reconciliation held segment files the ledger does not hold, and the delete stays queued.
func TestDeleteDVRKeepsARecordingWithHeldSegments(t *testing.T) {
	h := setupDeleteHandlers(t)
	dvrHash := "2026120206175357c0bb07fafc447d"
	recordingDir := filepath.Join(h.storagePath, "dvr", "stream-1", dvrHash)
	if err := os.MkdirAll(filepath.Join(recordingDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recordingDir, dvrHash+".m3u8"), []byte("#EXTM3U\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(recordingDir, "segments", "a199e84da0914d6e8249075318eb2da5_30_123.ts")
	if err := os.WriteFile(held, []byte("ts-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dvrprotect.Protect(recordingDir, map[string]string{filepath.Base(held): dvrprotect.ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}

	_, err := h.DeleteDVR(dvrHash)
	if !errors.Is(err, leases.ErrLeaseHeld) {
		t.Errorf("DeleteDVR = %v, want a lease-held refusal so the delete stays queued", err)
	}
	if _, statErr := os.Stat(held); statErr != nil {
		t.Fatalf("DeleteDVR removed a held segment file the segment ledger does not hold: %v", statErr)
	}

	if _, relErr := dvrprotect.Release(recordingDir, nil); relErr != nil {
		t.Fatal(relErr)
	}
	if _, err := h.DeleteDVR(dvrHash); err != nil {
		t.Fatalf("DeleteDVR after release: %v", err)
	}
	if _, statErr := os.Stat(recordingDir); !os.IsNotExist(statErr) {
		t.Fatal("the recording directory must go once its holds are released")
	}
}
