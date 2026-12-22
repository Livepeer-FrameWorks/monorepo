package state

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func benchNodes(b *testing.B, literal bool) *StreamStateManager {
	previous := nodeHostAddrs
	nodeHostAddrs = &hostAddrCache{ttl: time.Hour, timeout: time.Second, entries: map[string]hostAddrEntry{},
		lookup: func(_ context.Context, host string) ([]string, error) { return []string{"198.51.100.250"}, nil }}
	b.Cleanup(func() { nodeHostAddrs = previous })
	sm := NewStreamStateManager()
	for i := range 1000 {
		id, host := fmt.Sprintf("edge-%d", i), fmt.Sprintf("edge-%d.example.test", i)
		ip := fmt.Sprintf("192.0.%d.%d", i/250, i%250+1)
		if literal {
			host = ip
		} else {
			nodeHostAddrs.entries[host] = hostAddrEntry{addrs: []string{ip}, resolvedAt: time.Now()}
		}
		sm.nodes[id] = &NodeState{NodeID: id, TenantID: fmt.Sprint("tenant-", i%100), BaseURL: "https://" + host + "/view", BinHost: hostToBinary(ip)}
	}
	return sm
}

func BenchmarkNodeAddresses1000(b *testing.B) {
	for _, literal := range []bool{true, false} {
		name := map[bool]string{true: "literal", false: "fqdn"}[literal]
		sm := benchNodes(b, literal)
		b.Run("NodeIDByClientIP/miss/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				sm.NodeIDByClientIP("203.0.113.1")
			}
		})
		b.Run("NodeHasClientIP/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !sm.NodeHasClientIP("edge-999", "192.0.3.250") {
					b.Fatal("no match")
				}
			}
		})
	}
	sm := benchNodes(b, true)
	b.Run("NodeAddressClaims", func(b *testing.B) {
		for b.Loop() {
			sm.NodeAddressClaims()
		}
	})
	b.Run("NodeTenantIDs", func(b *testing.B) {
		for b.Loop() {
			sm.NodeTenantIDs()
		}
	})
}
