package control

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The connection an index job is sent on must have declared support: the node may have reconnected with an
// older sidecar after it was chosen.
func TestSendLocalProcessingJobRefusesIndexJobForOlderSidecar(t *testing.T) {
	stream := &fakeControlStream{}
	t.Cleanup(SetupTestRegistry("edge", stream))
	registry.mu.Lock()
	registry.conns["edge"].protocolVersion = MediaIndexProtocolMin - 1
	registry.mu.Unlock()
	job := &ipcpb.ProcessingJobRequest{JobId: "job", JobType: mist.ProcessingJobTypeIndex}
	if err := SendLocalProcessingJob("edge", job); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("index job to an older sidecar: err=%v, want FailedPrecondition", err)
	}
	registry.mu.Lock()
	registry.conns["edge"].protocolVersion = MediaIndexProtocolMin
	registry.mu.Unlock()
	if err := SendLocalProcessingJob("edge", job); err != nil {
		t.Fatalf("index job to a supporting sidecar: %v", err)
	}
}
