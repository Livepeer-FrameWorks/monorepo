package control

import (
	"os"
	"path/filepath"
	"testing"
)

// The listing names every segment file of the recording and nothing else:
// no directory, empty file or name that is not a plain segment name.
func TestListDVRRepairFilesListsOnlySegmentFiles(t *testing.T) {
	dir := t.TempDir()
	prev := dvrRepairSegmentsDir
	dvrRepairSegmentsDir = func(string) (string, bool) { return dir, true }
	t.Cleanup(func() { dvrRepairSegmentsDir = prev })
	for name, body := range map[string]string{"a_1_1.ts": "x", "a_1_2.ts": "yy", "empty.ts": "", ".hidden.ts": "z"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.ts"), 0o755); err != nil {
		t.Fatal(err)
	}
	files, err := listDVRRepairFiles("dvrhash")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, f := range files {
		got[f.GetSegmentName()] = f.GetSizeBytes()
	}
	if len(got) != 2 || got["a_1_1.ts"] != 1 || got["a_1_2.ts"] != 2 {
		t.Fatalf("listed %v, want a_1_1.ts (1 byte) and a_1_2.ts (2 bytes)", got)
	}
	if _, err := listDVRRepairFiles("../etc"); err == nil {
		t.Fatal("a recording hash naming another directory was listed")
	}
}
