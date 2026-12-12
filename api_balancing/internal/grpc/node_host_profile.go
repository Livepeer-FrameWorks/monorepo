package grpc

import (
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
)

// nodeHostProfileResponse compares the node's host profile report with the
// revision this Foghorn delivers. It is set for every node, so a caller can
// tell a Foghorn that compares (desired_revision > 0) from one that predates
// host profiles (unset).
func nodeHostProfileResponse(node *state.NodeState) *foghorncontrolpb.NodeHostProfile {
	out := &foghorncontrolpb.NodeHostProfile{DesiredRevision: edgehostprofile.Revision}
	if node == nil {
		out.State = string(edgehostprofile.StateNotReported)
		return out
	}
	status := node.HostProfileStatus
	out.State = string(edgehostprofile.Classify(edgehostprofile.Revision, status))
	if status == nil {
		out.Detail = "Helmsman reports no host profile; it predates host profiles"
		return out
	}
	out.NodeDesiredRevision = status.GetDesiredRevision()
	out.AppliedRevision = status.GetAppliedRevision()
	out.Reason = status.GetReason()
	out.Detail = status.GetDetail()
	out.HelperVersion = status.GetHelperVersion()
	out.ReportedAtUnix = status.GetUpdatedAtUnix()
	return out
}
