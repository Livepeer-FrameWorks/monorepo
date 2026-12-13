package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
)

// A running pull input is a live stream of its tenant on the node that pulls
// it. An operator block (named stop) and a suspension (tenant stop) both reach
// that node with the stream's internal name; Helmsman widens the name to the
// pull+ runtime.
func TestStopsReachTheNodeOfARunningPullInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*FoghornGRPCServer) (*foghorncontrolpb.TerminateTenantStreamsResponse, error)
	}{
		{"operator block", func(s *FoghornGRPCServer) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
			return s.TerminateStreamSessions(context.Background(), &foghorncontrolpb.TerminateStreamSessionsRequest{TenantId: "tenant-1", Reason: "operator_blocked", StreamNames: []string{"pirate"}})
		}},
		{"tenant suspension", func(s *FoghornGRPCServer) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
			return s.TerminateTenantStreams(context.Background(), &foghorncontrolpb.TerminateTenantStreamsRequest{TenantId: "tenant-1", Reason: "account_inactive"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			if err := sm.UpdateStreamFromBuffer("pull+pirate", "pirate", "node-pull", "tenant-1", "FULL", ""); err != nil {
				t.Fatal(err)
			}
			sm.UpdateNodeStats("pirate", "node-pull", 3, 1, 1024, 0, false)
			node := setupLocalRegistry(t, "node-pull")
			server := NewFoghornGRPCServer(nil, logging.NewLogger(), balancer.NewLoadBalancer(logging.NewLogger()), nil, nil, nil, nil, nil)
			resp, err := tc.stop(server)
			if err != nil || resp.GetSessionsTerminated() != 1 || len(resp.GetStreamNames()) != 1 || resp.GetStreamNames()[0] != "pirate" {
				t.Fatalf("stop = %+v, %v; want the pull input stopped on its node", resp, err)
			}
			if len(node.sent) == 0 {
				t.Fatal("the pulling node received no stop")
			}
			stop := node.sent[0].GetStopSessionsRequest()
			if stop.GetTenantId() != "tenant-1" || len(stop.GetStreamNames()) != 1 || stop.GetStreamNames()[0] != "pirate" {
				t.Fatalf("stop request = %+v, want the pull stream by internal name", stop)
			}
		})
	}
}
