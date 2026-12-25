package control

import (
	"slices"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestBlockedAddressesReachPlatformNodesOnly(t *testing.T) {
	platform, customer := &fakeControlStream{}, &fakeControlStream{}
	t.Cleanup(SetupTestRegistryNodes(map[string]ipcpb.HelmsmanControl_ConnectServer{"platform": platform, "customer": customer}))
	registry.conns["platform"].clusterID = "official-1"
	registry.conns["customer"].clusterID = "customer-1"
	derived, derivedAt, official := platformSharedDerived.Load(), platformSharedDerivedAt.Load(), relayOfficial.Load()
	t.Cleanup(func() {
		platformSharedDerived.Store(derived)
		platformSharedDerivedAt.Store(derivedAt)
		relayOfficial.Store(official)
	})
	relayOfficial.Store(nil)
	sync := func(addresses ...string) { syncBlockedAddresses(t.Context(), addresses, logging.NewLogger()) }

	sync("198.51.100.7")
	if len(customer.sent) != 0 {
		t.Fatalf("customer node got %v before the platform clusters are known", customer.sent)
	}
	applyPlatformSharedRefresh([]*quartermasterpb.InfrastructureCluster{{ClusterId: "official-1", IsPlatformOfficial: true, IsActive: true}})
	sync("198.51.100.7")
	sync("198.51.100.7")
	sync("198.51.100.7", "2001:db8::7")
	sync()

	var lists [][]string
	for _, msg := range platform.sent {
		lists = append(lists, msg.GetBlockedAddresses().GetAddresses())
	}
	want := [][]string{{"198.51.100.7"}, {"198.51.100.7", "2001:db8::7"}, nil}
	if !slices.EqualFunc(lists, want, slices.Equal[[]string]) {
		t.Errorf("platform node got %v, want each changed list once: %v", lists, want)
	}
	if len(customer.sent) != 1 || customer.sent[0].GetBlockedAddresses() == nil || len(customer.sent[0].GetBlockedAddresses().GetAddresses()) != 0 {
		t.Errorf("customer node got %v, want one empty list", customer.sent)
	}
}
