package handlers

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// A node reports its own base URL, so another node naming the source address
// says nothing about the token's node.
func TestAuthorizeSignedLivepeerLiveJobIgnoresOtherNodesAddressClaims(t *testing.T) {
	const openSession = "66666666-6666-4666-8666-666666666666"
	claimVictimAddress := func(sm *state.StreamStateManager) {
		for _, id := range []string{"rogue-1", "rogue-2", "rogue-3", "rogue-4", "rogue-5", "rogue-6", "rogue-7", "rogue-8"} {
			sm.SetNodeInfo(id, "https://203.0.113.4", true, nil, nil, "", "", nil)
		}
	}
	t.Run("connected node", func(t *testing.T) {
		claimVictimAddress(configureLivepeerAuthNode(t, true, true, false))
		// Map order decided the old answer, so one pass could succeed by luck.
		for range 10 {
			expectLiveAuthSession(t, openSession, "active", false, "")
			got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", liveAuthRequest(t, openSession))
			if reason != "" || got == nil || got.NodeID != "edge-1" {
				t.Fatalf("reason=%q context=%+v, want the token's node authorised", reason, got)
			}
		}
	})
	t.Run("evicted node", func(t *testing.T) {
		configureLivepeerAuthNode(t, true, true, false)
		claimVictimAddress(state.ResetDefaultManagerForTests())
		oldLookup := livepeerSourceNodeRecord
		t.Cleanup(func() { livepeerSourceNodeRecord = oldLookup })
		livepeerSourceNodeRecord = func(context.Context, string) (*quartermasterpb.InfrastructureNode, error) {
			external := "203.0.113.4"
			return &quartermasterpb.InfrastructureNode{NodeId: "edge-1", ClusterId: "edge-cell", NodeType: "edge", ExternalIp: &external}, nil
		}
		expectLiveAuthSession(t, openSession, "active", false, "")
		if got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", liveAuthRequest(t, openSession)); reason != "" || got == nil {
			t.Fatalf("reason=%q context=%+v, want the recorded address authorised", reason, got)
		}
	})
}
