package state

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type dtshNeedsRepo struct {
	tripleWriteArtifactRepo
	needs    []DtshSyncNeed
	reported map[string]*int64
}

func (r *dtshNeedsRepo) ArtifactsNeedingDtshSync(_ context.Context, reported map[string]*int64) ([]DtshSyncNeed, error) {
	r.reported = reported
	return r.needs, nil
}

// A report starts every missing index upload but only a few replacements, each with the reported version.
func TestDtshSyncBoundsReplacementsPerReport(t *testing.T) {
	sm := ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	repo := &dtshNeedsRepo{}
	var artifacts []*ipcpb.StoredArtifact
	version := int64(9)
	for i := range 3 * maxDtshReplacementsPerReport {
		hash := fmt.Sprintf("replace-%02d", i)
		repo.needs = append(repo.needs, DtshSyncNeed{ArtifactHash: hash, ArtifactType: "vod", Replaces: true})
		artifacts = append(artifacts, &ipcpb.StoredArtifact{ClipHash: hash, FilePath: "/vod/" + hash, HasDtsh: true, IndexVersion: &version})
	}
	for i := range 3 * maxDtshReplacementsPerReport {
		hash := fmt.Sprintf("missing-%02d", i)
		repo.needs = append(repo.needs, DtshSyncNeed{ArtifactHash: hash, ArtifactType: "vod"})
		artifacts = append(artifacts, &ipcpb.StoredArtifact{ClipHash: hash, FilePath: "/vod/" + hash, HasDtsh: true})
	}
	artifacts = append(artifacts, &ipcpb.StoredArtifact{ClipHash: "no-index", FilePath: "/vod/no-index"})
	sm.mu.Lock()
	sm.repos.Artifacts = repo
	sm.mu.Unlock()

	var mu sync.Mutex
	started := map[bool]int{}
	SetDtshSyncHandler(func(_, hash, _, path string, reported *int64) {
		mu.Lock()
		defer mu.Unlock()
		replaces := hash[:7] == "replace"
		if path != "/vod/"+hash || (reported != nil) != replaces || (replaces && *reported != version) {
			t.Errorf("sync of %s: path %s, version %v", hash, path, reported)
		}
		started[replaces]++
	})
	t.Cleanup(func() { SetDtshSyncHandler(nil) })

	sm.checkAndTriggerDtshSync(t.Context(), "node-1", artifacts)
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if started[true] != maxDtshReplacementsPerReport || started[false] != 3*maxDtshReplacementsPerReport {
		t.Fatalf("started %d replacements and %d first uploads, want %d and %d", started[true], started[false], maxDtshReplacementsPerReport, 3*maxDtshReplacementsPerReport)
	}
	if _, asked := repo.reported["no-index"]; asked || len(repo.reported) != 6*maxDtshReplacementsPerReport {
		t.Fatalf("asked about %d artifacts (without an index: %t)", len(repo.reported), asked)
	}
}
