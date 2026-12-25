package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// A clip is produced on its source node when that node can transcode it, and the processing router places
// the job only on nodes of the clip's origin cluster, whose storage alone may receive the clip
// (authorizeStorageReplication). A source node outside the stream's cluster therefore makes the clip's
// origin its own cluster; with the stream's cluster as origin the job waited as "preferred source node
// unavailable" until the source node was gone. A source cluster that may not hold the tenant's media is
// not adopted: the clip is then produced in the stream's cluster by a node reading the source remotely.
func TestClipProducerOriginIsTheProducingNodesCluster(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	ctx := context.Background()
	capacity := map[string]state.ClassCapacity{mist.ProcessingClassVideoTranscode: {Total: 4}}
	for node, cluster := range map[string]string{"src-same": "stream-cluster", "src-other": "other-cluster", "src-unentitled": "foreign-cluster", "src-unknown": ""} {
		sm.SetNodeConnectionInfo(ctx, node, "h-"+node, "", cluster, nil)
		seedProcessingNode(sm, node, true, capacity)
	}
	orig := clipProducerClusterAccessible
	clipProducerClusterAccessible = func(_ context.Context, cluster, tenant string) bool {
		return tenant == "tenant-a" && cluster != "foreign-cluster"
	}
	t.Cleanup(func() { clipProducerClusterAccessible = orig })

	for _, tt := range []struct {
		source, wantNode, wantOrigin string
	}{
		{"src-same", "src-same", "stream-cluster"},
		{"src-other", "src-other", "other-cluster"},
		{"src-unentitled", "", "stream-cluster"},
		{"src-unknown", "src-unknown", "stream-cluster"},
		{"", "", "stream-cluster"},
	} {
		node, origin := clipProducer(ctx, tt.source, "tenant-a", "stream-cluster")
		if node != tt.wantNode || origin != tt.wantOrigin {
			t.Errorf("source %q: produced on %q with origin %q, want %q with origin %q", tt.source, node, origin, tt.wantNode, tt.wantOrigin)
		}
	}
}
