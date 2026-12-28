package grpc

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const (
	endedStopTenant     = "10000000-0000-0000-0000-000000000001"
	endedStopStream     = "20000000-0000-0000-0000-000000000001"
	endedStopGeneration = "30000000-0000-0000-0000-000000000001"
)

type drainRecorder struct {
	ipcpb.HelmsmanControl_ConnectServer
	drains []*ipcpb.DrainStreamRequest
}

func (r *drainRecorder) Send(message *ipcpb.ControlMessage) error {
	if drain := message.GetDrainStreamRequest(); drain != nil {
		r.drains = append(r.drains, drain)
	}
	return nil
}

func endedStopServer(t *testing.T) (*FoghornGRPCServer, sqlmock.Sqlmock, *drainRecorder) {
	t.Helper()
	manager := state.ResetDefaultManagerForTests()
	t.Cleanup(manager.Shutdown)
	server, mock := newLifecycleServer(t)
	server.lb = balancer.NewLoadBalancer(logging.NewLogger())
	node := &drainRecorder{}
	t.Cleanup(control.SetupTestRegistryNodes(map[string]ipcpb.HelmsmanControl_ConnectServer{"node": node}))
	return server, mock, node
}

func expectRecentlyEndedPublisher(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("ListRecentlyEndedPublishers").WillReturnRows(
		sqlmock.NewRows([]string{"session_id", "node_id", "stream_internal_name", "ended_reason", "runtime_name"}).
			AddRow(endedStopGeneration, "node", "stream", "stream_end", "live+stream"))
}

func requireEndedPublisherDrained(t *testing.T, mock sqlmock.Sqlmock, node *drainRecorder) {
	t.Helper()
	if len(node.drains) != 1 {
		t.Fatalf("the node got %d stops for the publisher of the ended session, want 1", len(node.drains))
	}
	drain := node.drains[0]
	if drain.GetRuntimeName() != "live+stream" || drain.GetPriorOwnerSourceGeneration() != endedStopGeneration || drain.GetTenantId() != endedStopTenant {
		t.Fatalf("stop is not bound to the ended generation: %+v", drain)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A stop of a claimed publisher whose session has already ended still reaches
// the node, without claiming the session's end for the platform.
func TestClaimedStreamStopReachesThePublisherOfAnEndedSession(t *testing.T) {
	server, mock, node := endedStopServer(t)
	mock.ExpectQuery("ListClaimedIngestStopTargets").WillReturnRows(
		sqlmock.NewRows([]string{"session_id", "node_id", "connector_pid", "runtime_name", "ended_at", "ended_reason", "ingest_disconnect_requested_at", "ingest_disconnected_at"}).
			AddRow(endedStopGeneration, "node", int64(42), "live+stream", time.Now(), "stream_end", nil, nil))
	response, err := server.TerminateClaimedStreamSessions(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"), &pb.TerminateStreamSessionsRequest{
		TenantId: endedStopTenant, StreamId: endedStopStream, StreamNames: []string{"stream"}, ClaimFences: map[string]string{"stream": "claim"}})
	if err != nil || response.GetSessionsTerminated() != 0 {
		t.Fatalf("stop = %v, %v", response, err)
	}
	requireEndedPublisherDrained(t, mock, node)
}

// An account suspension reaches a publisher whose stream is no longer live in
// Foghorn's stream state.
func TestTenantStopReachesThePublisherOfAnEndedSession(t *testing.T) {
	server, mock, node := endedStopServer(t)
	expectRecentlyEndedPublisher(mock)
	if _, err := server.TerminateTenantStreams(t.Context(), &pb.TerminateTenantStreamsRequest{TenantId: endedStopTenant, Reason: "account_inactive"}); err != nil {
		t.Fatal(err)
	}
	requireEndedPublisherDrained(t, mock, node)
}

// A named stop is the suspension of a single stream and a pull stream's block.
func TestNamedStopReachesThePublisherOfAnEndedSession(t *testing.T) {
	server, mock, node := endedStopServer(t)
	expectRecentlyEndedPublisher(mock)
	if _, err := server.TerminateStreamSessions(t.Context(), &pb.TerminateStreamSessionsRequest{TenantId: endedStopTenant, StreamNames: []string{"stream"}, Reason: "account_inactive"}); err != nil {
		t.Fatal(err)
	}
	requireEndedPublisherDrained(t, mock, node)
}

// A tenant stop whose session records cannot be read stays pending.
func TestTenantStopStaysPendingWithoutSessionRecords(t *testing.T) {
	server, mock, _ := endedStopServer(t)
	mock.ExpectQuery("ListRecentlyEndedPublishers").WillReturnError(context.DeadlineExceeded)
	if _, err := server.TerminateTenantStreams(t.Context(), &pb.TerminateTenantStreamsRequest{TenantId: endedStopTenant}); err == nil {
		t.Fatal("the stop completed without reading the ended sessions")
	}
}
