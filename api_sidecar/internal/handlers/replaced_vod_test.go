package handlers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"frameworks/api_sidecar/internal/leases"
)

func writeSized(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A node that held a chapter's previous version drops that copy, its index
// and the relay's block cache of the chapter, and the chapter can still be
// finalized on it again: the drop records no deletion of the artifact.
func TestDropReplacedVODDropsThePreviousVersionOnly(t *testing.T) {
	h := setupDeleteHandlers(t)
	const hash = "aabbccddeeff00112233445566778899"
	vod := filepath.Join(h.storagePath, "vod")
	media := filepath.Join(vod, hash+".mkv")
	writeSized(t, media, 1000)
	writeSized(t, media+".dtsh", 10)
	writeSized(t, media+".gop", 10)
	writeSized(t, filepath.Join(vod, hash+".mkv.blocks", "meta.json"), 5)
	staged := filepath.Join(vod, hash+".mkv.partial")
	writeSized(t, staged, 7)

	drop, err := h.DropReplacedVOD(hash, 2000)
	if err != nil || !drop.Dropped || !drop.Removed || drop.FreedBytes == 0 || drop.HeldSizeBytes != 0 || drop.RelayCacheBytes != 0 {
		t.Fatalf("DropReplacedVOD = %+v, %v; want the previous version dropped and nothing held", drop, err)
	}
	for _, gone := range []string{media, media + ".dtsh", media + ".gop", filepath.Join(vod, hash+".mkv.blocks")} {
		if exists(gone) {
			t.Fatalf("%s kept, want it dropped with the previous version", gone)
		}
	}
	if !exists(staged) {
		t.Fatal("the .partial fill was dropped; only the previous version's files go")
	}
	if nodeArtifactDeletions.deletedRecently(hash) {
		t.Fatal("dropping a previous version recorded the artifact as deleted, which refuses its next finalize on this node")
	}
}

// A node that read a chapter only through the relay holds its index without a
// media file. The index describes the previous bytes as well, so it goes with
// the block cache; one next to a kept current copy stays.
func TestDropReplacedVODDropsAnIndexWithoutItsMedia(t *testing.T) {
	for name, withBlocks := range map[string]bool{"next to a block cache": true, "alone": false} {
		t.Run(name, func(t *testing.T) {
			h := setupDeleteHandlers(t)
			const hash = "aabbccddeeff00112233445566778811"
			vod := filepath.Join(h.storagePath, "vod")
			index := filepath.Join(vod, hash+".mkv.dtsh")
			hints := filepath.Join(vod, hash+".mkv.gop")
			writeSized(t, index, 10)
			writeSized(t, hints, 10)
			current := filepath.Join(vod, hash+".mp4")
			writeSized(t, current, 2000)
			writeSized(t, current+".dtsh", 10)
			if withBlocks {
				writeSized(t, filepath.Join(vod, hash+".mkv.blocks", "meta.json"), 5)
			}

			drop, err := h.DropReplacedVOD(hash, 2000)
			if err != nil || !drop.Removed || drop.Dropped {
				t.Fatalf("DropReplacedVOD = %+v, %v; want the index removed and no whole copy reported dropped", drop, err)
			}
			for _, gone := range []string{index, hints} {
				if exists(gone) {
					t.Errorf("%s kept: the relay serves it with the current media", filepath.Base(gone))
				}
			}
			if !exists(current) || !exists(current+".dtsh") {
				t.Error("the current copy or its index was removed")
			}
		})
	}
}

// A node that already holds the current version keeps it and its index.
func TestDropReplacedVODKeepsTheCurrentVersion(t *testing.T) {
	h := setupDeleteHandlers(t)
	const hash = "aabbccddeeff00112233445566778800"
	media := filepath.Join(h.storagePath, "vod", hash+".mkv")
	writeSized(t, media, 2000)
	writeSized(t, media+".dtsh", 10)

	drop, err := h.DropReplacedVOD(hash, 2000)
	if err != nil || drop.Dropped || drop.Removed || drop.HeldSizeBytes != 2000 {
		t.Fatalf("drop=%+v err=%v; want the current version kept and reported held", drop, err)
	}
	if !exists(media) || !exists(media+".dtsh") {
		t.Fatal("the current version or its index was removed")
	}
}

// A copy of the previous version that a running stream holds is still
// dropped: the node stops every stream that holds it, so no viewer keeps
// reading the previous media and the next one is served the current media.
func TestDropReplacedVODStopsTheStreamsHoldingThePreviousVersion(t *testing.T) {
	h := setupDeleteHandlers(t)
	tracker := installTestTracker(t)
	leases.MarkMistReconcileDone()
	var stopped []string
	prevStop := stopMistStream
	stopMistStream = func(name string) error { stopped = append(stopped, name); return nil }
	t.Cleanup(func() { stopMistStream = prevStop })

	const hash = "aabbccddeeff00112233445566778877"
	media := filepath.Join(h.storagePath, "vod", hash+".mkv")
	writeSized(t, media, 1000)
	writeSized(t, media+".dtsh", 10)
	tracker.AcquireResolvedSource("vod+playback1", []string{media, media + ".dtsh"}, leases.AssetKey{Type: "vod", Hash: hash}, nil,
		leases.SourceEntry{StreamName: "vod+playback1", LocalPath: media, AssetType: "vod", InternalName: "playback1"})
	tracker.AcquireViewer("session-1", "vod+playback2", media)

	drop, err := h.DropReplacedVOD(hash, 2000)
	if err != nil || !drop.Dropped {
		t.Fatalf("drop=%+v err=%v; want the previous version dropped although streams held it", drop, err)
	}
	if exists(media) || exists(media+".dtsh") {
		t.Fatal("the previous version or its index stayed on disk")
	}
	slices.Sort(stopped)
	if !slices.Equal(stopped, []string{"vod+playback1", "vod+playback2"}) {
		t.Fatalf("stopped streams = %v, want every stream holding the previous version", stopped)
	}
}

// A stream that reads the VOD through the relay holds no local copy, but its
// input loaded the previous version's index and metadata. It is stopped too,
// and so are the streams holding the relay's block cache.
func TestDropReplacedVODStopsTheStreamsReadingThePreviousVersionThroughTheRelay(t *testing.T) {
	h := setupDeleteHandlers(t)
	tracker := installTestTracker(t)
	leases.MarkMistReconcileDone()
	var stopped []string
	prevStop := stopMistStream
	stopMistStream = func(name string) error { stopped = append(stopped, name); return nil }
	t.Cleanup(func() { stopMistStream = prevStop })

	const hash = "aabbccddeeff00112233445566778866"
	media := filepath.Join(h.storagePath, "vod", hash+".mkv")
	tracker.AcquireResolvedSource("vod+relayed", []string{media, media + ".partial", media + ".dtsh"}, leases.AssetKey{Type: "vod", Hash: hash}, nil,
		leases.SourceEntry{StreamName: "vod+relayed", LocalPath: media, AssetType: "vod", InternalName: hash})

	if _, err := h.DropReplacedVOD(hash, 2000); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !slices.Equal(stopped, []string{"vod+relayed"}) {
		t.Fatalf("stopped streams = %v, want the stream that reads the previous version through the relay", stopped)
	}

	// A node that holds the current version keeps its streams.
	stopped = nil
	writeSized(t, media, 2000)
	if _, err := h.DropReplacedVOD(hash, 2000); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(stopped) != 0 {
		t.Fatalf("stopped streams = %v on a node that holds the current version", stopped)
	}
}

// A drop that cannot stop a stream holding the previous version is refused,
// and says what the node still holds, so Foghorn records the refusal and asks
// again.
func TestDropReplacedVODRefusedReportsWhatItHolds(t *testing.T) {
	h := setupDeleteHandlers(t)
	tracker := installTestTracker(t)
	leases.MarkMistReconcileDone()
	prevStop := stopMistStream
	stopMistStream = func(string) error { return errors.New("mist unreachable") }
	t.Cleanup(func() { stopMistStream = prevStop })
	const hash = "aabbccddeeff00112233445566778855"
	vod := filepath.Join(h.storagePath, "vod")
	media := filepath.Join(vod, hash+".mkv")
	writeSized(t, media, 1000)
	writeSized(t, filepath.Join(vod, hash+".mkv.blocks", "0000000000.blk"), 64)
	tracker.AcquireViewer("session-1", "vod+playback1", media)

	drop, err := h.DropReplacedVOD(hash, 2000)
	if err == nil || drop.Removed || drop.HeldSizeBytes != 1000 || drop.RelayCacheBytes != 64 {
		t.Fatalf("drop=%+v err=%v; want a refusal that reports the 1000-byte copy and 64 cached bytes", drop, err)
	}
	if !exists(media) {
		t.Fatal("a refused drop removed the copy")
	}
}

// The relay learns the current size from the drop request before anything
// else, so it stops serving the previous version even when the drop is
// refused.
func TestDropReplacedVODTellsTheRelayTheCurrentSize(t *testing.T) {
	h := setupDeleteHandlers(t)
	installTestTracker(t)
	var told []string
	prev := relayVersions.Load()
	SetRelayVersions(RelayVersions{Current: func(kind, hash string, size uint64) {
		told = append(told, kind+"/"+hash+"/"+strconv.FormatUint(size, 10))
	}})
	t.Cleanup(func() {
		if prev != nil {
			relayVersions.Store(prev)
		} else {
			relayVersions.Store(nil)
		}
	})
	const hash = "aabbccddeeff00112233445566778844"
	_, _ = h.DropReplacedVOD(hash, 2000)
	if !slices.Equal(told, []string{"vod/" + hash + "/2000"}) {
		t.Fatalf("relay told %v, want the current size of the VOD", told)
	}
}

// The relay learns of a new version before it replaces the served file, so
// a read in between never takes the new file for a previous version.
func TestPublishProcessedOutputTellsTheRelayBeforeTheFileIsServed(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "staged.mkv")
	served := filepath.Join(dir, "vod", "h.mkv")
	writeSized(t, staged, 2000)
	writeSized(t, served, 1000)
	var servedSizeAtNote int64 = -1
	var notedSize uint64
	prev := relayVersions.Load()
	SetRelayVersions(RelayVersions{Produced: func(path string, size uint64) {
		if path != served {
			t.Errorf("produced path %q, want %q", path, served)
		}
		if info, err := os.Stat(served); err == nil {
			servedSizeAtNote = info.Size()
		}
		notedSize = size
	}})
	t.Cleanup(func() { relayVersions.Store(prev) })

	if err := publishProcessedOutput(context.Background(), staged, served, nil); err != nil {
		t.Fatal(err)
	}
	if notedSize != 2000 || servedSizeAtNote != 1000 {
		t.Fatalf("relay told size %d while the served file was %d bytes; want 2000 told while the previous 1000-byte file was still served", notedSize, servedSizeAtNote)
	}
}
