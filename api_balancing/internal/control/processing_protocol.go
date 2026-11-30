package control

import "context"

// NodeProcessingProtocolOK uses authenticated registration metadata shared with
// the connection owner. Unknown ownership is checked by the final owning send.
func NodeProcessingProtocolOK(ctx context.Context, nodeID string) (supported, known bool) {
	features, known := NodeControlFeatures(ctx, nodeID)
	return features.ProcessingTenantEcho, known
}

// NodeControlFeatures returns the capabilities of the node's current control connection, whichever instance
// of the cell holds it. known is false when the cell has no version for it; a failed lookup is known and
// supports nothing.
func NodeControlFeatures(ctx context.Context, nodeID string) (features ControlFeatures, known bool) {
	if store := GetRedisStore(); store != nil {
		owner, protocol, err := store.GetConnOwnerProtocol(ctx, nodeID)
		if err != nil {
			return ControlFeatures{}, true
		}
		if owner.InstanceID != "" && protocol.Fence > 0 {
			return ControlFeaturesForProtocol(protocol.ProtocolVersion), true
		}
		return ControlFeatures{}, false
	}
	if session, ok := currentNodeSession(nodeID); ok {
		return ControlFeaturesForProtocol(session.ProtocolVersion), true
	}
	return ControlFeatures{}, false
}
