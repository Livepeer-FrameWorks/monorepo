package control

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type fakeSupersededLister struct {
	got  foghorndb.ListSupersededChapterCopiesParams
	rows []foghorndb.ListSupersededChapterCopiesRow
	err  error
}

func (f *fakeSupersededLister) ListSupersededChapterCopies(_ context.Context, arg foghorndb.ListSupersededChapterCopiesParams) ([]foghorndb.ListSupersededChapterCopiesRow, error) {
	f.got = arg
	return f.rows, f.err
}

func vodCopy(hash string, size uint64) *ipcpb.StoredArtifact {
	return &ipcpb.StoredArtifact{ClipHash: hash, SizeBytes: size, ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_VOD}
}

// A node returning after a chapter was finalized again elsewhere reports the
// previous version. It is told to drop that copy, and the copy is returned so
// routing skips it; its other copies are left alone.
func TestReconcileTellsTheNodeToDropAPreviousChapterVersion(t *testing.T) {
	lister := &fakeSupersededLister{rows: []foghorndb.ListSupersededChapterCopiesRow{{ArtifactHash: "chapter", CurrentSizeBytes: 2000}}}
	var sent []string
	send := func(nodeID string, req *ipcpb.VodDeleteRequest) error {
		sent = append(sent, fmt.Sprintf("%s/%s@%d", nodeID, req.GetVodHash(), req.GetCurrentSizeBytes()))
		return nil
	}
	artifacts := []*ipcpb.StoredArtifact{
		vodCopy("chapter", 1000),
		vodCopy("other", 500),
		{ClipHash: "clip", SizeBytes: 10, ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP},
		vodCopy("empty", 0),
	}

	got, ok := reconcileSupersededChapterCopies(context.Background(), lister, "old-node", artifacts, send)

	if !ok || len(got) != 1 || got["chapter"] != 1000 {
		t.Fatalf("superseded = %v ok=%v, want chapter at the reported 1000 bytes", got, ok)
	}
	if len(sent) != 1 || sent[0] != "old-node/chapter@2000" {
		t.Fatalf("deletes = %v, want old-node told to drop chapter copies other than the 2000-byte current version", sent)
	}
	if lister.got.NodeID != "old-node" || len(lister.got.ArtifactHashes) != 2 ||
		lister.got.ArtifactHashes[0] != "chapter" || lister.got.ReportedSizes[0] != 1000 {
		t.Fatalf("query params = %+v, want the node's sized VOD copies only", lister.got)
	}
}

// A failed lookup decides nothing: the earlier verdict stays and no delete is sent.
func TestReconcileLookupFailureKeepsTheEarlierVerdict(t *testing.T) {
	lister := &fakeSupersededLister{err: errors.New("db down")}
	send := func(string, *ipcpb.VodDeleteRequest) error {
		t.Fatal("no delete without a verdict")
		return nil
	}
	if _, ok := reconcileSupersededChapterCopies(context.Background(), lister, "n", []*ipcpb.StoredArtifact{vodCopy("chapter", 1)}, send); ok {
		t.Fatal("ok=true on a failed lookup")
	}
}

// A copy the node could not be told to drop is still kept out of routing.
func TestReconcileKeepsAnUndeliveredCopyOutOfRouting(t *testing.T) {
	lister := &fakeSupersededLister{rows: []foghorndb.ListSupersededChapterCopiesRow{{ArtifactHash: "chapter", CurrentSizeBytes: 2000}}}
	send := func(string, *ipcpb.VodDeleteRequest) error { return errors.New("stream down") }
	got, ok := reconcileSupersededChapterCopies(context.Background(), lister, "n", []*ipcpb.StoredArtifact{vodCopy("chapter", 1000)}, send)
	if !ok || got["chapter"] != 1000 {
		t.Fatalf("superseded = %v ok=%v, want the copy kept out of routing", got, ok)
	}
}
