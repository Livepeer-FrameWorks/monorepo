package handlers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"frameworks/api_sidecar/internal/relay"
)

type leaseOnFirstEviction struct{ acquire func() }

func (h *leaseOnFirstEviction) Levels() []logrus.Level { return logrus.AllLevels }

func (h *leaseOnFirstEviction) Fire(entry *logrus.Entry) error {
	if h.acquire != nil && strings.HasPrefix(entry.Message, "Evicted relay block cache") {
		h.acquire()
		h.acquire = nil
	}
	return nil
}

// A viewer that starts after the eviction pass listed its candidates keeps the cache it reads from.
func TestPressureEvictionKeepsACacheLeasedDuringThePass(t *testing.T) {
	sm := newCapacityStorageManager(t, "vod")
	tracker := installTestTracker(t)
	older := filepath.Join(sm.basePath, "vod", "202401011200abcdef1234.mkv.blocks")
	newer := filepath.Join(sm.basePath, "vod", "202401011200abcdef5678.mkv.blocks")
	for i, dir := range []string{older, newer} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "body.blk"), []byte("BODYBODY"), 0o644); err != nil {
			t.Fatal(err)
		}
		used := time.Now().Add(time.Duration(i-3) * time.Hour)
		if err := os.Chtimes(dir, used, used); err != nil {
			t.Fatal(err)
		}
	}
	passLogger := logrus.New()
	passLogger.SetOutput(t.Output())
	passLogger.AddHook(&leaseOnFirstEviction{acquire: func() {
		tracker.AcquireViewer("viewer-1", "vod+202401011200abcdef5678", newer)
	}})
	sm.logger = passLogger

	if freed := sm.evictBlockCaches(16); freed != 8 {
		t.Errorf("freed = %d, want only the 8 bytes of the unleased cache", freed)
	}
	if _, err := os.Stat(filepath.Join(newer, "body.blk")); err != nil {
		t.Errorf("the cache of an active viewer was evicted: %v", err)
	}
	if left, err := filepath.Glob(filepath.Join(sm.basePath, "vod", "202401011200abcdef1234*")); err != nil || len(left) != 0 {
		t.Errorf("left of the evicted cache: %v (err=%v)", left, err)
	}
}

// Playback that starts during a delete finds the whole recording or none of it.
func TestDeleteDVRNeverExposesAPartOfTheRecording(t *testing.T) {
	h := setupDeleteHandlers(t)
	installTestTracker(t)
	const hash, segments = "20261021120000aabbccdd", 4000
	recording := filepath.Join(h.storagePath, "dvr", "stream-a", hash)
	if err := os.MkdirAll(recording, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recording, hash+".m3u8"), []byte("#EXTM3U\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range segments {
		if err := os.WriteFile(filepath.Join(recording, fmt.Sprintf("%06d.ts", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	type outcome struct {
		size uint64
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		size, err := h.deleteDVRImmediate(hash)
		done <- outcome{size, err}
	}()
	for {
		// A listing that races the rename itself can be short, so a partial one counts only when the directory is
		// still there afterwards.
		entries, err := os.ReadDir(recording)
		if err == nil && len(entries) < segments+1 {
			if _, statErr := os.Stat(recording); statErr == nil {
				t.Errorf("recording has %d of %d files while it is deleted", len(entries), segments+1)
				<-done
				return
			}
		}
		select {
		case got := <-done:
			if got.err != nil || got.size != segments+8 {
				t.Fatalf("deleteDVRImmediate = %d, %v; want %d bytes", got.size, got.err, segments+8)
			}
			if _, err := os.Stat(recording); !os.IsNotExist(err) {
				t.Fatalf("recording remains: %v", err)
			}
			return
		default:
		}
	}
}

// What an interrupted eviction leaves behind is a retired cache, which later passes reclaim.
func TestInterruptedCacheEvictionLeavesARetiredCache(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	sm := newCapacityStorageManager(t, "vod")
	installTestTracker(t)
	cache := filepath.Join(sm.basePath, "vod", "202401011200abcdef1234.mkv.blocks")
	locked := filepath.Join(cache, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "body.blk"), []byte("BODYBODY"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.Walk(sm.basePath, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.IsDir() {
				return os.Chmod(path, 0o755)
			}
			return nil
		})
	})
	if freed := sm.evictBlockCaches(8); freed != 0 {
		t.Errorf("freed = %d although the files remain", freed)
	}
	left, err := filepath.Glob(filepath.Join(sm.basePath, "vod", "*.blocks"))
	if err != nil || len(left) != 1 || !relay.IsRetiredBlockCache(left[0]) {
		t.Fatalf("left = %v (err=%v), want one retired cache", left, err)
	}
}
