package leases

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/dvrprotect"
)

// heldDVRDir is a recording directory whose reconciliation held rec_30_123.ts, a segment file the segment ledger
// does not hold.
func heldDVRDir(t *testing.T) string {
	t.Helper()
	dvrDir := filepath.Join(t.TempDir(), "dvr", "stream", "h")
	if err := os.MkdirAll(filepath.Join(dvrDir, "segments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dvrDir, "segments", "rec_30_123.ts"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dvrprotect.Protect(dvrDir, map[string]string{"rec_30_123.ts": dvrprotect.ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return dvrDir
}

func assertHeldFileKept(t *testing.T, dvrDir string, err error) {
	t.Helper()
	if !errors.Is(err, ErrSegmentsHeld) || !errors.Is(err, ErrLeaseHeld) {
		t.Errorf("delete = %v, want ErrSegmentsHeld (an ErrLeaseHeld, so deferred deletes retry)", err)
	}
	if _, statErr := os.Stat(filepath.Join(dvrDir, "segments", "rec_30_123.ts")); statErr != nil {
		t.Errorf("the DVR directory delete removed held rec_30_123.ts: %v", statErr)
	}
}

func TestTrackerDVRDirDeleteKeepsADirectoryWithHeldSegments(t *testing.T) {
	dvrDir := heldDVRDir(t)
	tr := NewTracker(nil, NewHeatTracker())
	assertHeldFileKept(t, dvrDir, tr.DeleteDVRDirIfUnleased(dvrDir, "h"))

	if _, err := dvrprotect.ReleaseByOperator(dvrDir, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tr.DeleteDVRDirIfUnleased(dvrDir, "h"); err != nil {
		t.Fatalf("delete after release: %v", err)
	}
	if _, err := os.Stat(dvrDir); !os.IsNotExist(err) {
		t.Fatal("the directory must go once its holds are released")
	}
}

func TestGlobalDVRDirDeleteKeepsADirectoryWithHeldSegments(t *testing.T) {
	resetGlobalsAfter(t)
	Install(nil, nil, nil, nil)
	dvrDir := heldDVRDir(t)
	assertHeldFileKept(t, dvrDir, DeleteDVRDirIfUnleased(dvrDir, "h"))
}

// A hold file that cannot be read holds the whole directory.
func TestDVRDirDeleteKeepsADirectoryWithAnUnreadableHoldFile(t *testing.T) {
	dvrDir := heldDVRDir(t)
	if err := os.WriteFile(filepath.Join(dvrDir, dvrprotect.FileName), []byte("{torn"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertHeldFileKept(t, dvrDir, NewTracker(nil, NewHeatTracker()).DeleteDVRDirIfUnleased(dvrDir, "h"))
}
