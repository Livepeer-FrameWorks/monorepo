package state

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sort"
	"sync"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Durable node inventory persistence.
//
// Every node reports its whole inventory every few seconds, but the durable placement table only
// has to follow changes. The writer therefore keeps, per node, the latest accepted snapshot and
// never more than one in-flight write: a report that arrives while that node's write runs replaces
// the pending snapshot instead of queueing behind it, and a fixed worker count bounds how many
// database connections inventory persistence can hold at once, whatever the node count.
//
// A snapshot whose durable content matches the last full write skips SQL entirely, refreshes
// presence with one statement once presenceRefreshInterval has passed, and is written in full
// again once fullRefreshInterval has passed. presenceRefreshInterval stays well inside the 90 s
// origin-liveness window that relay and federation read from last_seen_at, and inside the 10 min
// stale-copy sweep.
const (
	inventoryWriteWorkers   = 3
	inventoryWriteTimeout   = 45 * time.Second
	presenceRefreshInterval = 30 * time.Second
	fullRefreshInterval     = 5 * time.Minute
)

// NodeInventoryWrite reports what one durable inventory write did.
type NodeInventoryWrite struct {
	// Present counts the snapshot's copies present in the placement table after the write.
	Present int
	// Stale is true when a newer (fence, seq) report had already been applied durably.
	Stale bool
}

// Inventory write outcomes passed to the metrics hook.
const (
	InventoryWriteFull       = "full"
	InventoryWriteRefresh    = "refresh"
	InventoryWriteUnchanged  = "unchanged"
	InventoryWriteStale      = "stale"
	InventoryWriteFailed     = "failed"
	InventoryWriteCoalesced  = "coalesced"
	InventoryRefreshMismatch = "refresh_mismatch"
)

var (
	inventoryWriteObserve func(outcome string, seconds float64)
	inventoryQueueObserve func(pendingNodes int)
)

// SetInventoryWriterMetricsHooks registers callbacks for durable inventory writes: one per write
// outcome with its duration, and the number of nodes waiting for a write after each change.
func SetInventoryWriterMetricsHooks(onWrite func(outcome string, seconds float64), onQueue func(pendingNodes int)) {
	inventoryWriteObserve = onWrite
	inventoryQueueObserve = onQueue
}

type inventoryJob struct {
	records []ArtifactRecord
	fence   int64
	// artifacts is the reported snapshot, checked for a pending incremental .dtsh sync after a full write.
	artifacts []*ipcpb.StoredArtifact
}

type inventoryMemo struct {
	fence    int64
	digest   [sha256.Size]byte
	present  int
	lastFull time.Time
	lastSeen time.Time
}

type inventoryWriter struct {
	repo       func() ArtifactRepository
	onDtsh     func(nodeID string, artifacts []*ipcpb.StoredArtifact)
	now        func() time.Time
	mu         sync.Mutex
	cond       *sync.Cond
	pending    map[string]inventoryJob
	queued     map[string]bool
	processing map[string]bool
	queue      []string
	memo       map[string]inventoryMemo
	started    bool
	stopped    bool
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

func newInventoryWriter(repo func() ArtifactRepository, onDtsh func(string, []*ipcpb.StoredArtifact)) *inventoryWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &inventoryWriter{
		repo:       repo,
		onDtsh:     onDtsh,
		now:        time.Now,
		pending:    make(map[string]inventoryJob),
		queued:     make(map[string]bool),
		processing: make(map[string]bool),
		memo:       make(map[string]inventoryMemo),
		ctx:        ctx,
		cancel:     cancel,
	}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// submit makes job the node's next durable write, replacing a snapshot still waiting.
func (w *inventoryWriter) submit(nodeID string, job inventoryJob) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if !w.started {
		w.started = true
		for i := 0; i < inventoryWriteWorkers; i++ {
			w.wg.Add(1)
			go w.run()
		}
	}
	if _, waiting := w.pending[nodeID]; waiting {
		observeInventoryWrite(InventoryWriteCoalesced, 0)
	}
	w.pending[nodeID] = job
	// A node being written is re-queued when its write finishes, so it never runs twice at once.
	if !w.queued[nodeID] && !w.processing[nodeID] {
		w.queued[nodeID] = true
		w.queue = append(w.queue, nodeID)
		w.cond.Signal()
	}
	observeInventoryQueue(len(w.pending))
}

// forget drops the node's write memo so its next snapshot is written in full.
func (w *inventoryWriter) forget(nodeID string) {
	w.mu.Lock()
	delete(w.memo, nodeID)
	w.mu.Unlock()
}

func (w *inventoryWriter) stop() {
	w.mu.Lock()
	w.stopped = true
	w.cond.Broadcast()
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
}

func (w *inventoryWriter) run() {
	defer w.wg.Done()
	for {
		w.mu.Lock()
		for len(w.queue) == 0 && !w.stopped {
			w.cond.Wait()
		}
		if w.stopped {
			w.mu.Unlock()
			return
		}
		nodeID := w.queue[0]
		w.queue = w.queue[1:]
		delete(w.queued, nodeID)
		job, ok := w.pending[nodeID]
		delete(w.pending, nodeID)
		w.processing[nodeID] = true
		memo, hasMemo := w.memo[nodeID]
		observeInventoryQueue(len(w.pending))
		w.mu.Unlock()

		var next inventoryMemo
		var keep bool
		if ok {
			next, keep = w.write(nodeID, job, memo, hasMemo)
		}

		w.mu.Lock()
		delete(w.processing, nodeID)
		if keep {
			w.memo[nodeID] = next
		} else {
			delete(w.memo, nodeID)
		}
		if _, waiting := w.pending[nodeID]; waiting && !w.queued[nodeID] && !w.stopped {
			w.queued[nodeID] = true
			w.queue = append(w.queue, nodeID)
			w.cond.Signal()
		}
		w.mu.Unlock()
	}
}

// write persists one snapshot and returns the memo to keep for the node. A failed or superseded
// write keeps no memo, so the node's next snapshot is written in full; nothing retries in place.
func (w *inventoryWriter) write(nodeID string, job inventoryJob, memo inventoryMemo, hasMemo bool) (inventoryMemo, bool) {
	repo := w.repo()
	if repo == nil || len(job.records) == 0 {
		return inventoryMemo{}, false
	}
	now := w.now()
	digest := inventoryDigest(job.fence, job.records)
	unchanged := hasMemo && memo.fence == job.fence && memo.digest == digest
	if unchanged && now.Sub(memo.lastFull) < fullRefreshInterval {
		if now.Sub(memo.lastSeen) < presenceRefreshInterval {
			observeInventoryWrite(InventoryWriteUnchanged, 0)
			return memo, true
		}
		ctx, cancel := context.WithTimeout(w.ctx, inventoryWriteTimeout)
		result, err := repo.RefreshNodeArtifactPresence(ctx, nodeID, job.records)
		cancel()
		elapsed := w.now().Sub(now).Seconds()
		switch {
		case err != nil:
			observeInventoryWrite(InventoryWriteFailed, elapsed)
			logInventoryWriteFailure(nodeID, err)
			return inventoryMemo{}, false
		case result.Stale:
			observeInventoryWrite(InventoryWriteStale, elapsed)
			return inventoryMemo{}, false
		case result.Present == memo.present:
			observeInventoryWrite(InventoryWriteRefresh, elapsed)
			memo.lastSeen = now
			return memo, true
		}
		// A copy was deleted, orphaned or restored by another writer since the last full write.
		observeInventoryWrite(InventoryRefreshMismatch, elapsed)
	}

	ctx, cancel := context.WithTimeout(w.ctx, inventoryWriteTimeout)
	result, err := repo.WriteNodeInventory(ctx, nodeID, job.records)
	cancel()
	elapsed := w.now().Sub(now).Seconds()
	if err != nil {
		observeInventoryWrite(InventoryWriteFailed, elapsed)
		logInventoryWriteFailure(nodeID, err)
		return inventoryMemo{}, false
	}
	if result.Stale {
		observeInventoryWrite(InventoryWriteStale, elapsed)
		return inventoryMemo{}, false
	}
	observeInventoryWrite(InventoryWriteFull, elapsed)
	if w.onDtsh != nil {
		w.onDtsh(nodeID, job.artifacts)
	}
	return inventoryMemo{fence: job.fence, digest: digest, present: result.Present, lastFull: now, lastSeen: now}, true
}

// inventoryDigest covers the fields that decide durable placement and .dtsh follow-up. Access
// statistics, capture times and sequence numbers change on every report and are excluded.
func inventoryDigest(fence int64, records []ArtifactRecord) [sha256.Size]byte {
	sorted := append([]ArtifactRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].ArtifactHash != sorted[j].ArtifactHash {
			return sorted[i].ArtifactHash < sorted[j].ArtifactHash
		}
		return sorted[i].FilePath < sorted[j].FilePath
	})
	h := sha256.New()
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(fence))
	h.Write(buf[:])
	for _, r := range sorted {
		for _, s := range []string{r.ArtifactHash, r.FilePath, r.StreamName, r.Role, r.ArtifactType} {
			binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
			h.Write(buf[:])
			h.Write([]byte(s))
		}
		binary.BigEndian.PutUint64(buf[:], uint64(r.SizeBytes))
		h.Write(buf[:])
		var flags byte
		if r.IsComplete {
			flags |= 1
		}
		if r.HasDtsh {
			flags |= 2
		}
		h.Write([]byte{flags})
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

func observeInventoryWrite(outcome string, seconds float64) {
	if inventoryWriteObserve != nil {
		inventoryWriteObserve(outcome, seconds)
	}
}

func observeInventoryQueue(pending int) {
	if inventoryQueueObserve != nil {
		inventoryQueueObserve(pending)
	}
}

func logInventoryWriteFailure(nodeID string, err error) {
	if stateLogger != nil {
		stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to persist node artifact inventory; the next report writes it in full")
	}
}
