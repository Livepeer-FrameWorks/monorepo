package state

import (
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"google.golang.org/protobuf/encoding/protojson"
)

// playbackFormatsJSON encodes a sidecar's typed playback format catalog for
// node_outputs; "" stores none, which is how a sidecar without one persists.
func playbackFormatsJSON(formats *commonpb.PlaybackFormatCatalog) string {
	if formats == nil {
		return ""
	}
	encoded, err := protojson.Marshal(formats)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// PersistedPlaybackFormats rebuilds a node's catalog from node_outputs: the
// stored typed catalog when it decodes, else the stored outputs converted by
// the legacy adapter. It also returns the typed catalog JSON it used.
func PersistedPlaybackFormats(formatsJSON string, outputs map[string]any) (mist.PlaybackFormatCatalog, string) {
	if formatsJSON != "" {
		var formats commonpb.PlaybackFormatCatalog
		if err := protojson.Unmarshal([]byte(formatsJSON), &formats); err == nil {
			return mist.NodePlaybackFormats(&formats, outputs), formatsJSON
		}
	}
	return mist.LegacyPlaybackFormatCatalog(outputs), ""
}

// NodePlaybackFormats is the catalog of a node: the catalog set with its
// outputs, or its outputs converted when a replica without the field wrote
// the node.
func (n *NodeState) NodePlaybackFormats() mist.PlaybackFormatCatalog {
	if n == nil {
		return nil
	}
	if n.PlaybackFormats != nil {
		return n.PlaybackFormats
	}
	return mist.LegacyPlaybackFormatCatalog(n.Outputs)
}

// NodePlaybackFormats is the catalog of the snapshotted node; a snapshot that
// carries no catalog is read from its outputs like a node without one.
func (s EnhancedBalancerNodeSnapshot) NodePlaybackFormats() mist.PlaybackFormatCatalog {
	if s.PlaybackFormats != nil {
		return s.PlaybackFormats
	}
	return mist.LegacyPlaybackFormatCatalog(s.Outputs)
}
