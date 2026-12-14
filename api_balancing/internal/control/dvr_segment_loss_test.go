package control

import (
	"context"
	"testing"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Only a retired or evicted node has left its cluster; an offline or
// maintenance node keeps its disk and may still offer its segments.
func TestNodeMembershipFromStatus(t *testing.T) {
	cases := map[string]NodeMembership{
		quartermasterpb.NodeStatusRetired: NodeMembershipRemoved,
		quartermasterpb.NodeStatusEvicted: NodeMembershipRemoved,
		"offline":                         NodeMembershipMember,
		"maintenance":                     NodeMembershipMember,
		"active":                          NodeMembershipMember,
		"":                                NodeMembershipMember,
	}
	for nodeStatus, want := range cases {
		if got := nodeMembershipFromStatus(nodeStatus); got != want {
			t.Errorf("nodeMembershipFromStatus(%q) = %v, want %v", nodeStatus, got, want)
		}
	}
}

// Without a Quartermaster answer there is no proof of removal.
func TestNodeClusterMembership_NoLookupIsUnknown(t *testing.T) {
	prev := quartermasterClient
	quartermasterClient = nil
	t.Cleanup(func() { quartermasterClient = prev })
	if got := NodeClusterMembership(context.Background(), "node-1"); got != NodeMembershipUnknown {
		t.Fatalf("membership without Quartermaster = %v, want unknown", got)
	}
}
