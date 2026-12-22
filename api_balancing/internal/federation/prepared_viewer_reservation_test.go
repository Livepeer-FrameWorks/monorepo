package federation

import (
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A viewer whose attempt ID already serves another stream is prepared. A full
// node answers with the status every released peer already handles, and keeps
// its cause for a caller in this process.
func TestPreparedViewerReservation(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("edge", "https://edge.test", true, nil, nil, "", "", nil)
	request := func(stream string) *placementpb.PreparePlacementRequest {
		return &placementpb.PreparePlacementRequest{AttemptId: "attempt", NodeId: "edge", Query: &placementpb.CandidateQuery{InternalName: stream}}
	}
	for _, stream := range []string{"first", "second"} {
		if err := reservePreparedViewer(t.Context(), request(stream)); err != nil {
			t.Fatalf("viewer of %s refused on an idle node: %v", stream, err)
		}
	}
	free := (capacity.Link{Budget: capacity.DefaultBudget, Reserved: sm.GetNodeState("edge").AddBandwidth}).Available()
	if ok, err := sm.ReserveNodeBandwidth(t.Context(), "load", "edge", "other", state.BandwidthEgress, free); err != nil || !ok {
		t.Fatalf("fill node: %v %v", ok, err)
	}
	err := reservePreparedViewer(t.Context(), request("third"))
	if status.Code(err) != codes.ResourceExhausted || !errors.Is(err, state.ErrNodeEgressCapacityExhausted) {
		t.Fatalf("full node = %v (code %s), want ResourceExhausted with its cause", err, status.Code(err))
	}
	if got := control.ClassifyViewerPlacementError(err); got != control.ViewerPlacementNotReady {
		t.Fatalf("full node classified %v, want retryable", got)
	}
}
