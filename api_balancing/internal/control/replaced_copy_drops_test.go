package control

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// fakeDropStore is an in-memory replaced_copy_drops / node_relay_caches.
type fakeDropStore struct {
	mu          sync.Mutex
	told        []foghorndb.RecordReplacedCopyDropToldParams
	answers     []foghorndb.RecordReplacedCopyDropAnswerParams
	retell      []foghorndb.ListReplacedCopyDropsToRetellRow
	retellNodes []string
	cacheNodes  map[string][]string
	superseded  []foghorndb.ListSupersededRelayCachesRow
	supersedArg []foghorndb.ListSupersededRelayCachesParams
	// current is the size/version each hash/node row names now; a retell
	// changes a row only while it names the listed version. Unset rows match.
	current map[string]string
	// failToldRead fails the next read of the nodes told of a version.
	failToldRead bool
}

func (f *fakeDropStore) ListReplacedCopyDropNodesForVersion(_ context.Context, arg foghorndb.ListReplacedCopyDropNodesForVersionParams) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failToldRead {
		f.failToldRead = false
		return nil, fmt.Errorf("connection reset")
	}
	var nodes []string
	for _, r := range f.told {
		if r.ArtifactHash == arg.ArtifactHash && r.CurrentSizeBytes == arg.CurrentSizeBytes && r.CurrentObjectVersion == arg.CurrentObjectVersion && !slices.Contains(nodes, r.NodeID) {
			nodes = append(nodes, r.NodeID)
		}
	}
	return nodes, nil
}

func (f *fakeDropStore) RetellReplacedCopyDrop(_ context.Context, arg foghorndb.RetellReplacedCopyDropParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur, ok := f.current[arg.ArtifactHash+"/"+arg.NodeID]; ok && cur != fmt.Sprintf("%d/%s", arg.CurrentSizeBytes, arg.CurrentObjectVersion) {
		return 0, nil
	}
	f.told = append(f.told, foghorndb.RecordReplacedCopyDropToldParams{
		ArtifactHash: arg.ArtifactHash, NodeID: arg.NodeID, RequestID: arg.RequestID,
		CurrentSizeBytes: arg.CurrentSizeBytes, CurrentObjectVersion: arg.CurrentObjectVersion,
	})
	return 1, nil
}

func (f *fakeDropStore) RecordReplacedCopyDropTold(_ context.Context, arg foghorndb.RecordReplacedCopyDropToldParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.told = append(f.told, arg)
	return nil
}

func (f *fakeDropStore) RecordReplacedCopyDropAnswer(_ context.Context, arg foghorndb.RecordReplacedCopyDropAnswerParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, arg)
	return 1, nil
}

func (f *fakeDropStore) ListReplacedCopyDropsToRetell(_ context.Context, arg foghorndb.ListReplacedCopyDropsToRetellParams) ([]foghorndb.ListReplacedCopyDropsToRetellRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retellNodes = append([]string(nil), arg.NodeIds...)
	var out []foghorndb.ListReplacedCopyDropsToRetellRow
	for _, r := range f.retell {
		if slices.Contains(arg.NodeIds, r.NodeID) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeDropStore) ListRelayCacheHolderNodes(_ context.Context, hash string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cacheNodes[hash], nil
}

func (f *fakeDropStore) ListSupersededRelayCaches(_ context.Context, arg foghorndb.ListSupersededRelayCachesParams) ([]foghorndb.ListSupersededRelayCachesRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.supersedArg = append(f.supersedArg, arg)
	return f.superseded, nil
}

func installDropStore(t *testing.T) *fakeDropStore {
	t.Helper()
	store := &fakeDropStore{cacheNodes: map[string][]string{}}
	prev := replacedCopyDrops
	replacedCopyDrops = func() replacedCopyDropStore { return store }
	t.Cleanup(func() { replacedCopyDrops = prev })
	return store
}

// A node that holds only relay blocks of a chapter is in no inventory and in
// no tenant access list when the cluster's history was lost, but its report
// names the cache: a replace tells it to drop the blocks, and every telling is
// recorded so the node's answer can confirm it.
func TestSendReplacedChapterTellsTheNodesThatReportRelayCachesAndRecordsEachTelling(t *testing.T) {
	store := installDropStore(t)
	nodes := []string{}
	rec := installFanOutSeams(t, &nodes)
	store.cacheNodes["chapterhash"] = []string{"edge-cache"}

	if failures := SendReplacedChapterToClusterNodes(t.Context(), "chapterhash", holderTenant, "", 8192, ""); len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
	if len(rec.vod["edge-cache"]) != 1 {
		t.Fatalf("deletes = %v, want the node that reports a relay cache of the chapter told", rec.vod)
	}
	if len(store.told) != 1 || store.told[0].NodeID != "edge-cache" || store.told[0].ArtifactHash != "chapterhash" ||
		store.told[0].CurrentSizeBytes != 8192 || store.told[0].RequestID == "" {
		t.Fatalf("recorded tellings = %+v, want one for edge-cache at 8192 bytes with its request id", store.told)
	}
}

// Each answer is recorded under the authenticated node, never the node the
// payload names, with the outcome, reason and what the node still holds.
func TestHandleVodVersionDropResultRecordsTheAnswerOfTheSessionNode(t *testing.T) {
	store := installDropStore(t)
	for _, tc := range []struct {
		outcome ipcpb.VodVersionDropResult_Outcome
		want    string
	}{
		{ipcpb.VodVersionDropResult_OUTCOME_DROPPED, "dropped"},
		{ipcpb.VodVersionDropResult_OUTCOME_NOT_HELD, "not_held"},
		{ipcpb.VodVersionDropResult_OUTCOME_REFUSED, "refused"},
	} {
		HandleVodVersionDropResult(t.Context(), "edge-session", &ipcpb.VodVersionDropResult{
			RequestId: "req-1", VodHash: "chapterhash", CurrentSizeBytes: 8192, Outcome: tc.outcome,
			Reason: "why", HeldSizeBytes: 4096, RelayCacheBytes: 64, NodeId: "edge-other",
		})
		got := store.answers[len(store.answers)-1]
		if got.NodeID != "edge-session" || got.Outcome != tc.want || got.Reason != "why" || got.ArtifactHash != "chapterhash" ||
			got.CurrentSizeBytes != 8192 || got.HeldSizeBytes != 4096 || got.RelayCacheBytes != 64 || got.RequestID != "req-1" {
			t.Fatalf("recorded %+v, want %s from edge-session", got, tc.want)
		}
	}
	HandleVodVersionDropResult(t.Context(), "edge-session", &ipcpb.VodVersionDropResult{VodHash: "chapterhash", CurrentSizeBytes: 8192})
	if len(store.answers) != 3 {
		t.Fatalf("an answer without an outcome was recorded: %+v", store.answers)
	}
}

// A refused or unanswered telling is sent again, with a new request id, by
// the Foghorn the node is connected to, and the telling is recorded again.
func TestRetellReplacedCopyDropsSendsAgainToThisFoghornsNodes(t *testing.T) {
	store := installDropStore(t)
	store.retell = []foghorndb.ListReplacedCopyDropsToRetellRow{
		{ArtifactHash: "chapterhash", NodeID: "edge-local", CurrentSizeBytes: 8192, Outcome: "refused", TellCount: 2},
		{ArtifactHash: "chapterhash", NodeID: "edge-elsewhere", CurrentSizeBytes: 8192, Outcome: "told", TellCount: 1},
	}
	prevNodes, prevSend := localControlNodeIDs, retellSendVod
	t.Cleanup(func() { localControlNodeIDs, retellSendVod = prevNodes, prevSend })
	localControlNodeIDs = func() []string { return []string{"edge-local"} }
	var sent []string
	retellSendVod = func(nodeID string, req *ipcpb.VodDeleteRequest) error {
		sent = append(sent, fmt.Sprintf("%s/%s@%d/%t", nodeID, req.GetVodHash(), req.GetCurrentSizeBytes(), req.GetRequestId() != ""))
		return nil
	}

	if n := RetellReplacedCopyDrops(t.Context()); n != 1 {
		t.Fatalf("sent again %d, want 1", n)
	}
	if !slices.Equal(sent, []string{"edge-local/chapterhash@8192/true"}) {
		t.Fatalf("sent %v, want the refused telling of this Foghorn's node only", sent)
	}
	if len(store.told) != 1 || store.told[0].NodeID != "edge-local" {
		t.Fatalf("recorded tellings = %+v, want the new telling of edge-local", store.told)
	}
}

// A node's report of a block cache of a previous version gets the node told
// to drop it; an unchanged report is not stored again within the recheck
// interval.
func TestRecordNodeRelayCachesTellsTheNodeToDropACacheOfAPreviousVersion(t *testing.T) {
	store := installDropStore(t)
	nodes := []string{}
	rec := installFanOutSeams(t, &nodes)
	var writes []foghorndb.InsertNodeRelayCachesParams
	prevWrite := replaceNodeRelayCaches
	t.Cleanup(func() { replaceNodeRelayCaches = prevWrite })
	replaceNodeRelayCaches = func(_ context.Context, nodeID string, arg foghorndb.InsertNodeRelayCachesParams) error {
		if nodeID != "edge-1" {
			t.Errorf("stored caches of %s", nodeID)
		}
		writes = append(writes, arg)
		return nil
	}
	relayCacheReports.mu.Lock()
	delete(relayCacheReports.stored, "edge-1")
	delete(relayCacheReports.checkedAt, "edge-1")
	relayCacheReports.mu.Unlock()
	store.superseded = []foghorndb.ListSupersededRelayCachesRow{{ArtifactHash: "chapterhash", CurrentSizeBytes: 8192}}
	caches := []*ipcpb.RelayCachedAsset{
		{AssetType: "vod", AssetHash: "chapterhash", TotalSizeBytes: 4096, CachedBytes: 64},
		{AssetType: "upload", AssetHash: "uploadhash", TotalSizeBytes: 77},
	}

	RecordNodeRelayCaches(t.Context(), "edge-1", caches)
	if len(writes) != 1 || !slices.Equal(writes[0].ArtifactHashes, []string{"chapterhash", "uploadhash"}) {
		t.Fatalf("stored %+v, want both caches", writes)
	}
	if len(store.supersedArg) != 1 || !slices.Equal(store.supersedArg[0].ArtifactHashes, []string{"chapterhash"}) ||
		!slices.Equal(store.supersedArg[0].TotalSizes, []int64{4096}) {
		t.Fatalf("checked %+v, want only the VOD cache at its object size", store.supersedArg)
	}
	if len(rec.vod["edge-1"]) != 1 || len(store.told) != 1 || store.told[0].CurrentSizeBytes != 8192 {
		t.Fatalf("deletes=%v tellings=%+v, want edge-1 told to keep 8192 bytes", rec.vod, store.told)
	}

	caches[0].CachedBytes = 128 // more blocks of the same object
	RecordNodeRelayCaches(t.Context(), "edge-1", caches)
	if len(writes) != 1 || len(store.supersedArg) != 1 {
		t.Fatalf("an unchanged report was stored or checked again within the interval: writes=%d checks=%d", len(writes), len(store.supersedArg))
	}
	relayCacheReports.mu.Lock()
	relayCacheReports.checkedAt["edge-1"] = time.Now().Add(-2 * relayCacheRecheckInterval)
	relayCacheReports.mu.Unlock()
	RecordNodeRelayCaches(t.Context(), "edge-1", caches)
	if len(writes) != 1 || len(store.supersedArg) != 2 {
		t.Fatalf("after the interval: writes=%d checks=%d, want the caches checked again but not stored", len(writes), len(store.supersedArg))
	}
}
