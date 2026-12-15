package handlers

import (
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
)

// TestGetTotalViewers pins the per-node viewer aggregation: the total is the sum
// of Viewers across every stream summary on the node, with an empty node
// summing to zero.
func TestGetTotalViewers(t *testing.T) {
	cases := []struct {
		name string
		node state.EnhancedBalancerNodeSnapshot
		want uint64
	}{
		{"no streams", state.EnhancedBalancerNodeSnapshot{}, 0},
		{
			name: "sums across streams",
			node: state.EnhancedBalancerNodeSnapshot{Streams: map[string]state.BalancerStreamSummary{
				"a": {Viewers: 3},
				"b": {Viewers: 5},
				"c": {Viewers: 0},
			}},
			want: 8,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := getTotalViewers(tc.node); got != tc.want {
				t.Fatalf("getTotalViewers = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestSummarizePullPlacementRejects pins the human-readable rendering of pull
// placement rejections: each reason code maps to its own phrasing (with the
// cluster id quoted where relevant), unknown reasons fall through to a generic
// "rejected" line, and multiple rejects join with "; ". An empty slice is "".
func TestSummarizePullPlacementRejects(t *testing.T) {
	cases := []struct {
		name    string
		rejects []pullsource.PlacementReject
		want    string
	}{
		{"empty", nil, ""},
		{
			name:    "empty for private",
			rejects: []pullsource.PlacementReject{{Reason: pullsource.PlacementRejectEmptyForPrivate}},
			want:    "private/multicast source has no allowed_cluster_ids configured",
		},
		{
			name:    "unknown cluster quotes id",
			rejects: []pullsource.PlacementReject{{ClusterID: "edge-1", Reason: pullsource.PlacementRejectUnknownCluster}},
			want:    `cluster "edge-1" is not in allowed_cluster_ids`,
		},
		{
			name:    "missing private capability quotes id",
			rejects: []pullsource.PlacementReject{{ClusterID: "edge-2", Reason: pullsource.PlacementRejectMissingPrivateCapability}},
			want:    `cluster "edge-2" does not allow private pull sources`,
		},
		{
			name:    "unknown reason falls through to generic",
			rejects: []pullsource.PlacementReject{{ClusterID: "edge-3", Reason: pullsource.PlacementRejectReason("weird")}},
			want:    `cluster "edge-3" rejected: weird`,
		},
		{
			name: "multiple joined with semicolon",
			rejects: []pullsource.PlacementReject{
				{ClusterID: "edge-1", Reason: pullsource.PlacementRejectUnknownCluster},
				{ClusterID: "edge-2", Reason: pullsource.PlacementRejectMissingPrivateCapability},
			},
			want: `cluster "edge-1" is not in allowed_cluster_ids; cluster "edge-2" does not allow private pull sources`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := summarizePullPlacementRejects(tc.rejects); got != tc.want {
				t.Fatalf("summarizePullPlacementRejects = %q, want %q", got, tc.want)
			}
		})
	}
}
