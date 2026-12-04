package provisioner

import (
	"strings"
	"sync"
	"testing"
)

// Several databases are read on one host at the same time, each uploading its
// own SQL file. Two uploads that get the same remote name run each other's
// SQL, and the first to finish deletes the file under the other.
func TestRemoteTempPathsNeverCollide(t *testing.T) {
	const perWorker, workers = 5000, 4
	names := make([][]string, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for range perWorker {
				names[w] = append(names[w], remoteTempPath("frameworks-sql", ".sql"))
			}
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, worker := range names {
		for _, name := range worker {
			if seen[name] {
				t.Fatalf("remote path %s was handed out twice among %d", name, perWorker*workers)
			}
			seen[name] = true
			if !strings.HasPrefix(name, "/tmp/frameworks-sql-") || !strings.HasSuffix(name, ".sql") {
				t.Fatalf("remote path %q lost its prefix or suffix", name)
			}
		}
	}
}
