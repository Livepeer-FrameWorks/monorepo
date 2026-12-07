package balancer

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// An edge's address is unknown (all zeros) on every replica that does not hold
// its control connection, and a client address that is not an IP is unknown
// too. Two unknown addresses are not the same host: source selection must not
// skip such an edge, and a viewer request must not boost it.
func TestGetTopNodesWithScores_UnknownAddressesNeverMatch(t *testing.T) {
	for _, clientIP := range []string{"not-an-ip", "0.0.0.0", "::"} {
		t.Run(clientIP, func(t *testing.T) {
			sm := setupTestManager(t)
			sm.SetWeights(0, 0, 1000, 0, 0)

			addTestNode(t, sm, "node-unknown", "node-unknown", 0, 0, true)
			addTestNode(t, sm, "node-unspecified", "node-unspecified", 0, 0, true)
			sm.SetNodeConnectionInfo(context.Background(), "node-unspecified", "0.0.0.0", "", "", nil)
			sm.UpdateNodeStats("live+x", "node-unknown", 1, 1, 0, 0, false)

			lb := NewLoadBalancer(logging.NewLoggerWithService("test"))
			if _, err := lb.GetTopNodesWithScores(context.Background(), "live+x", 0, 0, nil, clientIP, 1, true); err != nil {
				t.Fatalf("source selection for client %q skipped an edge with an unknown address: %v", clientIP, err)
			}

			nodes, err := lb.GetTopNodesWithScores(context.Background(), "", 0, 0, nil, clientIP, 5, false)
			if err != nil {
				t.Fatalf("viewer selection: %v", err)
			}
			if len(nodes) != 2 || nodes[0].Score != nodes[1].Score {
				t.Fatalf("an unknown address earned the same-host boost for client %q: %+v", clientIP, nodes)
			}
		})
	}
}

// The client address is the request's peer IP. Anything else is unknown and
// is never looked up in DNS: a lookup would stall the routing request and a
// name chosen by the caller says nothing about its host.
func TestClientAddressIsNeverLookedUp(t *testing.T) {
	lb := NewLoadBalancer(logging.NewLoggerWithService("test"))
	got := lb.hostToBinary("localhost")
	if state.KnownHost(got) {
		t.Fatalf("hostToBinary(localhost) = % x, want an unknown address without a DNS lookup", got)
	}
}

// A node that has not reported its base URL has an empty host. An empty host
// names no node.
func TestGetNodeIDByHostNeverMatchesAnEmptyHost(t *testing.T) {
	sm := setupTestManager(t)
	sm.TouchNode("node-without-url", true)
	addTestNode(t, sm, "node-1", "edge-1.example.com", 0, 0, true)

	lb := NewLoadBalancer(logging.NewLoggerWithService("test"))
	if got := lb.GetNodeIDByHost(""); got != "" {
		t.Fatalf("GetNodeIDByHost(\"\") = %q, want no node", got)
	}
}
