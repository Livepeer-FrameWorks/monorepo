package handlers

import (
	"runtime"
	"sync"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Every processing job Foghorn sends holds one processing slot from its
// arrival until its handler returns, except a clip of expiring media, which
// passes the clip lanes instead (clipCutLane). A job that arrives with every
// slot taken is not started: it is answered retryable with
// mist.ProcessingRetryCauseSlotsFull, which Foghorn does not count as an
// attempt. Foghorn already sends a node no more jobs than its reported free
// slots; this holds the bound when its view lags the node, or another Foghorn
// replica sent one too.
var (
	processingSlotsMu    sync.Mutex
	processingSlotsInUse int
	// processingSlotLimit is a seam over ProcessingSlotLimit for tests.
	processingSlotLimit = ProcessingSlotLimit
)

// ProcessingSlotLimit is the number of processing jobs this node runs at once:
// HELMSMAN_MAX_TRANSCODES when set, otherwise sized from the node's CPUs and
// memory (mist.DefaultProcessingSlots).
func ProcessingSlotLimit() int {
	if configured := appconfig.Runtime().MaxTranscodeSlots(); configured > 0 {
		return configured
	}
	return mist.DefaultProcessingSlots(runtime.GOMAXPROCS(0), config.MemoryCapacityBytes())
}

// ProcessingSlotsInUse is the number of processing jobs holding a slot.
func ProcessingSlotsInUse() int {
	processingSlotsMu.Lock()
	defer processingSlotsMu.Unlock()
	return processingSlotsInUse
}

// processingJobReplacesActive reports whether the job's processing stream is
// already reserved on this node: a second delivery of a running job, which its
// handler ignores, or a newer attempt of a running chapter finalize, which
// replaces the running one. Neither adds a job, so neither is refused for
// slots; refusing a second delivery would report the running job as refused.
func processingJobReplacesActive(req *ipcpb.ProcessingJobRequest) bool {
	hash := req.GetArtifactHash()
	return hash != "" && (HasPendingJob("processing+"+hash) || HasPendingJob("index+"+hash))
}

// acquireProcessingSlot takes a processing slot. ok is false when all limit
// slots are taken, unless replacing is set: a job that replaces a running one
// takes a slot past the limit until the job it replaces returns its own.
// release returns a taken slot and is safe to call more than once.
func acquireProcessingSlot(replacing bool) (release func(), inUse, limit int, ok bool) {
	limit = processingSlotLimit()
	processingSlotsMu.Lock()
	defer processingSlotsMu.Unlock()
	if processingSlotsInUse >= limit && !replacing {
		return func() {}, processingSlotsInUse, limit, false
	}
	processingSlotsInUse++
	var once sync.Once
	return func() {
		once.Do(func() {
			processingSlotsMu.Lock()
			processingSlotsInUse--
			processingSlotsMu.Unlock()
		})
	}, processingSlotsInUse, limit, true
}
