package jobs

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

func stubNodesAwaitingChapterFinalize(t *testing.T, nodes []string, err error) {
	t.Helper()
	orig := nodesAwaitingChapterFinalize
	nodesAwaitingChapterFinalize = func(context.Context) ([]string, error) { return nodes, err }
	t.Cleanup(func() { nodesAwaitingChapterFinalize = orig })
}

// A chapter's finalize runs only on its recording origin and waits there for a free processing
// slot, while a thumbnail backfill job may run on any node of the cluster and holds its slot for
// about as long as the asset plays. A backfill job routed to the recording origin while a chapter
// waits there takes the slot the finalize waits for, and the next backfill job takes it again when
// it frees: the recording stays unplayable behind background work. Backfill keeps off a node
// while a chapter awaits its finalize there; other jobs route as before.
func TestThumbnailBackfillKeepsOffANodeWhoseChapterAwaitsFinalize(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	origAccess := clusterAccessibleForTenant
	clusterAccessibleForTenant = func(context.Context, string, string) bool { return true }
	t.Cleanup(func() { clusterAccessibleForTenant = origAccess })

	touchInCluster(sm, "recorder", routeTestCluster)
	setNodeProcessing(sm, "recorder", true, 1, 0) // idle, would win on load
	stubNodesAwaitingChapterFinalize(t, []string{"recorder"}, nil)

	thumbnail := originJob()
	thumbnail.JobType = mist.ProcessingJobTypeThumbnail
	tick := newProcessingTickInventory(true)
	tick.clusters[routeTestCluster] = processingClusterInventory{ids: []string{"recorder"}}
	node, reason, wait := routeProcessingJobWithInventory(context.Background(), thumbnail, tick)
	if node != "" || wait != mist.ProcessingWaitSlots {
		t.Fatalf("thumbnail backfill routed to (%q, %q, wait %q), want it to wait for a slot while the recording origin's chapter awaits its finalize", node, reason, wait)
	}

	transcode := originJob()
	transcode.JobType = "transcode"
	if node, reason := routeProcessingJob(transcode); node != "recorder" {
		t.Fatalf("an upload's transcode routed to (%q, %q), want the recording origin", node, reason)
	}

	touchInCluster(sm, "other", routeTestCluster)
	setNodeProcessing(sm, "other", true, 4, 3) // busier, but no chapter waits on it
	if node, reason := routeProcessingJob(thumbnail); node != "other" {
		t.Fatalf("thumbnail backfill routed to (%q, %q), want the node no finalize waits on", node, reason)
	}

	stubNodesAwaitingChapterFinalize(t, nil, nil)
	if node, reason := routeProcessingJob(thumbnail); node != "recorder" {
		t.Fatalf("thumbnail backfill routed to (%q, %q) with no chapter awaiting finalize, want the idle node", node, reason)
	}

	// Without the chapter state the backfill waits a tick instead of risking the slot.
	stubNodesAwaitingChapterFinalize(t, nil, errors.New("database unavailable"))
	if node, reason := routeProcessingJob(thumbnail); node != "" {
		t.Fatalf("thumbnail backfill routed to (%q, %q) while the awaiting chapters are unknown", node, reason)
	}
}
