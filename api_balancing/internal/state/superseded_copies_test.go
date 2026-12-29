package state

import (
	"context"
	"slices"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// holders returns the nodes artifact routing may pick for the hash.
func holders(sm *StreamStateManager, hash string) []string {
	var ids []string
	for _, n := range sm.FindNodesByArtifactHash(hash) {
		ids = append(ids, n.NodeID)
	}
	slices.Sort(ids)
	return ids
}

// chapterHolders makes old-node hold the previous version of a chapter
// (1000 bytes) and new-node the current one (2000 bytes).
func chapterHolders(t *testing.T, hash string) *StreamStateManager {
	t.Helper()
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	for node, size := range map[string]uint64{"old-node": 1000, "new-node": 2000} {
		sm.SetNodeArtifacts(node, []*ipcpb.StoredArtifact{{ClipHash: hash, FilePath: "/d/vod/" + hash + ".mkv", SizeBytes: size,
			ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD}}, ArtifactReportOrder{Fence: 1, Seq: 1})
		sm.SetNodeInfo(node, "http://"+node+":8080", true, nil, nil, "", "", nil)
	}
	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node", "old-node"}) {
		t.Fatalf("holders before any verdict = %v, want both nodes", got)
	}
	return sm
}

// A chapter finalized again on new-node leaves old-node's copy of the
// previous version in old-node's last report. Routing never picks it.
func TestFinalizedAgainChapterRoutesOnlyToTheCurrentVersion(t *testing.T) {
	const hash = "chapter-hash-refinalized"
	sm := chapterHolders(t, hash)

	sm.MarkArtifactVersionReplaced(hash, "new-node", 2000, "")

	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node"}) {
		t.Fatalf("holders = %v, want only new-node, which holds the current version", got)
	}
}

// A node that was offline during the replacement reports the previous version
// when it returns; the reconciler's verdict on that report keeps the copy out
// of routing, and a later report without it lifts the verdict.
func TestReconciledReportKeepsAPreviousVersionOutOfRouting(t *testing.T) {
	const hash = "chapter-hash-returning-node"
	sm := chapterHolders(t, hash)
	var asked []string
	sm.SetSupersededCopyReconciler(func(_ context.Context, nodeID string, artifacts []*ipcpb.StoredArtifact) (map[string]uint64, bool) {
		asked = append(asked, nodeID)
		if nodeID == "old-node" && len(artifacts) > 0 {
			return map[string]uint64{hash: artifacts[0].GetSizeBytes()}, true
		}
		return nil, true
	})

	old := []*ipcpb.StoredArtifact{{ClipHash: hash, SizeBytes: 1000, ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD}}
	sm.afterInventoryWrite(context.Background(), "old-node", old)
	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node"}) {
		t.Fatalf("holders = %v, want only new-node after old-node's report named the previous version", got)
	}

	sm.SetSupersededCopyReconciler(func(context.Context, string, []*ipcpb.StoredArtifact) (map[string]uint64, bool) {
		return nil, false
	})
	sm.afterInventoryWrite(context.Background(), "old-node", old)
	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node"}) {
		t.Fatalf("holders = %v, want the verdict kept when the reconciler could not decide", got)
	}

	sm.ReplaceSupersededCopies("old-node", nil)
	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node", "old-node"}) {
		t.Fatalf("holders = %v, want old-node back once no copy of it is a previous version", got)
	}
	if !slices.Equal(asked, []string{"old-node"}) {
		t.Fatalf("reconciler asked for %v, want old-node", asked)
	}
}

// Only the copy of the recorded size is kept out: a copy of the current size
// on the same node is the current version.
func TestSupersededVerdictNamesOneSize(t *testing.T) {
	const hash = "chapter-hash-same-node"
	sm := chapterHolders(t, hash)
	sm.ReplaceSupersededCopies("old-node", map[string]uint64{hash: 1500})
	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node", "old-node"}) {
		t.Fatalf("holders = %v, want old-node kept: its copy is not of the superseded size", got)
	}
}

// A node that is unhealthy while the media is replaced keeps its copy of the
// previous version out of routing once it is healthy again.
func TestReplacedVersionStaysOutOfRoutingOnANodeThatWasUnhealthy(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef"
	sm := chapterHolders(t, hash)
	sm.SetNodeInfo("old-node", "http://old-node:8080", false, nil, nil, "", "", nil)
	sm.MarkArtifactVersionReplaced(hash, "", 2000, "")
	sm.SetNodeInfo("old-node", "http://old-node:8080", true, nil, nil, "", "", nil)
	if got := holders(sm, hash); !slices.Equal(got, []string{"new-node"}) {
		t.Fatalf("holders = %v, want only the node with the current version", got)
	}
}
