package control

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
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
	tellCellNodesOfReplacedVersion = func(_ context.Context, hash, _, keep string, size uint64, version string) (map[string]error, bool) {
		cell = append(cell, cellTelling{hash, keep, version, size})
		return nil, true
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

// A node the fan-out could not judge (its cluster's access history was
// unreadable) gets no drop and no ledger row, so nothing would tell it again:
// the fan-out stays pending with its nodes untold, and the next pass tells it.
func TestNodeThatCouldNotBeJudgedIsToldOnTheNextPass(t *testing.T) {
	installMediaHolders(t, holderNodes)
	served := listTenantClusterAccessFn
	failNext := true
	listTenantClusterAccessFn = func(ctx context.Context, tenantID string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
		if failNext {
			failNext = false
			return nil, errors.New("rpc error: code = Unavailable")
		}
		return served(ctx, tenantID)
	}
	nodes := []string{"edge-revoked"}
	rec := installFanOutSeams(t, &nodes)
	drops := installDropStore(t)
	store := &fakeFanoutStore{}
	prevStore := replacedVersionFanouts
	replacedVersionFanouts = func() replacedVersionFanoutStore { return store }
	t.Cleanup(func() { replacedVersionFanouts = prevStore })
	f := ReplacedVersionFanout{Hash: "chapterhash", TenantID: holderTenant, SizeBytes: 8192, ObjectVersion: "v2"}

	RunReplacedVersionFanout(t.Context(), f)
	if len(store.settled) != 1 || store.settled[0].NodesTold || store.settled[0].LastError == "" {
		t.Fatalf("settled %+v after a node could not be judged, want pending with its nodes untold", store.settled)
	}
	if len(rec.vod["edge-revoked"]) != 0 || len(drops.told) != 0 {
		t.Fatalf("deletes %v ledger %+v, want none for the node that could not be judged", rec.vod, drops.told)
	}

	f.NodesTold = store.settled[0].NodesTold
	RunReplacedVersionFanout(t.Context(), f)
	if len(rec.vod["edge-revoked"]) != 1 || len(drops.told) != 1 || drops.told[0].CurrentObjectVersion != "v2" {
		t.Fatalf("deletes %v ledger %+v, want edge-revoked told on the next pass with v2", rec.vod, drops.told)
	}
	if last := store.settled[len(store.settled)-1]; !last.NodesTold || last.LastError != "" {
		t.Fatalf("settled %+v, want done", last)
	}
}

// The retell of an open drop sends nothing when a newer replace was recorded
// for the node after the listing: the row is not set back to the listed
// version, and the node is not told to keep it.
func TestRetellOfAnOvertakenDropSendsNothing(t *testing.T) {
	drops := installDropStore(t)
	drops.retell = []foghorndb.ListReplacedCopyDropsToRetellRow{{ArtifactHash: "chapterhash", NodeID: "edge-1", CurrentSizeBytes: 8192, CurrentObjectVersion: "v2", Outcome: "told"}}
	drops.current = map[string]string{"chapterhash/edge-1": "8200/v3"} // recorded after the listing
	prevNodes, prevSend := localControlNodeIDs, retellSendVod
	t.Cleanup(func() { localControlNodeIDs, retellSendVod = prevNodes, prevSend })
	localControlNodeIDs = func() []string { return []string{"edge-1"} }
	var sent []*ipcpb.VodDeleteRequest
	retellSendVod = func(_ string, req *ipcpb.VodDeleteRequest) error {
		sent = append(sent, req)
		return nil
	}

	if n := RetellReplacedCopyDrops(t.Context()); n != 0 || len(sent) != 0 {
		t.Fatalf("retold %d, sent %v; want nothing for a drop a newer replace overtook", n, sent)
	}
	if drops.current["chapterhash/edge-1"] != "8200/v3" || len(drops.told) != 0 {
		t.Fatalf("row = %s, tellings %+v; want the newer v3 left alone", drops.current["chapterhash/edge-1"], drops.told)
	}
}

// A pass that tells the cell again, because one node could not be judged,
// leaves alone the nodes told of this version before: node A answered and may
// serve the current media by now, and telling it again would drop that copy
// and the streams reading it. Only node B, not told yet, is tried again.
func TestRepeatPassTellsOnlyTheNodesNotToldYet(t *testing.T) {
	installMediaHolders(t, holderNodes)
	served := listTenantClusterAccessFn
	failNext := true
	listTenantClusterAccessFn = func(ctx context.Context, tenantID string) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
		if failNext {
			failNext = false
			return nil, errors.New("rpc error: code = Unavailable")
		}
		return served(ctx, tenantID)
	}
	nodes := []string{"edge-platform", "edge-revoked"}
	rec := installFanOutSeams(t, &nodes)
	installDropStore(t)
	store := &fakeFanoutStore{}
	prevStore := replacedVersionFanouts
	replacedVersionFanouts = func() replacedVersionFanoutStore { return store }
	t.Cleanup(func() { replacedVersionFanouts = prevStore })
	f := ReplacedVersionFanout{Hash: "chapterhash", TenantID: holderTenant, SizeBytes: 8192, ObjectVersion: "v2"}

	RunReplacedVersionFanout(t.Context(), f)
	if len(rec.vod["edge-platform"]) != 1 || len(rec.vod["edge-revoked"]) != 0 || store.settled[0].NodesTold {
		t.Fatalf("first pass deletes %v settled %+v, want edge-platform told, edge-revoked not judged and the pass pending", rec.vod, store.settled)
	}
	f.NodesTold = false
	RunReplacedVersionFanout(t.Context(), f)
	if len(rec.vod["edge-platform"]) != 1 {
		t.Fatalf("edge-platform got %d drops, want only the first: it was told of this version already", len(rec.vod["edge-platform"]))
	}
	if len(rec.vod["edge-revoked"]) != 1 {
		t.Fatalf("edge-revoked got %v, want it told on the second pass", rec.vod["edge-revoked"])
	}
}

// The operator restore's fan-out tells a node once per version too: running
// it again (the background pass after the immediate one) tells nobody twice.
func TestRestoreFanoutTellsANodeOncePerVersion(t *testing.T) {
	installMediaHolders(t, holderNodes)
	nodes := []string{"edge-platform"}
	rec := installFanOutSeams(t, &nodes)
	installDropStore(t)
	store := &fakeFanoutStore{}
	prevStore := replacedVersionFanouts
	replacedVersionFanouts = func() replacedVersionFanoutStore { return store }
	t.Cleanup(func() { replacedVersionFanouts = prevStore })
	f := ReplacedVersionFanout{Hash: "chapterhash", TenantID: holderTenant, SizeBytes: 8192, ObjectVersion: "v2"}

	ReplaceArtifactVersion(t.Context(), f)
	// The background pass settles once it has run.
	deadline := time.Now().Add(5 * time.Second)
	for {
		store.mu.Lock()
		settled := len(store.settled)
		store.mu.Unlock()
		if settled > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	RunReplacedVersionFanout(t.Context(), f)
	if len(rec.vod["edge-platform"]) != 1 {
		t.Fatalf("edge-platform got %d drops for one version, want 1", len(rec.vod["edge-platform"]))
	}
}

// A peer cell told of its origin's replace reports its nodes not all told
// while the ledger of who was told cannot be read: it tells nobody then, and
// tells them when the origin's next command comes.
func TestPeerCellTellingWithoutTheLedgerIsIncomplete(t *testing.T) {
	installMediaHolders(t, holderNodes)
	nodes := []string{"edge-platform"}
	rec := installFanOutSeams(t, &nodes)
	drops := installDropStore(t)
	drops.failToldRead = true

	if _, complete := TellCellNodesOfReplacedVersion(t.Context(), "chapterhash", holderTenant, "", 8192, "v2"); complete || len(rec.vod["edge-platform"]) != 0 {
		t.Fatalf("complete=%v deletes=%v while the ledger could not be read, want incomplete and nobody told", complete, rec.vod)
	}
	if _, complete := TellCellNodesOfReplacedVersion(t.Context(), "chapterhash", holderTenant, "", 8192, "v2"); !complete || len(rec.vod["edge-platform"]) != 1 {
		t.Fatalf("complete=%v deletes=%v on the next command, want edge-platform told", complete, rec.vod)
	}
}
