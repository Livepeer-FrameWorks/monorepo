package state

import (
	"context"
	"fmt"
	"slices"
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

// A node copy of another size than the stored media is another version of it
// (the previous version of a chapter finalized again), so its index describes
// other bytes and is never uploaded as the stored media's index.
func TestDtshSyncSkipsCopiesOfAnotherVersion(t *testing.T) {
	sm := ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	repo := &dtshNeedsRepo{needs: []DtshSyncNeed{
		{ArtifactHash: "current", ArtifactType: "vod", MediaSizeBytes: 2000},
		{ArtifactHash: "previous", ArtifactType: "vod", MediaSizeBytes: 2000},
		{ArtifactHash: "unknown-size", ArtifactType: "vod"},
	}}
	sm.mu.Lock()
	sm.repos.Artifacts = repo
	sm.mu.Unlock()

	var mu sync.Mutex
	var started []string
	SetDtshSyncHandler(func(_, hash, _, _ string, _ *int64) {
		mu.Lock()
		defer mu.Unlock()
		started = append(started, hash)
	})
	t.Cleanup(func() { SetDtshSyncHandler(nil) })

	sm.checkAndTriggerDtshSync(t.Context(), "node-1", []*ipcpb.StoredArtifact{
		{ClipHash: "current", FilePath: "/vod/current.mkv", HasDtsh: true, SizeBytes: 2000},
		{ClipHash: "previous", FilePath: "/vod/previous.mkv", HasDtsh: true, SizeBytes: 1000},
		{ClipHash: "unknown-size", FilePath: "/vod/unknown-size.mkv", HasDtsh: true, SizeBytes: 1000},
	})
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(started) != 2 || slices.Contains(started, "previous") {
		t.Fatalf("index uploads started for %v, want current and unknown-size only", started)
	}
}
