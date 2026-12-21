package control

import (
	"os"
	"path/filepath"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A reclaim names segments from the ledger, whose names a recording node chose.
func TestReclaimDeletesNothingOutsideTheSegmentsDirectory(t *testing.T) {
	root := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", root)
	segments := filepath.Join(root, "dvr", "stream", "dvr-escape", "segments")
	if err := os.MkdirAll(segments, 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(root, "identity.key")
	own := filepath.Join(segments, "1.ts")
	for _, path := range []string{kept, own} {
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dm := &DVRManager{logger: logging.NewLogger()}
	if n, _ := dm.EvictUploadedSegments("dvr-escape", []string{"../../../../identity.key", "1.ts"}, "chapter_reclaim"); n != 1 {
		t.Errorf("reclaim deleted %d files, want only the recording's own segment", n)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("reclaim deleted a file outside the recording: %v", err)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("reclaim left the recording's own segment: %v", err)
	}
}
