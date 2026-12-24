package state

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"
)

type writerCall struct {
	nodeID  string
	kind    string // "write", "refresh" or "stats"
	seq     int64
	hashes  []string
	written time.Time
}

// writerRepo records inventory writes and can hold or fail them.
type writerRepo struct {
	tripleWriteArtifactRepo
	mu         sync.Mutex
	calls      []writerCall
	inFlight   map[string]int
	maxPerNode int
	active     int
	maxActive  int
	gate       chan struct{}
	// refreshGate holds every presence call until it is closed.
	refreshGate chan struct{}
	// watermark is each node's newest applied sequence: a write needs a newer one, a refresh an equal or newer one.
	watermark  map[string]int64
	failWrites int
	// writeErr is the error a failed write returns; nil returns a generic injected failure.
	writeErr error
	// missing marks hashes the database cannot place; refreshPresent overrides the refresh count.
	missing        map[string]bool
	refreshPresent func(records []ArtifactRecord) int
	// failRefresh fails the presence refresh of these nodes; batches records each presence call's nodes.
	failRefresh map[string]bool
	batches     [][]string
	// sweepStall is how long a presence call keeps working after it decided every node's outcome, as a
	// stale-copy sweep that waits for a held row does.
	sweepStall time.Duration
}

func newWriterRepo() *writerRepo {
	return &writerRepo{inFlight: make(map[string]int), missing: make(map[string]bool), watermark: make(map[string]int64)}
}

func hashesOf(records []ArtifactRecord) []string {
	out := make([]string, 0, len(records))
	for _, r := range records {
		out = append(out, r.ArtifactHash)
	}
	sort.Strings(out)
	return out
}

func (r *writerRepo) begin(nodeID, kind string, records []ArtifactRecord) (gate chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, writerCall{nodeID: nodeID, kind: kind, seq: records[0].ReportSeq, hashes: hashesOf(records), written: time.Now()})
	r.inFlight[nodeID]++
	if r.inFlight[nodeID] > r.maxPerNode {
		r.maxPerNode = r.inFlight[nodeID]
	}
	if kind == "write" {
		r.active++
		if r.active > r.maxActive {
			r.maxActive = r.active
		}
	}
	return r.gate
}

func (r *writerRepo) end(nodeID, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inFlight[nodeID]--
	if kind == "write" {
		r.active--
	}
}

func (r *writerRepo) WriteNodeInventory(_ context.Context, nodeID string, records []ArtifactRecord) (NodeInventoryWrite, error) {
	if gate := r.begin(nodeID, "write", records); gate != nil {
		<-gate
	}
	defer r.end(nodeID, "write")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrites > 0 {
		r.failWrites--
		if r.writeErr != nil {
			return NodeInventoryWrite{}, r.writeErr
		}
		return NodeInventoryWrite{}, errors.New("injected write failure")
	}
	if records[0].ReportSeq <= r.watermark[nodeID] {
		return NodeInventoryWrite{Stale: true}, nil
	}
	r.watermark[nodeID] = records[0].ReportSeq
	result := NodeInventoryWrite{}
	for _, rec := range records {
		if r.missing[rec.ArtifactHash] {
			result.Missing = append(result.Missing, rec.ArtifactHash)
		} else {
			result.Present++
		}
	}
	return result, nil
}

func (r *writerRepo) RefreshNodesPresence(_ context.Context, nodes []NodePresenceRefresh) []NodePresenceResult {
	out := make([]NodePresenceResult, len(nodes))
	batch := make([]string, 0, len(nodes))
	for i, n := range nodes {
		batch = append(batch, n.NodeID)
		kind := "refresh"
		if n.Warm {
			kind = "warm"
		}
		r.begin(n.NodeID, kind, n.Artifacts)
		r.mu.Lock()
		if gate := r.refreshGate; gate != nil {
			r.mu.Unlock()
			<-gate
			r.mu.Lock()
		}
		out[i].Present = len(n.Artifacts)
		if r.refreshPresent != nil && !n.Warm {
			out[i].Present = r.refreshPresent(n.Artifacts)
		}
		if r.failRefresh[n.NodeID] {
			out[i] = NodePresenceResult{Err: errors.New("injected refresh failure")}
		} else if seq := n.Artifacts[0].ReportSeq; !n.Warm && seq < r.watermark[n.NodeID] {
			out[i] = NodePresenceResult{NodeInventoryWrite: NodeInventoryWrite{Stale: true}}
		} else if !n.Warm {
			r.watermark[n.NodeID] = seq
		}
		out[i].DecidedAt = time.Now()
		r.mu.Unlock()
		r.end(n.NodeID, kind)
	}
	r.mu.Lock()
	r.batches = append(r.batches, batch)
	stall := r.sweepStall
	r.mu.Unlock()
	time.Sleep(stall)
	return out
}

func (r *writerRepo) RaiseArtifactReportStats(_ context.Context, records []ArtifactRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, writerCall{kind: "stats", seq: records[0].ReportSeq, hashes: hashesOf(records), written: time.Now()})
	return nil
}

func (r *writerRepo) snapshot(kind string) []writerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []writerCall
	for _, c := range r.calls {
		if kind == "" || c.kind == kind {
			out = append(out, c)
		}
	}
	return out
}

func inventoryJobAt(seq int64, hashes ...string) inventoryJob {
	records := make([]ArtifactRecord, 0, len(hashes))
	for _, h := range hashes {
		records = append(records, ArtifactRecord{ArtifactHash: h, FilePath: "/data/vod/" + h, ReportConnectionFence: 7, ReportSeq: seq})
	}
	return inventoryJob{records: records, fence: 7}
}

func waitForCalls(t *testing.T, repo *writerRepo, kind string, want int) []writerCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls := repo.snapshot(kind)
		if len(calls) >= want {
			return calls
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d %s calls, want %d: %+v", len(calls), kind, want, repo.snapshot(""))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// fastIntervals shrinks the writer's intervals for a test and restores them afterwards.
func fastIntervals(t *testing.T, refresh, full, missing time.Duration) {
	t.Helper()
	prevRefresh, prevFull, prevMissing := presenceRefreshInterval, fullRefreshInterval, missingRetryInterval
	presenceRefreshInterval, fullRefreshInterval, missingRetryInterval = refresh, full, missing
	t.Cleanup(func() {
		presenceRefreshInterval, fullRefreshInterval, missingRetryInterval = prevRefresh, prevFull, prevMissing
	})
}

func newTestWriter(t *testing.T, repo *writerRepo) *inventoryWriter {
	t.Helper()
	w := newInventoryWriter(func() ArtifactRepository { return repo }, nil)
	t.Cleanup(w.stop)
	return w
}

// Reports that arrive while a node's write is held replace one another: the node never has two writes in
// flight, and the write after the held one carries the newest snapshot and only what changed.
func TestInventoryWriterCoalescesWhileANodeWriteIsHeld(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	repo.gate = make(chan struct{})
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, "write", 1)
	for seq := int64(2); seq <= 40; seq++ {
		w.submit("node-1", inventoryJobAt(seq, "a", "b"))
	}
	close(repo.gate)

	waitForCalls(t, repo, "write", 2)
	time.Sleep(50 * time.Millisecond)
	writes := repo.snapshot("write")
	if len(writes) != 2 {
		t.Fatalf("got %d writes for 40 reports, want 2 (the held one and the newest): %+v", len(writes), writes)
	}
	if writes[1].seq != 40 || len(writes[1].hashes) != 1 || writes[1].hashes[0] != "b" {
		t.Fatalf("second write = %+v, want seq 40 writing only the added artifact b", writes[1])
	}
	if repo.maxPerNode != 1 {
		t.Fatalf("node had %d concurrent writes, want 1", repo.maxPerNode)
	}
}

// However many nodes report at once, no more than the write lane's worker count writes concurrently.
func TestInventoryWriterBoundsConcurrentWritesAcrossNodes(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	repo.gate = make(chan struct{})
	w := newTestWriter(t, repo)

	const nodes = 50
	for i := 0; i < nodes; i++ {
		w.submit(nodeName(i), inventoryJobAt(1, "a"))
	}
	waitForCalls(t, repo, "write", inventoryWriteWorkers)
	time.Sleep(50 * time.Millisecond)
	if got := len(repo.snapshot("write")); got != inventoryWriteWorkers {
		t.Fatalf("%d writes started while all were held, want %d", got, inventoryWriteWorkers)
	}
	close(repo.gate)
	waitForCalls(t, repo, "write", nodes)
	if repo.maxActive > inventoryWriteWorkers {
		t.Fatalf("%d concurrent writes, want <= %d", repo.maxActive, inventoryWriteWorkers)
	}
}

func nodeName(i int) string {
	return "node-" + string(rune('A'+i/26)) + string(rune('a'+i%26))
}

// An unchanged snapshot writes nothing; the refresh lane refreshes presence for a node that keeps
// reporting; a changed snapshot writes only its changed artifacts; the re-verify writes it in full.
func TestInventoryWriterWritesChangesAndRefreshesPresence(t *testing.T) {
	fastIntervals(t, 60*time.Millisecond, 600*time.Millisecond, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, "write", 1)
	for seq := int64(2); seq <= 6; seq++ {
		w.submit("node-1", inventoryJobAt(seq, "a", "b"))
		time.Sleep(30 * time.Millisecond)
	}
	if writes := repo.snapshot("write"); len(writes) != 1 {
		t.Fatalf("unchanged snapshots wrote %d times, want only the first full write: %+v", len(writes), writes)
	}
	refreshes := waitForCalls(t, repo, "refresh", 1)
	if got := refreshes[len(refreshes)-1]; got.seq < 2 || len(got.hashes) != 2 {
		t.Fatalf("refresh = %+v, want the latest snapshot's two placed artifacts", got)
	}

	w.submit("node-1", inventoryJobAt(7, "a", "b", "c"))
	writes := waitForCalls(t, repo, "write", 2)
	if got := writes[1]; got.seq != 7 || len(got.hashes) != 1 || got.hashes[0] != "c" {
		t.Fatalf("changed snapshot wrote %+v, want seq 7 writing only c", got)
	}

	time.Sleep(fullRefreshInterval)
	w.submit("node-1", inventoryJobAt(8, "a", "b", "c"))
	writes = waitForCalls(t, repo, "write", 3)
	if got := writes[2]; len(got.hashes) != 3 {
		t.Fatalf("re-verify wrote %+v, want all three artifacts", got)
	}
}

// A refresh that finds fewer copies than the memo expects re-verifies the node with a full write.
func TestInventoryWriterReverifiesOnPresenceMismatch(t *testing.T) {
	fastIntervals(t, 40*time.Millisecond, time.Hour, time.Hour)
	repo := newWriterRepo()
	repo.refreshPresent = func(records []ArtifactRecord) int { return len(records) - 1 }
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, "write", 1)
	time.Sleep(10 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	waitForCalls(t, repo, "refresh", 1)
	time.Sleep(20 * time.Millisecond)
	if writes := repo.snapshot("write"); len(writes) != 1 {
		t.Fatalf("writes after the refresh = %+v, want none of the sequence the refresh applied", writes)
	}
	w.mu.Lock()
	kept := w.memo["node-1"] != nil
	w.mu.Unlock()
	if !kept {
		t.Fatal("the mismatch dropped the node's memo, so its other copies stop being refreshed")
	}
	w.submit("node-1", inventoryJobAt(3, "a", "b"))
	writes := waitForCalls(t, repo, "write", 2)
	if got := writes[1]; len(got.hashes) != 2 || got.seq != 3 {
		t.Fatalf("write after a refresh mismatch = %+v, want a full write of both artifacts", got)
	}
}

// holdBothWriters occupies the write workers with two other nodes and returns the gate that frees them.
func holdBothWriters(t *testing.T, w *inventoryWriter, repo *writerRepo) chan struct{} {
	t.Helper()
	before := len(repo.snapshot("write"))
	gate := make(chan struct{})
	repo.mu.Lock()
	repo.gate = gate
	repo.mu.Unlock()
	w.submit("other-1", inventoryJobAt(1, "a"))
	w.submit("other-2", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, "write", before+2)
	return gate
}

// refreshHeld takes node-1 into a presence refresh that lasts until the returned function is called.
func refreshHeld(t *testing.T, w *inventoryWriter, repo *writerRepo, kind string) (finish func()) {
	t.Helper()
	gate, done := make(chan struct{}), make(chan struct{})
	repo.mu.Lock()
	repo.refreshGate = gate
	repo.mu.Unlock()
	go func() { w.refreshBatch([]string{"node-1"}); close(done) }()
	waitForCalls(t, repo, kind, 1)
	return func() { close(gate); <-done }
}

// A change that waits for a write worker is not written while the refresh lane holds its node: a refresh
// overtaken by a newer write is refused, and the node would be written in full again.
func TestInventoryWriterDoesNotWriteAQueuedNodeUnderRefresh(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)
	grown := func(seq int64) inventoryJob {
		job := inventoryJobAt(seq, "a", "b")
		job.records[1].SizeBytes = seq
		return job
	}
	w.submit("node-1", grown(1))
	waitForCalls(t, repo, "write", 1)
	time.Sleep(20 * time.Millisecond)

	writers := holdBothWriters(t, w, repo)
	w.submit("node-1", grown(2))
	finish := refreshHeld(t, w, repo, "refresh")
	close(writers)
	time.Sleep(50 * time.Millisecond)
	finish()
	waitForCalls(t, repo, "write", 4)
	time.Sleep(20 * time.Millisecond)
	w.submit("node-1", grown(3))
	for i, c := range waitForCalls(t, repo, "write", 5)[3:] {
		if c.nodeID != "node-1" || len(c.hashes) != 1 {
			t.Errorf("write %d after the refresh = %+v, want only the changed artifact", i+1, c)
		}
	}
	if repo.maxPerNode != 1 {
		t.Errorf("%d database calls ran at once for one node", repo.maxPerNode)
	}
}

// The end of a warm-up does not let a second worker write a node whose first full write still runs.
func TestInventoryWriterWritesAWarmedNodeOnce(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)
	writers := holdBothWriters(t, w, repo)
	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	finish := refreshHeld(t, w, repo, "warm")
	first := make(chan struct{})
	repo.mu.Lock()
	repo.gate = first
	repo.mu.Unlock()
	close(writers)
	time.Sleep(50 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	finish()
	time.Sleep(50 * time.Millisecond)
	close(first)
	time.Sleep(50 * time.Millisecond)
	if writes := repo.snapshot("write"); len(writes) != 3 || repo.maxPerNode != 1 {
		t.Fatalf("writes = %+v with %d at once for one node, want one of node-1", writes, repo.maxPerNode)
	}
}

// An unchanged snapshot that waits for its missing-artifact retry cannot be written once a refresh applied
// its sequence; the next report retries, and the node keeps its memo.
func TestInventoryWriterRetriesWithTheNextReportAfterARefresh(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, 0)
	repo := newWriterRepo()
	repo.missing["b"] = true
	w := newTestWriter(t, repo)
	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, "write", 1)
	time.Sleep(20 * time.Millisecond)
	writers := holdBothWriters(t, w, repo)
	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	finish := refreshHeld(t, w, repo, "refresh")
	finish()
	close(writers)
	time.Sleep(50 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(3, "a", "b"))
	writes := waitForCalls(t, repo, "write", 4)
	if got := writes[3]; got.seq != 3 || len(got.hashes) != 1 || got.hashes[0] != "b" {
		t.Fatalf("write after the refresh = %+v, want a retry of the missing artifact alone", got)
	}
}

// An artifact the database could not place is left out of presence refreshes and retried on its own once the
// retry interval passes, so a parent row created after the file landed is picked up.
func TestInventoryWriterRetriesUnplacedArtifacts(t *testing.T) {
	fastIntervals(t, 40*time.Millisecond, time.Hour, 150*time.Millisecond)
	repo := newWriterRepo()
	repo.missing["b"] = true
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, "write", 1)
	time.Sleep(10 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	refreshes := waitForCalls(t, repo, "refresh", 1)
	if got := refreshes[0].hashes; len(got) != 1 || got[0] != "a" {
		t.Fatalf("refresh covered %v, want only the placed artifact a", got)
	}

	repo.mu.Lock()
	delete(repo.missing, "b")
	repo.mu.Unlock()
	time.Sleep(missingRetryInterval)
	w.submit("node-1", inventoryJobAt(3, "a", "b"))
	writes := waitForCalls(t, repo, "write", 2)
	if got := writes[1]; len(got.hashes) != 1 || got.hashes[0] != "b" {
		t.Fatalf("retry wrote %+v, want only the unplaced artifact b", got)
	}
	time.Sleep(10 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(4, "a", "b"))
	deadline := time.Now().Add(2 * time.Second)
	for {
		refreshes = repo.snapshot("refresh")
		if last := refreshes[len(refreshes)-1]; len(last.hashes) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("refreshes after the retry placed b: %+v, want both artifacts", refreshes)
		}
		w.submit("node-1", inventoryJobAt(5, "a", "b"))
		time.Sleep(10 * time.Millisecond)
	}
}

// forget during an in-flight write wins: the write's memo is discarded and the node's next snapshot is written
// in full even though it matches what the held write wrote.
func TestInventoryWriterForgetWinsOverAnInFlightWrite(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	repo.gate = make(chan struct{})
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a", "b"))
	waitForCalls(t, repo, "write", 1)
	w.forget("node-1")
	close(repo.gate)
	time.Sleep(20 * time.Millisecond)

	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	writes := waitForCalls(t, repo, "write", 2)
	if got := writes[1]; len(got.hashes) != 2 {
		t.Fatalf("write after forget = %+v, want a full write of both artifacts", got)
	}
}

// A failed write keeps the node's previous memo, so its copies stay refreshed while the next report retries the
// change.
func TestInventoryWriterKeepsRefreshingAfterAFailedWrite(t *testing.T) {
	fastIntervals(t, 40*time.Millisecond, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, "write", 1)
	repo.mu.Lock()
	repo.failWrites = 1
	repo.mu.Unlock()
	w.submit("node-1", inventoryJobAt(2, "a", "b"))
	waitForCalls(t, repo, "write", 2)
	time.Sleep(10 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(3, "a", "b"))

	writes := waitForCalls(t, repo, "write", 3)
	if got := writes[2]; got.seq != 3 || len(got.hashes) != 1 || got.hashes[0] != "b" {
		t.Fatalf("retry after a failed write = %+v, want seq 3 writing only b", got)
	}
	time.Sleep(10 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(4, "a", "b"))
	waitForCalls(t, repo, "refresh", 1)
}

// A node that stops reporting is not refreshed: its copies age out through the stale sweep.
func TestInventoryWriterStopsRefreshingANodeThatStoppedReporting(t *testing.T) {
	fastIntervals(t, 30*time.Millisecond, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)

	w.submit("node-1", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, "write", 1)
	time.Sleep(10 * time.Millisecond)
	w.submit("node-1", inventoryJobAt(2, "a"))
	waitForCalls(t, repo, "refresh", 1)
	time.Sleep(200 * time.Millisecond)
	if got := len(repo.snapshot("refresh")); got != 1 {
		t.Fatalf("%d refreshes for a node that reported once after its write, want 1", got)
	}
}

// Access statistics are raised only when the snapshot's statistics changed since they were last raised.
func TestInventoryWriterRaisesStatsOnlyWhenTheyChange(t *testing.T) {
	fastIntervals(t, 30*time.Millisecond, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)

	job := func(seq, access int64) inventoryJob {
		j := inventoryJobAt(seq, "a")
		j.records[0].AccessCount = access
		return j
	}
	w.submit("node-1", job(1, 5))
	waitForCalls(t, repo, "write", 1)
	for seq := int64(2); seq <= 6; seq++ {
		w.submit("node-1", job(seq, 5))
		time.Sleep(20 * time.Millisecond)
	}
	waitForCalls(t, repo, "refresh", 2)
	if got := len(repo.snapshot("stats")); got != 0 {
		t.Fatalf("%d stats writes for unchanged statistics, want 0", got)
	}
	w.submit("node-1", job(7, 9))
	waitForCalls(t, repo, "stats", 1)
}

// The placement fingerprint ignores per-report noise (sequence, access statistics, capture time) but covers
// placement fields.
func TestRecordPrintsCoverPlacementFieldsOnly(t *testing.T) {
	base := []ArtifactRecord{{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1}, {ArtifactHash: "b", FilePath: "/b", SizeBytes: 2}}
	noisy := []ArtifactRecord{
		{ArtifactHash: "b", FilePath: "/b", SizeBytes: 2, ReportSeq: 9, AccessCount: 4, ReportedAtMs: 99},
		{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1, LastAccessed: 5},
	}
	if !samePrints(recordPrints(base), recordPrints(noisy)) {
		t.Fatal("prints changed with report order, sequence or access statistics")
	}
	for name, changed := range map[string][]ArtifactRecord{
		"size":     {{ArtifactHash: "a", FilePath: "/a", SizeBytes: 3}, base[1]},
		"complete": {{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1, IsComplete: true}, base[1]},
		"dtsh":     {{ArtifactHash: "a", FilePath: "/a", SizeBytes: 1, HasDtsh: true}, base[1]},
		"path":     {{ArtifactHash: "a", FilePath: "/a2", SizeBytes: 1}, base[1]},
		"removed":  base[:1],
	} {
		if samePrints(recordPrints(base), recordPrints(changed)) {
			t.Errorf("prints unchanged when %s changed", name)
		}
	}
}

// A node whose first write is still waiting is warmed only while it keeps reporting; once it stops, its copies
// age out instead of being kept live by the replica.
func TestInventoryWriterStopsWarmingANodeThatStoppedReporting(t *testing.T) {
	fastIntervals(t, 30*time.Millisecond, time.Hour, time.Hour)
	repo := newWriterRepo()
	repo.gate = make(chan struct{})
	w := newTestWriter(t, repo)
	defer close(repo.gate)

	// node-0 holds the only write worker slots busy so node-1's first write waits.
	w.submit("node-0", inventoryJobAt(1, "a"))
	w.submit("node-x", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, "write", inventoryWriteWorkers)
	w.submit("node-1", inventoryJobAt(1, "a"))
	waitForCalls(t, repo, "warm", 1)
	time.Sleep(200 * time.Millisecond)
	var node1 int
	for _, c := range repo.snapshot("warm") {
		if c.nodeID == "node-1" {
			node1++
		}
	}
	if node1 != 1 {
		t.Fatalf("node-1 reported once and was warmed %d times, want 1", node1)
	}
}
