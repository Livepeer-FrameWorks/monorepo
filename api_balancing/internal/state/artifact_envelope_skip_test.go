package state

import (
	"context"
	"errors"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func envelopeReport(paths ...string) []*ipcpb.StoredArtifact {
	out := make([]*ipcpb.StoredArtifact, 0, len(paths))
	for _, p := range paths {
		out = append(out, &ipcpb.StoredArtifact{ClipHash: "hash-" + p, FilePath: "/data/vod/" + p, SizeBytes: 10})
	}
	return out
}

// A report whose inventory matches the envelope this replica last published for the connection advances only the
// Redis ordering watermark: no new envelope value and no changelog entry for peers to decode. Ownership is still
// checked on every report, a changed inventory is published in full, and losing the fence still cordons the node.
func TestSetNodeArtifacts_UnchangedInventoryAdvancesOnlyTheFence(t *testing.T) {
	sm, store, mr, _ := setupTripleWriteTest(t)
	changelogLen := func() int {
		n, err := store.client.XLen(context.Background(), store.changelog.Key()).Result()
		if err != nil {
			t.Fatalf("xlen: %v", err)
		}
		return int(n)
	}

	if err := sm.SetNodeArtifacts("node-1", envelopeReport("a", "b"), ArtifactReportOrder{Fence: 7, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	afterFirst := changelogLen()
	stored, _ := mr.Get(store.keyArtifact("node-1"))

	// The same inventory in a different order, as Helmsman's map iteration produces it.
	for seq := int64(2); seq <= 5; seq++ {
		if err := sm.SetNodeArtifacts("node-1", envelopeReport("b", "a"), ArtifactReportOrder{Fence: 7, Seq: seq}); err != nil {
			t.Fatal(err)
		}
	}
	if got := changelogLen(); got != afterFirst {
		t.Fatalf("unchanged reports appended %d changelog entries, want 0", got-afterFirst)
	}
	if now, _ := mr.Get(store.keyArtifact("node-1")); now != stored {
		t.Fatal("unchanged reports rewrote the stored envelope")
	}
	if wm, _ := mr.Get(store.keyArtifactWatermark("node-1")); wm != "7-5" {
		t.Fatalf("watermark = %q after unchanged reports, want 7-5", wm)
	}

	if err := sm.SetNodeArtifacts("node-1", envelopeReport("a", "b", "c"), ArtifactReportOrder{Fence: 7, Seq: 6}); err != nil {
		t.Fatal(err)
	}
	if got := changelogLen(); got != afterFirst+1 {
		t.Fatalf("a changed report appended %d changelog entries, want 1", got-afterFirst)
	}

	// A peer takes the node over with a higher fence; this replica's next unchanged report must lose and cordon.
	if err := mr.Set(store.keyArtifactWatermark("node-1"), "9-1"); err != nil {
		t.Fatal(err)
	}
	err := sm.SetNodeArtifacts("node-1", envelopeReport("a", "b", "c"), ArtifactReportOrder{Fence: 7, Seq: 7})
	if !errors.Is(err, ErrArtifactInventorySuperseded) {
		t.Fatalf("unchanged report after a takeover: err = %v, want ErrArtifactInventorySuperseded", err)
	}
	for _, n := range sm.GetAllNodesSnapshot().Nodes {
		if n.NodeID == "node-1" && n.ArtifactInventoryReady {
			t.Fatal("an unchanged report that lost the fence left the node routable")
		}
	}
}
