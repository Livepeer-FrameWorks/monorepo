package control

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/lib/pq"
)

func queuedDrops(w *dvrSegmentDropWriter) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.queued
}

func awaitQueuedDrops(t *testing.T, w *dvrSegmentDropWriter, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); queuedDrops(w) != want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d reports queued, want %d", queuedDrops(w), want)
		}
	}
}

// Reports that arrive while the workers are busy are applied in batches, a
// recording with a long queue shares the workers with the others, and at most
// dvrSegmentDropWorkers batches run at once.
func TestDVRSegmentDropWriterBatchesFairlyWithBoundedWorkers(t *testing.T) {
	var running, peak atomic.Int32
	var mu sync.Mutex
	sizes := map[string][]int{}
	var order []string
	release := make(chan struct{})
	w := newDVRSegmentDropWriter(func(key dvrSegmentDropKey, batch []dvrSegmentDropReport) error {
		if n := running.Add(1); n > peak.Load() {
			peak.Store(n)
		}
		defer running.Add(-1)
		mu.Lock()
		order = append(order, key.dvrHash)
		sizes[key.dvrHash] = append(sizes[key.dvrHash], len(batch))
		mu.Unlock()
		<-release
		return nil
	})
	var submits sync.WaitGroup
	submit := func(hash string, uploaded bool, n int) {
		for i := range n {
			submits.Add(1)
			go func() {
				defer submits.Done()
				key := dvrSegmentDropKey{dvrHash: hash, nodeID: "edge", reason: "chapter_reclaim", uploaded: uploaded}
				if err := w.submit(key, &ipcpb.DVRSegmentDropped{SegmentName: fmt.Sprintf("seg-%d.ts", i)}, logging.NewLogger()); err != nil {
					t.Errorf("submit: %v", err)
				}
			}()
		}
	}
	for i := range dvrSegmentDropWorkers {
		submit(fmt.Sprintf("busy-%d", i), true, 1)
	}
	for deadline := time.Now().Add(5 * time.Second); running.Load() != dvrSegmentDropWorkers; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d workers running, want %d", running.Load(), dvrSegmentDropWorkers)
		}
	}
	large := 3 * dvrSegmentDropBatchMax
	submit("large", true, large)
	awaitQueuedDrops(t, w, large)
	submit("small", true, 1)
	submit("lost", false, 3)
	awaitQueuedDrops(t, w, large+4)
	close(release)
	submits.Wait()

	if got := peak.Load(); got != dvrSegmentDropWorkers {
		t.Errorf("%d batches ran at once, want %d", got, dvrSegmentDropWorkers)
	}
	if got := fmt.Sprint(sizes["large"]); got != fmt.Sprint([]int{dvrSegmentDropBatchMax, dvrSegmentDropBatchMax, dvrSegmentDropBatchMax}) {
		t.Errorf("large recording's batches = %s, want 3 of %d", got, dvrSegmentDropBatchMax)
	}
	if got := fmt.Sprint(sizes["lost"]); got != "[1 1 1]" {
		t.Errorf("lost segments' batches = %s, want each alone", got)
	}
	lastLarge, small := 0, 0
	for i, hash := range order {
		switch hash {
		case "large":
			lastLarge = i
		case "small":
			small = i
		}
	}
	if small > lastLarge {
		t.Errorf("the small recording waited for the whole large one: %v", order)
	}
	if n := queuedDrops(w); n != 0 || len(w.pending) != 0 {
		t.Errorf("writer kept %d queued reports and %d keys", n, len(w.pending))
	}
}

// Every report in a failed batch is refused, so Helmsman sends each again, and
// a full queue refuses a report at once instead of growing.
func TestDVRSegmentDropWriterRefusals(t *testing.T) {
	failure := errors.New("database unavailable")
	release := make(chan struct{})
	w := newDVRSegmentDropWriter(func(dvrSegmentDropKey, []dvrSegmentDropReport) error {
		<-release
		return failure
	})
	key := dvrSegmentDropKey{dvrHash: "dvr", nodeID: "edge", uploaded: true}
	results := make(chan error, 5)
	for range 5 {
		go func() { results <- w.submit(key, &ipcpb.DVRSegmentDropped{}, logging.NewLogger()) }()
	}
	close(release)
	for range 5 {
		if err := <-results; !errors.Is(err, failure) {
			t.Fatalf("report outcome = %v, want the batch's failure", err)
		}
	}

	w.mu.Lock()
	w.queued = dvrSegmentDropQueueMax
	w.mu.Unlock()
	if err := w.submit(key, &ipcpb.DVRSegmentDropped{}, logging.NewLogger()); !errors.Is(err, errDVRSegmentDropQueueFull) {
		t.Fatalf("report to a full queue = %v, want %v", err, errDVRSegmentDropQueueFull)
	}
}

// A retryable database error is retried inside the batch's deadline. Refusing
// the batch instead would make Helmsman send every report in it again.
func TestDVRSegmentDropBatchRetriesATransientDatabaseError(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
	mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("completed", "edge"))
	args := []driver.Value{"deleted_local", "chapter_reclaim", true, "dvr", pq.Array([]string{"a.ts", "b.ts"}), "tenant-1"}
	mock.ExpectExec("UPDATE foghorn.dvr_segments").WithArgs(args...).
		WillReturnError(&pq.Error{Code: "40001", Message: "could not serialize access due to concurrent update"})
	mock.ExpectExec("UPDATE foghorn.dvr_segments").WithArgs(args...).WillReturnResult(sqlmock.NewResult(0, 2))

	key := dvrSegmentDropKey{dvrHash: "dvr", nodeID: "edge", reason: "chapter_reclaim", uploaded: true}
	var batch []dvrSegmentDropReport
	for _, name := range []string{"a.ts", "b.ts"} {
		batch = append(batch, dvrSegmentDropReport{req: &ipcpb.DVRSegmentDropped{SegmentName: name}, logger: logging.NewLogger()})
	}
	if err := applyDVRSegmentDrops(key, batch); err != nil {
		t.Fatalf("a batch that hit one transient error was refused: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
