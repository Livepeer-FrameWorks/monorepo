package control

import (
	"context"
	"strings"
)

// LocalSourcePullURL records that destNodeID pulls runtimeName from
// sourceNodeID, two nodes of this cell, and returns raw with that pull's source
// credential. The source node's Foghorn then admits the DTSC connection as this
// pull (AcceptedOutboundPull) and not as a viewer. The pull keeps the source's
// runtime name on the destination, as a recording's writer and a same-cell
// /source pull do.
//
// ok is false, and raw is returned unchanged, when the pull cannot be bound:
// the stream has no current source on sourceNodeID in this cell, the runtime
// name is not that source's, or destNodeID already has another pull of the
// stream recorded. The source then evaluates the connection as a viewer.
func LocalSourcePullURL(ctx context.Context, tenantID, runtimeName, sourceNodeID, destNodeID, raw string) (string, bool) {
	r := StreamRegistryInstance
	tenantID, runtimeName = strings.TrimSpace(tenantID), strings.TrimSpace(runtimeName)
	sourceNodeID, destNodeID = strings.TrimSpace(sourceNodeID), strings.TrimSpace(destNodeID)
	if r == nil || tenantID == "" || runtimeName == "" || strings.HasPrefix(runtimeName, "dvr+") ||
		sourceNodeID == "" || destNodeID == "" || sourceNodeID == destNodeID {
		return raw, false
	}
	sourceCluster, destCluster := registeredCluster(sourceNodeID), registeredCluster(destNodeID)
	base := SourcePullBaseURL(raw)
	if sourceCluster == "" || destCluster == "" || base == "" || base != raw {
		return raw, false
	}
	internalName := sourceInternalKey(runtimeName)
	entry, found, err := r.currentSourceEntry(ctx, internalName)
	if err != nil || !found || entry.TenantID != tenantID {
		return raw, false
	}
	loc, _ := entry.LocalLocation(r.clusterID)
	pull := OutboundPull{TenantID: tenantID, SourceMediaClusterID: sourceCluster, SourceNodeID: sourceNodeID,
		DestClusterID: destCluster, DestNodeID: destNodeID, DTSCURL: base}
	configured := false
	switch {
	case loc.SourceActive && loc.OwnerNodeID == sourceNodeID && loc.SourceGeneration != "":
		if loc.SourceRuntimeName != "" && loc.SourceRuntimeName != runtimeName {
			return raw, false
		}
		pull.SourceGeneration, pull.SourceRevision, pull.SourceLeaseEpoch = loc.SourceGeneration, loc.SourceRevision, loc.SourceLeaseEpoch
		pull.SourceRuntimeName, pull.DestRuntimeName = loc.SourceRuntimeName, loc.SourceRuntimeName
	case entry.IngestMode == IngestPull || entry.IngestMode == IngestMistNative:
		pull.ConfiguredSource, configured = true, true
	default:
		return raw, false
	}
	recorded, err := r.recordOutboundPull(ctx, internalName, pull, configured, true)
	if err != nil {
		return raw, false
	}
	credentialed, err := SourcePullURL(raw, runtimeName, recorded)
	if err != nil {
		return raw, false
	}
	return credentialed, true
}
