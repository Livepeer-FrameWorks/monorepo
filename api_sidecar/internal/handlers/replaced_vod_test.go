package handlers

import (
	"os"
	"path/filepath"
	"slices"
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

	freed, dropped, err := h.DropReplacedVOD(hash, 2000)
	if err != nil || !dropped {
		t.Fatalf("DropReplacedVOD = %d, %v, %v; want the previous version dropped", freed, dropped, err)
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

// A node that already holds the current version keeps it and its index.
func TestDropReplacedVODKeepsTheCurrentVersion(t *testing.T) {
	h := setupDeleteHandlers(t)
	const hash = "aabbccddeeff00112233445566778800"
	media := filepath.Join(h.storagePath, "vod", hash+".mkv")
	writeSized(t, media, 2000)
	writeSized(t, media+".dtsh", 10)

	_, dropped, err := h.DropReplacedVOD(hash, 2000)
	if err != nil || dropped {
		t.Fatalf("dropped=%v err=%v; want the current version kept", dropped, err)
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

	_, dropped, err := h.DropReplacedVOD(hash, 2000)
	if err != nil || !dropped {
		t.Fatalf("dropped=%v err=%v; want the previous version dropped although streams held it", dropped, err)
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

	if _, _, err := h.DropReplacedVOD(hash, 2000); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !slices.Equal(stopped, []string{"vod+relayed"}) {
		t.Fatalf("stopped streams = %v, want the stream that reads the previous version through the relay", stopped)
	}

	// A node that holds the current version keeps its streams.
	stopped = nil
	writeSized(t, media, 2000)
	if _, _, err := h.DropReplacedVOD(hash, 2000); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(stopped) != 0 {
		t.Fatalf("stopped streams = %v on a node that holds the current version", stopped)
	}
}
