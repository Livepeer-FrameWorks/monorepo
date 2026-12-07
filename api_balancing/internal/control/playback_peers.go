package control

import (
	"context"
	"fmt"
	"slices"
	"time"

	"frameworks/api_balancing/internal/state"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// PlaybackPeer is another replica of this cell: one that holds the control
// connection of at least one recently seen node.
type PlaybackPeer struct {
	InstanceID string
	Addr       string
}

// playbackPeerNodeWindow is how recently a node must have been seen for its
// connection owner to be asked.
const playbackPeerNodeWindow = 10 * time.Minute

// PlaybackPeers lists the other replicas that own a node connection, from the
// connection owners in Redis. Without the HA relay there are none.
func PlaybackPeers(ctx context.Context) ([]PlaybackPeer, error) {
	if commandRelay == nil || commandRelay.store == nil {
		return nil, nil
	}
	seen := map[string]PlaybackPeer{}
	for _, nodeID := range state.DefaultManager().AliveNodeIDs(playbackPeerNodeWindow) {
		owner, err := commandRelay.store.GetConnOwner(ctx, nodeID)
		if err != nil {
			return nil, fmt.Errorf("read connection owner of %s: %w", nodeID, err)
		}
		if owner.InstanceID == "" || owner.InstanceID == commandRelay.instanceID || owner.GRPCAddr == "" {
			continue
		}
		seen[owner.InstanceID] = PlaybackPeer{InstanceID: owner.InstanceID, Addr: owner.GRPCAddr}
	}
	peers := make([]PlaybackPeer, 0, len(seen))
	for _, peer := range seen {
		peers = append(peers, peer)
	}
	slices.SortFunc(peers, func(a, b PlaybackPeer) int {
		if a.InstanceID < b.InstanceID {
			return -1
		}
		if a.InstanceID > b.InstanceID {
			return 1
		}
		return 0
	})
	return peers, nil
}

type playbackDiagnosisClient interface {
	DiagnosePlayback(context.Context, *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error)
}

// ReadPeerPlayback asks one peer replica for its own counts, over the relay
// pool and its service credential.
func ReadPeerPlayback(ctx context.Context, peer PlaybackPeer, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	if commandRelay == nil || commandRelay.pool == nil {
		return nil, fmt.Errorf("relay: no client pool configured")
	}
	client, err := commandRelay.pool.GetOrCreate(peer.InstanceID, peer.Addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", peer.Addr, err)
	}
	reader, ok := client.(playbackDiagnosisClient)
	if !ok {
		return nil, fmt.Errorf("relay client cannot read playback diagnosis")
	}
	return reader.DiagnosePlayback(ctx, req)
}
