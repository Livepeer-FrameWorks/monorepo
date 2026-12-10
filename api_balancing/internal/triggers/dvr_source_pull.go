package triggers

import (
	"context"

	"frameworks/api_balancing/internal/control"
)

// localDVRSourcePull binds an in-cell edge pull to the same per-attempt
// credential and fresh recording-owner check used for cross-cell pulls.
func (p *Processor) localDVRSourcePull(ctx context.Context, runtimeName string, recording *control.DVRArtifactDispatch, destinationNode string) string {
	registry := control.StreamRegistryInstance
	if recording == nil || registry == nil || runtimeName != "dvr+"+recording.InternalName ||
		!control.DVRRecordingSource(ctx, control.GetDB(), recording.TenantID, recording.InternalName, recording.RecordingNode) {
		return ""
	}
	destinationCluster := p.resolveNodeClusterIDWithContext(ctx, destinationNode)
	sourceCluster := p.resolveNodeClusterIDWithContext(ctx, recording.RecordingNode)
	base := control.BuildDTSCURI(recording.RecordingNode, runtimeName, p.logger)
	if destinationCluster == "" || sourceCluster == "" || base == "" {
		return ""
	}
	// Any node's Mist can raise STREAM_SOURCE for a dvr+ name with no viewer
	// behind it, so the puller's own cluster must be one the tenant may be
	// served from, under the same policy as a cross-cell DVR pull.
	if !control.AuthoritativeClusterServableWithPolicy(destinationCluster, recording.TenantID, recording.ClusterPeers, recording.AllowPlatformSharedPlayback) {
		return ""
	}
	pull, err := registry.RecordOutboundPull(ctx, runtimeName, control.OutboundPull{
		TenantID: recording.TenantID, SourceMediaClusterID: sourceCluster, SourceNodeID: recording.RecordingNode,
		DestClusterID: destinationCluster, DestNodeID: destinationNode, DTSCURL: base,
	})
	if err != nil {
		return ""
	}
	credentialed, err := control.SourcePullURL(base, runtimeName, pull)
	if err != nil {
		return ""
	}
	decision := control.DecideRelay(ctx, recording.TenantID, control.LocalRelaySource(recording.RecordingNode), destinationNode)
	result, err := control.RelaySourceURL(ctx, credentialed, decision, control.RelayNeedsLiteral(runtimeName))
	if err != nil || ctx.Err() != nil {
		return ""
	}
	return result
}
