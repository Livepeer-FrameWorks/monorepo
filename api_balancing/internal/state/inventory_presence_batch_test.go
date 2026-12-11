package state

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// writtenNodes submits one snapshot per node and waits until each was written in full, so every node has a memo.
func writtenNodes(t *testing.T, w *inventoryWriter, repo *writerRepo, copies []int) []string {
	t.Helper()
	ids := make([]string, 0, len(copies))
	for i, n := range copies {
		id := fmt.Sprintf("node-%03d", i)
		hashes := make([]string, 0, n)
		for c := 0; c < n; c++ {
			hashes = append(hashes, fmt.Sprintf("%s-copy-%04d", id, c))
		}
		w.submit(id, inventoryJobAt(1, hashes...))
		ids = append(ids, id)
	}
	waitForCalls(t, repo, "write", len(copies))
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.mu.Lock()
		ready := len(w.memo) == len(copies) && len(w.processing) == 0
		w.mu.Unlock()
		if ready {
			return ids
		}
		if time.Now().After(deadline) {
			t.Fatal("full writes did not leave a memo for every node")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Due nodes are refreshed up to presenceBatchNodes at a time, each batch in one repository call.
func TestInventoryWriterRefreshesDueNodesInBatches(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)
	copies := make([]int, 60)
	for i := range copies {
		copies[i] = 2
	}
	due := writtenNodes(t, w, repo, copies)

	var taken []int
	for len(due) > 0 {
		n := w.refreshBatch(due)
		taken = append(taken, n)
		due = due[n:]
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if fmt.Sprint(taken) != "[25 25 10]" || len(repo.batches) != 3 || len(repo.batches[0]) != 25 || len(repo.batches[2]) != 10 {
		t.Fatalf("60 due nodes were taken as %v in %d repository calls, want [25 25 10] in 3", taken, len(repo.batches))
	}
}

// A batch also stops at presenceBatchCopies copies; a node larger than that is refreshed alone.
func TestInventoryWriterBoundsABatchByCopies(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)
	due := writtenNodes(t, w, repo, []int{presenceBatchCopies + 1, 1000, 1000, 1000})

	if n := w.refreshBatch(due); n != 1 {
		t.Fatalf("a node with %d copies shared its batch: took %d nodes", presenceBatchCopies+1, n)
	}
	if n := w.refreshBatch(due[1:]); n != 2 {
		t.Fatalf("nodes of 1000 copies were taken %d at a time, want 2 within %d copies", n, presenceBatchCopies)
	}
}

// A node whose refresh failed stays as it was and is retried; the other nodes of its batch are current.
func TestInventoryWriterFailedNodeDoesNotHoldItsBatch(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)
	due := writtenNodes(t, w, repo, []int{2, 2, 2, 2, 2})
	repo.mu.Lock()
	repo.failRefresh = map[string]bool{due[2]: true}
	repo.mu.Unlock()

	w.mu.Lock()
	before := make(map[string]time.Time, len(due))
	for _, id := range due {
		before[id] = w.memo[id].lastSeen
	}
	w.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	if n := w.refreshBatch(due); n != len(due) {
		t.Fatalf("took %d of %d nodes", n, len(due))
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range due {
		m := w.memo[id]
		if m == nil {
			t.Fatalf("%s lost its memo", id)
		}
		refreshed := m.lastSeen.After(before[id])
		if id == due[2] && refreshed {
			t.Errorf("%s was marked current although its refresh failed", id)
		}
		if id != due[2] && !refreshed {
			t.Errorf("%s was not marked current although only %s failed in its batch", id, due[2])
		}
		if len(w.processing) != 0 {
			t.Errorf("nodes still marked in flight after the batch: %v", w.processing)
		}
	}
}

// A refresh and a warm-up report the time their own outcome took. Work the repository does for the batch after
// deciding them, such as a stale-copy sweep that waits for a held row, is not part of their duration, so a node whose
// refresh committed within the batch deadline never reports a duration past it.
func TestInventoryWriterTimesEachRefreshToItsOwnOutcome(t *testing.T) {
	fastIntervals(t, time.Hour, time.Hour, time.Hour)
	repo := newWriterRepo()
	w := newTestWriter(t, repo)
	due := writtenNodes(t, w, repo, []int{2, 2, 2})
	// A snapshot from a new connection fence makes the last node a warm-up.
	warmJob := inventoryJobAt(1, "warm-copy")
	warmJob.fence = 8
	w.mu.Lock()
	warmJob.receivedAt = w.now()
	w.warm[due[2]] = &inventoryWarm{latest: warmJob}
	w.mu.Unlock()
	const stall = 300 * time.Millisecond
	repo.mu.Lock()
	repo.sweepStall = stall
	repo.mu.Unlock()

	var mu sync.Mutex
	took := make(map[string][]float64)
	SetInventoryWriterMetrics(InventoryWriterMetrics{Write: func(kind, _ string, seconds float64) {
		mu.Lock()
		took[kind] = append(took[kind], seconds)
		mu.Unlock()
	}})
	t.Cleanup(func() { SetInventoryWriterMetrics(InventoryWriterMetrics{}) })

	if n := w.refreshBatch(due); n != len(due) {
		t.Fatalf("took %d of %d nodes", n, len(due))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(took[InventoryWriteRefresh]) != 2 || len(took[InventoryWriteWarm]) != 1 {
		t.Fatalf("observed %v, want two refreshes and one warm-up", took)
	}
	for kind, durations := range took {
		for _, seconds := range durations {
			if seconds >= stall.Seconds() {
				t.Errorf("a %s reported %.3fs, including the %s the repository worked after deciding it", kind, seconds, stall)
			}
		}
	}
}
