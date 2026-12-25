package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func writeSeed(t *testing.T, peers ...staticPeer) string {
	t.Helper()
	data, err := json.Marshal(staticPeersFile{Version: "seed-v1", Peers: peers})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "static-peers.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func returnedPeer(name, key, address string) *quartermasterpb.InfrastructurePeer {
	return &quartermasterpb.InfrastructurePeer{NodeName: name, PublicKey: key, Endpoint: "198.51.100.1:51820", AllowedIps: []string{address}, KeepAlive: 25}
}

func syncOnce(t *testing.T, seed string, peers ...*quartermasterpb.InfrastructurePeer) (*Agent, *fakeWireguard, *fakeDNS) {
	t.Helper()
	wg, dns := &fakeWireguard{}, &fakeDNS{}
	client := &fakeMeshClient{syncResponses: []meshSyncResult{{resp: &quartermasterpb.InfrastructureSyncResponse{
		WireguardIp: "10.0.0.10", WireguardPort: 51820, Peers: peers,
	}}}}
	agent := newTestAgent(t, client, wg, dns)
	agent.metrics = newTestMetrics()
	agent.staticPeersFile = seed
	agent.sync()
	return agent, wg, dns
}

func appliedAddresses(t *testing.T, wg *fakeWireguard) map[string]string {
	t.Helper()
	if len(wg.applied) == 0 {
		t.Fatal("no network was applied")
	}
	out := map[string]string{}
	for _, p := range wg.applied[len(wg.applied)-1].Peers {
		for _, n := range p.AllowedIPs {
			if other, taken := out[n.String()]; taken {
				t.Fatalf("%s belongs to %s and %s", n.String(), other, p.PublicKey)
			}
			out[n.String()] = p.PublicKey.String()
		}
	}
	return out
}

// The seed file decides which key an address belongs to. A returned peer that
// says otherwise is left out, and the rest of the network is still applied.
func TestSyncKeepsTheSeedsKeyForAnAddress(t *testing.T) {
	seedKey, otherKey, newKey := mustGenPubB64(t), mustGenPubB64(t), mustGenPubB64(t)
	seed := writeSeed(t, staticPeer{Name: "core-2", PublicKey: seedKey, AllowedIPs: []string{"10.0.0.2/32"}, Endpoint: "203.0.113.2:51820"})
	agent, wg, dns := syncOnce(t, seed,
		returnedPeer("elsewhere", otherKey, "10.0.0.2/32"),
		returnedPeer("edge-1", newKey, "10.0.0.3/32"))
	got := appliedAddresses(t, wg)
	if len(got) != 2 || got["10.0.0.2/32"] != seedKey || got["10.0.0.3/32"] != newKey {
		t.Fatalf("applied %v, want 10.0.0.2 for the seed's key and 10.0.0.3 for the returned one", got)
	}
	if _, resolved := dns.updates[len(dns.updates)-1]["elsewhere"]; resolved {
		t.Fatal("the name of a peer that was left out resolves")
	}
	if agent.consecutiveFails.Load() != 0 {
		t.Fatal("one refused peer failed the sync")
	}
	if n := testutil.ToFloat64(agent.metrics.MeshPeersRefused.WithLabelValues("seed_address")); n != 1 {
		t.Fatalf("refused peers = %v, want 1", n)
	}
}

// A key change reaches the seed file before the registry. The new key keeps
// the address while the registry still returns the old one.
func TestSyncAppliesAKeyChangeFromTheSeed(t *testing.T) {
	oldKey, newKey := mustGenPubB64(t), mustGenPubB64(t)
	seed := writeSeed(t, staticPeer{Name: "core-2", PublicKey: newKey, AllowedIPs: []string{"10.0.0.2/32"}, Endpoint: "203.0.113.2:51820"})
	_, wg, _ := syncOnce(t, seed, returnedPeer("core-2", oldKey, "10.0.0.2/32"))
	if got := appliedAddresses(t, wg); got["10.0.0.2/32"] != newKey {
		t.Fatalf("10.0.0.2 belongs to %s, want the seed's new key", got["10.0.0.2/32"])
	}
}

func TestSyncLeavesOutAPeerWithThisMachinesAddress(t *testing.T) {
	otherKey, goodKey := mustGenPubB64(t), mustGenPubB64(t)
	agent, wg, _ := syncOnce(t, "", returnedPeer("other", otherKey, "10.0.0.10/32"), returnedPeer("good", goodKey, "10.0.0.3/32"))
	if got := appliedAddresses(t, wg); len(got) != 1 || got["10.0.0.3/32"] != goodKey {
		t.Fatalf("applied %v, want only 10.0.0.3", got)
	}
	if n := testutil.ToFloat64(agent.metrics.MeshPeersRefused.WithLabelValues("own_address")); n != 1 {
		t.Fatalf("refused peers = %v, want 1", n)
	}
}

// Two returned peers with one address leave nothing to decide by, so the
// network stays as it was.
func TestSyncRefusesTwoReturnedPeersWithOneAddress(t *testing.T) {
	agent, wg, _ := syncOnce(t, "",
		returnedPeer("a", mustGenPubB64(t), "10.0.0.3/32"), returnedPeer("b", mustGenPubB64(t), "10.0.0.3/32"))
	if len(wg.applied) != 0 {
		t.Fatalf("applied %+v, want the previous network kept", wg.applied)
	}
	if n := testutil.ToFloat64(agent.metrics.MeshApplyFailures.WithLabelValues("managed", "policy")); n != 1 {
		t.Fatalf("policy failures = %v, want 1", n)
	}
	if agent.consecutiveFails.Load() != 1 {
		t.Fatal("the refused sync counted as a success")
	}
}

// A saved network is held to the same rule as a returned one, and a saved
// network that cannot be used gives way to the seed.
func TestStartupKeepsTheSeedsKeyForAnAddress(t *testing.T) {
	oldKey, newKey := mustGenPubB64(t), mustGenPubB64(t)
	seed := writeSeed(t, staticPeer{Name: "core-2", PublicKey: newKey, AllowedIPs: []string{"10.0.0.2/32"}, Endpoint: "203.0.113.2:51820"})
	saved := func(peers ...lastKnownPeer) string {
		path := filepath.Join(t.TempDir(), "last_known_mesh.json")
		if err := writeLastKnown(path, &lastKnownMesh{Source: "dynamic", Version: "rev", Peers: peers}); err != nil {
			t.Fatal(err)
		}
		return path
	}
	peer := func(key, address string) lastKnownPeer {
		return lastKnownPeer{Name: "p", PublicKey: key, AllowedIPs: []string{address}, Endpoint: "198.51.100.1:51820", KeepAlive: 25}
	}
	for _, tc := range []struct {
		name  string
		peers []lastKnownPeer
	}{
		{"the saved network has the old key", []lastKnownPeer{peer(oldKey, "10.0.0.2/32")}},
		{"the saved network has both keys", []lastKnownPeer{peer(newKey, "10.0.0.2/32"), peer(oldKey, "10.0.0.2/32")}},
		{"the saved network is unusable", []lastKnownPeer{peer(mustGenPubB64(t), "10.0.0.3/32"), peer(mustGenPubB64(t), "10.0.0.3/32")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wg := &fakeWireguard{}
			agent := newTestAgent(t, nil, wg, &fakeDNS{})
			agent.metrics = newTestMetrics()
			agent.staticPeersFile = seed
			agent.lastKnownPath = saved(tc.peers...)
			agent.applyStartupMesh()
			if got := appliedAddresses(t, wg); len(got) != 1 || got["10.0.0.2/32"] != newKey {
				t.Fatalf("applied %v, want 10.0.0.2 for the seed's key", got)
			}
		})
	}
}

// A seed file that enrollment wrote is what the registry returned on the day
// the machine joined, and nothing updates it. A later answer replaces it.
func TestSyncReplacesAnEnrollmentSeedsKey(t *testing.T) {
	oldKey, newKey := mustGenPubB64(t), mustGenPubB64(t)
	doc := staticPeersFile{Peers: []staticPeer{{Name: "core-2", PublicKey: oldKey, AllowedIPs: []string{"10.0.0.2/32"}, Endpoint: "203.0.113.2:51820"}}}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = SeedContentHash(body)
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(t.TempDir(), "static-peers.json")
	if err := os.WriteFile(seed, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, wg, _ := syncOnce(t, seed, returnedPeer("core-2", newKey, "10.0.0.2/32"))
	if got := appliedAddresses(t, wg); len(got) != 1 || got["10.0.0.2/32"] != newKey {
		t.Fatalf("applied %v, want 10.0.0.2 for the returned key", got)
	}
}
