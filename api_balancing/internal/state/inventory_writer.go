package state

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"hash/fnv"
	"sort"
	"sync"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Durable node inventory persistence.
//
// Every node reports its whole inventory every few seconds, but the durable placement table only
// has to follow changes. The writer keeps, per node, a memo of what it last made durable: a
// placement fingerprint per artifact, the artifacts the database could not place (no artifact row
// yet, or a newer node-clock deletion), and when the node's copies were last refreshed.
//
// Two lanes share a per-node single-flight guard, so a node never has two writes in flight:
//
//   - The write lane writes what changed. A snapshot whose fingerprints match the memo costs no
//     SQL. Otherwise only the added or changed artifacts are written, so a new clip on a node with
//     a thousand VODs writes one row. A snapshot is written in full on the node's first report,
//     after a connection-fence change, and once per jittered fullRefreshInterval as a re-verify.
//     Artifacts the database could not place are retried every missingRetryInterval. A report that
//     arrives while the node is queued or written replaces the waiting snapshot.
//   - The refresh lane keeps the copies of a still-reporting node live: once per jittered
//     presenceRefreshInterval it refreshes last_seen_at for the placed artifacts of the node's
//     latest snapshot. The due nodes are refreshed in batches of up to presenceBatchNodes nodes and
//     presenceBatchCopies copies, each in one short transaction; the repository then runs the
//     stale-copy sweep of the refreshed nodes. It never waits behind full writes. A node is current
//     only when the refresh found every copy the memo expects; a refresh that finds fewer (one was
//     deleted or orphaned elsewhere) has the node's next report written in full.
//   - Until a node has a memo for its current connection fence (its first report on this replica,
//     after a failover or a reconnect), the refresh lane warms its existing copies instead: the
//     same presence refresh, in the same batches, without advancing the report watermark or
//     sweeping, so a backlog of first full writes never lets copies that were live on the previous
//     replica age out.
//
// While the refresh worker can serve every node within an interval, a node's copies age at most
// presenceRefreshInterval plus its own write's deadline, 60 s, inside the 90 s origin-liveness window
// that relay and federation read from last_seen_at and the 10 min stale-copy sweep. Beyond that, they
// age by the worker's pass over all nodes: its time per batch times the number of batches, plus each
// refreshed node's .dtsh check. The worker counts match the inventory database pool, so inventory work
// holds at most that many connections.
const (
	inventoryWriteWorkers   = 2
	inventoryRefreshWorkers = 1
	presenceBatchNodes      = 25
	presenceBatchCopies     = 2500
)

const (
	// InventoryWriteTimeout bounds one node's durable inventory write.
	InventoryWriteTimeout = 30 * time.Second
	// InventoryRefreshTimeout bounds one presence refresh batch, including the retries of its parts
	// that ran into the repository's statement timeout and the stale-copy sweep after them.
	InventoryRefreshTimeout = 30 * time.Second
)

var (
	presenceRefreshInterval = 30 * time.Second
	fullRefreshInterval     = 30 * time.Minute
	missingRetryInterval    = time.Minute
)

// NodeInventoryWrite reports what one durable inventory write did.
type NodeInventoryWrite struct {
	// Present counts the written or refreshed copies present in the placement table afterwards.
	Present int
	// Missing lists written artifacts the database could not place: no artifact row, or a newer
	// node-clock deletion.
	Missing []string
	// Stale is true when a newer (fence, seq) report had already been applied durably.
	Stale bool
}

// NodePresenceRefresh is one node's part of a batched presence refresh.
type NodePresenceRefresh struct {
	NodeID    string
	Artifacts []ArtifactRecord
	// Warm refreshes the node's existing copies without advancing its report watermark or sweeping
	// its stale copies, for a node whose first write on this replica has not run yet.
	Warm bool
}

// NodePresenceResult is what a batched presence refresh did for one node. Present counts the
// node's refreshed copies; Stale is never set for a warm refresh.
type NodePresenceResult struct {
	NodeInventoryWrite
	Err error
	// DecidedAt is when the transaction that decided this node's outcome ended. The repository's work
	// for the rest of the batch (other parts, the stale-copy sweep) runs after it and is not part of
	// this node's refresh.
	DecidedAt time.Time
}

// Snapshot outcomes and write kinds and results passed to the metrics hooks.
const (
	InventorySnapshotUnchanged = "unchanged"
	InventorySnapshotCoalesced = "coalesced"
	InventorySnapshotQueued    = "queued"

	InventoryWriteFull    = "full"
	InventoryWriteDiff    = "diff"
	InventoryWriteRefresh = "refresh"
	InventoryWriteWarm    = "warm"

	InventoryResultOK       = "ok"
	InventoryResultStale    = "stale"
	InventoryResultFailed   = "failed"
	InventoryResultMismatch = "mismatch"
)

// InventoryWriterMetrics receives durable inventory metrics; nil fields are skipped.
type InventoryWriterMetrics struct {
	// Snapshot is called once per accepted snapshot with its outcome.
	Snapshot func(outcome string)
	// Write is called once per database write with its kind, result and duration.
	Write func(kind, result string, seconds float64)
	// Pending reports how many nodes have a snapshot waiting for the write lane.
	Pending func(nodes int)
	// OldestPresence reports the age of the oldest presence refresh among still-reporting nodes.
	OldestPresence func(seconds float64)
}

var inventoryMetrics InventoryWriterMetrics

// SetInventoryWriterMetrics registers the durable inventory metrics callbacks.
func SetInventoryWriterMetrics(m InventoryWriterMetrics) {
	inventoryMetrics = m
}

type recordPrint [sha256.Size]byte

type inventoryJob struct {
	records []ArtifactRecord
	fence   int64
	// artifacts is the reported snapshot, checked for a pending incremental .dtsh sync.
	artifacts  []*ipcpb.StoredArtifact
	prints     map[string]recordPrint
	receivedAt time.Time
}

type inventoryMemo struct {
	fence int64
	// prints holds the placement fingerprint of every artifact in the last written snapshot.
	prints map[string]recordPrint
	// missing holds the artifacts of prints the database could not place.
	missing          map[string]bool
	stats            [sha256.Size]byte
	lastSeen         time.Time
	lastAttempt      time.Time
	lastMissingRetry time.Time
	verifyAt         time.Time
	// lastReportAt is when the node's newest snapshot arrived; a node that stopped reporting is
	// not refreshed.
	lastReportAt time.Time
	// latest is the newest accepted snapshot whose placement matches prints.
	latest inventoryJob
}

// inventoryWarm tracks a node whose snapshot has no memo for its connection fence yet.
type inventoryWarm struct {
	latest      inventoryJob
	lastSeen    time.Time
	lastAttempt time.Time
}

func (m *inventoryMemo) clone() *inventoryMemo {
	c := *m
	return &c
}

type inventoryWriter struct {
	repo       func() ArtifactRepository
	onDtsh     func(ctx context.Context, nodeID string, artifacts []*ipcpb.StoredArtifact)
	now        func() time.Time
	mu         sync.Mutex
	cond       *sync.Cond
	pending    map[string]inventoryJob
	queued     map[string]bool
	processing map[string]bool
	queue      []string
	memo       map[string]*inventoryMemo
	warm       map[string]*inventoryWarm
	// gen counts forget calls per node; a write or refresh stores its result only when the node's
	// generation is unchanged since it started.
	gen map[string]uint64
	// diag holds each node's last write outcome, failures by kind and commit replays for diagnostics.
	diag    map[string]*nodeInventoryDiag
	started bool
	stopped bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// newerThan reports whether j may be written after other's sequence was applied. Reports without an
// order are always written.
func (j inventoryJob) newerThan(other inventoryJob) bool {
	if j.fence != other.fence || len(j.records) == 0 || len(other.records) == 0 {
		return true
	}
	return j.records[0].ReportSeq == 0 || j.records[0].ReportSeq > other.records[0].ReportSeq
}

func newInventoryWriter(repo func() ArtifactRepository, onDtsh func(context.Context, string, []*ipcpb.StoredArtifact)) *inventoryWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &inventoryWriter{
		repo:       repo,
		onDtsh:     onDtsh,
		now:        time.Now,
		pending:    make(map[string]inventoryJob),
		queued:     make(map[string]bool),
		processing: make(map[string]bool),
		memo:       make(map[string]*inventoryMemo),
		warm:       make(map[string]*inventoryWarm),
		gen:        make(map[string]uint64),
		diag:       make(map[string]*nodeInventoryDiag),
		ctx:        ctx,
		cancel:     cancel,
	}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// submit takes one accepted snapshot for the node.
func (w *inventoryWriter) submit(nodeID string, job inventoryJob) {
	job.prints = recordPrints(job.records)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	now := w.now()
	job.receivedAt = now
	if !w.started {
		w.started = true
		for i := 0; i < inventoryWriteWorkers; i++ {
			w.wg.Add(1)
			go w.runWrites()
		}
		for i := 0; i < inventoryRefreshWorkers; i++ {
			w.wg.Add(1)
			go w.runRefreshes()
		}
	}
	_, waiting := w.pending[nodeID]
	if m := w.memo[nodeID]; m == nil || m.fence != job.fence {
		if wm := w.warm[nodeID]; wm != nil {
			wm.latest = job
		} else {
			w.warm[nodeID] = &inventoryWarm{latest: job}
		}
	}
	if m := w.memo[nodeID]; m != nil {
		m.lastReportAt = now
		if m.fence == job.fence && samePrints(m.prints, job.prints) {
			// The refresh lane keeps this snapshot's copies live while any write waits.
			m.latest = job
		}
		if !waiting && !w.processing[nodeID] && !w.needsWriteLocked(m, job, now) {
			observeInventorySnapshot(InventorySnapshotUnchanged)
			return
		}
	}
	if waiting {
		observeInventorySnapshot(InventorySnapshotCoalesced)
	} else {
		observeInventorySnapshot(InventorySnapshotQueued)
	}
	w.pending[nodeID] = job
	// A node being written is re-queued when its write finishes, so it never runs twice at once.
	if !w.queued[nodeID] && !w.processing[nodeID] {
		w.queued[nodeID] = true
		w.queue = append(w.queue, nodeID)
		w.cond.Signal()
	}
	observeInventoryPending(len(w.pending))
}

func (w *inventoryWriter) needsWriteLocked(m *inventoryMemo, job inventoryJob, now time.Time) bool {
	if m.fence != job.fence || !now.Before(m.verifyAt) || !samePrints(m.prints, job.prints) {
		return true
	}
	return len(m.missing) > 0 && !now.Before(m.lastMissingRetry.Add(missingRetryInterval))
}

// forget drops the node's memo, also against a write or refresh in flight, so its next snapshot is
// written in full.
func (w *inventoryWriter) forget(nodeID string) {
	w.mu.Lock()
	w.gen[nodeID]++
	delete(w.memo, nodeID)
	delete(w.warm, nodeID)
	delete(w.diag, nodeID)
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

func (w *inventoryWriter) runWrites() {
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
		if w.processing[nodeID] {
			// The refresh lane took the queued node; its end queues the waiting snapshot again.
			w.mu.Unlock()
			continue
		}
		job, ok := w.pending[nodeID]
		delete(w.pending, nodeID)
		w.processing[nodeID] = true
		gen := w.gen[nodeID]
		var memo *inventoryMemo
		if m := w.memo[nodeID]; m != nil {
			memo = m.clone()
		}
		observeInventoryPending(len(w.pending))
		w.mu.Unlock()

		next, keep := memo, memo != nil
		if ok {
			next, keep = w.write(nodeID, gen, job, memo)
		}

		w.mu.Lock()
		delete(w.processing, nodeID)
		if w.gen[nodeID] == gen {
			if keep {
				// Reports accepted during the write moved the current memo on; keep the newest.
				if cur := w.memo[nodeID]; cur != nil {
					if cur.lastReportAt.After(next.lastReportAt) {
						next.lastReportAt = cur.lastReportAt
					}
					if cur.latest.receivedAt.After(next.latest.receivedAt) && cur.latest.fence == next.fence && samePrints(next.prints, cur.latest.prints) {
						next.latest = cur.latest
					}
				}
				w.memo[nodeID] = next
				if wm := w.warm[nodeID]; wm != nil && wm.latest.fence == next.fence {
					delete(w.warm, nodeID)
				}
			} else {
				delete(w.memo, nodeID)
			}
		}
		if _, waiting := w.pending[nodeID]; waiting && !w.queued[nodeID] && !w.stopped {
			w.queued[nodeID] = true
			w.queue = append(w.queue, nodeID)
			w.cond.Signal()
		}
		w.mu.Unlock()
	}
}

// write persists the part of a snapshot the memo does not already reflect and returns the memo to
// keep. A failed write keeps the previous memo, so the node's copies stay refreshed while the next
// report retries the write; a superseded write keeps none.
func (w *inventoryWriter) write(nodeID string, gen uint64, job inventoryJob, m *inventoryMemo) (*inventoryMemo, bool) {
	repo := w.repo()
	if repo == nil || len(job.records) == 0 {
		return nil, false
	}
	now := w.now()
	full := m == nil || m.fence != job.fence || !now.Before(m.verifyAt)
	retryMissing := !full && len(m.missing) > 0 && !now.Before(m.lastMissingRetry.Add(missingRetryInterval))

	toWrite := job.records
	if !full {
		toWrite = nil
		for _, r := range job.records {
			old, known := m.prints[r.ArtifactHash]
			if !known || old != job.prints[r.ArtifactHash] || (retryMissing && m.missing[r.ArtifactHash]) {
				toWrite = append(toWrite, r)
			}
		}
	}
	if len(toWrite) == 0 {
		// Only artifacts left the snapshot: a report asserts presence, so their copies age out
		// through the stale sweep and nothing is written.
		next := m.clone()
		next.prints = job.prints
		next.missing = keepMissing(m.missing, job.prints, nil, nil)
		next.latest = job
		return next, true
	}

	kind := InventoryWriteDiff
	if full {
		kind = InventoryWriteFull
	}
	ctx, cancel := context.WithTimeout(w.ctx, InventoryWriteTimeout)
	result, err := repo.WriteNodeInventory(ctx, nodeID, toWrite)
	cancel()
	elapsed := w.now().Sub(now).Seconds()
	switch {
	case err != nil:
		observeInventoryWrite(kind, InventoryResultFailed, elapsed)
		w.recordOutcome(nodeID, gen, kind, InventoryResultFailed, err)
		logInventoryWriteFailure(nodeID, err)
		if m == nil || m.fence != job.fence {
			return nil, false
		}
		next := m.clone()
		next.latest = job
		return next, true
	case result.Stale:
		observeInventoryWrite(kind, InventoryResultStale, elapsed)
		w.recordOutcome(nodeID, gen, kind, InventoryResultStale, nil)
		return nil, false
	}
	observeInventoryWrite(kind, InventoryResultOK, elapsed)
	w.recordOutcome(nodeID, gen, kind, InventoryResultOK, nil)

	next := &inventoryMemo{fence: job.fence, prints: job.prints, latest: job, lastReportAt: job.receivedAt}
	if m != nil && m.lastReportAt.After(next.lastReportAt) {
		next.lastReportAt = m.lastReportAt
	}
	if full {
		next.missing = keepMissing(nil, job.prints, nil, result.Missing)
		next.lastSeen = now
		next.lastMissingRetry = now
		next.verifyAt = now.Add(jittered(nodeID, fullRefreshInterval, 0.75, 0.5))
		next.stats = statsDigest(job.records)
	} else {
		next.missing = keepMissing(m.missing, job.prints, toWrite, result.Missing)
		next.lastSeen = m.lastSeen
		next.lastAttempt = m.lastAttempt
		next.lastMissingRetry = m.lastMissingRetry
		if retryMissing {
			next.lastMissingRetry = now
		}
		next.verifyAt = m.verifyAt
		next.stats = m.stats
	}
	if w.onDtsh != nil {
		w.onDtsh(w.ctx, nodeID, job.artifacts)
	}
	return next, true
}

// keepMissing returns the artifacts of prints that are still unplaced: previously missing ones that
// were not written again, plus those this write could not place.
func keepMissing(previous map[string]bool, prints map[string]recordPrint, written []ArtifactRecord, missing []string) map[string]bool {
	rewritten := make(map[string]bool, len(written))
	for _, r := range written {
		rewritten[r.ArtifactHash] = true
	}
	out := make(map[string]bool)
	for hash := range previous {
		if _, still := prints[hash]; still && !rewritten[hash] {
			out[hash] = true
		}
	}
	for _, hash := range missing {
		out[hash] = true
	}
	return out
}

func (w *inventoryWriter) runRefreshes() {
	defer w.wg.Done()
	tick := presenceRefreshInterval / 20
	if tick < 5*time.Millisecond {
		tick = 5 * time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
		}
		for due := w.dueRefreshes(); len(due) > 0; {
			if w.ctx.Err() != nil {
				return
			}
			due = due[w.refreshBatch(due):]
		}
	}
}

// dueRefreshes returns the still-reporting nodes whose presence refresh is due, oldest first, and
// reports the oldest presence age.
func (w *inventoryWriter) dueRefreshes() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	type due struct {
		nodeID   string
		lastSeen time.Time
	}
	var candidates []due
	var oldest time.Duration
	for nodeID, m := range w.memo {
		if !m.lastReportAt.After(m.lastSeen) {
			continue // the node stopped reporting; its copies age out
		}
		if age := now.Sub(m.lastSeen); age > oldest {
			oldest = age
		}
		if !w.refreshableLocked(nodeID, m) || now.Before(m.lastSeen.Add(jittered(nodeID, presenceRefreshInterval, 0.8, 0.2))) ||
			now.Before(m.lastAttempt.Add(presenceRefreshInterval/5)) {
			continue
		}
		candidates = append(candidates, due{nodeID: nodeID, lastSeen: m.lastSeen})
	}
	for nodeID, wm := range w.warm {
		if !wm.latest.receivedAt.After(wm.lastSeen) {
			continue // the node stopped reporting; its copies age out
		}
		if !wm.lastSeen.IsZero() {
			if age := now.Sub(wm.lastSeen); age > oldest {
				oldest = age
			}
		}
		if w.processing[nodeID] || now.Before(wm.lastSeen.Add(jittered(nodeID, presenceRefreshInterval, 0.8, 0.2))) ||
			now.Before(wm.lastAttempt.Add(presenceRefreshInterval/5)) {
			continue
		}
		// A warm-up is due before any regular refresh: its copies have not been refreshed on this replica.
		candidates = append(candidates, due{nodeID: nodeID, lastSeen: wm.lastSeen})
	}
	if inventoryMetrics.OldestPresence != nil {
		inventoryMetrics.OldestPresence(oldest.Seconds())
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].lastSeen.Before(candidates[j].lastSeen) })
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.nodeID)
	}
	return out
}

// refreshableLocked reports whether the node's placed copies may be refreshed now. A write in flight
// refreshes or rewrites them itself; a waiting snapshot from the same connection does not stop the
// refresh, so a saturated write lane never lets copies age; a waiting snapshot from a new
// connection fence is written in full first.
func (w *inventoryWriter) refreshableLocked(nodeID string, m *inventoryMemo) bool {
	if w.processing[nodeID] {
		return false
	}
	if waiting, ok := w.pending[nodeID]; ok && waiting.fence != m.fence {
		return false
	}
	return true
}

// presenceEntry is one node of a presence refresh batch.
type presenceEntry struct {
	nodeID string
	gen    uint64
	// warm marks a node without a memo for its connection fence: its existing copies are warmed.
	warm   bool
	latest inventoryJob
	// records are the copies refreshed: the placed artifacts of the latest snapshot, or all of a
	// warm node's snapshot.
	records    []ArtifactRecord
	stats      [sha256.Size]byte
	raiseStats bool
	result     NodePresenceResult
}

// presenceEntryLocked returns the refresh the node is due for, or nil when it may not be refreshed now.
func (w *inventoryWriter) presenceEntryLocked(nodeID string) *presenceEntry {
	if w.processing[nodeID] {
		return nil
	}
	if wm := w.warm[nodeID]; wm != nil {
		if m := w.memo[nodeID]; m == nil || m.fence != wm.latest.fence {
			return &presenceEntry{nodeID: nodeID, gen: w.gen[nodeID], warm: true, latest: wm.latest, records: wm.latest.records}
		}
	}
	m := w.memo[nodeID]
	if m == nil || !w.refreshableLocked(nodeID, m) {
		return nil
	}
	e := &presenceEntry{nodeID: nodeID, gen: w.gen[nodeID], latest: m.latest}
	e.records = make([]ArtifactRecord, 0, len(m.latest.records))
	for _, r := range m.latest.records {
		if _, known := m.prints[r.ArtifactHash]; known && !m.missing[r.ArtifactHash] {
			e.records = append(e.records, r)
		}
	}
	e.stats = statsDigest(m.latest.records)
	e.raiseStats = e.stats != m.stats
	return e
}

// refreshBatch refreshes the first due nodes, up to presenceBatchNodes nodes and presenceBatchCopies
// copies (a larger node alone), and returns how many of the due nodes it went through.
func (w *inventoryWriter) refreshBatch(due []string) int {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return len(due)
	}
	now := w.now()
	var entries []*presenceEntry
	taken, copies := 0, 0
	for _, nodeID := range due {
		if e := w.presenceEntryLocked(nodeID); e != nil {
			if len(entries) == presenceBatchNodes || (len(entries) > 0 && copies+len(e.records) > presenceBatchCopies) {
				break
			}
			if e.warm {
				w.warm[nodeID].lastAttempt = now
			} else {
				w.memo[nodeID].lastAttempt = now
			}
			w.processing[nodeID] = true
			entries = append(entries, e)
			copies += len(e.records)
		}
		taken++
	}
	w.mu.Unlock()

	w.refreshPresence(entries, now)

	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range entries {
		w.applyPresenceLocked(e, now)
	}
	return taken
}

// refreshPresence sends the entries that have copies to the repository in one call, raises the access
// statistics of the refreshed nodes that reported new ones, and records each node's outcome.
func (w *inventoryWriter) refreshPresence(entries []*presenceEntry, started time.Time) {
	repo := w.repo()
	if repo == nil {
		return
	}
	var sent []*presenceEntry
	var requests []NodePresenceRefresh
	for _, e := range entries {
		if len(e.records) > 0 {
			sent = append(sent, e)
			requests = append(requests, NodePresenceRefresh{NodeID: e.nodeID, Artifacts: e.records, Warm: e.warm})
		}
	}
	if len(requests) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, InventoryRefreshTimeout)
	results := repo.RefreshNodesPresence(ctx, requests)
	var stats []ArtifactRecord
	for i, e := range sent {
		if i < len(results) {
			e.result = results[i]
		} else {
			e.result = NodePresenceResult{Err: context.Canceled}
		}
		if !e.warm && e.result.Err == nil && !e.result.Stale && e.raiseStats {
			stats = append(stats, e.records...)
		} else {
			e.raiseStats = false
		}
	}
	if len(stats) > 0 {
		if err := repo.RaiseArtifactReportStats(ctx, stats); err != nil {
			for _, e := range sent {
				e.raiseStats = false
			}
			if stateLogger != nil {
				stateLogger.WithError(err).Warn("Failed to raise reported artifact access statistics")
			}
		}
	}
	cancel()

	batchEnded := w.now()
	for _, e := range sent {
		// A node's refresh ends with the transaction that decided it; every part runs under ctx, so
		// that is within the batch deadline. The parts after it and the sweep are not its work.
		ended := batchEnded
		if !e.result.DecidedAt.IsZero() && e.result.DecidedAt.Before(batchEnded) {
			ended = e.result.DecidedAt
		}
		elapsed := ended.Sub(started).Seconds()
		kind, outcome := InventoryWriteRefresh, refreshResult(e.result.Err, e.result.NodeInventoryWrite, len(e.records))
		if e.warm {
			kind, outcome = InventoryWriteWarm, InventoryResultOK
			if e.result.Err != nil {
				outcome = InventoryResultFailed
			}
		}
		observeInventoryWrite(kind, outcome, elapsed)
		w.recordOutcome(e.nodeID, e.gen, kind, outcome, e.result.Err)
		if e.result.Err != nil {
			logInventoryWriteFailure(e.nodeID, e.result.Err)
			continue
		}
		if !e.warm && !e.result.Stale && w.onDtsh != nil {
			w.onDtsh(w.ctx, e.nodeID, e.latest.artifacts)
		}
	}
}

// applyPresenceLocked stores one node's refresh outcome. A refreshed node is current only when every
// copy its memo expects was refreshed.
func (w *inventoryWriter) applyPresenceLocked(e *presenceEntry, now time.Time) {
	delete(w.processing, e.nodeID)
	defer w.requeueLocked(e.nodeID)
	if w.gen[e.nodeID] != e.gen {
		return
	}
	if e.warm {
		if cur := w.warm[e.nodeID]; cur != nil && e.result.Err == nil {
			cur.lastSeen = now
		}
		return
	}
	cur := w.memo[e.nodeID]
	if cur == nil {
		return
	}
	if e.result.Err == nil && !e.result.Stale && len(e.records) > 0 {
		// The refresh applied its snapshot's sequence and a write needs a newer one, so what that
		// snapshot still had to write waits for the node's next report.
		if waiting, ok := w.pending[e.nodeID]; ok && !waiting.newerThan(e.latest) {
			delete(w.pending, e.nodeID)
			observeInventoryPending(len(w.pending))
		}
	}
	switch {
	case e.result.Err != nil:
		// Retried after the attempt back-off; the memo stays as it was.
	case e.result.Stale:
		delete(w.memo, e.nodeID)
	case e.result.Present != len(e.records):
		// A copy was deleted or orphaned since the memo was written: the next report is written in full.
		cur.verifyAt = now
	default:
		cur.lastSeen = now
		if e.raiseStats {
			cur.stats = e.stats
		}
	}
}

func (w *inventoryWriter) requeueLocked(nodeID string) {
	if _, waiting := w.pending[nodeID]; waiting && !w.queued[nodeID] && !w.processing[nodeID] && !w.stopped {
		w.queued[nodeID] = true
		w.queue = append(w.queue, nodeID)
		w.cond.Signal()
	}
}

func refreshResult(err error, result NodeInventoryWrite, expected int) string {
	switch {
	case err != nil:
		return InventoryResultFailed
	case result.Stale:
		return InventoryResultStale
	case result.Present != expected:
		return InventoryResultMismatch
	default:
		return InventoryResultOK
	}
}

// jittered spreads a per-node interval over [base*from, base*(from+span)) by a stable hash of the
// node ID, so nodes that connected together do not refresh or re-verify together.
func jittered(nodeID string, base time.Duration, from, span float64) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(nodeID))
	frac := float64(h.Sum32()) / float64(1<<32)
	return time.Duration(float64(base) * (from + span*frac))
}

// recordPrints fingerprints the fields that decide an artifact's durable placement and .dtsh
// follow-up. Access statistics, capture times and sequence numbers change on every report and
// are excluded.
func recordPrints(records []ArtifactRecord) map[string]recordPrint {
	out := make(map[string]recordPrint, len(records))
	var buf [8]byte
	for _, r := range records {
		h := sha256.New()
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
		var p recordPrint
		copy(p[:], h.Sum(nil))
		out[r.ArtifactHash] = p
	}
	return out
}

func samePrints(a, b map[string]recordPrint) bool {
	if len(a) != len(b) {
		return false
	}
	for hash, p := range a {
		if b[hash] != p {
			return false
		}
	}
	return true
}

// statsDigest covers the access statistics a snapshot reports.
func statsDigest(records []ArtifactRecord) [sha256.Size]byte {
	sorted := append([]ArtifactRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ArtifactHash < sorted[j].ArtifactHash })
	h := sha256.New()
	var buf [8]byte
	for _, r := range sorted {
		h.Write([]byte(r.ArtifactHash))
		binary.BigEndian.PutUint64(buf[:], uint64(r.AccessCount))
		h.Write(buf[:])
		binary.BigEndian.PutUint64(buf[:], uint64(r.LastAccessed))
		h.Write(buf[:])
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

func observeInventorySnapshot(outcome string) {
	if inventoryMetrics.Snapshot != nil {
		inventoryMetrics.Snapshot(outcome)
	}
}

func observeInventoryWrite(kind, result string, seconds float64) {
	if inventoryMetrics.Write != nil {
		inventoryMetrics.Write(kind, result, seconds)
	}
}

func observeInventoryPending(pending int) {
	if inventoryMetrics.Pending != nil {
		inventoryMetrics.Pending(pending)
	}
}

func logInventoryWriteFailure(nodeID string, err error) {
	if stateLogger != nil {
		stateLogger.WithError(err).WithField("node_id", nodeID).Warn("Failed to persist node artifact inventory; the next report retries it")
	}
}
