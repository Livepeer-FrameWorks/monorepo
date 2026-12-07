package cmd

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// completionEdgeRolloutSource also answers Foghorn's done proof.
type completionEdgeRolloutSource struct {
	fakeEdgeRolloutSource
	answer *foghorncontrolpb.GetClusterUpdateCompletionResponse
	err    error
	asked  []string
}

func (s *completionEdgeRolloutSource) Completion(_ context.Context, _ string, nodeIDs []string, _ edgeRolloutExpectation) (*foghorncontrolpb.GetClusterUpdateCompletionResponse, error) {
	s.asked = nodeIDs
	return s.answer, s.err
}

// The rollout is converged only when Foghorn's done proof, read from its saved
// rows for every edge, agrees: an edge whose reported versions look done but
// whose saved update is still open is not converged.
func TestRolloutStatusUsesTheDoneProof(t *testing.T) {
	versions := map[string]string{"helmsman": "v0.3.11", "mist": "v3.10.1"}
	src := &completionEdgeRolloutSource{
		fakeEdgeRolloutSource: fakeEdgeRolloutSource{
			exp:      v0311Expectation(),
			enrolled: []string{"edge-1", "edge-2"},
			statuses: []*foghorncontrolpb.NodeUpdateStatus{edgeStatus("edge-1", "idle", "", versions), edgeStatus("edge-2", "idle", "", versions)},
		},
		answer: &foghorncontrolpb.GetClusterUpdateCompletionResponse{Nodes: []*foghorncontrolpb.NodeUpdateCompletion{
			{NodeId: "edge-1", State: "done"}, {NodeId: "edge-2", State: "open", Phase: "warming"},
		}},
	}
	var out bytes.Buffer
	outcome := waitEdgeRollout(context.Background(), &out, src, []string{"media-eu"}, 0, time.Millisecond)
	if outcome.Converged() {
		t.Fatal("converged although the done proof names an open update")
	}
	if !slices.Equal(src.asked, []string{"edge-1", "edge-2"}) {
		t.Fatalf("done proof asked for %q, want every edge", src.asked)
	}

	src.answer = &foghorncontrolpb.GetClusterUpdateCompletionResponse{Done: true, Nodes: []*foghorncontrolpb.NodeUpdateCompletion{
		{NodeId: "edge-1", State: "done"}, {NodeId: "edge-2", State: "done"},
	}}
	if outcome := evaluateEdgeRollout(context.Background(), src, []string{"media-eu"}); !outcome.Converged() {
		t.Fatalf("not converged although the done proof agrees: %+v", outcome)
	}

	// A Foghorn before the done proof answers Unimplemented; the versions decide.
	src.answer, src.err = nil, status.Error(codes.Unimplemented, "unknown method")
	if outcome := evaluateEdgeRollout(context.Background(), src, []string{"media-eu"}); !outcome.Converged() {
		t.Fatalf("an older Foghorn made the rollout unreadable: %+v", outcome)
	}
}
