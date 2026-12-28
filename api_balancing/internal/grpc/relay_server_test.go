package grpc

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeControlStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	mu   sync.Mutex
	sent []*ipcpb.ControlMessage
}

func (f *fakeControlStream) Send(msg *ipcpb.ControlMessage) error {
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	f.mu.Unlock()
	if req := msg.GetStopSessionsRequest(); req != nil {
		control.CompleteTestStopSessions(req.GetNodeId(), req, "")
	}
	return nil
}

func setupLocalRegistry(t *testing.T, nodeID string) *fakeControlStream {
	t.Helper()
	stream := &fakeControlStream{}
	cleanup := control.SetupTestRegistry(nodeID, stream, max(control.ClaimedPublisherStopProtocolMin, control.ProcessingTenantEchoProtocolMin, control.MultipartFreezeProtocolMin))
	t.Cleanup(cleanup)
	return stream
}

func TestForwardCommand_MissingNodeID(t *testing.T) {
	srv := NewRelayServer(logging.NewLogger())

	_, err := srv.ForwardCommand(context.Background(), &foghornrelaypb.ForwardCommandRequest{})
	if err == nil {
		t.Fatal("expected error for empty target_node_id")
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}
}

func TestForwardCommand_UnknownCommandType(t *testing.T) {
	srv := NewRelayServer(logging.NewLogger())

	_, err := srv.ForwardCommand(context.Background(), &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1"})
	if err == nil {
		t.Fatal("expected error for nil command")
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}
}

func TestForwardCommand_NodeNotConnected(t *testing.T) {
	cleanup := control.SetupTestRegistry("", nil)
	t.Cleanup(cleanup)
	srv := NewRelayServer(logging.NewLogger())

	resp, err := srv.ForwardCommand(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-missing",
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{}},
	})
	if err != nil {
		t.Fatalf("expected nil gRPC error (soft failure), got %v", err)
	}
	if resp.Delivered {
		t.Fatal("expected Delivered=false for missing node")
	}
	if resp.Error == "" {
		t.Fatal("expected non-empty error in response")
	}
}

func TestForwardCommand_AllCommandTypes(t *testing.T) {
	stream := setupLocalRegistry(t, "node-1")
	srv := NewRelayServer(logging.NewLogger())

	commands := []struct {
		field   string
		cmd     *foghornrelaypb.ForwardCommandRequest
		payload string
	}{
		{"config_seed", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_ConfigSeed{ConfigSeed: &ipcpb.ConfigSeed{NodeId: "node-1"}}}, "config_seed"},
		{"dvr_start", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DvrStart{DvrStart: &ipcpb.DVRStartRequest{}}}, "dvr_start_request"},
		{"dvr_stop", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{}}}, "dvr_stop_request"},
		{"clip_delete", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_ClipDelete{ClipDelete: &ipcpb.ClipDeleteRequest{}}}, "clip_delete"},
		{"dvr_delete", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DvrDelete{DvrDelete: &ipcpb.DVRDeleteRequest{}}}, "dvr_delete"},
		{"vod_delete", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_VodDelete{VodDelete: &ipcpb.VodDeleteRequest{}}}, "vod_delete"},
		{"dtsh_sync", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DtshSync{DtshSync: &ipcpb.DtshSyncRequest{}}}, "dtsh_sync_request"},
		{"stop_claimed_sessions", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_StopClaimedSessions{StopClaimedSessions: &ipcpb.StopSessionsRequest{TenantId: "tenant", StreamNames: []string{"stream"}, Targets: []*ipcpb.StopSessionsTarget{{InternalName: "stream", SourceGeneration: "10000000-0000-0000-0000-000000000001", ConnectorPid: 123, FenceAdmission: true}}}}}, "stop_sessions_request"},
		{"stop_sessions", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_StopSessions{StopSessions: &ipcpb.StopSessionsRequest{TenantId: "tenant", StreamNames: []string{"stream"}}}}, "stop_sessions_request"},
		{"invalidate_sessions", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_InvalidateSessions{InvalidateSessions: &ipcpb.InvalidateSessionsRequest{}}}, "invalidate_sessions_request"},
		{"deactivate_push_targets", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DeactivatePushTargets{DeactivatePushTargets: &ipcpb.DeactivatePushTargets{}}}, "deactivate_push_targets"},
		{"processing_job", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_ProcessingJob{ProcessingJob: &ipcpb.ProcessingJobRequest{}}}, "processing_job_request"},
		{"freeze", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_Freeze{Freeze: &ipcpb.FreezeRequest{}}}, "freeze_request"},
		{"processing_memory_reservation", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_ProcessingMemoryReservation{ProcessingMemoryReservation: &ipcpb.ProcessingMemoryReservation{}}}, "processing_memory_reservation"},
		{"apply_managed_stream", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_ApplyManagedStream{ApplyManagedStream: &ipcpb.ApplyManagedStream{Name: "demo"}}}, "apply_managed_stream"},
		{"retract_managed_stream", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_RetractManagedStream{RetractManagedStream: &ipcpb.RetractManagedStream{Name: "demo"}}}, "retract_managed_stream"},
		{"drain_stream", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DrainStream{DrainStream: &ipcpb.DrainStreamRequest{RuntimeName: "live+demo"}}}, "drain_stream_request"},
		{"reclaim_dvr_segment", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_ReclaimDvrSegment{ReclaimDvrSegment: &ipcpb.ReclaimDVRSegment{DvrHash: "dvr1"}}}, "reclaim_dvr_segment"},
		{"dvr_repair_list", &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1", Command: &foghornrelaypb.ForwardCommandRequest_DvrRepairList{DvrRepairList: &ipcpb.DVRRepairListRequest{DvrHash: "dvr1"}}}, "dvr_repair_list_request"},
	}

	oneofFields := foghornrelaypb.File_foghorn_relay_proto.Messages().ByName("ForwardCommandRequest").Oneofs().ByName("command").Fields()
	protoFields := make(map[string]struct{}, oneofFields.Len())
	for i := 0; i < oneofFields.Len(); i++ {
		protoFields[string(oneofFields.Get(i).Name())] = struct{}{}
	}
	// TestRelayedUpdateIsRefused covers the one command that is never delivered.
	delete(protoFields, "desired_state_update")
	commandFields := map[string]struct{}{}
	for _, tc := range commands {
		commandFields[tc.field] = struct{}{}
	}
	if !maps.Equal(protoFields, commandFields) {
		t.Fatalf("relay dispatch coverage mismatch: proto=%v tests=%v", sortedKeys(protoFields), sortedKeys(commandFields))
	}

	for _, tc := range commands {
		t.Run(tc.field, func(t *testing.T) {
			resp, err := srv.ForwardCommand(context.Background(), tc.cmd)
			if err != nil {
				t.Fatalf("ForwardCommand(%s): %v", tc.field, err)
			}
			if !resp.Delivered {
				t.Fatalf("ForwardCommand(%s): expected Delivered=true, got error=%s", tc.field, resp.Error)
			}

			stream.mu.Lock()
			msg := stream.sent[len(stream.sent)-1]
			stream.mu.Unlock()
			gotPayload := string(msg.ProtoReflect().WhichOneof(msg.ProtoReflect().Descriptor().Oneofs().ByName("payload")).Name())
			if gotPayload != tc.payload {
				t.Fatalf("ForwardCommand(%s): expected payload=%s got=%s", tc.field, tc.payload, gotPayload)
			}
		})
	}
}

// An update relayed by a replica below update feature level 3 is refused,
// also for a node whose connection this replica holds: a relayed update can
// arrive after a newer one, and it carries no attempt ID. The sender records
// its update as failed.
func TestRelayedUpdateIsRefused(t *testing.T) {
	stream := setupLocalRegistry(t, "node-1")
	srv := NewRelayServer(logging.NewLogger())
	resp, err := srv.ForwardCommand(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command: &foghornrelaypb.ForwardCommandRequest_DesiredStateUpdate{DesiredStateUpdate: &ipcpb.DesiredStateUpdate{
			NodeId: "node-1", TargetRelease: "stable:v2", Components: []*ipcpb.DesiredComponent{{Component: "helmsman", Version: "v2"}},
		}},
	})
	if err != nil {
		t.Fatalf("ForwardCommand: %v", err)
	}
	if resp.GetDelivered() || resp.GetError() == "" {
		t.Fatalf("response = %+v, want not delivered with a reason", resp)
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	for _, msg := range stream.sent {
		if msg.GetDesiredStateUpdate() != nil {
			t.Fatalf("the relayed update was sent to the node: %v", msg)
		}
	}
}

func sortedKeys(m map[string]struct{}) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}

type unusedRelayPool struct{}

func (unusedRelayPool) GetOrCreate(string, string) (control.CommandRelayClient, error) {
	return nil, errors.New("unused")
}

func TestForwardCommand_UnconfirmedSeedPreservesStatus(t *testing.T) {
	stream := setupLocalRegistry(t, "edge")
	redis := miniredis.RunT(t)
	store := state.NewRedisStateStore(goredis.NewClient(&goredis.Options{Addr: redis.Addr()}), "cell")
	control.InitRelay(store, "inst-self", "10.0.0.1:9090", unusedRelayPool{}, logging.NewLogger())
	t.Cleanup(func() { control.InitRelay(nil, "", "", nil, logging.NewLogger()) })
	redis.SetError("unavailable")
	response, err := NewRelayServer(logging.NewLogger()).ForwardCommand(t.Context(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "edge",
		Command:      &foghornrelaypb.ForwardCommandRequest_ConfigSeed{ConfigSeed: &ipcpb.ConfigSeed{NodeId: "edge"}},
	})
	if status.Code(err) != codes.FailedPrecondition || response != nil || len(stream.sent) != 0 {
		t.Fatalf("unconfirmed relay: response=%v error=%v sent=%d", response, err, len(stream.sent))
	}
}

func TestForwardCommand_ProcessingRefusalPreservesStatus(t *testing.T) {
	stream := &fakeControlStream{}
	cleanup := control.SetupTestRegistry("legacy", stream, control.ProcessingTenantEchoProtocolMin-1)
	t.Cleanup(cleanup)
	srv := NewRelayServer(logging.NewLogger())
	response, err := srv.ForwardCommand(t.Context(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "legacy",
		Command:      &foghornrelaypb.ForwardCommandRequest_ProcessingJob{ProcessingJob: &ipcpb.ProcessingJobRequest{JobId: "job", TenantId: "tenant"}},
	})
	if status.Code(err) != codes.FailedPrecondition || response != nil {
		t.Fatalf("owning relay lost processing protocol refusal: response=%v error=%v", response, err)
	}
	if len(stream.sent) != 0 {
		t.Fatal("legacy edge received processing")
	}
}
