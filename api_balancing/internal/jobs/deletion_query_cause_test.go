package jobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/sourcedir"
)

// Every query that deletes an artifact records why.
func TestEveryDeletionQueryRecordsItsCause(t *testing.T) {
	dir := filepath.Join(sourcedir.Package(t), "..", "database", "queries")
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, file := range files {
		content, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, query := range strings.Split(string(content), "-- name: ")[1:] {
			compact := strings.ReplaceAll(query, " ", "")
			if !strings.Contains(compact, "SETstatus='deleted'") {
				continue
			}
			seen++
			if !strings.Contains(compact, "deletion_cause=") {
				t.Errorf("%s deletes an artifact without a deletion_cause", strings.Fields(query)[0])
			}
		}
	}
	if seen < 9 {
		t.Fatalf("found %d deletion queries; the scan no longer matches them", seen)
	}
}
