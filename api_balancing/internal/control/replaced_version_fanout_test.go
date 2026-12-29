package control

import (
	"context"
	"sync"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// fakeFanoutStore is an in-memory replaced_version_fanouts.
type fakeFanoutStore struct {
	mu       sync.Mutex
	stored   []foghorndb.ListReplacedVersionKeysStoredRow
	resolved []foghorndb.ResolveReplacedVersionKeyParams
	pending  []foghorndb.ListReplacedVersionFanoutsRow
	settled  []foghorndb.SettleReplacedVersionFanoutParams
}

func (f *fakeFanoutStore) ListReplacedVersionKeysStored(context.Context, int32) ([]foghorndb.ListReplacedVersionKeysStoredRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored, nil
}

func (f *fakeFanoutStore) ResolveReplacedVersionKey(_ context.Context, arg foghorndb.ResolveReplacedVersionKeyParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, arg)
	return 1, nil
}

func (f *fakeFanoutStore) ListReplacedVersionFanouts(context.Context, foghorndb.ListReplacedVersionFanoutsParams) ([]foghorndb.ListReplacedVersionFanoutsRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pending, nil
}

func (f *fakeFanoutStore) SettleReplacedVersionFanout(_ context.Context, arg foghorndb.SettleReplacedVersionFanoutParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled = append(f.settled, arg)
	return nil
}

type cellTelling struct {
	hash, keep, version string
	size                uint64
}

func installFanoutSeams(t *testing.T, peerSetKnown *bool) (*fakeFanoutStore, *[]cellTelling, *[]string) {
	t.Helper()
	store := &fakeFanoutStore{}
	prevStore, prevCell := replacedVersionFanouts, tellCellNodesOfReplacedVersion
	replacedVersionFanouts = func() replacedVersionFanoutStore { return store }
	var cell []cellTelling
	tellCellNodesOfReplacedVersion = func(_ context.Context, hash, _, keep string, size uint64, version string) map[string]error {
		cell = append(cell, cellTelling{hash, keep, version, size})
		return nil
	}
	var peers []string
	SetReplacedVersionPeerNotifier(func(_ context.Context, _, hash string, _ uint64, version string) bool {
		peers = append(peers, hash+"@"+version)
		return *peerSetKnown
	}, nil)
	t.Cleanup(func() {
		replacedVersionFanouts, tellCellNodesOfReplacedVersion = prevStore, prevCell
		SetReplacedVersionPeerNotifier(nil, nil)
	})
	return store, &cell, &peers
}

// A chapter finalized again knows its version once its new object is stored:
// the fan-out then tells this cell's nodes, keeping the finalizing node's
// copy, and the peer cells, with that version, so a re-finalize of the same
// size is told apart from the previous version too.
func TestStoredChapterVersionIsToldToTheCellAndThePeers(t *testing.T) {
	known := true
	store, cell, peers := installFanoutSeams(t, &known)
	store.stored = []foghorndb.ListReplacedVersionKeysStoredRow{{ArtifactHash: "chapterhash", CurrentSizeBytes: 8192, MediaKey: "vod/t/chapterhash.mkv.att-2"}}
	want := ObjectVersion("vod/t/chapterhash.mkv.att-2")
	store.pending = []foghorndb.ListReplacedVersionFanoutsRow{{ArtifactHash: "chapterhash", TenantID: "tenant-a", KeepNodeID: "node-1", CurrentSizeBytes: 8192, CurrentObjectVersion: want}}

	if n := RunReplacedVersionFanouts(t.Context()); n != 1 {
		t.Fatalf("ran %d fan-outs, want 1", n)
	}
	if len(store.resolved) != 1 || store.resolved[0].CurrentObjectVersion != want || store.resolved[0].CurrentSizeBytes != 8192 {
		t.Fatalf("resolved %+v, want the stored object's version %s at 8192 bytes", store.resolved, want)
	}
	if len(*cell) != 1 || (*cell)[0] != (cellTelling{"chapterhash", "node-1", want, 8192}) {
		t.Fatalf("cell told %+v, want the version, keeping node-1", *cell)
	}
	if len(*peers) != 1 || (*peers)[0] != "chapterhash@"+want {
		t.Fatalf("peers told %v, want the version", *peers)
	}
	if len(store.settled) != 1 || store.settled[0].LastError != "" || !store.settled[0].NodesTold {
		t.Fatalf("settled %+v, want done", store.settled)
	}
}

// While the cell's peer set is not known (a replica that just started, a
// leadership change), the fan-out stays pending: the nodes are told once, and
// the peers on a later pass.
func TestFanoutWaitsForThePeerSet(t *testing.T) {
	known := false
	store, cell, peers := installFanoutSeams(t, &known)
	f := ReplacedVersionFanout{Hash: "h", TenantID: "tenant-a", SizeBytes: 10, ObjectVersion: "v2"}

	RunReplacedVersionFanout(t.Context(), f)
	if len(store.settled) != 1 || store.settled[0].LastError == "" || !store.settled[0].NodesTold {
		t.Fatalf("settled %+v, want pending with the nodes told", store.settled)
	}
	f.NodesTold = true
	known = true
	RunReplacedVersionFanout(t.Context(), f)
	if len(*cell) != 1 {
		t.Fatalf("cell told %d times, want once", len(*cell))
	}
	if len(*peers) != 2 || len(store.settled) != 2 || store.settled[1].LastError != "" {
		t.Fatalf("peers %v settled %+v, want the second pass to record the peers and finish", *peers, store.settled)
	}
}
