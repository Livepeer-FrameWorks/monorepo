package state

import "testing"

func TestNodeAddressClaims(t *testing.T) {
	sm := NewStreamStateManager()
	connect := func(id, baseURL, peer string) {
		sm.nodes[id] = &NodeState{NodeID: id, BaseURL: baseURL, BinHost: hostToBinary(peer)}
	}
	connect("fqdn", "https://edge.example.test/view", "198.51.100.1")
	connect("same", "https://198.51.100.2/view", "198.51.100.2")
	connect("other", "https://203.0.113.9/view", "198.51.100.3")
	connect("private", "https://10.0.0.4/view", "10.0.0.4")
	connect("unknown-peer", "https://198.51.100.5/view", "")
	connect("dual-stack", "https://[2001:db8::1]/view", "198.51.100.6")
	got := sm.NodeAddressClaims()
	want := map[string]AddressClaim{
		"same": AddressClaimPeer, "other": AddressClaimOther, "private": AddressClaimNotPublic,
		"unknown-peer": AddressClaimPeerUnknown, "dual-stack": AddressClaimOtherFamily,
	}
	if len(got) != len(want) {
		t.Fatalf("claims = %v, want %v", got, want)
	}
	for id, claim := range want {
		if got[id] != claim {
			t.Errorf("%s = %q, want %q", id, got[id], claim)
		}
	}
}
