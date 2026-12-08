package updater

import (
	"os"
	"testing"
)

// Helmsman signals and kills the MistControllers it finds in the process
// table. On a shared machine the real table lists other people's Mist
// processes, so the package's tests must search an empty one.
func TestTestsNeverSearchTheRealProcessTable(t *testing.T) {
	if mistProcRoot == "/proc" {
		t.Fatal("tests search the real process table; TestMain must point mistProcRoot at an empty directory")
	}
	entries, err := os.ReadDir(mistProcRoot)
	if err != nil {
		t.Fatalf("test process table %q: %v", mistProcRoot, err)
	}
	if len(entries) != 0 {
		t.Fatalf("test process table %q holds %d entries, want none", mistProcRoot, len(entries))
	}
}
