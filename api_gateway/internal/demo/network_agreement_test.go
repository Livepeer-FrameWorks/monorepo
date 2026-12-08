package demo

import (
	"testing"

	"frameworks/api_gateway/graph/model"
)

// The public network explorer reads the demo networkStatus for its map and the
// demo summary for its counters; both must describe the same network.
func TestDemoNetworkStatusAndSummaryAgree(t *testing.T) {
	status := GenerateNetworkStatus()
	nodes, healthy := map[string]int{}, map[string]int{}
	for _, n := range status.Nodes {
		nodes[n.ClusterID]++
		if n.Status == "active" {
			healthy[n.ClusterID]++
		}
	}
	var streams, viewers int
	var totalNodes, healthyNodes int
	for _, c := range status.Clusters {
		if c.NodeCount != nodes[c.ClusterID] || c.HealthyNodeCount != healthy[c.ClusterID] {
			t.Errorf("cluster %s reports %d/%d nodes, its node list has %d/%d", c.ClusterID, c.HealthyNodeCount, c.NodeCount, healthy[c.ClusterID], nodes[c.ClusterID])
		}
		streams += c.CurrentStreams
		viewers += c.CurrentViewers
		totalNodes += c.NodeCount
		healthyNodes += c.HealthyNodeCount
	}
	if status.TotalNodes != totalNodes || status.HealthyNodes != healthyNodes {
		t.Errorf("networkStatus totals %d/%d, clusters add up to %d/%d", status.HealthyNodes, status.TotalNodes, healthyNodes, totalNodes)
	}
	for _, window := range model.AllNetworkSummaryWindow {
		summary := GeneratePublicNetworkSummary(window)
		live := summary.Live
		if live.ActiveBroadcasters == nil || *live.ActiveBroadcasters < 1 || *live.ActiveBroadcasters > live.Streams {
			t.Errorf("%s live broadcasters = %v, want between 1 and the %d live streams", window, live.ActiveBroadcasters, live.Streams)
		}
		totals := summary.Totals
		if totals.ActiveBroadcasters < *live.ActiveBroadcasters || totals.ActiveAccounts < totals.ActiveBroadcasters {
			t.Errorf("%s window broadcasters=%d accounts=%d, want live <= broadcasters <= accounts", window, totals.ActiveBroadcasters, totals.ActiveAccounts)
		}
		for _, p := range summary.Series {
			if p.ActiveBroadcasters > totals.ActiveBroadcasters {
				t.Errorf("%s point %v has %d broadcasters, more than the window's %d", window, p.Ts, p.ActiveBroadcasters, totals.ActiveBroadcasters)
			}
		}
		if live.NodesHealthy != status.HealthyNodes || live.NodesTotal != status.TotalNodes {
			t.Errorf("%s summary nodes %d/%d, networkStatus %d/%d", window, live.NodesHealthy, live.NodesTotal, status.HealthyNodes, status.TotalNodes)
		}
		if live.Clusters != len(status.Clusters) || live.Streams != streams || live.Viewers != viewers {
			t.Errorf("%s summary clusters=%d streams=%d viewers=%d, networkStatus %d/%d/%d", window, live.Clusters, live.Streams, live.Viewers, len(status.Clusters), streams, viewers)
		}
	}
}
