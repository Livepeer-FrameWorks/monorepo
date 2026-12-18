package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// LocalSegmentIndexInstance is the lazily-built process-global cache. First
// call constructs it; later calls return the same instance.
func TestLocalSegmentIndexInstanceLazySingleton(t *testing.T) {
	localSegmentIndexMu.Lock()
	saved := localSegmentIndex
	localSegmentIndex = nil
	localSegmentIndexMu.Unlock()
	t.Cleanup(func() {
		localSegmentIndexMu.Lock()
		localSegmentIndex = saved
		localSegmentIndexMu.Unlock()
	})

	first := LocalSegmentIndexInstance(logging.NewLogger())
	if first == nil {
		t.Fatal("instance must not be nil")
	}
	if second := LocalSegmentIndexInstance(logging.NewLogger()); second != first {
		t.Fatal("expected the same singleton on subsequent calls")
	}
}

func TestMarkUploaded(t *testing.T) {
	idx := newTestSegmentIndex()
	idx.MarkUploaded("dvr-1", "seg-1", "/data/seg-1.ts", 4096)

	ref, ok := idx.testRef("dvr-1", "seg-1")
	if !ok {
		t.Fatal("entry missing after MarkUploaded")
	}
	if !ref.Uploaded || ref.LedgerStatus != "uploaded" || ref.SizeBytes != 4096 {
		t.Fatalf("segment not marked uploaded: %+v", ref)
	}
	// MarkUploaded is the recorder upload path, so it claims the active set.
	if !ref.ActiveRecording {
		t.Fatal("MarkUploaded should mark the segment as active-recording")
	}

	// Nil receiver is a tolerated no-op (index may not be initialized yet).
	var nilIdx *LocalSegmentIndex
	nilIdx.MarkUploaded("dvr-1", "seg-1", "/p", 1)
}

func TestRestoreFromDiskNilAndMissingRoot(t *testing.T) {
	var nilIdx *LocalSegmentIndex
	if err := nilIdx.RestoreFromDisk(context.Background(), t.TempDir()); err == nil {
		t.Fatal("nil index must error")
	}

	// A base path with no dvr/ subtree is not an error — nothing to restore.
	idx := newTestSegmentIndex()
	if err := idx.RestoreFromDisk(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("missing dvr root should be a no-op, got %v", err)
	}
}

// RestoreFromDisk walks dvr/<stream>/<hash>/segments/, asks Foghorn for ledger
// state, and rebuilds the index: segments the ledger knows get its status;
// on-disk files the ledger doesn't return are inserted as orphans (empty
// status) so the eviction sweep can reclaim them. Dotfiles are skipped.
func TestRestoreFromDiskRebuildsIndex(t *testing.T) {
	base := t.TempDir()
	segDir := filepath.Join(base, "dvr", "live+stream-1", "dvr-1", "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"seg-1.ts", "seg-2.ts", ".hidden"} {
		if err := os.WriteFile(filepath.Join(segDir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stream := connectFake(t)
	idx := &LocalSegmentIndex{
		entries: map[localSegmentKey]*LocalSegmentRef{},
		logger:  logging.NewLogger(),
	}

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = idx.RestoreFromDisk(context.Background(), base)
	}()

	sent := waitForControlMessage(t, stream.sendCh, "restore local segment index request")
	req := sent.GetRestoreLocalSegmentIndexRequest()
	if req == nil || req.GetDvrHash() != "dvr-1" {
		t.Fatalf("unexpected restore request: %+v", req)
	}
	if len(req.GetSegmentNames()) != 2 {
		t.Fatalf("dotfile should be skipped; got names %v", req.GetSegmentNames())
	}

	// Ledger knows seg-1 (uploaded); seg-2 is absent → orphan on disk.
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: req.GetRequestId(),
		DvrHash:   "dvr-1",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "seg-1.ts", Status: "uploaded"},
		},
	})

	waitForTestDone(t, done, "restore from disk")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	seg1, ok := idx.testRef("dvr-1", "seg-1.ts")
	if !ok || seg1.LedgerStatus != "uploaded" || !seg1.Uploaded {
		t.Fatalf("seg-1 not restored from ledger: %+v", seg1)
	}
	if seg1.LocalPath != filepath.Join(segDir, "seg-1.ts") || seg1.SizeBytes != 4 {
		t.Fatalf("seg-1 disk facts not captured: %+v", seg1)
	}
	seg2, ok := idx.testRef("dvr-1", "seg-2.ts")
	if !ok || seg2.LedgerStatus != "" || seg2.Uploaded {
		t.Fatalf("orphan seg-2 should be inserted with empty status: %+v", seg2)
	}
	if _, ok := idx.testRef("dvr-1", ".hidden"); ok {
		t.Fatal("dotfile must not be indexed")
	}
}

func TestRestoreFromDiskWhileServing(t *testing.T) {
	stream := connectFake(t)
	idx := newTestSegmentIndex()
	const hash, name, path = "dvr-1", "seg-1.ts", "/data/seg-1.ts"
	idx.MarkUploaded(hash, name, path, 4)
	done := make(chan error, 1)
	go func() {
		done <- idx.flushRestoreBatch(context.Background(), hash, []string{name},
			map[string]string{name: path}, map[string]int64{name: 8}, false)
	}()
	sent := waitForControlMessage(t, stream.sendCh, "restore local segment index request")
	req := sent.GetRestoreLocalSegmentIndexRequest()
	if req == nil {
		t.Fatal("expected a restore request")
	}
	idx.AcquireView(hash, name)
	idx.MarkRollingWindow(hash, name, true)
	idx.PinCachedSegment(hash, name, time.Now().Add(time.Hour))
	before, _ := idx.testRef(hash, name)
	pin, access := before.PinnedUntil, before.LastAccessed
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: req.GetRequestId(),
		DvrHash:   hash,
		Segments:  []*ipcpb.DVRSegmentRef{{SegmentName: name, Status: "uploaded"}},
	})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, ok := idx.testRef(hash, name)
	if !ok || !got.Uploaded || got.SizeBytes != 8 {
		t.Fatalf("restore did not refresh disk and ledger facts: %+v", got)
	}
	if got.ActiveViews != 1 || !got.InRollingWindow || !got.PinnedUntil.Equal(pin) || !got.LastAccessed.Equal(access) {
		t.Errorf("restore lost in-flight protections: %+v", got)
	}
	if idx.EvictionEligible(hash, name, 0) {
		t.Error("restore made an in-use segment evictable")
	}
}

// A lease acquired during the last batch of a large restore must survive
// until its reader releases it, including a concurrent post-stop reclaim.
func TestRestoreBacklogPreservesReaderUntilReclaim(t *testing.T) {
	root := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", root)
	const hash, held = "dvr-backlog", "seg-0500.ts"
	dir := filepath.Join(root, "dvr", "stream", hash, "segments")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= 500; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("seg-%04d.ts", i)), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stream := connectFake(t)
	logger := logging.NewLogger()
	dm := &DVRManager{logger: logger}
	idx := LocalSegmentIndexInstance(logger)
	path := filepath.Join(dir, held)
	idx.TrackCachedSegment(hash, held, path, 4, false)
	t.Cleanup(func() {
		for i := 0; i <= 500; i++ {
			idx.Forget(hash, fmt.Sprintf("seg-%04d.ts", i))
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- idx.RestoreFromDisk(ctx, root) }()
	for _, count := range []int{500, 1} {
		req := waitForControlMessage(t, stream.sendCh, "segment batch").GetRestoreLocalSegmentIndexRequest()
		if req.GetDvrHash() != hash || len(req.GetSegmentNames()) != count {
			t.Fatalf("unexpected batch for %s with %d names", req.GetDvrHash(), len(req.GetSegmentNames()))
		}
		resp := &ipcpb.RestoreLocalSegmentIndexResponse{RequestId: req.GetRequestId(), DvrHash: hash}
		for _, name := range req.GetSegmentNames() {
			if name == held {
				idx.AcquireView(hash, name)
			}
			resp.Segments = append(resp.Segments, &ipcpb.DVRSegmentRef{SegmentName: name, Status: "uploaded"})
		}
		handleRestoreLocalSegmentIndexResponse(resp)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n, _ := dm.EvictUploadedSegments(hash, []string{held}, "reclaim"); n != 0 {
		t.Fatal("reclaim removed the segment while a viewer was using it")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	idx.ReleaseView(hash, held)
	if n, size := dm.EvictUploadedSegments(hash, []string{held}, "reclaim"); n != 1 || size != 4 {
		t.Fatalf("reclaim after release removed %d files, %d bytes", n, size)
	}
}

// A restore pass that has run out of its budget stops asking Foghorn. Before,
// every remaining DVR still sent its lookup and gave up on the reply at once,
// so an edge with a week of recordings sent one lookup per DVR within a second
// (edge-us-1, 2026-12-17 00:14:38: 173 lookups) and Foghorn queued them all
// for two lookup slots.
func TestRestoreFromDiskSendsNoLookupsAfterItsBudget(t *testing.T) {
	base := t.TempDir()
	for i := range 5 {
		segDir := filepath.Join(base, "dvr", "live+stream-1", fmt.Sprintf("dvr-%d", i), "segments")
		if err := os.MkdirAll(segDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(segDir, "seg-1.ts"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stream := &fakeControlStream{sendCh: make(chan *ipcpb.ControlMessage, 16)}
	storeConn(stream, "test-node")
	t.Cleanup(clearConn)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	idx := &LocalSegmentIndex{entries: map[localSegmentKey]*LocalSegmentRef{}, logger: logging.NewLogger()}
	err := idx.RestoreFromDisk(ctx, base)

	if sent := len(stream.sendCh); sent != 0 {
		t.Fatalf("restore pass sent %d lookups after its context ended, want 0", sent)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RestoreFromDisk = %v, want context.Canceled", err)
	}
}
