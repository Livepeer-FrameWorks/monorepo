package federation

import (
	"context"
	"testing"
	"time"
)

// The peers to tell of a replaced artifact version do not depend on the live
// peer map, which is empty while a replica starts and after it loses
// leadership: Quartermaster's peer set, from the leader's last answer or the
// copy stored in Redis, names them. Without either, the set is not known,
// which is not the same as a cell without peers.
func TestNoticePeersOutliveAnEmptyPeerMap(t *testing.T) {
	cache, _ := setupTestCache(t)
	pm := &PeerManager{clusterID: "cell-eu", logger: testLogger(), peers: map[string]*peerState{}, cache: cache}

	if peers, known := pm.NoticePeers(); known || len(peers) != 0 {
		t.Fatalf("before any Quartermaster answer: peers=%v known=%v, want none and not known", peers, known)
	}

	if err := cache.StoreQuartermasterPeerSnapshot(context.Background(), map[string]PeerHint{
		"cell-us": {Addr: "foghorn.us:18019", AlwaysOn: true},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	peers, known := pm.NoticePeers()
	if !known || peers["cell-us"] != "foghorn.us:18019" {
		t.Fatalf("follower with an empty peer map: peers=%v known=%v, want cell-us from the stored peer set", peers, known)
	}

	if err := cache.StoreQuartermasterPeerSnapshot(context.Background(), map[string]PeerHint{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if peers, known := pm.NoticePeers(); !known || len(peers) != 0 {
		t.Fatalf("a cell Quartermaster names no peers for: peers=%v known=%v, want none and known", peers, known)
	}

	leader := &PeerManager{clusterID: "cell-eu", logger: testLogger(), peers: map[string]*peerState{},
		quartermasterHints:            map[string]PeerHint{"cell-ap": {Addr: "foghorn.ap:18019"}, "cell-eu": {Addr: "self"}},
		quartermasterHintsRefreshedAt: time.Now()}
	if peers, known := leader.NoticePeers(); !known || len(peers) != 1 || peers["cell-ap"] != "foghorn.ap:18019" {
		t.Fatalf("leader between disconnect and reconnect: peers=%v known=%v, want cell-ap and not itself", peers, known)
	}
}
