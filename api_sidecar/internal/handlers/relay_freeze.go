package handlers

import (
	"strings"

	"frameworks/api_sidecar/internal/control"
)

var sendMediaIndexBuilt = control.SendMediaIndexBuilt

// relayFreezeHandoff reports relay-generated .dtsh sidecars, so Foghorn can
// store each one that is new or newer than its stored index. The relay itself
// uploads nothing.
type relayFreezeHandoff struct{}

// NewRelayFreezeHandoff returns the FreezeHandoff implementation used by main.go
// when constructing the relay. Returns an interface so the relay package can
// accept it without importing handlers.
func NewRelayFreezeHandoff() interface {
	OnLocalDtshGenerated(assetKind, assetHash, localPath string, replaced bool)
} {
	return &relayFreezeHandoff{}
}

func (h *relayFreezeHandoff) OnLocalDtshGenerated(kind, hash, localPath string, replaced bool) {
	if logger != nil {
		logger.WithField("asset_kind", kind).
			WithField("asset_hash", hash).
			WithField("local_path", localPath).
			Debug("Relay accepted .dtsh PUT; updating artifact report")
	}
	// Update the artifact heartbeat immediately so Foghorn can request
	// incremental .dtsh sync without waiting for the 60s filesystem scan. It
	// only lists media stored here; an index built from stored media that this
	// node only read is reported on its own.
	markLocalDtshPresent(kind, hash, localPath)
	TriggerArtifactReport()
	if version := localIndexVersion(localPath); version != nil && (kind == "vod" || kind == "clip") {
		if err := sendMediaIndexBuilt(kind, hash, strings.TrimSuffix(localPath, ".dtsh"), *version, replaced); err != nil && logger != nil {
			logger.WithError(err).WithField("asset_hash", hash).Warn("Could not report a rebuilt media index")
		}
	}

	// Keep the storage-pressure path nudged as a secondary backstop.
	TriggerStorageCheck()
}
