package state

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type writerCall struct {
	nodeID  string
	refresh bool
	seq     int64
}

// writerRepo records inventory writes and can hold them until released.
type writerRepo struct {
	tripleWriteArtifactRepo
	mu         sync.Mutex
	calls      []writerCall
	inFlight   map[string]int
	maxPerNode int
	active     int
	maxActive  int
	gate       chan struct{}
	present    func(records []ArtifactRecord, refresh bool) int
	failNext   bool
}

func newWriterRepo() *writerRepo {
	return &writerRepo{inFlight: make(map[string]int)}
}

func (r *writerRepo) record(nodeID string, records []ArtifactRecord, refresh bool) (NodeInventoryWrite, error) {
	r.mu.Lock()
	r.calls = append(r.calls, writerCall{nodeID: nodeID, refresh: refresh, seq: records[0].ReportSeq})
	r.inFlight[nodeID]++
	if r.inFlight[nodeID] > r.maxPerNode {
		r.maxPerNode = r.inFlight[nodeID]
	}
	r.active++
	if r.active > r.maxActive {
		r.maxActive = r.active
	}
	gate := r.gate
	fail := r.failNext
	r.failNext = false
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	r.mu.Lock()
	r.inFlight[nodeID]--
	r.active--
	present := len(records)
	if r.present != nil {
		present = r.present(records, refresh)
	}
	r.mu.Unlock()
	if fail {
		return NodeInventoryWrite{}, errors.New("injected write failure")
	}
	return NodeInventoryWrite{Present: present}, nil
}

func (r *writerRepo) WriteNodeInventory(_ context.Context, nodeID string, records []ArtifactRecord) (NodeInventoryWrite, error) {
	return r.record(nodeID, records, false)
}

func (r *writerRepo) RefreshNodeArtifactPresence(_ context.Context, nodeID string, records []ArtifactRecord) (NodeInventoryWrite, error) {
	return r.record(nodeID, records, true)
}

func (r *writerRepo) snapshot() []writerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]writerCall(nil), r.calls...)
}

func inventoryJobAt(seq int64, hashes ...string) inventoryJob {
	records := make([]ArtifactRecord, 0, len(hashes))
	for _, h := range hashes {
		records = append(records, ArtifactRecord{ArtifactHash: h, FilePath: "/data/vod/" + h, ReportConnectionFence: 7, ReportSeq: seq, AccessCount: seq})
	}
	return inventoryJob{records: records, fence: 7}
}

func waitForCalls(t *testing.T, repo *writerRepo, want int) []writerCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls := repo.snapshot()
		if len(calls) >= want {
			return calls
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d inventory writes, want %d: %+v", len(calls), want, calls)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Reports that arrive while a node's write is held replace one another: the node never has two writes in
// flight, and the write after the held one carries the newest snapshot.
func TestInventoryWriterCoalescesWhileANodeWriteIsHeld(t *testing.T) {
	repo := newWriterRepo()
	repo.gate = make(chan struct{})
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()

	w.submit("node-1", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, 1)
	for seq := int64(2); seq <= 40; seq++ {
		w.submit("node-1", inventoryJobAt(seq, "a", "b"))
	}
	close(repo.gate)

	waitForCalls(t, repo, 2)
	time.Sleep(50 * time.Millisecond)
	calls := repo.snapshot()
	if len(calls) != 2 {
		t.Fatalf("got %d writes for 40 reports, want 2 (the held one and the newest): %+v", len(calls), calls)
	}
	if calls[1].seq != 40 || calls[1].refresh {
		t.Fatalf("second write = %+v, want a full write of seq 40", calls[1])
	}
	if repo.maxPerNode != 1 {
		t.Fatalf("node had %d concurrent writes, want 1", repo.maxPerNode)
	}
}

// However many nodes report at once, no more than the fixed worker count writes concurrently.
func TestInventoryWriterBoundsConcurrentWritesAcrossNodes(t *testing.T) {
	repo := newWriterRepo()
	repo.gate = make(chan struct{})
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()

	const nodes = 50
	for i := 0; i < nodes; i++ {
		w.submit(nodeName(i), inventoryJobAt(1, "a"))
	}
	waitForCalls(t, repo, inventoryWriteWorkers)
	time.Sleep(50 * time.Millisecond)
	if got := len(repo.snapshot()); got != inventoryWriteWorkers {
		t.Fatalf("%d writes started while all were held, want %d", got, inventoryWriteWorkers)
	}
	close(repo.gate)
	waitForCalls(t, repo, nodes)
	if repo.maxActive > inventoryWriteWorkers {
		t.Fatalf("%d concurrent writes, want <= %d", repo.maxActive, inventoryWriteWorkers)
	}
}

func nodeName(i int) string {
	return "node-" + string(rune('A'+i/26)) + string(rune('a'+i%26))
}

// An unchanged snapshot skips SQL until the presence-refresh interval, then refreshes presence; a full write
// follows once the full-refresh interval passes, and a changed snapshot is written in full at once.
func TestInventoryWriterWritesOnlyChangesAndRefreshesPresence(t *testing.T) {
	repo := newWriterRepo()
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	w.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	submit := func(job inventoryJob) {
		w.submit("node-1", job)
		// The worker drains each submit before the clock moves on.
		deadline := time.Now().Add(5 * time.Second)
		for {
			w.mu.Lock()
			idle := len(w.pending) == 0 && !w.processing["node-1"]
			w.mu.Unlock()
			if idle {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("writer did not drain")
			}
			time.Sleep(time.Millisecond)
		}
	}

	submit(inventoryJobAt(1, "a", "b"))
	advance(10 * time.Second)
	submit(inventoryJobAt(2, "a", "b"))
	advance(10 * time.Second)
	submit(inventoryJobAt(3, "a", "b"))
	if got := repo.snapshot(); len(got) != 1 {
		t.Fatalf("unchanged snapshots inside the refresh interval wrote %d times, want 1 (the first full write): %+v", len(got), got)
	}

	advance(presenceRefreshInterval)
	submit(inventoryJobAt(4, "a", "b"))
	calls := repo.snapshot()
	if len(calls) != 2 || !calls[1].refresh || calls[1].seq != 4 {
		t.Fatalf("after the refresh interval: %+v, want a presence refresh of seq 4", calls)
	}

	submit(inventoryJobAt(5, "a", "b", "c"))
	calls = repo.snapshot()
	if len(calls) != 3 || calls[2].refresh || calls[2].seq != 5 {
		t.Fatalf("changed snapshot: %+v, want a full write of seq 5", calls)
	}

	advance(fullRefreshInterval)
	submit(inventoryJobAt(6, "a", "b", "c"))
	calls = repo.snapshot()
	if len(calls) != 4 || calls[3].refresh {
		t.Fatalf("after the full-refresh interval: %+v, want a full write", calls)
	}
}

// A refresh that finds fewer copies than the last full write (one was deleted or orphaned elsewhere) falls
// back to the full write in the same pass.
func TestInventoryWriterFallsBackToFullWriteOnPresenceMismatch(t *testing.T) {
	repo := newWriterRepo()
	repo.present = func(records []ArtifactRecord, refresh bool) int {
		if refresh {
			return len(records) - 1
		}
		return len(records)
	}
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	w.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, 1)
	mu.Lock()
	now = now.Add(presenceRefreshInterval)
	mu.Unlock()
	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	calls := waitForCalls(t, repo, 3)
	if !calls[1].refresh || calls[2].refresh || calls[2].seq != 2 {
		t.Fatalf("calls = %+v, want refresh then full write of seq 2", calls)
	}
}

// A failed write keeps no memo, so the next unchanged snapshot is written in full instead of being skipped.
func TestInventoryWriterRewritesInFullAfterAFailure(t *testing.T) {
	repo := newWriterRepo()
	repo.failNext = true
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	defer w.stop()

	w.submit("node-1", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, 1)
	time.Sleep(20 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(2, "a"))
	calls := waitForCalls(t, repo, 2)
	if calls[1].refresh || calls[1].seq != 2 {
		t.Fatalf("write after failure = %+v, want a full write of seq 2", calls[1])
	}
}

// The digest ignores per-report noise (sequence, access statistics, capture time) but covers placement fields.
func TestInventoryDigestCoversPlacementFieldsOnly(t *testing.T) {
	base := []ArtifactRecord{{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1}, {ArtifactHash: "b", FilePath: "/b", SizeBytes: 2}}
	noisy := []ArtifactRecord{
		{ArtifactHash: "b", FilePath: "/b", SizeBytes: 2, ReportSeq: 9, AccessCount: 4, ReportedAtMs: 99},
		{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1, LastAccessed: 5},
	}
	if inventoryDigest(1, base) != inventoryDigest(1, noisy) {
		t.Fatal("digest changed with report order, sequence or access statistics")
	}
	for name, changed := range map[string][]ArtifactRecord{
		"size":     {{ArtifactHash: "a", FilePath: "/a", SizeBytes: 3}, base[1]},
		"complete": {{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1, IsComplete: true}, base[1]},
		"dtsh":     {{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1, HasDtsh: true}, base[1]},
		"path":     {{ArtifactHash: "a", FilePath: "/a2", SizeBytes: 1}, base[1]},
		"removed":  base[:1],
	} {
		if inventoryDigest(1, base) == inventoryDigest(1, changed) {
			t.Errorf("digest unchanged when %s changed", name)
		}
	}
	if inventoryDigest(1, base) == inventoryDigest(2, base) {
		t.Error("digest unchanged across connection fences")
	}
}
