package control

import (
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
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
	sm := freshStateManager(t)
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
	sm := freshStateManager(t)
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

// The media a live clip is cut from leaves its source while the clip waits, so
// it is sent to a full node and takes no slot of the node's count.
func TestClipOfExpiringMediaIsSentToAFullNode(t *testing.T) {
	ensureRegistry(t)
	setCommandRelay(t, nil)
	sm := freshStateManager(t)
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("worker", "https://edge.test", true, nil, nil, "", "", nil)
	sm.UpdateNodeMetrics("worker", state.NodeMetrics{CapProcessing: true, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 1, Used: 1},
	}})
	stream := &fakeControlStream{}
	registry.conns["worker"] = &conn{stream: stream, protocolVersion: ProcessingTenantEchoProtocolMin}
	sm.SetNodeInfo("free", "https://edge.test", true, nil, nil, "", "", nil)
	sm.UpdateNodeMetrics("free", state.NodeMetrics{CapProcessing: true, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 1},
	}})
	registry.conns["free"] = &conn{stream: &fakeControlStream{}, protocolVersion: ProcessingTenantEchoProtocolMin}
	if err := SendProcessingJob("free", &ipcpb.ProcessingJobRequest{JobType: "process", Params: map[string]string{"source_kind": "live", "source_stream_name": "live+source"}}); err != nil {
		t.Fatal(err)
	}
	if err := SendProcessingJob("free", &ipcpb.ProcessingJobRequest{JobType: "process"}); err != nil {
		t.Errorf("upload after a live clip = %v, want the free slot the clip did not take", err)
	}
	for kind, wantErr := range map[string]error{"live": nil, "dvr_rolling": nil, "chapter": ErrProcessingSlotsFull} {
		err := SendProcessingJob("worker", &ipcpb.ProcessingJobRequest{JobType: "process", Params: map[string]string{"source_kind": kind, "source_stream_name": "live+source"}})
		if !errors.Is(err, wantErr) {
			t.Errorf("%s clip to a full node = %v, want %v", kind, err, wantErr)
		}
	}
	// A failed send returns only a slot it took.
	stream.err = errors.New("stream write failed")
	if err := SendProcessingJob("worker", &ipcpb.ProcessingJobRequest{JobType: "process", Params: map[string]string{"source_kind": "live", "source_stream_name": "live+source"}}); !errors.Is(err, stream.err) {
		t.Errorf("failing send = %v, want the stream error", err)
	}
	if used := sm.GetNodeState("worker").ProcessingClasses[mist.ProcessingClassVideoTranscode].Used; used != 1 {
		t.Errorf("slots counted = %d, want the one running job", used)
	}
}

// A node keeps the cut of a clip until its job has ended. A job of another
// tenant, or one that is gone, has ended; a read that fails answers nothing.
func TestHeldClipCutsOfEndedJobsAreNamed(t *testing.T) {
	_, mock, _, _ := setupArtifactTestDepsWithDB(t)
	const running, gone, tenant = "7a900000-0000-4000-8000-000000000001", "7a900000-0000-4000-8000-000000000002", "7a900000-0000-4000-8000-0000000000aa"
	request := &ipcpb.HeldClipCutsRequest{RequestId: "r", Cuts: []*ipcpb.HeldClipCut{
		{JobId: running, TenantId: tenant}, {JobId: gone, TenantId: tenant}, {JobId: "not-a-job", TenantId: tenant},
	}}
	mock.ExpectQuery("FROM foghorn.processing_jobs").WillReturnRows(sqlmock.NewRows([]string{"job_id", "tenant_id"}).AddRow(running, tenant))
	stream := &fakeControlStream{}
	processHeldClipCutsRequest(request, stream, logging.NewLogger())
	if len(stream.sent) != 1 {
		t.Fatalf("sent %d answers, want 1", len(stream.sent))
	}
	if got := stream.sent[0].GetHeldClipCutsResponse(); got.GetRequestId() != "r" || len(got.GetEndedJobIds()) != 1 || got.GetEndedJobIds()[0] != gone {
		t.Fatalf("answer = %v, want only %s ended", got, gone)
	}
	mock.ExpectQuery("FROM foghorn.processing_jobs").WillReturnError(errors.New("read failed"))
	processHeldClipCutsRequest(request, stream, logging.NewLogger())
	if len(stream.sent) != 1 {
		t.Fatal("a failed read was answered")
	}
}
