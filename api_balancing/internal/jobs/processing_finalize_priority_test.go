package jobs

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

func stubChapterFinalizeSlotDemand(t *testing.T, demand []control.ChapterFinalizeSlotDemand, err error) {
	t.Helper()
	orig := chapterFinalizeSlotDemand
	chapterFinalizeSlotDemand = func(context.Context) ([]control.ChapterFinalizeSlotDemand, error) { return demand, err }
	t.Cleanup(func() { chapterFinalizeSlotDemand = orig })
}

func routeFinalizePriorityTest(t *testing.T) *state.StreamStateManager {
	t.Helper()
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	origAccess := clusterAccessibleForTenant
	clusterAccessibleForTenant = func(context.Context, string, string) bool { return true }
	t.Cleanup(func() { clusterAccessibleForTenant = origAccess })
	return sm
}

func thumbnailJob() *processingJob {
	job := originJob()
	job.JobType = mist.ProcessingJobTypeThumbnail
	return job
}

// A chapter's finalize runs only on its recording origin and waits there for a free processing
// slot, while a thumbnail backfill job may run on any node of the cluster and holds its slot for
// about as long as the asset plays. A backfill job routed to the recording origin while a chapter
// waits there takes the slot the finalize waits for, and the next backfill job takes it again when
// it frees: the recording stays unplayable behind background work. Backfill keeps off a node
// while a chapter awaits its finalize there; other jobs route as before.
func TestThumbnailBackfillKeepsOffANodeWhoseChapterAwaitsFinalize(t *testing.T) {
	sm := routeFinalizePriorityTest(t)

	touchInCluster(sm, "recorder", routeTestCluster)
	setNodeProcessing(sm, "recorder", true, 1, 0) // idle, would win on load
	stubChapterFinalizeSlotDemand(t, []control.ChapterFinalizeSlotDemand{{NodeID: "recorder", ClosedChapters: 1}}, nil)

	thumbnail := thumbnailJob()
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

	stubChapterFinalizeSlotDemand(t, nil, nil)
	if node, reason := routeProcessingJob(thumbnail); node != "recorder" {
		t.Fatalf("thumbnail backfill routed to (%q, %q) with no chapter awaiting finalize, want the idle node", node, reason)
	}

	// Without the chapter state the backfill waits a tick instead of risking the slot.
	stubChapterFinalizeSlotDemand(t, nil, errors.New("database unavailable"))
	if node, reason := routeProcessingJob(thumbnail); node != "" {
		t.Fatalf("thumbnail backfill routed to (%q, %q) while the awaiting chapters are unknown", node, reason)
	}
}

// Backfill keeps one slot of a recording origin per chapter waiting there for its finalize and
// may take a slot beyond those: a node with spare slots runs backfill while a chapter waits.
func TestThumbnailBackfillTakesARecordingOriginsSlotsBeyondItsWaitingFinalizes(t *testing.T) {
	sm := routeFinalizePriorityTest(t)
	touchInCluster(sm, "recorder", routeTestCluster)
	thumbnail := thumbnailJob()

	setNodeProcessing(sm, "recorder", true, 2, 0)
	stubChapterFinalizeSlotDemand(t, []control.ChapterFinalizeSlotDemand{{NodeID: "recorder", ClosedChapters: 1}}, nil)
	if node, reason := routeProcessingJob(thumbnail); node != "recorder" {
		t.Fatalf("thumbnail backfill routed to (%q, %q), want the slot beyond the one waiting finalize", node, reason)
	}

	stubChapterFinalizeSlotDemand(t, []control.ChapterFinalizeSlotDemand{{NodeID: "recorder", ClosedChapters: 2}}, nil)
	if node, reason := routeProcessingJob(thumbnail); node != "" {
		t.Fatalf("thumbnail backfill routed to (%q, %q), want both free slots left to the two waiting finalizes", node, reason)
	}
}

// A one-slot node that records without pause (an always-on channel) has a chapter waiting only
// between a chapter's close and its finalize. Backfill runs there whenever none waits; a
// finalize that closes during a backfill waits for at most that backfill, since processing jobs
// are never preempted.
func TestThumbnailBackfillRunsOnAOneSlotNodeThatRecordsWithoutPause(t *testing.T) {
	sm := routeFinalizePriorityTest(t)
	touchInCluster(sm, "recorder", routeTestCluster)
	setNodeProcessing(sm, "recorder", true, 1, 0)
	thumbnail := thumbnailJob()

	stubChapterFinalizeSlotDemand(t, nil, nil)
	if node, reason := routeProcessingJob(thumbnail); node != "recorder" {
		t.Fatalf("thumbnail backfill routed to (%q, %q), want the recording node while no chapter waits there", node, reason)
	}
	stubChapterFinalizeSlotDemand(t, []control.ChapterFinalizeSlotDemand{{NodeID: "recorder", ClosedChapters: 1}}, nil)
	if node, reason := routeProcessingJob(thumbnail); node != "" {
		t.Fatalf("thumbnail backfill routed to (%q, %q) while a chapter waits for the node's only slot", node, reason)
	}
}

// A chapter whose recording origin's slots are full waits for a free slot. The freed slot wakes
// the processing dispatcher at once; it wakes the chapter finalization queue too, so the
// finalize takes the slot without waiting for the queue's next tick.
func TestFreedProcessingSlotWakesTheChapterFinalizationQueue(t *testing.T) {
	wake := make(chan struct{}, 1)
	registerChapterFinalizationWake(wake)
	t.Cleanup(func() { unregisterChapterFinalizationWake(wake) })

	d := &ProcessingDispatcher{capacityCh: make(chan string, 1)}
	d.capacityChanged("recorder")
	select {
	case <-wake:
	default:
		t.Fatal("a freed processing slot left the chapter finalization queue waiting for its next tick")
	}
	if got := <-d.capacityCh; got != "recorder" {
		t.Fatalf("the dispatcher was woken for %q, want the node whose slot freed", got)
	}
}
