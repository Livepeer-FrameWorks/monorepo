package state

import "testing"

// A connecting node can choose its reported host, and the state lock is held
// while the host is stored, so only an IP address may be used. A name must not
// be looked up.
func TestSetNodeConnectionInfoLooksUpNoName(t *testing.T) {
	mapped := [16]byte{10: 0xff, 11: 0xff, 12: 203, 13: 0, 14: 113, 15: 4}
	for host, want := range map[string][16]byte{
		"203.0.113.4":        mapped,
		"::ffff:203.0.113.4": mapped,
		"2001:db8::1":        {0: 0x20, 1: 0x01, 2: 0x0d, 3: 0xb8, 15: 1},
		"localhost":          {},
		"127.0.0.1:18090":    {},
	} {
		t.Run(host, func(t *testing.T) {
			sm := ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "node", "198.51.100.1", "", "", nil)
			sm.SetNodeConnectionInfo(t.Context(), "node", host, "tenant", "cluster", nil)
			node := sm.GetNodeState("node")
			if node.BinHost != want {
				t.Errorf("address = % x, want % x", node.BinHost, want)
			}
			if node.TenantID != "tenant" || node.ClusterID != "cluster" {
				t.Errorf("tenant %q and cluster %q were not stored", node.TenantID, node.ClusterID)
			}
		})
	}
}
