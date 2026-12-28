package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func isolateClipPublishLane(t *testing.T, places, perAccount int) {
	t.Helper()
	saved := clipPublishLane
	clipPublishLane = newClipLane(places, perAccount)
	t.Cleanup(func() { clipPublishLane = saved })
}

// laneQueue enters clips one after the other and records who gets a place.
type laneQueue struct {
	t       *testing.T
	lane    *clipLane
	entered chan string
	mu      sync.Mutex
	leave   map[string]func()
}

func (q *laneQueue) enter(name, account string, expires time.Time) {
	q.t.Helper()
	settled := make(chan struct{})
	go func() {
		var once sync.Once
		leave, err := q.lane.enter(context.Background(), account, expires, func() { once.Do(func() { close(settled) }) })
		if err != nil {
			q.t.Error(err)
		}
		q.mu.Lock()
		q.leave[name] = leave
		q.mu.Unlock()
		q.entered <- name
		once.Do(func() { close(settled) })
	}()
	<-settled
}

func (q *laneQueue) next() string {
	q.t.Helper()
	select {
	case name := <-q.entered:
		return name
	case <-time.After(5 * time.Second):
		q.t.Fatal("nobody got the place")
		return ""
	}
}

func (q *laneQueue) release(name string) {
	q.mu.Lock()
	leave := q.leave[name]
	q.mu.Unlock()
	leave()
	leave()
}

func TestClipLaneOrder(t *testing.T) {
	now := time.Now()
	q := &laneQueue{t: t, lane: newClipLane(2, 1), entered: make(chan string, 10), leave: map[string]func(){}}
	q.enter("a1", "a", now)
	if got := q.next(); got != "a1" {
		t.Fatalf("first = %s", got)
	}
	// The account has its share, although a place is free.
	q.enter("a2", "a", now)
	q.enter("b1", "b", now.Add(time.Hour))
	if got := q.next(); got != "b1" {
		t.Fatalf("free place went to %s, want the other account", got)
	}
	q.enter("c1", "c", time.Time{})
	q.enter("d1", "d", now.Add(time.Minute))
	q.release("b1")
	if got := q.next(); got != "d1" {
		t.Fatalf("place went to %s, want the clip whose media expires first", got)
	}
	q.release("a1")
	if got := q.next(); got != "a2" {
		t.Fatalf("place went to %s, want the clip whose media expired", got)
	}
	q.release("d1")
	if got := q.next(); got != "c1" {
		t.Fatalf("place went to %s, want the clip without a known limit", got)
	}
}

// A clip that waits past its account's share returns no place it never had.
func TestClipLaneWaitEndsWithItsContext(t *testing.T) {
	lane := newClipLane(1, 1)
	leave, err := lane.enter(context.Background(), "a", time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("ended")
	ctx, cancel := context.WithCancelCause(context.Background())
	if _, err := lane.enter(ctx, "b", time.Time{}, func() { cancel(cause) }); !errors.Is(err, cause) {
		t.Fatalf("ended wait = %v, want its cause", err)
	}
	leave()
	if lane.inUse != 0 || len(lane.waiting) != 0 || len(lane.running) != 0 {
		t.Fatalf("lane keeps %d places, %d waiters, %v", lane.inUse, len(lane.waiting), lane.running)
	}
}

// startWaitingClip runs a live clip up to its wait for a publish place.
func startWaitingClip(t *testing.T, hash string) (h *ProcessingJobHandler, messages func() []*ipcpb.ControlMessage, done chan struct{}) {
	t.Helper()
	isolatePendingJobs(t)
	isolateProcessingOverrideState(t)
	isolateClipPublishLane(t, 1, 1)
	leave, err := clipPublishLane.enter(context.Background(), "other", time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(leave)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(fakeMistCutBody()) }))
	t.Cleanup(server.Close)
	stopping, stop := context.WithCancel(context.Background())
	h = &ProcessingJobHandler{logger: discardLog().Logger, storagePath: t.TempDir(), stopping: stopping, stopWork: stop}
	var mu sync.Mutex
	var sent []*ipcpb.ControlMessage
	done = make(chan struct{})
	go func() {
		defer close(done)
		h.Handle(&ipcpb.ProcessingJobRequest{
			JobId: "job-" + hash, TenantId: "tenant", JobType: "process", ArtifactHash: hash, SourceUrl: server.URL + "/source.mkv",
			Params: map[string]string{"source_kind": "live", "source_stream_name": "live+a"},
		}, func(msg *ipcpb.ControlMessage) {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, msg)
		})
	}()
	messages = func() []*ipcpb.ControlMessage {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sent)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, msg := range messages() {
			if msg.GetProcessingJobProgress().GetWaiting() {
				return h, messages, done
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the clip that waits to publish never reported that it waits")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitClipEnd(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the clip still waits")
	}
}

func TestWaitingClipEndsWhenItIsDeleted(t *testing.T) {
	oldDeletions := nodeArtifactDeletions
	nodeArtifactDeletions = newArtifactDeletions()
	t.Cleanup(func() { nodeArtifactDeletions = oldDeletions })
	h, messages, done := startWaitingClip(t, "deletedwaiting")
	nodeArtifactDeletions.noteDeleted("deletedwaiting")
	awaitClipEnd(t, done)
	sent := messages()
	if result := sent[len(sent)-1].GetProcessingJobResult(); result.GetStatus() != "failed" {
		t.Errorf("deleted clip = %v, want failed", result)
	}
	if left, _ := os.ReadDir(filepath.Join(h.storagePath, "processing")); len(left) != 0 {
		t.Errorf("deleted clip left %v", left)
	}
}

func TestWaitingClipEndsWhenHelmsmanStops(t *testing.T) {
	h, messages, done := startWaitingClip(t, "stoppedwaiting")
	h.stopWork()
	awaitClipEnd(t, done)
	for _, msg := range messages() {
		if result := msg.GetProcessingJobResult(); result != nil {
			t.Errorf("stopping Helmsman reported %v", result)
		}
	}
	if _, _, ok := keptClipCut(filepath.Join(h.storagePath, "processing"), &ipcpb.ProcessingJobRequest{JobId: "job-stoppedwaiting", ArtifactHash: "stoppedwaiting"}); !ok {
		t.Error("the cut was not kept for the attempt after the restart")
	}
}

// The sweep removes the cuts of ended jobs, deleted clips and passed
// deadlines, also one that was never completed, and keeps the others.
func TestClipCutSweep(t *testing.T) {
	isolatePendingJobs(t)
	storage := t.TempDir()
	procDir := filepath.Join(storage, "processing")
	hour := time.Now().Add(time.Hour).UnixMilli()
	for hash, deadline := range map[string]int64{"sweepended": hour, "sweepwaiting": hour, "sweeprunning": hour, "sweepdeleted": hour, "sweeplate": 1} {
		record := clipCutRecord{JobID: hash, ArtifactHash: hash, File: hash + ".mkv", DeadlineUnixMs: deadline}
		if err := record.write(procDir); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{hash + ".mkv", hash + ".mkv.partial", hash + ".mkv.dtsh"} {
			if err := os.WriteFile(filepath.Join(procDir, name), []byte("cut"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, _, claimed := claimPendingJob("processing+sweeprunning", "sweeprunning"); !claimed {
		t.Fatal("claim running job")
	}
	nodeArtifactDeletions.noteDeleted("sweepdeleted")
	left := func() map[string]int {
		counts := map[string]int{}
		entries, _ := os.ReadDir(procDir)
		for _, e := range entries {
			hash, _, _ := strings.Cut(e.Name(), ".")
			counts[hash]++
		}
		return counts
	}
	sweepClipCuts(context.Background(), storage, discardLog().Logger, func(_ context.Context, cuts []*ipcpb.HeldClipCut) ([]string, error) {
		return nil, errors.New("no answer")
	})
	if got := left(); len(got) != 3 || got["sweepended"] != 4 {
		t.Fatalf("without an answer %v stay, want the ended, waiting and running cuts", got)
	}
	sweepClipCuts(context.Background(), storage, discardLog().Logger, func(_ context.Context, cuts []*ipcpb.HeldClipCut) ([]string, error) {
		if len(cuts) != 2 {
			t.Errorf("asked about %v, want the two idle jobs", cuts)
		}
		return []string{"sweepended", "sweeprunning"}, nil
	})
	if got := left(); len(got) != 2 || got["sweepwaiting"] != 4 || got["sweeprunning"] != 4 {
		t.Fatalf("%v stay, want the waiting and running cuts whole", got)
	}
}
