package state

import (
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
)

// viewerEstimateNode is a node with the default 125 MB/s egress budget and
// nothing on its link.
func viewerEstimateNode(t *testing.T) *StreamStateManager {
	t.Helper()
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("node", "https://edge.test", true, nil, nil, "", "", nil)
	return sm
}

func requireIdleNodeAdmitsViewer(t *testing.T, sm *StreamStateManager, stream string) {
	t.Helper()
	estimate := sm.EstimateStreamBandwidth("node", stream)
	allowed, err := sm.ReserveNodeBandwidth(t.Context(), "viewer", "node", stream, BandwidthEgress, estimate)
	if err != nil || !allowed {
		t.Fatalf("idle node refused a viewer estimated at %d B/s: allowed=%v err=%v", estimate, allowed, err)
	}
	// Recording and source placement gate on the snapshot's estimate.
	for _, snap := range sm.GetBalancerSnapshotAtomic().Nodes {
		if link := (capacity.Link{Budget: capacity.DefaultBudget}); snap.NodeID == "node" && !link.Admits(snap.EstBandwidthPerUser) {
			t.Fatalf("snapshot estimate %d B/s excludes the idle node from placement", snap.EstBandwidthPerUser)
		}
	}
}

// The node's upload rate includes recording uploads and replication, so one
// connection during such a peak yields an estimate near the whole link. Once
// the peak is over the node must admit viewers, or nothing would ever correct
// the estimate: it is measured only while someone is connected.
func TestIdleNodeAdmitsViewersAfterAnUploadPeak(t *testing.T) {
	const peak = 120_000_000
	t.Run("last viewer left", func(t *testing.T) {
		sm := viewerEstimateNode(t)
		sm.ReconcileVirtualViewers("node", 1, peak)
		sm.ReconcileVirtualViewers("node", 0, 400_000)
		requireIdleNodeAdmitsViewer(t, sm, "stream")
		if got := sm.GetNodeState("node").EstBandwidthPerUser; got != 0 {
			t.Fatalf("estimate of a node without viewers = %d, want none", got)
		}
	})
	t.Run("node reports to another replica", func(t *testing.T) {
		sm := viewerEstimateNode(t)
		sm.ReconcileVirtualViewers("node", 1, 5_000_000)
		sm.mu.Lock()
		sm.nodes["node"].LastPollTime = time.Now().Add(-viewerEstimateLifetime - time.Second)
		sm.mu.Unlock()
		if got := sm.EstimateStreamBandwidth("node", "stream"); got >= 5_000_000 {
			t.Fatalf("estimate %d B/s outlived the reports it was measured from", got)
		}
	})
	t.Run("peak still running", func(t *testing.T) {
		sm := viewerEstimateNode(t)
		sm.ReconcileVirtualViewers("node", 1, peak)
		requireIdleNodeAdmitsViewer(t, sm, "stream")
	})
}

// A track's bitrate is a measurement of a few packets when the track is new,
// and the last reported value stays until the next track report.
func TestIdleNodeAdmitsViewersOfAStreamWithAnImplausibleBitrate(t *testing.T) {
	sm := viewerEstimateNode(t)
	sm.mu.Lock()
	sm.streams["stream"] = &StreamState{InternalName: "stream"}
	sm.streams["uhd"] = &StreamState{InternalName: "uhd"}
	sm.streamInstances["stream"] = map[string]*StreamInstanceState{"node": {NodeID: "node", Status: "live", Inputs: 1, Tracks: []StreamTrack{{Type: "video", Bitrate: 900_000}}}}
	sm.streamInstances["uhd"] = map[string]*StreamInstanceState{"node": {NodeID: "node", Status: "live", Inputs: 1, Tracks: []StreamTrack{{Type: "video", Bitrate: 80_000}}}}
	sm.mu.Unlock()
	requireIdleNodeAdmitsViewer(t, sm, "stream")
	if got, want := sm.EstimateStreamBandwidth("node", "uhd"), capacity.EstimateFromTopBitrateKbps(80_000); got != want {
		t.Fatalf("80 Mbit/s stream estimated at %d B/s, want %d", got, want)
	}
}
