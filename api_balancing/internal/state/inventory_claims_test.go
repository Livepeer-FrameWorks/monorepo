package state

import (
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node reports which files it has. It cannot make its copy the canonical one:
// a claimed origin would become the source other nodes fetch the artifact from.
func TestSetNodeArtifactsRecordsEveryReportedCopyAsAnIncompleteCache(t *testing.T) {
	sm, _, _, repo := setupTripleWriteTest(t)
	if err := sm.SetNodeArtifacts("node-1", []*ipcpb.StoredArtifact{{
		ClipHash: "victim-artifact", FilePath: "/d/victim-artifact.mp4", SizeBytes: 7,
		Role: ipcpb.StoredArtifact_ROLE_ORIGIN, IsComplete: true,
	}}, ArtifactReportOrder{Fence: 1, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	var records []ArtifactRecord
	for deadline := time.Now().Add(5 * time.Second); len(records) == 0 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		repo.mu.Lock()
		if len(repo.upsertCalls) > 0 {
			records = repo.upsertCalls[0].Records
		}
		repo.mu.Unlock()
	}
	if len(records) != 1 {
		t.Fatalf("records = %+v, want the one reported copy", records)
	}
	if records[0].Role != "cache" || records[0].IsComplete {
		t.Fatalf("a reported copy was recorded as role %q, complete %v; want an incomplete cache", records[0].Role, records[0].IsComplete)
	}
}
