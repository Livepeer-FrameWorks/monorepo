package handlers

import (
	"os"
	"runtime"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func isolateProcessingSlots(t *testing.T, limit int) {
	t.Helper()
	processingSlotsMu.Lock()
	savedInUse, savedLimit := processingSlotsInUse, processingSlotLimit
	processingSlotsInUse = 0
	processingSlotLimit = func() int { return limit }
	processingSlotsMu.Unlock()
	t.Cleanup(func() {
		processingSlotsMu.Lock()
		processingSlotsInUse, processingSlotLimit = savedInUse, savedLimit
		processingSlotsMu.Unlock()
	})
}

// A processing node without HELMSMAN_MAX_TRANSCODES advertises a slot total
// sized from the node, never 0: edge-eu-1 advertised 0, which Foghorn read as
// unbounded, and was sent 85 chapter finalizes at once.
func TestUnconfiguredNodeAdvertisesBoundedProcessingSlots(t *testing.T) {
	trigger := &ipcpb.MistTrigger{TriggerPayload: &ipcpb.MistTrigger_NodeLifecycleUpdate{NodeLifecycleUpdate: &ipcpb.NodeLifecycleUpdate{NodeId: "edge-eu-1"}}}
	enrichNodeLifecycleTrigger(trigger, "1", "1", "1", "1", nil)
	classes := trigger.GetNodeLifecycleUpdate().GetLimits().GetProcessingClasses()
	if len(classes) != 1 || classes[0].GetSlotsTotal() <= 0 {
		t.Fatalf("advertised processing classes = %v, want a video_transcode slot total above 0", classes)
	}
	if want := mist.DefaultProcessingSlots(runtime.GOMAXPROCS(0), config.MemoryCapacityBytes()); int(classes[0].GetSlotsTotal()) != want {
		t.Fatalf("slot total = %d, want %d sized from the node", classes[0].GetSlotsTotal(), want)
	}
}

// A job that arrives with every slot taken is not started: it is answered
// retryable with the slots-full cause, which Foghorn does not count as an
// attempt, and it reserves no processing stream.
func TestProcessingJobPastTheSlotsIsRefusedRetryable(t *testing.T) {
	isolatePendingJobs(t)
	isolateProcessingSlots(t, 1)
	release, _, _, ok := acquireProcessingSlot(false)
	if !ok {
		t.Fatal("first slot refused")
	}

	var results []*ipcpb.ProcessingJobResult
	h := &ProcessingJobHandler{logger: discardLog().Logger, storagePath: t.TempDir()}
	h.Handle(&ipcpb.ProcessingJobRequest{
		JobId: "chapter-finalize-v2-1-chapter", TenantId: "tenant", JobType: "dvr_chapter_finalize",
		ArtifactHash: "chapterhash", SourceChapterId: "chapter", DeadlineUnixMs: time.Now().Add(time.Hour).UnixMilli(),
		SourceSegments: []*ipcpb.DVRChapterSegmentRef{{SegmentName: "1.ts"}},
	}, func(message *ipcpb.ControlMessage) {
		if result := message.GetProcessingJobResult(); result != nil {
			results = append(results, result)
		}
	})
	if len(results) != 1 || results[0].GetStatus() != "retryable" || results[0].GetOutputs()[mist.ProcessingResultRetryCause] != mist.ProcessingRetryCauseSlotsFull {
		t.Fatalf("results = %v, want one retryable result with cause %s", results, mist.ProcessingRetryCauseSlotsFull)
	}
	if HasPendingJob("processing+chapterhash") {
		t.Fatal("refused job reserved its processing stream")
	}
	if n := ProcessingSlotsInUse(); n != 1 {
		t.Fatalf("slots in use after a refusal = %d, want 1", n)
	}

	release()
	release()
	if n := ProcessingSlotsInUse(); n != 0 {
		t.Fatalf("slots in use after release = %d, want 0", n)
	}
	if _, _, _, ok := acquireProcessingSlot(false); !ok {
		t.Fatal("slot refused after it was released")
	}
}

// A second delivery of a running job, or a newer attempt of a running chapter
// finalize, arrives while every slot is taken. It adds no job, so it is not
// refused: refusing it would report the running job as refused for slots.
func TestRedeliveryOfARunningJobIsNotRefusedForSlots(t *testing.T) {
	isolatePendingJobs(t)
	isolateProcessingSlots(t, 1)
	release, _, _, ok := acquireProcessingSlot(false)
	if !ok {
		t.Fatal("first slot refused")
	}
	defer release()
	const jobID = "chapter-finalize-v2-1-chapter"
	if _, _, claimed := claimPendingJob("processing+chapterhash", jobID); !claimed {
		t.Fatal("claim running job")
	}

	var results []*ipcpb.ProcessingJobResult
	h := &ProcessingJobHandler{logger: discardLog().Logger, storagePath: t.TempDir()}
	h.Handle(&ipcpb.ProcessingJobRequest{
		JobId: jobID, TenantId: "tenant", JobType: "dvr_chapter_finalize",
		ArtifactHash: "chapterhash", SourceChapterId: "chapter", DeadlineUnixMs: time.Now().Add(time.Hour).UnixMilli(),
		SourceSegments: []*ipcpb.DVRChapterSegmentRef{{SegmentName: "1.ts"}},
	}, func(message *ipcpb.ControlMessage) {
		if result := message.GetProcessingJobResult(); result != nil {
			results = append(results, result)
		}
	})
	if len(results) != 0 {
		t.Fatalf("second delivery of a running job answered %v, want it ignored", results)
	}
	if n := ProcessingSlotsInUse(); n != 1 {
		t.Fatalf("slots in use after the ignored delivery = %d, want 1", n)
	}
}

// The live buffer drops the clip's range while the clip waits, so a live clip
// is cut and published although other jobs hold every slot.
func TestLiveClipIsCutWhileEverySlotIsTaken(t *testing.T) {
	isolatePendingJobs(t)
	isolateProcessingSlots(t, 1)
	release, _, _, ok := acquireProcessingSlot(false)
	if !ok {
		t.Fatal("first slot refused")
	}
	defer release()
	hx := startRecordingGraceJob(t, "live clip", "liveclipfullslots")
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	hx.pushEnd(`{"active_seconds":10}`)
	SignalProcessingRecordingEnd(hx.cleanRecordingEnd())
	if result := hx.awaitResult(t, 20*time.Second); result.GetStatus() != "completed" {
		t.Fatalf("live clip on a full node = %q (%s), want completed", result.GetStatus(), result.GetError())
	}
}

// A finalized chapter keeps its media, so its clip waits in Foghorn's queue
// like any other job.
func TestChapterClipPastTheSlotsIsRefusedRetryable(t *testing.T) {
	isolatePendingJobs(t)
	isolateProcessingSlots(t, 0)
	var results []*ipcpb.ProcessingJobResult
	h := &ProcessingJobHandler{logger: discardLog().Logger, storagePath: t.TempDir()}
	h.Handle(&ipcpb.ProcessingJobRequest{
		JobId: "clip-chapter", JobType: "process", ArtifactHash: "chapterclip",
		Params: map[string]string{"source_kind": "chapter", "source_stream_name": "vod+chapter"},
	}, func(message *ipcpb.ControlMessage) {
		if result := message.GetProcessingJobResult(); result != nil {
			results = append(results, result)
		}
	})
	if len(results) != 1 || results[0].GetOutputs()[mist.ProcessingResultRetryCause] != mist.ProcessingRetryCauseSlotsFull {
		t.Fatalf("results = %v, want one refusal for slots", results)
	}
}
