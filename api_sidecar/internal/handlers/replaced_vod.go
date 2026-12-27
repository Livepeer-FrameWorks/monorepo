package handlers

import (
	"os"
	"path/filepath"
	"strings"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/leases"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// stopMistStream ends a stream on this node's MistServer with all its viewers.
var stopMistStream = func(name string) error {
	return mist.NewClient(logger, appconfig.MistClient()).NukeStream(name)
}

// DropReplacedVOD removes what this node holds of a previous version of a VOD
// that was replaced under the same hash (a chapter finalized again, or media
// an operator repaired): every canonical copy whose size is not currentSize,
// with its .dtsh and .gop, and the relay's block caches and resolutions of the
// hash, which carry no version. A canonical copy of the current size, a
// .partial fill and staging files stay. Unlike DeleteVOD it records no
// deletion of the artifact, so a later finalize of the chapter on this node is
// not refused, and it queues nothing. dropped reports whether a canonical copy
// went.
//
// Leases do not keep a previous version: a stream holding it serves media the
// asset no longer has. The streams that hold one of the files are stopped, so
// their viewers reconnect to the current media, and the files are removed
// although those streams' leases still name them. Only a boot whose first Mist
// reconciliation has not run yet, which cannot tell which streams hold the
// files, leaves them for Foghorn to ask again.
func (h *Handlers) DropReplacedVOD(vodHash string, currentSize uint64) (freed uint64, dropped bool, err error) {
	if !leases.IsDestructiveCleanupAllowed() {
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
	if dropped {
		for _, stream := range leases.GlobalTracker().StreamsHoldingPaths(paths) {
			if stopErr := stopMistStream(stream); stopErr != nil {
				logger.WithError(stopErr).WithFields(logging.Fields{"vod_hash": vodHash, "stream": stream}).
					Warn("Could not stop a stream that holds a previous version of a replaced VOD")
				return 0, false, stopErr
			}
		}
	}
	for _, p := range paths {
		size := pathSize(p)
		if rmErr := os.RemoveAll(p); rmErr != nil {
			logger.WithError(rmErr).WithField("file", p).Warn("Failed to remove a previous version of a replaced VOD")
			return freed, false, rmErr
		}
		freed += size
	}
	forgetRelayResolutions("vod", vodHash)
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

// pathSize is the size of a file, or of every file under a directory.
func pathSize(path string) uint64 {
	var total uint64
	_ = filepath.Walk(path, func(_ string, fi os.FileInfo, walkErr error) error { //nolint:errcheck // a size that cannot be read counts as 0
		if walkErr == nil && fi != nil && !fi.IsDir() {
			total += uint64(fi.Size()) //nolint:gosec // file sizes are non-negative
		}
		return nil
	})
	return total
}
