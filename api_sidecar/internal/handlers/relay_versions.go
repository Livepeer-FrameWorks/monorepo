package handlers

import (
	"os"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/relay"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// RelayVersions is how the handlers tell the relay which version of an
// artifact is current (see relay/versions.go).
type RelayVersions struct {
	// Produced records a file this node just wrote as a new version.
	Produced func(path string, size uint64)
	// Current records the size of an artifact's current version that a
	// replace named.
	Current func(kind, hash string, size uint64)
}

var relayVersions atomic.Pointer[RelayVersions]

// SetRelayVersions registers the relay's version book.
func SetRelayVersions(v RelayVersions) {
	relayVersions.Store(&v)
}

func noteRelayCurrentVersion(kind, hash string, size uint64) {
	if v := relayVersions.Load(); v != nil && v.Current != nil {
		v.Current(kind, hash, size)
	}
}

// noteRelayProducedVersion records that the file at stagedPath is about to
// become servedPath, before it does: a relay read in between must not take
// the new file for a previous version.
func noteRelayProducedVersion(stagedPath, servedPath string) {
	v := relayVersions.Load()
	if v == nil || v.Produced == nil {
		return
	}
	if info, err := os.Stat(stagedPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		v.Produced(servedPath, uint64(info.Size())) //nolint:gosec // file sizes are non-negative
	}
}

// DropStaleCopy is the relay's stale-copy handler: the relay met a local copy
// of a previous version of a VOD, so the node drops it as Foghorn's replace
// request would, and reports the outcome to Foghorn.
func DropStaleCopy(kind, hash string, currentSize uint64) {
	if kind != "vod" || Current() == nil {
		return
	}
	control.DropReplacedVodLocally(logger, hash, currentSize)
}

// relayCacheScanInterval bounds how often a lifecycle report rescans the
// relay block caches; reports in between carry the last scan.
const relayCacheScanInterval = 30 * time.Second

var relayCacheScan struct {
	mu     sync.Mutex
	at     time.Time
	caches []*ipcpb.RelayCachedAsset
}

// captureRelayCaches is the relay block caches this node holds, for its
// lifecycle report.
func captureRelayCaches(storagePath string, now time.Time) []*ipcpb.RelayCachedAsset {
	relayCacheScan.mu.Lock()
	defer relayCacheScan.mu.Unlock()
	if relayCacheScan.at.IsZero() || now.Sub(relayCacheScan.at) >= relayCacheScanInterval {
		relayCacheScan.caches = relay.ScanBlockCaches(storagePath)
		relayCacheScan.at = now
	}
	return relayCacheScan.caches
}
