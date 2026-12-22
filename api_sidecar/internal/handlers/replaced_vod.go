package handlers

import (
	"os"
	"path/filepath"
	"strings"

	"frameworks/api_sidecar/internal/leases"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// DropReplacedVOD removes what this node holds of a previous version of a VOD
// that was replaced under the same hash (a chapter finalized again): every
// canonical copy whose size is not currentSize, with its .dtsh and .gop, and
// the relay's block caches of the hash, which carry no version. A canonical
// copy of the current size, a .partial fill and staging files stay. Unlike
// DeleteVOD it records no deletion of the artifact, so a later finalize of the
// chapter on this node is not refused, and it queues nothing: a copy kept by a
// lease or paused cleanup stays until Foghorn asks again. dropped reports
// whether a canonical copy went.
func (h *Handlers) DropReplacedVOD(vodHash string, currentSize uint64) (freed uint64, dropped bool, err error) {
	if !leases.IsDestructiveCleanupAllowed() {
		return 0, false, leases.ErrLeaseHeld
	}
	if tracker := leases.GlobalTracker(); tracker != nil && tracker.DegradedVodCleanupActive() {
		return 0, false, leases.ErrLeaseHeld
	}
	matches, err := h.assetLocalPaths(vodHash)
	if err != nil {
		return 0, false, err
	}
	var paths []string
	for _, p := range matches {
		info, statErr := os.Stat(p)
		if statErr != nil {
			continue
		}
		name := filepath.Base(p)
		switch {
		case info.IsDir() && strings.HasSuffix(name, ".blocks"):
			paths = append(paths, p)
		case info.Mode().IsRegular() && !strings.Contains(strings.TrimPrefix(name, vodHash+"."), ".") &&
			uint64(info.Size()) != currentSize:
			dropped = true
			paths = append(paths, p)
			for _, sidecar := range []string{p + ".dtsh", p + ".gop"} {
				if _, sideErr := os.Stat(sidecar); sideErr == nil {
					paths = append(paths, sidecar)
				}
			}
		}
	}
	if len(paths) == 0 {
		return 0, false, nil
	}
	freed, leaseHeld := deleteAssetPaths("vod", vodHash, paths)
	if leaseHeld {
		return freed, false, leases.ErrLeaseHeld
	}
	if dropped {
		forgetArtifact(vodHash)
		logger.WithFields(logging.Fields{
			"vod_hash":           vodHash,
			"current_size_bytes": currentSize,
			"freed_bytes":        freed,
		}).Info("Dropped a previous version of a replaced VOD")
	}
	return freed, dropped, nil
}
