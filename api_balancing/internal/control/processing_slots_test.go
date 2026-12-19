package control

import (
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node that reports a processing class without a slot total (an unset
// HELMSMAN_MAX_TRANSCODES) is sent no more jobs between two of its reports than
// a bounded node would be: 50 chapters closed on one recording origin reach it
// a bounded number at a time, and the rest are refused before anything is sent.
func TestSendProcessingJobHoldsANodeToItsFreeSlots(t *testing.T) {
	ensureRegistry(t)
	setCommandRelay(t, nil)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("edge-eu-1", "https://edge.test", true, nil, nil, "", "", nil)
	sm.UpdateNodeMetrics("edge-eu-1", state.NodeMetrics{CapProcessing: true, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 0, Used: 0},
	}})
	stream := &fakeControlStream{}
	registry.conns["edge-eu-1"] = &conn{stream: stream, protocolVersion: ProcessingTenantEchoProtocolMin}

	sent, refused := 0, 0
	for i := range 50 {
		err := SendProcessingJob("edge-eu-1", &ipcpb.ProcessingJobRequest{JobId: fmt.Sprintf("chapter-finalize-v2-1-chapter-%d", i), JobType: "dvr_chapter_finalize"})
		switch {
		case err == nil:
			sent++
		case errors.Is(err, ErrProcessingSlotsFull):
			refused++
		default:
			t.Fatalf("dispatch %d: %v", i, err)
		}
	}
	if sent != mist.UnreportedProcessingSlots || refused != 50-sent || len(stream.sent) != sent {
		t.Fatalf("sent=%d refused=%d delivered=%d, want %d sent and the rest refused", sent, refused, len(stream.sent), mist.UnreportedProcessingSlots)
	}

	// The node's next report replaces the count: one job finished, so one more
	// is sent.
	sm.UpdateNodeMetrics("edge-eu-1", state.NodeMetrics{CapProcessing: true, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 0, Used: mist.UnreportedProcessingSlots - 1},
	}})
	if err := SendProcessingJob("edge-eu-1", &ipcpb.ProcessingJobRequest{JobId: "chapter-finalize-v2-1-next", JobType: "dvr_chapter_finalize"}); err != nil {
		t.Fatalf("dispatch after a freed slot: %v", err)
	}
	if err := SendProcessingJob("edge-eu-1", &ipcpb.ProcessingJobRequest{JobId: "chapter-finalize-v2-1-over", JobType: "dvr_chapter_finalize"}); !errors.Is(err, ErrProcessingSlotsFull) {
		t.Fatalf("dispatch past the freed slot = %v, want ErrProcessingSlotsFull", err)
	}
}

// A send that fails returns the slot it took, so an undelivered job does not
// keep the node's capacity until its next report.
func TestFailedProcessingSendReturnsItsSlot(t *testing.T) {
	ensureRegistry(t)
	setCommandRelay(t, nil)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("worker", "https://edge.test", true, nil, nil, "", "", nil)
	sm.UpdateNodeMetrics("worker", state.NodeMetrics{CapProcessing: true, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 1},
	}})
	stream := &fakeControlStream{err: errors.New("stream write failed")}
	registry.conns["worker"] = &conn{stream: stream, protocolVersion: ProcessingTenantEchoProtocolMin}
	if err := SendProcessingJob("worker", &ipcpb.ProcessingJobRequest{JobId: "job-1"}); err == nil || errors.Is(err, ErrProcessingSlotsFull) {
		t.Fatalf("failing send = %v, want the stream error", err)
	}
	if n := sm.GetNodeState("worker"); n.ProcessingClasses[mist.ProcessingClassVideoTranscode].Used != 0 {
		t.Fatalf("failed send kept its slot: %+v", n.ProcessingClasses)
	}
	stream.err = nil
	if err := SendProcessingJob("worker", &ipcpb.ProcessingJobRequest{JobId: "job-2"}); err != nil {
		t.Fatalf("send after a failed one: %v", err)
	}
}
