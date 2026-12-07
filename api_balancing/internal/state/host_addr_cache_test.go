package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Staging: an intermittent Livepeer auth node_mismatch for a known edge. The
// edge's FQDN was resolved on every request inside a shared 500 ms budget.
// Resolved addresses are now cached, and a failed refresh keeps the last ones.
func TestNodeIDByClientIPUsesCachedHostAddresses(t *testing.T) {
	calls := 0
	failing := false
	previous := nodeHostAddrs
	nodeHostAddrs = &hostAddrCache{
		ttl:     time.Minute,
		timeout: time.Second,
		entries: map[string]hostAddrEntry{},
		lookup: func(context.Context, string) ([]string, error) {
			calls++
			if failing {
				return nil, errors.New("dns timeout")
			}
			return []string{"192.0.2.24"}, nil
		},
	}
	t.Cleanup(func() { nodeHostAddrs = previous })

	sm := NewStreamStateManager()
	sm.nodes["edge-us"] = &NodeState{NodeID: "edge-us", BaseURL: "https://edge-us.example.test"}

	if got := sm.NodeIDByClientIP("192.0.2.24"); got != "edge-us" {
		t.Fatalf("first lookup = %q, want edge-us", got)
	}
	failing = true
	if got := sm.NodeIDByClientIP("192.0.2.24"); got != "edge-us" || calls != 1 {
		t.Fatalf("cached lookup = %q after %d DNS calls, want edge-us after 1", got, calls)
	}
	// Past the TTL a failed refresh keeps the last known addresses.
	entry := nodeHostAddrs.entries["edge-us.example.test"]
	entry.resolvedAt = time.Now().Add(-time.Hour)
	nodeHostAddrs.entries["edge-us.example.test"] = entry
	if got := sm.NodeIDByClientIP("192.0.2.24"); got != "edge-us" {
		t.Fatalf("lookup after a failed refresh = %q, want edge-us", got)
	}
	if got := sm.NodeIDByClientIP("198.51.100.9"); got != "" {
		t.Fatalf("unknown IP = %q, want none", got)
	}
}

// With DNS down, every request that matches no node used to wait on one
// lookup per FQDN node. A failed lookup is remembered for a while, with or
// without addresses from an earlier success.
func TestNodeIDByClientIPDoesNotRepeatFailedLookups(t *testing.T) {
	calls := map[string]int{}
	previous := nodeHostAddrs
	nodeHostAddrs = &hostAddrCache{
		ttl:     time.Minute,
		timeout: time.Second,
		entries: map[string]hostAddrEntry{},
		lookup: func(_ context.Context, host string) ([]string, error) {
			calls[host]++
			if host == "edge-ok.example.test" && calls[host] == 1 {
				return []string{"192.0.2.30"}, nil
			}
			return nil, errors.New("dns down")
		},
	}
	t.Cleanup(func() { nodeHostAddrs = previous })

	sm := NewStreamStateManager()
	sm.nodes["edge-down"] = &NodeState{NodeID: "edge-down", BaseURL: "https://edge-down.example.test"}
	sm.nodes["edge-ok"] = &NodeState{NodeID: "edge-ok", BaseURL: "https://edge-ok.example.test"}

	if got := sm.NodeIDByClientIP("192.0.2.30"); got != "edge-ok" {
		t.Fatalf("first lookup = %q, want edge-ok", got)
	}
	entry := nodeHostAddrs.entries["edge-ok.example.test"]
	entry.resolvedAt = time.Now().Add(-time.Hour)
	nodeHostAddrs.entries["edge-ok.example.test"] = entry

	for i := 0; i < 3; i++ {
		if got := sm.NodeIDByClientIP("198.51.100.9"); got != "" {
			t.Fatalf("unmatched IP = %q, want none", got)
		}
	}
	if calls["edge-down.example.test"] != 1 || calls["edge-ok.example.test"] != 2 {
		t.Fatalf("lookups = %v, want one failed lookup per host to be remembered", calls)
	}
	if got := sm.NodeIDByClientIP("192.0.2.30"); got != "edge-ok" {
		t.Fatalf("lookup after a failed refresh = %q, want the last known edge-ok", got)
	}
}

// An unspecified client address is unknown and names no node, even a node
// that reports an unspecified address itself.
func TestNodeIDByClientIPIgnoresUnspecifiedAddresses(t *testing.T) {
	sm := NewStreamStateManager()
	sm.nodes["edge-any"] = &NodeState{NodeID: "edge-any", BaseURL: "https://0.0.0.0:4242"}
	for _, ip := range []string{"0.0.0.0", "::"} {
		if got := sm.NodeIDByClientIP(ip); got != "" {
			t.Fatalf("NodeIDByClientIP(%q) = %q, want none", ip, got)
		}
	}
}

func TestSameKnownHost(t *testing.T) {
	ip := hostToBinary("192.0.2.1")
	cases := []struct {
		name string
		a, b [16]byte
		want bool
	}{
		{"same IP", ip, hostToBinary("192.0.2.1"), true},
		{"different IP", ip, hostToBinary("192.0.2.2"), false},
		{"both unknown", [16]byte{}, [16]byte{}, false},
		{"one unknown", ip, [16]byte{}, false},
		{"both unspecified v4", hostToBinary("0.0.0.0"), hostToBinary("0.0.0.0"), false},
		{"both unspecified v6", hostToBinary("::"), hostToBinary("::"), false},
	}
	for _, c := range cases {
		if got := SameKnownHost(c.a, c.b); got != c.want {
			t.Errorf("%s: SameKnownHost = %v, want %v", c.name, got, c.want)
		}
	}
}
