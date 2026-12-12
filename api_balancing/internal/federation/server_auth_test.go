package federation

import (
	"context"
	"io"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"

	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func newFederationTestLogger() *logrus.Logger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l
}

func serviceAuthContext() context.Context {
	return context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
}

func TestQueryStream_RequiresServiceAuthAndTenant(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})

	_, err := srv.QueryStream(context.Background(), &foghornfederationpb.QueryStreamRequest{
		StreamName:        "stream-1",
		RequestingCluster: "cluster-b",
		TenantId:          "tenant-a",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied for non-service auth, got %v", err)
	}

	_, err = srv.QueryStream(federationFixtureIdentity(t, srv, "cluster-b"), &foghornfederationpb.QueryStreamRequest{
		StreamName:        "stream-1",
		RequestingCluster: "cluster-b",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected invalid argument when tenant missing, got %v", err)
	}
}

func TestNotifyOriginPull_RejectsTenantMismatch(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)

	nodeID := "node-1"
	streamName := "stream-1"
	tenantID := "tenant-a"

	sm.SetNodeInfo(nodeID, nodeID, true, nil, nil, "", "", nil)
	if err := sm.UpdateStreamFromBuffer(streamName, streamName, nodeID, tenantID, "READY", ""); err != nil {
		t.Fatalf("UpdateStreamFromBuffer: %v", err)
	}

	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	resp, err := srv.NotifyOriginPull(federationFixtureIdentity(t, srv, "cluster-b"), &foghornfederationpb.OriginPullNotification{
		StreamName:    streamName,
		SourceNodeId:  nodeID,
		DestClusterId: "cluster-b",
		DestNodeId:    "dest-node",
		TenantId:      "tenant-b",
	})
	if err != nil {
		t.Fatalf("NotifyOriginPull returned error: %v", err)
	}
	if resp.GetAccepted() {
		t.Fatalf("expected pull to be rejected for tenant mismatch")
	}
}

type mockPeerChannelStream struct {
	ctx  context.Context
	msgs []*foghornfederationpb.PeerMessage
	idx  int
}

func (m *mockPeerChannelStream) Context() context.Context                    { return m.ctx }
func (m *mockPeerChannelStream) SetHeader(metadata.MD) error                 { return nil }
func (m *mockPeerChannelStream) SendHeader(metadata.MD) error                { return nil }
func (m *mockPeerChannelStream) SetTrailer(metadata.MD)                      {}
func (m *mockPeerChannelStream) Send(*foghornfederationpb.PeerMessage) error { return nil }
func (m *mockPeerChannelStream) SendMsg(any) error                           { return nil }
func (m *mockPeerChannelStream) RecvMsg(any) error                           { return nil }

func (m *mockPeerChannelStream) Recv() (*foghornfederationpb.PeerMessage, error) {
	if m.idx >= len(m.msgs) {
		return nil, io.EOF
	}
	msg := m.msgs[m.idx]
	m.idx++
	return msg, nil
}

func TestPeerChannel_RejectsClusterIDMismatch(t *testing.T) {
	cache, _ := setupTestCache(t)
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", Cache: cache, AllowFederationMutations: true})
	stream := &mockPeerChannelStream{
		ctx: federationFixtureIdentity(t, srv, "cluster-b"),
		msgs: []*foghornfederationpb.PeerMessage{
			{ClusterId: "cluster-b", Payload: &foghornfederationpb.PeerMessage_PeerHeartbeat{PeerHeartbeat: &foghornfederationpb.PeerHeartbeat{}}},
			{ClusterId: "cluster-c", Payload: &foghornfederationpb.PeerMessage_PeerHeartbeat{PeerHeartbeat: &foghornfederationpb.PeerHeartbeat{}}},
		},
	}

	err := srv.PeerChannel(stream)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied on cluster mismatch, got %v", err)
	}
}

func TestPeerChannel_RequiresInitialClusterID(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	stream := &mockPeerChannelStream{
		ctx: serviceAuthContext(),
		msgs: []*foghornfederationpb.PeerMessage{
			{ClusterId: "", Payload: &foghornfederationpb.PeerMessage_PeerHeartbeat{PeerHeartbeat: &foghornfederationpb.PeerHeartbeat{}}},
		},
	}

	err := srv.PeerChannel(stream)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected invalid argument for missing initial cluster id, got %v", err)
	}
}

func TestPeerChannel_RejectsNonServiceAuth(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	stream := &mockPeerChannelStream{ctx: context.Background()}
	err := srv.PeerChannel(stream)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied, got %v", err)
	}
}

func TestCreateRemoteClip_RequiresServiceAuth(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	_, err := srv.CreateRemoteClip(context.Background(), &foghornfederationpb.RemoteClipRequest{
		InternalName: "stream-1",
		TenantId:     "tenant-a",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied for non-service auth, got %v", err)
	}
}

func TestCreateRemoteDVR_RequiresServiceAuth(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	_, err := srv.CreateRemoteDVR(context.Background(), &foghornfederationpb.RemoteDVRRequest{
		InternalName: "stream-1",
		TenantId:     "tenant-a",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied for non-service auth, got %v", err)
	}
}

func TestListTenantArtifacts_RequiresServiceAuth(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	_, err := srv.ListTenantArtifacts(context.Background(), &foghornfederationpb.ListTenantArtifactsRequest{
		TenantId: "tenant-a",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied for non-service auth, got %v", err)
	}
}

func TestMigrateArtifactMetadata_RequiresServiceAuth(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	_, err := srv.MigrateArtifactMetadata(context.Background(), &foghornfederationpb.MigrateArtifactMetadataRequest{
		TenantId:        "tenant-a",
		SourceClusterId: "cluster-b",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected permission denied for non-service auth, got %v", err)
	}
}

func TestFederationUnaryMethodPolicyComplete(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: newFederationTestLogger(), ClusterID: "cluster-a", AllowFederationMutations: true})
	tests := map[string]func(context.Context) error{
		"QueryPlacementCandidates": func(ctx context.Context) error {
			_, err := srv.QueryPlacementCandidates(ctx, &placementpb.CandidateQuery{})
			return err
		},
		"PreparePlacement": func(ctx context.Context) error {
			_, err := srv.PreparePlacement(ctx, &placementpb.PreparePlacementRequest{})
			return err
		},
		"QueryStream": func(ctx context.Context) error {
			_, err := srv.QueryStream(ctx, &foghornfederationpb.QueryStreamRequest{})
			return err
		},
		"NotifyOriginPull": func(ctx context.Context) error {
			_, err := srv.NotifyOriginPull(ctx, &foghornfederationpb.OriginPullNotification{})
			return err
		},
		"PrepareArtifact": func(ctx context.Context) error {
			_, err := srv.PrepareArtifact(ctx, &foghornfederationpb.PrepareArtifactRequest{})
			return err
		},
		"CreateRemoteClip": func(ctx context.Context) error {
			_, err := srv.CreateRemoteClip(ctx, &foghornfederationpb.RemoteClipRequest{})
			return err
		},
		"CreateRemoteDVR": func(ctx context.Context) error {
			_, err := srv.CreateRemoteDVR(ctx, &foghornfederationpb.RemoteDVRRequest{})
			return err
		},
		"ListTenantArtifacts": func(ctx context.Context) error {
			_, err := srv.ListTenantArtifacts(ctx, &foghornfederationpb.ListTenantArtifactsRequest{})
			return err
		},
		"MigrateArtifactMetadata": func(ctx context.Context) error {
			_, err := srv.MigrateArtifactMetadata(ctx, &foghornfederationpb.MigrateArtifactMetadataRequest{})
			return err
		},
		"ForwardArtifactCommand": func(ctx context.Context) error {
			_, err := srv.ForwardArtifactCommand(ctx, &foghornfederationpb.ForwardArtifactCommandRequest{})
			return err
		},
		"MintStorageURLs": func(ctx context.Context) error {
			_, err := srv.MintStorageURLs(ctx, &foghornfederationpb.MintStorageURLsRequest{})
			return err
		},
		"DeleteStorageObjects": func(ctx context.Context) error {
			_, err := srv.DeleteStorageObjects(ctx, &foghornfederationpb.DeleteStorageObjectsRequest{})
			return err
		},
	}
	for _, method := range foghornfederationpb.FoghornFederation_ServiceDesc.Methods {
		if _, ok := tests[method.MethodName]; !ok {
			t.Fatalf("unary method %q is missing from the authentication policy test", method.MethodName)
		}
	}
	if len(tests) != len(foghornfederationpb.FoghornFederation_ServiceDesc.Methods) {
		t.Fatalf("authentication policy table has %d entries for %d unary methods", len(tests), len(foghornfederationpb.FoghornFederation_ServiceDesc.Methods))
	}
	for name, invoke := range tests {
		t.Run(name, func(t *testing.T) {
			if code := status.Code(invoke(context.Background())); code != codes.PermissionDenied {
				t.Fatalf("unauthenticated method returned %s, want PermissionDenied", code)
			}
		})
	}
}
