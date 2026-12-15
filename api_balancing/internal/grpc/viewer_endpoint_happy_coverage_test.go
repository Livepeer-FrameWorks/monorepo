package grpc

import (
	"context"
	"net"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"frameworks/api_balancing/internal/triggers"

	"github.com/DATA-DOG/go-sqlmock"
	commodorecli "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// These tests unlock the ResolveViewerEndpoint HAPPY paths that wave 2 left at
// ~8% because every successful arm sits behind a SUCCESSFUL control.ResolveContent,
// which reads the concrete exported global control.CommodoreClient. By dialing a
// localhost commodorepb InternalService fake we drive ResolveContent to a real
// resolution and assert the type-dispatch DECISION (which sub-resolver fires) plus
// the billing/payment GATE outcome.
//
// The remaining federation arm (resolveRemoteArtifact) is deliberately skipped:
// it needs a live federationClient + peerManager channel to a peer cluster,
// which is out of reach of an in-process fake. Reported in the structured output.

// commodoreViewerHappyFake is an in-process Commodore InternalService double whose
// resolution RPCs are settable funcs. Unset RPCs return an empty/not-found
// response (the UnimplementedInternalServiceServer embedding handles the rest with
// codes.Unimplemented, which the resolver treats as "no enrichment").
type commodoreViewerHappyFake struct {
	commodorepb.UnimplementedInternalServiceServer

	artifactPlayback func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error)
	playbackID       func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error)
	artifactInternal func(context.Context, *commodorepb.ResolveArtifactInternalNameRequest) (*commodorepb.ResolveArtifactInternalNameResponse, error)
	dvrHash          func(context.Context, *commodorepb.ResolveDVRHashRequest) (*commodorepb.ResolveDVRHashResponse, error)
}

func (f *commodoreViewerHappyFake) ResolveArtifactPlaybackID(ctx context.Context, req *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
	if f.artifactPlayback != nil {
		return f.artifactPlayback(ctx, req)
	}
	return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
}

func (f *commodoreViewerHappyFake) ResolvePlaybackID(ctx context.Context, req *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
	if f.playbackID != nil {
		return f.playbackID(ctx, req)
	}
	return &commodorepb.ResolvePlaybackIDResponse{}, nil
}

func (f *commodoreViewerHappyFake) ResolveArtifactInternalName(ctx context.Context, req *commodorepb.ResolveArtifactInternalNameRequest) (*commodorepb.ResolveArtifactInternalNameResponse, error) {
	if f.artifactInternal != nil {
		return f.artifactInternal(ctx, req)
	}
	return &commodorepb.ResolveArtifactInternalNameResponse{}, nil
}

func (f *commodoreViewerHappyFake) ResolveDVRHash(ctx context.Context, req *commodorepb.ResolveDVRHashRequest) (*commodorepb.ResolveDVRHashResponse, error) {
	if f.dvrHash != nil {
		return f.dvrHash(ctx, req)
	}
	return &commodorepb.ResolveDVRHashResponse{}, nil
}

// startViewerHappyCommodoreFake serves fake on a localhost gRPC listener, builds a
// real *commodore.GRPCClient against it, and points control.CommodoreClient (read
// by ResolveContent + ResolveDVRArtifactDispatch) at it. Restored on cleanup.
func startViewerHappyCommodoreFake(t *testing.T, fake *commodoreViewerHappyFake) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	commodorepb.RegisterInternalServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()

	client, err := commodorecli.NewGRPCClient(commodorecli.GRPCConfig{
		GRPCAddr:      lis.Addr().String(),
		AllowInsecure: true,
		ServiceToken:  "test-service-token",
		Logger:        logging.NewLogger(),
		Timeout:       5 * time.Second,
	})
	if err != nil {
		srv.Stop()
		_ = lis.Close()
		t.Fatalf("commodore client: %v", err)
	}

	prev := control.CommodoreClient
	control.CommodoreClient = client
	t.Cleanup(func() {
		control.CommodoreClient = prev
		_ = client.Close()
		srv.Stop()
		_ = lis.Close()
	})
}

// billingCacheViewerHappy is a CacheInvalidator whose GetBillingStatus returns a
// settable status. nil status means "no billing info" — the gate is not tripped.
// This is the seam the payment gate inside ResolveViewerEndpoint reads.
type billingCacheViewerHappy struct {
	status                  *triggers.BillingStatus
	statusAfterInvalidation *triggers.BillingStatus
	calls                   int
	invalidations           int
}

func (b *billingCacheViewerHappy) InvalidateTenantCache(string) int {
	b.invalidations++
	if b.statusAfterInvalidation != nil {
		b.status = b.statusAfterInvalidation
	}
	return 1
}
func (b *billingCacheViewerHappy) InvalidatePlaybackAuthCache(string, []string) int { return 0 }
func (b *billingCacheViewerHappy) GetBillingStatus(context.Context, string, string) *triggers.BillingStatus {
	b.calls++
	return b.status
}
func (b *billingCacheViewerHappy) GetClusterPeers(string, string) []*clusterpeerpb.TenantClusterPeer {
	return nil
}

// newViewerHappyManager resets the package-global state manager (the source the
// balancer snapshots) and registers a fresh balancer so each test starts from a
// clean node set. Returns the manager + a balancer wired to it.
func newViewerHappyManager(t *testing.T) (*state.StreamStateManager, *balancer.LoadBalancer) {
	t.Helper()
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	control.AddPlatformSharedCluster("viewer-happy-platform")
	lb := balancer.NewLoadBalancer(logging.NewLogger())
	lb.SetClusterServeAuthorizer(control.ClusterServeAccessibleForScope)
	return sm, lb
}

// seedLiveEdgeViewerHappy registers a healthy, probe-verified edge node carrying
// HLS outputs and marks the live stream present+active on it (the balancer's
// presence requirement for a push/live+ stream — without an active input on some
// node every candidate is rejected). Mirrors the control-package live-winner
// recipe. The stream presence is keyed by the BARE internal name. The HLS
// listener is advertised the way Mist reports one — a template whose HOST is
// filled from the node's public base — so a prepared endpoint can be resolved
// from it; the node offers no WebRTC listener, so protocol negotiation must
// fall through to HLS instead of inventing a WebRTC URL.
func seedLiveEdgeViewerHappy(t *testing.T, sm *state.StreamStateManager, nodeID, baseURL, bareInternalName, tenantID string) {
	t.Helper()
	lat, lon := 52.0, 5.0
	sm.SetNodeInfo(nodeID, baseURL, true, &lat, &lon, "loc-"+nodeID, "", map[string]any{"HLS": "http://HOST:8080/hls/$/index.m3u8"})
	sm.UpdateNodeMetrics(nodeID, struct {
		CPU                  float64
		RAMMax               float64
		RAMCurrent           float64
		UpSpeed              float64
		DownSpeed            float64
		BWLimit              float64
		CapIngest            bool
		CapEdge              bool
		CapStorage           bool
		CapProcessing        bool
		Roles                []string
		StorageCapacityBytes uint64
		StorageUsedBytes     uint64
		ProcessingClasses    map[string]state.ClassCapacity
	}{
		CPU:     10,
		RAMMax:  16_000_000_000,
		BWLimit: 1_000_000_000,
		UpSpeed: 1_000,
		CapEdge: true,
	})
	sm.TouchNode(nodeID, true)
	sm.SetProbeVerified(nodeID, true)
	sm.SetNodeConnectionInfo(context.Background(), nodeID, baseURL, "", "viewer-happy-platform", nil)
	sm.SetStreamInstanceInputs(bareInternalName, nodeID, 1)
	if err := sm.UpdateStreamFromBuffer("live+"+bareInternalName, bareInternalName, nodeID, tenantID, "FULL", ""); err != nil {
		t.Fatalf("UpdateStreamFromBuffer: %v", err)
	}
}

// seedStorageArtifactViewerHappy registers an active, probe-verified storage node
// that holds the artifact identified by clipHash and advertises HLS outputs, so
// ResolveArtifactPlayback finds it via FindNodesByArtifactHash and emits a viewer
// endpoint to it.
func seedStorageArtifactViewerHappy(t *testing.T, sm *state.StreamStateManager, nodeID, baseURL, clipHash string) {
	t.Helper()
	lat, lon := 52.0, 5.0
	sm.SetNodeInfo(nodeID, baseURL, true, &lat, &lon, "loc-"+nodeID, "", map[string]any{"HLS": "http://HOST:8080/hls/$/index.m3u8"})
	sm.UpdateNodeMetrics(nodeID, struct {
		CPU                  float64
		RAMMax               float64
		RAMCurrent           float64
		UpSpeed              float64
		DownSpeed            float64
		BWLimit              float64
		CapIngest            bool
		CapEdge              bool
		CapStorage           bool
		CapProcessing        bool
		Roles                []string
		StorageCapacityBytes uint64
		StorageUsedBytes     uint64
		ProcessingClasses    map[string]state.ClassCapacity
	}{
		CPU:        10,
		RAMMax:     16_000_000_000,
		BWLimit:    1_000_000_000,
		UpSpeed:    1_000,
		CapEdge:    true,
		CapStorage: true,
	})
	sm.TouchNode(nodeID, true)
	sm.SetProbeVerified(nodeID, true)
	sm.SetNodeArtifacts(nodeID, []*ipcpb.StoredArtifact{
		{ClipHash: clipHash, FilePath: "/data/" + clipHash + ".mp4", StreamName: "vod+art"},
	}, state.ArtifactReportOrder{Fence: 1, Seq: 1})
}

// Invariant: a content_id that Commodore resolves to a LIVE stream dispatches to
// resolveLiveViewerEndpoint, and the present+active local edge is returned as the
// primary viewer endpoint with live metadata. This locks the live arm of the
// ResolveViewerEndpoint type switch — the decision that wave 2 could not reach
// without a successful ResolveContent.
func TestResolveViewerEndpoint_LiveDispatchesToLiveWinner(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-live-1", "https://edge1.example.com", "demo_stream", "tenant-live")

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		// Artifact path must MISS so ResolveContent falls through to the live path.
		artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
		},
		playbackID: func(_ context.Context, req *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			if req.GetPlaybackId() != "live-pid" {
				t.Errorf("ResolvePlaybackID got %q, want live-pid", req.GetPlaybackId())
			}
			return &commodorepb.ResolvePlaybackIDResponse{
				InternalName: "live+demo_stream",
				TenantId:     "tenant-live",
				StreamId:     "stream-77",
			}, nil
		},
	})

	s := &FoghornGRPCServer{logger: logrus.New(), lb: lb,
		cacheInvalidator: &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-live", BillingModel: "postpaid"}}}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	resp, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
	if err != nil {
		t.Fatalf("live resolve failed: %v", err)
	}
	if resp.GetPrimary() == nil || resp.GetPrimary().GetNodeId() != "edge-live-1" {
		t.Fatalf("primary should be the seeded live edge, got %+v", resp.GetPrimary())
	}
	md := resp.GetMetadata()
	if md == nil || md.GetContentType() != "live" || !md.GetIsLive() {
		t.Fatalf("live metadata expected, got %+v", md)
	}
	if md.GetTenantId() != "tenant-live" {
		t.Fatalf("metadata tenant = %q, want tenant-live", md.GetTenantId())
	}
}

// Invariant: a content_id Commodore resolves to a VOD artifact dispatches to
// resolveArtifactViewerEndpoint and routes to the warm storage node holding the
// artifact's bytes. This locks the clip/vod arm of the type switch and the
// FindNodesByArtifactHash -> viewer-endpoint selection. The foghorn.artifacts
// lifecycle row is served from sqlmock filtered by (hash, type, tenant).
func TestResolveViewerEndpoint_VodDispatchesToStorageNode(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	control.SetLocalClusterID("viewer-happy-platform")
	control.AddPlatformSharedCluster("viewer-happy-platform")
	sm, lb := newViewerHappyManager(t)
	seedStorageArtifactViewerHappy(t, sm, "store-1", "https://store1.example.com", "vodhash1")

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// Tenant isolation: the artifacts lifecycle read MUST be scoped by tenant_id;
	// assert the resolved tenant is the third bound arg. storage_cluster_id is
	// returned as the authorized platform-shared local cluster.
	mock.ExpectQuery(`SELECT COALESCE\(internal_name`).
		WithArgs("vodhash1", "vod", "tenant-vod").
		WillReturnRows(sqlmock.NewRows([]string{
			"internal_name", "status", "duration_seconds", "size_bytes", "created_at",
			"format", "storage_location", "sync_status", "has_thumbnails", "authoritative_cluster", "thumbnail_serving_cluster", "tracks_json",
		}).AddRow("art", "ready", int64(120), int64(1000), time.Now(), "mp4", "node", "synced", false, "viewer-happy-platform", "", ""))

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(_ context.Context, req *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			if req.GetPlaybackId() != "vod-pid" {
				t.Errorf("ResolveArtifactPlaybackID got %q, want vod-pid", req.GetPlaybackId())
			}
			return &commodorepb.ResolveArtifactPlaybackIDResponse{
				Found:           true,
				ArtifactHash:    "vodhash1",
				InternalName:    "art",
				TenantId:        "tenant-vod",
				ContentType:     "vod",
				OriginClusterId: "viewer-happy-platform",
			}, nil
		},
	})

	s := &FoghornGRPCServer{logger: logrus.New(), lb: lb, db: db,
		cacheInvalidator: &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-vod", BillingModel: "postpaid"}}}
	resp, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "vod-pid"})
	if err != nil {
		t.Fatalf("vod resolve failed: %v", err)
	}
	if resp.GetPrimary() == nil || resp.GetPrimary().GetNodeId() != "store-1" {
		t.Fatalf("primary should be the warm storage node, got %+v", resp.GetPrimary())
	}
	md := resp.GetMetadata()
	if md == nil || md.GetContentType() != "vod" {
		t.Fatalf("vod metadata expected, got %+v", md)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestResolveViewerEndpoint_ChapterDispatchesToVODStorageNode(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	control.SetLocalClusterID("viewer-happy-platform")
	control.AddPlatformSharedCluster("viewer-happy-platform")
	sm, lb := newViewerHappyManager(t)
	seedStorageArtifactViewerHappy(t, sm, "store-chapter", "https://chapter.example.com", "chapterhash1")

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mock.ExpectQuery(`SELECT COALESCE\(internal_name`).
		WithArgs("chapterhash1", "vod", "tenant-chapter").
		WillReturnRows(sqlmock.NewRows([]string{
			"internal_name", "status", "duration_seconds", "size_bytes", "created_at",
			"format", "storage_location", "sync_status", "has_thumbnails", "authoritative_cluster", "thumbnail_serving_cluster", "tracks_json",
		}).AddRow("chapterhash1", "ready", int64(60), int64(500), time.Now(), "mkv", "node", "synced", false, "viewer-happy-platform", "", ""))

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(_ context.Context, req *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			if req.GetPlaybackId() != "chapter-pid" {
				t.Errorf("ResolveArtifactPlaybackID got %q, want chapter-pid", req.GetPlaybackId())
			}
			return &commodorepb.ResolveArtifactPlaybackIDResponse{
				Found: true, ArtifactHash: "chapterhash1", InternalName: "chapterhash1",
				TenantId: "tenant-chapter", ContentType: "chapter", OriginClusterId: "viewer-happy-platform",
			}, nil
		},
	})

	s := &FoghornGRPCServer{logger: logrus.New(), lb: lb, db: db,
		cacheInvalidator: &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-chapter", BillingModel: "postpaid"}}}
	resp, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "chapter-pid"})
	if err != nil {
		t.Fatalf("chapter resolve failed: %v", err)
	}
	if resp.GetPrimary() == nil || resp.GetPrimary().GetNodeId() != "store-chapter" {
		t.Fatalf("primary should be the chapter byte-storage node, got %+v", resp.GetPrimary())
	}
	if md := resp.GetMetadata(); md == nil || md.GetContentType() != "chapter" {
		t.Fatalf("chapter metadata expected, got %+v", md)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

// A recording uses artifact placement; its parent identifies the recording
// source and analytics stream, never the viewer's policy object.
func TestResolveViewerEndpoint_ActiveDVRUsesArtifactPlacement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	prevDB := control.GetDB()
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(prevDB) })
	mock.ExpectQuery("SELECT COALESCE\\(artifact_type").
		WithArgs("dvrhash1").WillReturnRows(sqlmock.NewRows([]string{"artifact_type", "stream_id", "stream_internal_name"}).
		AddRow("dvr", "parent-stream", "parent-name"))
	mock.ExpectQuery("SELECT status").WithArgs("dvrhash1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("recording"))
	mock.ExpectQuery("SELECT node_id, COALESCE").WithArgs("dvrhash1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "is_orphaned"}).AddRow("recording-edge", false))
	s := &FoghornGRPCServer{logger: logrus.New(), db: db}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(func(_ context.Context, req control.ViewerPlacementRequest) (balancer.PlacementPreparationResult, error) {
		if req.StreamID != "" || req.ArtifactID != "recording-id" || req.ArtifactHash != "dvrhash1" || req.InternalName != "recording-name" || req.PlaybackID != "dvr-pid" {
			t.Fatalf("wrong placement identity: %+v", req)
		}
		now := time.Now()
		attempt, attemptErr := placement.NewPreparationAttemptID(now)
		if attemptErr != nil {
			t.Fatal(attemptErr)
		}
		return balancer.PlacementPreparationResult{Outcome: balancer.PlacementAccepted, TenantID: req.TenantID,
			ObjectID: "artifact:recording-id", SourceGeneration: "dvr:generation", NodeID: "viewer-edge", ClusterID: "private",
			Protocol: "hls", Endpoint: "https://edge.example/hls/dvr-pid/index.m3u8", PublicBaseURL: "https://edge.example",
			OutputsJSON: `{"HLS":"https://edge.example/hls/$/index.m3u8"}`, AttemptID: attempt, ExpiresAt: now.Add(10 * time.Second)}, nil
	}))
	resp, err := s.resolveDVRViewerEndpoint(t.Context(), &sharedpb.ViewerEndpointRequest{ContentId: "dvr-pid", Protocol: "hls"}, 0, 0,
		&control.ContentResolution{ContentType: "dvr", ContentId: "dvr-pid", InternalName: "dvr+recording-name", ArtifactHash: "dvrhash1",
			ArtifactID: "recording-id", TenantId: "tenant", StreamId: "parent-stream", ParentStreamInternalName: "parent-name", LocalAuthority: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetPrimary().GetNodeId() != "viewer-edge" || resp.GetMetadata().GetContentType() != "dvr" || resp.GetMetadata().GetStreamId() != "parent-stream" || !resp.GetMetadata().GetIsLive() {
		t.Fatalf("recording response: %v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Invariant: a viewer whose content owner is a SUSPENDED prepaid tenant, with no
// x402 payment presented, is BLOCKED at ResolveViewerEndpoint with
// FailedPrecondition before any edge selection — playback is gated on the owner's
// billing state, not node availability. This is the hard-block arm of the payment
// gate, reached only when ResolveContent yields a non-empty TenantId.
func TestResolveViewerEndpoint_SuspendedTenantBlocked(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	// Seed a healthy winner so a passing gate would otherwise succeed — proving
	// the gate, not a routing failure, is what rejects.
	seedLiveEdgeViewerHappy(t, sm, "edge-susp-1", "https://s.example.com", "suspstream", "tenant-susp")

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
		},
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{
				InternalName: "live+suspstream",
				TenantId:     "tenant-susp",
				StreamId:     "stream-susp",
			}, nil
		},
	})

	billing := &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-susp", BillingModel: "prepaid", IsSuspended: true}}
	s := &FoghornGRPCServer{
		logger:           logrus.New(),
		lb:               lb,
		cacheInvalidator: billing,
	}
	// With the state-backed preparer installed a passing gate would resolve to
	// the seeded edge, so the denial below can only come from the gate.
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	_, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("suspended owner: want FailedPrecondition (payment gate), got %v", err)
	}
	if billing.calls != 1 || billing.invalidations != 0 {
		t.Fatalf("normal denied viewer cache activity = calls %d invalidations %d, want 1/0", billing.calls, billing.invalidations)
	}
}

func TestViewerBillingStatus_PostPaymentPreservesInactiveTenantDenial(t *testing.T) {
	billing := &billingCacheViewerHappy{
		status: &triggers.BillingStatus{
			TenantID:          "tenant-inactive",
			BillingModel:      "prepaid",
			IsBalanceNegative: true,
		},
		statusAfterInvalidation: &triggers.BillingStatus{
			TenantID:     "tenant-inactive",
			BillingModel: "postpaid",
			State:        triggers.BillingStatusDenied,
			DeniedReason: "tenant_inactive",
		},
	}
	s := &FoghornGRPCServer{cacheInvalidator: billing}

	status := s.viewerBillingStatus(context.Background(), "stream-1", "tenant-inactive", true)
	if status == nil || status.State != triggers.BillingStatusDenied || status.DeniedReason != "tenant_inactive" {
		t.Fatalf("post-payment status = %+v, want fresh inactive-tenant denial", status)
	}
	if billing.calls != 1 || billing.invalidations != 1 {
		t.Fatalf("post-payment cache activity = calls %d invalidations %d, want 1/1", billing.calls, billing.invalidations)
	}
}

// Invariant: a prepaid owner whose balance is NEGATIVE (soft block, not yet
// hard-suspended), with no x402 payment, is likewise blocked with a payment-
// required FailedPrecondition. Locks that the is_balance_negative warning state on
// a prepaid owner gates new viewer playback.
func TestResolveViewerEndpoint_PrepaidNegativeBalanceBlocked(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-neg-1", "https://n.example.com", "negstream", "tenant-neg")

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
		},
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{
				InternalName: "live+negstream",
				TenantId:     "tenant-neg",
				StreamId:     "stream-neg",
			}, nil
		},
	})

	s := &FoghornGRPCServer{
		logger:           logrus.New(),
		lb:               lb,
		cacheInvalidator: &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-neg", BillingModel: "prepaid", IsBalanceNegative: true}},
	}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	_, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("prepaid negative balance: want FailedPrecondition (payment gate), got %v", err)
	}
}

// Invariant: a prepaid owner in GOOD standing (not suspended, balance positive)
// does NOT trip the payment gate — resolution proceeds to live edge selection and
// returns the healthy winner. Negative control proving the gate keys on the
// billing FLAGS, not merely on TenantId being populated.
func TestResolveViewerEndpoint_HealthyPrepaidProceeds(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-ok-1", "https://ok.example.com", "okstream", "tenant-ok")

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		artifactPlayback: func(context.Context, *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
		},
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{
				InternalName: "live+okstream",
				TenantId:     "tenant-ok",
				StreamId:     "stream-ok",
			}, nil
		},
	})

	s := &FoghornGRPCServer{
		logger:           logrus.New(),
		lb:               lb,
		cacheInvalidator: &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-ok", BillingModel: "prepaid"}},
	}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	resp, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid"})
	if err != nil {
		t.Fatalf("healthy prepaid must not be gated, got %v", err)
	}
	if resp.GetPrimary() == nil || resp.GetPrimary().GetNodeId() != "edge-ok-1" {
		t.Fatalf("healthy prepaid should resolve to the live edge, got %+v", resp.GetPrimary())
	}
}

// referrerBlockingPolicy is a localPlaybackPolicyEvaluator whose referrer
// blocklist refuses one Referer host and whose policy evaluation is never
// reached for public content.
type referrerBlockingPolicy struct {
	blockedReferer string
	refusals       int
	gotTenant      string
	gotInternal    string
	gotConnector   string
}

func (r *referrerBlockingPolicy) EvaluateLocalPlaybackPolicy(context.Context, string, string, *ipcpb.ViewerConnectTrigger) (string, bool) {
	return "", false
}

func (r *referrerBlockingPolicy) RefuseBlockedReferrer(_ context.Context, internalName, tenantID string, viewer *ipcpb.ViewerConnectTrigger) bool {
	if viewer.GetReferer() != r.blockedReferer {
		return false
	}
	r.refusals++
	r.gotTenant, r.gotInternal, r.gotConnector = tenantID, internalName, viewer.GetConnector()
	return true
}

// Invariant: the gRPC resolve path refuses a blocklisted referrer host for
// public content with PermissionDenied before billing or endpoint selection,
// matching the HTTP resolve path and USER_NEW.
func TestResolveViewerEndpoint_BlockedReferrerRefusedForPublicContent(t *testing.T) {
	t.Cleanup(control.SetupTestRegistry("", nil))
	sm, lb := newViewerHappyManager(t)
	seedLiveEdgeViewerHappy(t, sm, "edge-live-1", "https://edge1.example.com", "demo_stream", "tenant-live")

	startViewerHappyCommodoreFake(t, &commodoreViewerHappyFake{
		playbackID: func(context.Context, *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
			return &commodorepb.ResolvePlaybackIDResponse{InternalName: "live+demo_stream", TenantId: "tenant-live", StreamId: "stream-77"}, nil
		},
	})

	billing := &billingCacheViewerHappy{status: &triggers.BillingStatus{TenantID: "tenant-live", BillingModel: "postpaid"}}
	policy := &referrerBlockingPolicy{blockedReferer: "https://blocked.example/page"}
	s := &FoghornGRPCServer{logger: logrus.New(), lb: lb, cacheInvalidator: billing}
	s.SetViewerPlacementPreparer(viewerPlacementFunc(prepareViewerFromNodeState))
	s.SetLocalPlaybackPolicyEvaluator(policy)

	blocked := "https://blocked.example/page"
	_, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid", ViewerReferer: &blocked})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("blocked referrer resolve: want PermissionDenied, got %v", err)
	}
	if policy.refusals != 1 || policy.gotTenant != "tenant-live" || policy.gotInternal != "demo_stream" || policy.gotConnector != triggers.ResolveConnector {
		t.Fatalf("referrer check input: refusals=%d tenant=%q internal=%q connector=%q", policy.refusals, policy.gotTenant, policy.gotInternal, policy.gotConnector)
	}
	if billing.calls != 0 {
		t.Fatalf("billing consulted %d times before the referrer refusal", billing.calls)
	}

	allowed := "https://allowed.example/page"
	resp, err := s.ResolveViewerEndpoint(context.Background(), &sharedpb.ViewerEndpointRequest{ContentId: "live-pid", ViewerReferer: &allowed})
	if err != nil || resp.GetPrimary().GetNodeId() != "edge-live-1" {
		t.Fatalf("allowed referrer resolve: resp=%+v err=%v", resp, err)
	}
}
