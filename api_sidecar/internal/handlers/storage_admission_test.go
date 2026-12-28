package handlers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/admission"
	"frameworks/api_sidecar/internal/storage"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Pins every declared StorageIntent against the Decide switch so a
// future enum addition can't silently fall through to "unknown
// storage intent" — that was the bug that swallowed chapter
// finalization (admission rejected before remux).
func TestStorageManager_Decide_HandlesEveryDeclaredIntent(t *testing.T) {
	intents := []admission.StorageIntent{
		admission.IntentDVRRecording,
		admission.IntentProcessingOutput,
		admission.IntentProcessingSourceStage,
		admission.IntentDVRChapterFinalization,
		admission.IntentUnsafeImportStage,
		admission.IntentPlaybackCache,
		admission.IntentProcessingInput,
		admission.IntentWarmCache,
	}
	dir := t.TempDir()
	sm := &StorageManager{
		basePath:             dir,
		freezeThreshold:      0.85,
		targetThreshold:      0.70,
		deleteThreshold:      0.95,
		softCleanupThreshold: 0.85,
	}
	for _, intent := range intents {
		t.Run(string(intent), func(t *testing.T) {
			_, err := sm.Decide(context.Background(), dir, intent, 0)
			if err != nil && strings.Contains(err.Error(), "unknown storage intent") {
				t.Fatalf("intent %s fell through to default branch: %v", intent, err)
			}
		})
	}
}

// TestAdmitDiskWrite_CapacityCountsWholeMediaRoot pins that write admission
// under a logical capacity counts every byte under the media root. Measuring
// only the write's own subdirectory sees it empty and admits a write the
// capacity has no room for.
func TestAdmitDiskWrite_CapacityCountsWholeMediaRoot(t *testing.T) {
	const capacity = 1 << 20
	sm := newTestStorageManager(t)
	sm.capacity = capacity
	sm.statDiskSpace = roomyFilesystem

	vodDir := filepath.Join(sm.basePath, "vod")
	procDir := filepath.Join(sm.basePath, "processing")
	for _, dir := range []string{vodDir, procDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A fresh VOD copy is inside minRetention, so no cleanup can reclaim it.
	if err := os.WriteFile(filepath.Join(vodDir, "202401011200abcdef1234.mp4"), make([]byte, capacity*95/100), 0o644); err != nil {
		t.Fatal(err)
	}

	err := sm.admitDiskWrite(context.Background(), capacity/5)
	if !errors.Is(err, storage.ErrInsufficientSpace) {
		t.Fatalf("admitDiskWrite = %v, want ErrInsufficientSpace: the media root holds 95%% of the capacity", err)
	}
}

// A cold asset's <hash>.blocks dir does not exist until the first CacheToDisk
// decision, so measuring a missing leaf must return its ancestor's filesystem
// stats rather than ENOENT.
func TestGetDiskSpaceWalk_ColdLeafReturnsAncestorStats(t *testing.T) {
	root := t.TempDir()
	coldBlocksDir := filepath.Join(root, "vod", "abc123.mkv.blocks")

	// Sanity: leaf must not exist.
	if _, err := os.Stat(coldBlocksDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("setup error: expected leaf missing, stat err=%v", err)
	}

	space, err := storage.GetDiskSpaceWalk(coldBlocksDir)
	if err != nil {
		t.Fatalf("walk must succeed against a missing leaf, got %v", err)
	}
	if space == nil || space.TotalBytes == 0 {
		t.Fatalf("walk must return real fs stats, got %+v", space)
	}
}

func resetBackgroundCleanupSentinel(t *testing.T) {
	t.Helper()
	backgroundCleanupRunning.Store(false)
}

func TestBackgroundCleanupSentinel_SingleRunner(t *testing.T) {
	resetBackgroundCleanupSentinel(t)

	if !backgroundCleanupRunning.CompareAndSwap(false, true) {
		t.Fatal("first acquisition must succeed when sentinel is idle")
	}
	if backgroundCleanupRunning.CompareAndSwap(false, true) {
		t.Fatal("second acquisition must fail while one is running")
	}
	backgroundCleanupRunning.Store(false)
	if !backgroundCleanupRunning.CompareAndSwap(false, true) {
		t.Fatal("third acquisition must succeed after release")
	}
}

func TestAdmissionThresholds_ProjectedUsageDecision(t *testing.T) {
	// Pure-math sanity check of the soft-threshold projection used by
	// admitDiskWrite: when (used + size) / total > softCleanupThreshold the
	// proactive cleanup tier should fire. This isolates the policy decision
	// from the syscalls that would normally feed it.

	type fixture struct {
		name              string
		total, used, size uint64
		soft              float64
		expectKickoff     bool
	}
	for _, f := range []fixture{
		{"low usage, no kickoff", 1000, 200, 100, 0.85, false},
		{"projected crosses soft", 1000, 700, 200, 0.85, true},
		{"projected exactly at soft", 1000, 700, 150, 0.85, false},
		{"already over soft, kicks off", 1000, 900, 10, 0.85, true},
	} {
		t.Run(f.name, func(t *testing.T) {
			projected := f.used + f.size
			ratio := float64(projected) / float64(f.total)
			got := ratio > f.soft
			if got != f.expectKickoff {
				t.Fatalf("projected=%d ratio=%.3f soft=%.2f: expected kickoff=%v got=%v",
					projected, ratio, f.soft, f.expectKickoff, got)
			}
		})
	}
}

func TestBackgroundCleanupSentinel_GoroutineRelease(t *testing.T) {
	resetBackgroundCleanupSentinel(t)

	if !backgroundCleanupRunning.CompareAndSwap(false, true) {
		t.Fatal("setup: acquire failed")
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		// Mimic kickoffBackgroundCleanup's defer release.
		defer backgroundCleanupRunning.Store(false)
		time.Sleep(2 * time.Millisecond)
	}()
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("background work did not release sentinel in time")
	}
	if !backgroundCleanupRunning.CompareAndSwap(false, true) {
		t.Fatal("sentinel must be free after goroutine exits")
	}
	backgroundCleanupRunning.Store(false)
}

// stalledUploads never finishes an upload before release is closed.
type stalledUploads struct {
	fakePresignedClient
	started chan string
	release chan struct{}
}

func (c *stalledUploads) UploadFileParts(_ context.Context, _ []string, localPath string, _, _ int64, _ storage.ProgressCallback) error {
	c.started <- localPath
	<-c.release
	return nil
}

func nearlyFullStorage(t *testing.T, clips int) (*StorageManager, []string) {
	t.Helper()
	const capacity = 1 << 20
	sm := newTestStorageManager(t)
	sm.capacity = capacity
	sm.statDiskSpace = roomyFilesystem
	paths := make([]string, clips)
	for i := range paths {
		paths[i] = filepath.Join(sm.basePath, "clips", fmt.Sprintf("202609271100%02daaaaaa.mp4", i))
		writeAged(t, paths[i], capacity*95/100/clips, 48*time.Hour)
	}
	return sm, paths
}

// A write that finds no room is refused while the recordings on disk still have to be uploaded. The uploads run on
// their own, one at a time, and no recording without a durable copy is deleted.
func TestAdmissionDoesNotWaitForUploads(t *testing.T) {
	sm, clips := nearlyFullStorage(t, 2)
	uploads := &stalledUploads{started: make(chan string, 4), release: make(chan struct{})}
	sm.presignedClient = uploads
	sm.requestCanDelete = func(context.Context, string) (bool, string, int64, error) { return false, "not_synced", 0, nil }
	sm.requestFreezePermission = func(context.Context, string, string, uint64) (*ipcpb.FreezePermissionResponse, error) {
		return &ipcpb.FreezePermissionResponse{Approved: true, Multipart: &ipcpb.MultipartFreeze{SizeBytes: 1, PartSizeBytes: 1, PartUrls: []string{"https://s3.example.com/part"}}}, nil
	}

	for range 2 {
		admitted := make(chan error, 1)
		go func() { admitted <- sm.admitDiskWrite(context.Background(), 1<<18) }()
		select {
		case err := <-admitted:
			if !errors.Is(err, storage.ErrInsufficientSpace) {
				t.Fatalf("admission = %v, want ErrInsufficientSpace", err)
			}
		case <-time.After(5 * time.Second):
			close(uploads.release)
			t.Fatal("admission waited for a recording to be uploaded")
		}
	}
	first := <-uploads.started
	select {
	case second := <-uploads.started:
		t.Fatalf("%s was uploaded while %s was still under way", second, first)
	case <-time.After(50 * time.Millisecond):
	}
	close(uploads.release)
	if second := <-uploads.started; second == first {
		t.Fatalf("%s was uploaded twice", first)
	}
	for _, clip := range clips {
		if _, err := os.Stat(clip); err != nil {
			t.Fatalf("a recording without a durable copy was removed: %v", err)
		}
	}
}

// Admission ends with its caller while Foghorn does not answer whether copies may go.
func TestAdmissionEndsWithItsCaller(t *testing.T) {
	sm, _ := nearlyFullStorage(t, 20)
	sm.requestCanDelete = func(ctx context.Context, _ string) (bool, string, int64, error) {
		<-ctx.Done()
		return false, "", 0, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	admitted := make(chan error, 1)
	go func() { admitted <- sm.admitDiskWrite(ctx, 1<<18) }()
	select {
	case err := <-admitted:
		if !errors.Is(err, storage.ErrInsufficientSpace) {
			t.Fatalf("admission = %v, want ErrInsufficientSpace", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("admission outlived its caller")
	}
}
