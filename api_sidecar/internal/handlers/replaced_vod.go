package handlers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/leases"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// stopMistStream ends a stream on this node's MistServer with all its viewers.
var stopMistStream = nukeMistStream

func nukeMistStream(name string) error {
	return mist.NewClient(logger, appconfig.MistClient()).NukeStream(name)
}

// DropReplacedVOD removes what this node holds of a previous version of a
// VOD that was replaced under the same hash (a chapter finalized again, or
// media an operator repaired): every canonical copy whose size is not
// currentSize, with its .dtsh and .gop, a .dtsh or .gop whose media file is
// not here, and the relay's block caches and resolutions of the hash, which
// carry no version. A canonical copy of the current size, a .partial fill
// and staging files stay. Unlike DeleteVOD it records no deletion of the
// artifact, so a later finalize of the chapter on this node is not refused,
// and it queues nothing. The result says what went and what the node still
// holds. The relay learns the current size first, so it serves no copy of
// another size even when the drop is refused.
//
// Leases do not keep a previous version: a stream holding it serves media
// the asset no longer has. Unless this node holds a canonical copy of the
// current size, every stream that holds one of the files or reads the VOD
// through the relay is stopped, so its viewers reconnect to the current
// media, and the files are removed although those streams' leases still name
// them. Only a boot whose first Mist reconciliation has not run yet, which
// cannot tell which streams hold the files, leaves them for Foghorn to ask
// again.
func (h *Handlers) DropReplacedVOD(vodHash string, currentSize uint64) (control.ReplacedVodDrop, error) {
	return h.DropReplacedVODVersion(vodHash, currentSize, "")
}

// DropReplacedVODVersion is DropReplacedVOD for a replace that names the
// current version's stored object as well. A whole copy on a node is written
// by the node itself and records no stored object, so it cannot be shown to be
// that object: with objectVersion set, a copy of the current size goes too, as
// a repair can keep the byte count. Block caches go in either case.
func (h *Handlers) DropReplacedVODVersion(vodHash string, currentSize uint64, objectVersion string) (control.ReplacedVodDrop, error) {
	var result control.ReplacedVodDrop
	noteRelayCurrentVersion("vod", vodHash, currentSize)
	matches, err := h.assetLocalPaths(vodHash)
	if err != nil {
		return result, err
	}
	if !leases.IsDestructiveCleanupAllowed() {
		result.HeldSizeBytes, result.RelayCacheBytes = heldCopies(vodHash, matches)
		return result, leases.ErrLeaseHeld
	}
	var paths []string
	holdsCurrent := false
	dropped := false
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
			uint64(info.Size()) == currentSize && objectVersion == "":
			holdsCurrent = true
			result.HeldSizeBytes = currentSize
		case info.Mode().IsRegular() && !strings.Contains(strings.TrimPrefix(name, vodHash+"."), "."):
			dropped = true
			paths = append(paths, p)
			for _, sidecar := range []string{p + ".dtsh", p + ".gop"} {
				if _, sideErr := os.Stat(sidecar); sideErr == nil {
					paths = append(paths, sidecar)
				}
			}
		case info.Mode().IsRegular():
			// An index without its media file was cached or built while the
			// relay read a previous version, and nothing on it names that version.
			if mediaPath, sidecar := sidecarMediaPath(p); sidecar && !isRegularFile(mediaPath) {
				paths = append(paths, p)
			}
		}
	}
	var streams []string
	if dropped || !holdsCurrent {
		streams = holdingStreams(vodHash, paths)
	}
	if len(paths) == 0 && len(streams) == 0 {
		return result, nil
	}
	for _, stream := range streams {
		if stopErr := stopMistStream(stream); stopErr != nil {
			logger.WithError(stopErr).WithFields(logging.Fields{"vod_hash": vodHash, "stream": stream}).
				Warn("Could not stop a stream that holds a previous version of a replaced VOD")
			held, relayBytes := heldCopies(vodHash, matches)
			result.HeldSizeBytes, result.RelayCacheBytes = held, relayBytes
			return result, fmt.Errorf("stop stream %s that holds the previous version: %w", stream, stopErr)
		}
	}
	for _, p := range paths {
		size := pathSize(p)
		if rmErr := os.RemoveAll(p); rmErr != nil {
			logger.WithError(rmErr).WithField("file", p).Warn("Failed to remove a previous version of a replaced VOD")
			result.HeldSizeBytes, result.RelayCacheBytes = heldCopies(vodHash, matches)
			return result, rmErr
		}
		result.FreedBytes += size
		result.Removed = true
	}
	result.Dropped = dropped
	forgetRelayResolutions("vod", vodHash)
	if dropped {
		forgetArtifact(vodHash)
		logger.WithFields(logging.Fields{
			"vod_hash":           vodHash,
			"current_size_bytes": currentSize,
			"freed_bytes":        result.FreedBytes,
		}).Info("Dropped a previous version of a replaced VOD")
	}
	return result, nil
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// heldCopies is what of paths, the local files of vodHash, still exists: the
// size of a whole copy (the largest when there are several) and the bytes of
// its relay block caches.
func heldCopies(vodHash string, paths []string) (wholeSize, relayCacheBytes uint64) {
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		name := filepath.Base(p)
		switch {
		case info.IsDir() && strings.HasSuffix(name, ".blocks"):
			relayCacheBytes += pathSize(p)
		case info.Mode().IsRegular() && !strings.Contains(strings.TrimPrefix(name, vodHash+"."), "."):
			wholeSize = max(wholeSize, uint64(info.Size())) //nolint:gosec // file sizes are non-negative
		}
	}
	return wholeSize, relayCacheBytes
}

// holdingStreams lists the streams that hold one of the paths or whose source
// lease names the VOD: a stream that reads it through the relay holds no copy
// here, but its input loaded the version it started with.
func holdingStreams(vodHash string, paths []string) []string {
	tracker := leases.GlobalTracker()
	streams := tracker.StreamsHoldingPaths(paths)
	for _, stream := range tracker.StreamsHoldingAsset(leases.AssetKey{Type: "vod", Hash: vodHash}) {
		if !slices.Contains(streams, stream) {
			streams = append(streams, stream)
		}
	}
	slices.Sort(streams)
	return streams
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
