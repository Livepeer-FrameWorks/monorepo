package control

import (
	"encoding/json"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
)

// A replica that holds no node connection now may still keep counts from when
// it did; it is read because it publishes its report with its relay address.
// A replica whose report stopped being refreshed is not asked, as it lost its
// counts when it stopped.
func TestPlaybackPeersIncludeReplicasWithoutNodeConnections(t *testing.T) {
	store, mr := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "foghorn-1", "foghorn-1:18019", nil))
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	publish := func(replica, addr string, at time.Time) {
		t.Helper()
		report, err := json.Marshal(map[string]any{"replica_id": replica, "observed_at": at, "relay_addr": addr})
		if err != nil {
			t.Fatal(err)
		}
		mr.HSet("{test-cluster}:inventory_diagnostics", replica, string(report))
	}
	now := time.Now().UTC()
	publish("foghorn-1", "foghorn-1:18019", now)
	publish("foghorn-2", "foghorn-2:18019", now.Add(-20*time.Second))
	publish("foghorn-3", "foghorn-3:18019", now.Add(-5*time.Minute))
	publish("foghorn-4", "", now)

	peers, err := PlaybackPeers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []PlaybackPeer{{InstanceID: "foghorn-2", Addr: "foghorn-2:18019"}}
	if len(peers) != len(want) || peers[0] != want[0] {
		t.Fatalf("peers = %+v, want %+v", peers, want)
	}
}

// A node's connection owner is read also when it publishes no report, as a
// replica of an older release does.
func TestPlaybackPeersKeepConnectionOwnersWithoutReport(t *testing.T) {
	store, _ := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "foghorn-1", "foghorn-1:18019", nil))
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("edge", "https://edge.example", true, nil, nil, "", "", nil)
	sm.TouchNode("edge", true)
	if _, err := store.AcquireConnOwnerFenced(t.Context(), "edge", "foghorn-2", "foghorn-2:18019", 1); err != nil {
		t.Fatal(err)
	}

	peers, err := PlaybackPeers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []PlaybackPeer{{InstanceID: "foghorn-2", Addr: "foghorn-2:18019"}}
	if len(peers) != len(want) || peers[0] != want[0] {
		t.Fatalf("peers = %+v, want %+v", peers, want)
	}
}
