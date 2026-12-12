package grpc

import (
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestNodeHostProfileResponseComparesTheReportWithTheDeliveredRevision(t *testing.T) {
	for name, tc := range map[string]struct {
		status    *ipcpb.EdgeHostProfileStatus
		wantState string
	}{
		"Helmsman without host profiles": {status: nil, wantState: "not_reported"},
		"helper missing": {status: &ipcpb.EdgeHostProfileStatus{
			DesiredRevision: edgehostprofile.Revision, State: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED, Reason: "helper_missing",
		}, wantState: "unsupported"},
		"applied": {status: &ipcpb.EdgeHostProfileStatus{
			DesiredRevision: edgehostprofile.Revision, AppliedRevision: edgehostprofile.Revision, State: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_APPLIED, HelperVersion: "v0.3.19",
		}, wantState: "applied"},
		"failed": {status: &ipcpb.EdgeHostProfileStatus{
			DesiredRevision: edgehostprofile.Revision, State: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED, Reason: "resolution_failed",
		}, wantState: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			got := nodeHostProfileResponse(&state.NodeState{NodeID: "edge-1", HostProfileStatus: tc.status})
			if got.GetDesiredRevision() != edgehostprofile.Revision || got.GetState() != tc.wantState {
				t.Fatalf("response = %+v, want desired %d state %s", got, edgehostprofile.Revision, tc.wantState)
			}
			if tc.status != nil && (got.GetReason() != tc.status.GetReason() || got.GetAppliedRevision() != tc.status.GetAppliedRevision() || got.GetHelperVersion() != tc.status.GetHelperVersion()) {
				t.Fatalf("response %+v does not carry the report %+v", got, tc.status)
			}
		})
	}
}
