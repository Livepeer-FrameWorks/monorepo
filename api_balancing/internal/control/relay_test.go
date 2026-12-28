package control

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// --- helpers ---

func buildRelay(t *testing.T, store *state.RedisStateStore, instanceID, addr string, pool CommandRelayPool) *CommandRelay {
	t.Helper()
	return &CommandRelay{
		store:         store,
		instanceID:    instanceID,
		advertiseAddr: addr,
		pool:          pool,
		logger:        logging.NewLogger(),
	}
}

func setCommandRelay(t *testing.T, r *CommandRelay) {
	t.Helper()
	prev := commandRelay
	commandRelay = r
	t.Cleanup(func() { commandRelay = prev })
}

func ensureRegistry(t *testing.T) {
	t.Helper()
	prev := registry
	registry = &Registry{conns: make(map[string]*conn), log: logging.NewLogger()}
	t.Cleanup(func() { registry = prev })
}

// freshStateManager gives the test an empty default state manager and leaves
// another empty one behind. A manager the test wired to its miniredis would
// otherwise outlive that server, and the next test's Redis-backed calls on the
// default manager would wait on a dead address until their deadline.
func freshStateManager(t *testing.T) *state.StreamStateManager {
	t.Helper()
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	return sm
}

func newTestStore(t *testing.T) (*state.RedisStateStore, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	return state.NewRedisStateStore(client, "test-cluster"), mr
}

// --- mocks ---

type mockRelayClient struct {
	relay foghornrelaypb.FoghornRelayClient
}

func (m *mockRelayClient) Relay() foghornrelaypb.FoghornRelayClient { return m.relay }

type mockRelayPool struct {
	client CommandRelayClient
	err    error
}

func (m *mockRelayPool) GetOrCreate(_, _ string) (CommandRelayClient, error) {
	return m.client, m.err
}

type fakeFoghornRelayClient struct {
	resp   *foghornrelaypb.ForwardCommandResponse
	err    error
	last   *foghornrelaypb.ForwardCommandRequest
	lastMD metadata.MD
}

func (f *fakeFoghornRelayClient) ForwardCommand(ctx context.Context, req *foghornrelaypb.ForwardCommandRequest, _ ...grpc.CallOption) (*foghornrelaypb.ForwardCommandResponse, error) {
	f.last = req
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		f.lastMD = md
	}
	return f.resp, f.err
}

type fakeControlStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	sent []*ipcpb.ControlMessage
	err  error
}

func (f *fakeControlStream) Send(msg *ipcpb.ControlMessage) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, msg)
	return nil
}

type trackingRelayPool struct {
	called *bool
}

func (p *trackingRelayPool) GetOrCreate(_, _ string) (CommandRelayClient, error) {
	*p.called = true
	return nil, fmt.Errorf("should not be called")
}

// --- ConnOwner round-trip ---

func TestConnOwnerEncodeDecode(t *testing.T) {
	store, mr := newTestStore(t)
	ctx := context.Background()

	t.Run("round trip", func(t *testing.T) {
		if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "inst-abc", "10.0.0.1:9090", 1); err != nil || !ok {
			t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
		}
		owner, err := store.GetConnOwner(ctx, "node-1")
		if err != nil {
			t.Fatalf("GetConnOwner: %v", err)
		}
		if owner.InstanceID != "inst-abc" {
			t.Fatalf("expected InstanceID=inst-abc, got %q", owner.InstanceID)
		}
		if owner.GRPCAddr != "10.0.0.1:9090" {
			t.Fatalf("expected GRPCAddr=10.0.0.1:9090, got %q", owner.GRPCAddr)
		}
	})

	t.Run("no separator backwards compat", func(t *testing.T) {
		key := "{test-cluster}:conn_owner:node-legacy"
		mr.Set(key, "legacy-instance-only")

		owner, err := store.GetConnOwner(ctx, "node-legacy")
		if err != nil {
			t.Fatalf("GetConnOwner: %v", err)
		}
		if owner.InstanceID != "legacy-instance-only" {
			t.Fatalf("expected InstanceID=legacy-instance-only, got %q", owner.InstanceID)
		}
		if owner.GRPCAddr != "" {
			t.Fatalf("expected empty GRPCAddr for legacy value, got %q", owner.GRPCAddr)
		}
	})

	t.Run("missing key returns empty", func(t *testing.T) {
		owner, err := store.GetConnOwner(ctx, "node-nonexistent")
		if err != nil {
			t.Fatalf("GetConnOwner: %v", err)
		}
		if owner.InstanceID != "" || owner.GRPCAddr != "" {
			t.Fatalf("expected zero ConnOwner for missing key, got %+v", owner)
		}
	})
}

func TestGeneratePresignedGETForArtifact_ParsesStoredS3URL(t *testing.T) {
	prev := s3Client
	// GeneratePresignedGETForArtifact now parses via ParseLocalS3URL (fails closed on a foreign bucket), so the
	// local-parse seam is what it consults.
	mock := &mockS3Client{
		parseLocalS3URLFn: func(s3URL string) (string, error) {
			if s3URL != "s3://frameworks/dev/vod/tenant/hash/hash.mkv" {
				t.Fatalf("ParseLocalS3URL got %q", s3URL)
			}
			return "vod/tenant/hash/hash.mkv", nil
		},
	}
	s3Client = mock
	t.Cleanup(func() { s3Client = prev })

	_, err := GeneratePresignedGETForArtifact(context.Background(), "s3://frameworks/dev/vod/tenant/hash/hash.mkv")
	if err != nil {
		t.Fatalf("GeneratePresignedGETForArtifact returned error: %v", err)
	}
	if got, want := mock.presignGETCalls, []string{"vod/tenant/hash/hash.mkv"}; !slices.Equal(got, want) {
		t.Fatalf("presigned keys = %v, want %v", got, want)
	}
}

func TestGenerateDtshPresignedGET_ParsesStoredS3URL(t *testing.T) {
	prev := s3Client
	mock := &mockS3Client{
		parseS3URLFn: func(s3URL string) (string, error) {
			if s3URL != "s3://frameworks/dev/vod/tenant/hash/hash.mkv" {
				t.Fatalf("ParseS3URL got %q", s3URL)
			}
			return "vod/tenant/hash/hash.mkv", nil
		},
	}
	s3Client = mock
	t.Cleanup(func() { s3Client = prev })

	_, err := generateDtshPresignedGET("s3://frameworks/dev/vod/tenant/hash/hash.mkv", time.Hour)
	if err != nil {
		t.Fatalf("generateDtshPresignedGET returned error: %v", err)
	}
	if got, want := mock.presignGETCalls, []string{"vod/tenant/hash/hash.mkv.dtsh"}; !slices.Equal(got, want) {
		t.Fatalf("presigned keys = %v, want %v", got, want)
	}
}

func TestProcessCanDelete_VerifiesDurableObjectBeforeAllowingEviction(t *testing.T) {
	prevRepo := artifactRepo
	prevS3 := s3Client
	artifactRepo = &mockArtifactRepo{
		getArtifactSyncInfoFn: func(_ context.Context, hash string) (*state.ArtifactSyncInfo, error) {
			return &state.ArtifactSyncInfo{
				ArtifactHash: hash,
				SyncStatus:   "synced",
				S3URL:        "s3://frameworks/dev/vod/hash/hash.mp4",
			}, nil
		},
	}
	s3Client = &mockS3Client{
		listPrefixFn: func(_ context.Context, prefix string) ([]string, error) {
			return []string{prefix}, nil
		},
	}
	t.Cleanup(func() {
		artifactRepo = prevRepo
		s3Client = prevS3
	})

	stream := &fakeControlStream{}
	processCanDeleteRequest(&ipcpb.CanDeleteRequest{AssetHash: "hash", NodeId: "node-1"}, "node-1", stream, logging.NewLogger())
	resp := stream.sent[0].GetCanDeleteResponse()
	if resp == nil || !resp.GetSafeToDelete() || resp.GetReason() != "synced_verified" {
		t.Fatalf("response=%+v, want safe synced_verified", resp)
	}
}

func TestProcessCanDelete_RejectsSyncedMetadataWhenDurableObjectMissing(t *testing.T) {
	prevRepo := artifactRepo
	prevS3 := s3Client
	artifactRepo = &mockArtifactRepo{
		getArtifactSyncInfoFn: func(_ context.Context, hash string) (*state.ArtifactSyncInfo, error) {
			return &state.ArtifactSyncInfo{
				ArtifactHash: hash,
				SyncStatus:   "synced",
				S3URL:        "s3://frameworks/dev/vod/hash/hash.mp4",
			}, nil
		},
	}
	s3Client = &mockS3Client{
		listPrefixFn: func(context.Context, string) ([]string, error) {
			return nil, nil
		},
	}
	t.Cleanup(func() {
		artifactRepo = prevRepo
		s3Client = prevS3
	})

	stream := &fakeControlStream{}
	processCanDeleteRequest(&ipcpb.CanDeleteRequest{AssetHash: "hash", NodeId: "node-1"}, "node-1", stream, logging.NewLogger())
	resp := stream.sent[0].GetCanDeleteResponse()
	if resp == nil || resp.GetSafeToDelete() || resp.GetReason() != "s3_object_missing" {
		t.Fatalf("response=%+v, want unsafe s3_object_missing", resp)
	}
}

func TestProcessCanDelete_AllowsTerminalCatalogArtifact(t *testing.T) {
	prevRepo := artifactRepo
	prevS3 := s3Client
	artifactRepo = &mockArtifactRepo{
		getArtifactSyncInfoFn: func(_ context.Context, hash string) (*state.ArtifactSyncInfo, error) {
			return &state.ArtifactSyncInfo{
				ArtifactHash:    hash,
				LifecycleStatus: "deleted",
				SyncStatus:      "pending",
			}, nil
		},
	}
	s3Client = nil
	t.Cleanup(func() {
		artifactRepo = prevRepo
		s3Client = prevS3
	})

	stream := &fakeControlStream{}
	processCanDeleteRequest(&ipcpb.CanDeleteRequest{AssetHash: "deleted-hash", NodeId: "node-1"}, "node-1", stream, logging.NewLogger())
	resp := stream.sent[0].GetCanDeleteResponse()
	if resp == nil || !resp.GetSafeToDelete() || resp.GetReason() != "catalog_terminal" {
		t.Fatalf("response=%+v, want safe catalog_terminal", resp)
	}
}

// --- forward() ---

func TestForward_NoOwner(t *testing.T) {
	store, _ := newTestStore(t)
	r := buildRelay(t, store, "self-1", "10.0.0.1:9090", nil)

	err := r.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "unknown-node",
	})
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected, got %v", err)
	}
}

func TestForward_OwnerIsSelf(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "self-instance", "10.0.0.1:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", nil)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1"})
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected when owner is self, got %v", err)
	}
}

func TestForward_OwnerNoAddr(t *testing.T) {
	store, mr := newTestStore(t)
	ctx := context.Background()

	key := "{test-cluster}:conn_owner:node-1"
	mr.Set(key, "other-instance")

	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", nil)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1"})
	if err == nil {
		t.Fatal("expected error when owner has no address")
	}
	if !strings.Contains(err.Error(), "no address") {
		t.Fatalf("expected 'no address' in error, got %v", err)
	}
}

func TestForward_Success(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{
		resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true},
	}
	pool := &mockRelayPool{
		client: &mockRelayClient{relay: fakeRelay},
	}

	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{}},
	})
	if err != nil {
		t.Fatalf("expected nil error on successful forward, got %v", err)
	}
}

func TestForward_PeerRejects(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{
		resp: &foghornrelaypb.ForwardCommandResponse{Delivered: false, Error: "node disconnected"},
	}
	pool := &mockRelayPool{
		client: &mockRelayClient{relay: fakeRelay},
	}

	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStart{DvrStart: &ipcpb.DVRStartRequest{}},
	})
	if err == nil {
		t.Fatal("expected error when peer rejects command")
	}
	if !strings.Contains(err.Error(), "node disconnected") {
		t.Fatalf("expected rejection reason in error, got %v", err)
	}
}

func TestForward_DialError(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	pool := &mockRelayPool{err: fmt.Errorf("connection refused")}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{}},
	})
	if err == nil {
		t.Fatal("expected error on dial failure")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected dial error, got %v", err)
	}

	owner, ownerErr := store.GetConnOwner(ctx, "node-1")
	if ownerErr != nil {
		t.Fatalf("GetConnOwner: %v", ownerErr)
	}
	if owner.InstanceID != "" {
		t.Fatalf("expected stale owner entry to be cleared after dial failure, got %+v", owner)
	}
}

func TestForward_DialError_PreservesFreshOwner(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "stale-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	// Pool that simulates a race: when dial is attempted (after forward reads
	// the stale owner), another instance takes over and writes a fresh owner.
	racingPool := &racingRelayPool{
		err:   fmt.Errorf("connection refused"),
		store: store,
	}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", racingPool)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{}},
	})
	if err == nil {
		t.Fatal("expected error on dial failure")
	}

	owner, ownerErr := store.GetConnOwner(ctx, "node-1")
	if ownerErr != nil {
		t.Fatalf("GetConnOwner: %v", ownerErr)
	}
	if owner.InstanceID != "fresh-instance" {
		t.Fatalf("expected fresh owner to survive stale eviction, got %+v", owner)
	}
}

func TestForward_PeerUnimplemented_PreservesOwner(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{
		err: status.Error(codes.Unimplemented, "unknown service foghorn_relay.FoghornRelay"),
	}
	pool := &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command:      &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{}},
	})
	if err == nil {
		t.Fatal("expected unimplemented relay error")
	}
	if !strings.Contains(err.Error(), "does not implement ForwardCommand") {
		t.Fatalf("expected unsupported relay error, got %v", err)
	}

	owner, ownerErr := store.GetConnOwner(ctx, "node-1")
	if ownerErr != nil {
		t.Fatalf("GetConnOwner: %v", ownerErr)
	}
	if owner.InstanceID != "peer-instance" {
		t.Fatalf("expected owner to be preserved, got %+v", owner)
	}
}

func TestForward_NilResponseClearsOwner(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{}
	pool := &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1"})
	if err == nil {
		t.Fatal("expected nil response error")
	}
	if !strings.Contains(err.Error(), "nil response") {
		t.Fatalf("expected nil response error, got %v", err)
	}

	owner, ownerErr := store.GetConnOwner(ctx, "node-1")
	if ownerErr != nil {
		t.Fatalf("GetConnOwner: %v", ownerErr)
	}
	if owner.InstanceID != "" {
		t.Fatalf("expected stale owner to be cleared after nil response, got %+v", owner)
	}
}

// racingRelayPool writes a fresh conn_owner when GetOrCreate is called,
// simulating another instance taking over between the read and eviction.
type racingRelayPool struct {
	err   error
	store *state.RedisStateStore
}

func (p *racingRelayPool) GetOrCreate(_, _ string) (CommandRelayClient, error) {
	// The takeover uses a strictly higher fence than the stale owner so it supersedes it.
	_, _ = p.store.AcquireConnOwnerFenced(context.Background(), "node-1", "fresh-instance", "10.0.0.3:9090", 2)
	return nil, p.err
}

func TestForward_NotConfigured(t *testing.T) {
	r := buildRelay(t, nil, "self-instance", "10.0.0.1:9090", nil)
	err := r.forward(context.Background(), &foghornrelaypb.ForwardCommandRequest{TargetNodeId: "node-1"})
	if err == nil {
		t.Fatal("expected not configured error")
	}
	if !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected not configured context, got %v", err)
	}
}

func TestForward_AttachesRelayMetadata(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true}}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}})

	err := r.forward(ctx, &foghornrelaypb.ForwardCommandRequest{
		TargetNodeId: "node-1",
		Command: &foghornrelaypb.ForwardCommandRequest_DvrStop{DvrStop: &ipcpb.DVRStopRequest{
			DvrHash:   "dvr-1",
			RequestId: "req-123",
		}},
	})
	if err != nil {
		t.Fatalf("expected nil error on successful relay, got %v", err)
	}
	if got := fakeRelay.lastMD.Get("x-foghorn-instance-id"); len(got) != 1 || got[0] != "self-instance" {
		t.Fatalf("expected x-foghorn-instance-id=self-instance, got %v", got)
	}
	if got := fakeRelay.lastMD.Get("x-relay-target-node-id"); len(got) != 1 || got[0] != "node-1" {
		t.Fatalf("expected x-relay-target-node-id=node-1, got %v", got)
	}
	if got := fakeRelay.lastMD.Get("x-relay-command-type"); len(got) != 1 || got[0] != "dvr_stop" {
		t.Fatalf("expected x-relay-command-type=dvr_stop, got %v", got)
	}
	if got := fakeRelay.lastMD.Get("x-relay-request-id"); len(got) != 1 || got[0] != "req-123" {
		t.Fatalf("expected x-relay-request-id=req-123, got %v", got)
	}
}

// --- Send* with relay ---

func TestSendWithRelay_LocalSuccess(t *testing.T) {
	ensureRegistry(t)

	fakeStream := &fakeControlStream{}
	registry.mu.Lock()
	registry.conns["node-1"] = &conn{stream: fakeStream}
	registry.mu.Unlock()

	store, _ := newTestStore(t)
	poolCalled := false
	pool := &trackingRelayPool{called: &poolCalled}

	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)
	setCommandRelay(t, r)

	err := SendInvalidateSessions("node-1", &ipcpb.InvalidateSessionsRequest{})
	if err != nil {
		t.Fatalf("expected nil error when local send succeeds, got %v", err)
	}
	if poolCalled {
		t.Fatal("relay pool should not be called when local send succeeds")
	}
}

func TestSendWithRelay_LocalFailRelay(t *testing.T) {
	ensureRegistry(t)

	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{
		resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true},
	}
	pool := &mockRelayPool{
		client: &mockRelayClient{relay: fakeRelay},
	}

	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)
	setCommandRelay(t, r)

	err := SendDVRStart("node-1", &ipcpb.DVRStartRequest{})
	if err != nil {
		t.Fatalf("expected nil error after relay success, got %v", err)
	}
}

func TestSendWithRelay_PropagatesRelayFailure(t *testing.T) {
	ensureRegistry(t)

	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{
		resp: &foghornrelaypb.ForwardCommandResponse{Delivered: false, Error: "peer says no"},
	}
	p := &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}}
	setCommandRelay(t, buildRelay(t, store, "self-instance", "10.0.0.1:9090", p))

	err := SendDVRStop("node-1", &ipcpb.DVRStopRequest{RequestId: "req-9"})
	if err == nil {
		t.Fatal("expected combined local+relay error")
	}
	if !strings.Contains(err.Error(), "relay failed") {
		t.Fatalf("expected relay failure details, got %v", err)
	}
}

func TestSendWithRelay_NoRelay(t *testing.T) {
	ensureRegistry(t)
	setCommandRelay(t, nil)

	err := SendDVRStop("node-1", &ipcpb.DVRStopRequest{})
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected when relay is nil, got %v", err)
	}
}

func TestSendWithRelay_ReturnsLocalAndRelayFailure(t *testing.T) {
	ensureRegistry(t)

	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	pool := &mockRelayPool{err: fmt.Errorf("dial timeout")}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)
	setCommandRelay(t, r)

	err := SendDVRStop("node-1", &ipcpb.DVRStopRequest{})
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("expected ErrNotConnected wrapper, got %v", err)
	}
	if !strings.Contains(err.Error(), "relay failed: relay: dial") {
		t.Fatalf("expected relay failure details in error, got %v", err)
	}
}

func TestSendWithRelay_MultipleSendTypes(t *testing.T) {
	ensureRegistry(t)

	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{
		resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true},
	}
	pool := &mockRelayPool{
		client: &mockRelayClient{relay: fakeRelay},
	}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)
	setCommandRelay(t, r)

	tests := []struct {
		name string
		fn   func() error
	}{
		{"DVRStart", func() error { return SendDVRStart("node-1", &ipcpb.DVRStartRequest{}) }},
		{"DVRStop", func() error { return SendDVRStop("node-1", &ipcpb.DVRStopRequest{}) }},
		{"ClipDelete", func() error { return SendClipDelete("node-1", &ipcpb.ClipDeleteRequest{}) }},
		{"DVRDelete", func() error { return SendDVRDelete("node-1", &ipcpb.DVRDeleteRequest{}) }},
		{"VodDelete", func() error { return SendVodDelete("node-1", &ipcpb.VodDeleteRequest{}) }},
		{"DtshSyncRequest", func() error { return SendDtshSyncRequest("node-1", &ipcpb.DtshSyncRequest{}) }},
		{"StopSessions", func() error { return SendStopSessions("node-1", &ipcpb.StopSessionsRequest{}) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); err != nil {
				t.Fatalf("Send%s relay should succeed, got %v", tc.name, err)
			}
		})
	}
}

func TestPushOperationalMode_MixedLocalAndRemoteOwnership(t *testing.T) {
	ensureRegistry(t)

	localStream := &fakeControlStream{}
	registry.mu.Lock()
	registry.conns["canonical-local"] = &conn{stream: localStream, peerAddr: "10.0.0.10:8080", fence: 1}
	registry.mu.Unlock()

	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "canonical-local", "self-instance", "10.0.0.1:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced local: ok=%v err=%v", ok, err)
	}
	if ok, err := store.AcquireConnOwnerFenced(ctx, "canonical-remote", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true}}
	pool := &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}}
	setCommandRelay(t, buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool))

	if err := PushOperationalMode("canonical-local", ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING); err != nil {
		t.Fatalf("PushOperationalMode local: %v", err)
	}
	if len(localStream.sent) != 1 {
		t.Fatalf("expected one local control message, got %d", len(localStream.sent))
	}
	localSeed := localStream.sent[0].GetConfigSeed()
	if localSeed == nil || localSeed.GetOperationalMode() != ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING {
		t.Fatalf("expected local draining config seed, got %+v", localSeed)
	}
	if localSeed.GetSeedVersion() == 0 {
		t.Fatal("local operational-mode seed was sent without an allocated version")
	}

	if err := PushOperationalMode("canonical-remote", ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE); err != nil {
		t.Fatalf("PushOperationalMode remote: %v", err)
	}
	if fakeRelay.last == nil {
		t.Fatal("expected relayed command for remote owner")
	}
	remoteSeed := fakeRelay.last.GetConfigSeed()
	if remoteSeed == nil {
		t.Fatal("expected relayed config seed command")
	}
	if remoteSeed.GetNodeId() != "canonical-remote" {
		t.Fatalf("expected remote seed node_id canonical-remote, got %q", remoteSeed.GetNodeId())
	}
	if remoteSeed.GetOperationalMode() != ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE {
		t.Fatalf("expected maintenance mode relay, got %s", remoteSeed.GetOperationalMode())
	}
	if remoteSeed.GetSeedVersion() == 0 {
		t.Fatal("relayed operational-mode seed was sent without an allocated version")
	}
}

func TestSendRelayCoverageMatchesForwardCommandOneof(t *testing.T) {
	ensureRegistry(t)

	store, _ := newTestStore(t)
	ctx := context.Background()
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "peer-instance", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	fakeRelay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true}}
	p := &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}}
	setCommandRelay(t, buildRelay(t, store, "self-instance", "10.0.0.1:9090", p))

	sendByField := map[string]func() error{
		"config_seed":   func() error { return SendConfigSeed("node-1", &ipcpb.ConfigSeed{NodeId: "node-1"}) },
		"dvr_start":     func() error { return SendDVRStart("node-1", &ipcpb.DVRStartRequest{}) },
		"dvr_stop":      func() error { return SendDVRStop("node-1", &ipcpb.DVRStopRequest{}) },
		"clip_delete":   func() error { return SendClipDelete("node-1", &ipcpb.ClipDeleteRequest{}) },
		"dvr_delete":    func() error { return SendDVRDelete("node-1", &ipcpb.DVRDeleteRequest{}) },
		"vod_delete":    func() error { return SendVodDelete("node-1", &ipcpb.VodDeleteRequest{}) },
		"dtsh_sync":     func() error { return SendDtshSyncRequest("node-1", &ipcpb.DtshSyncRequest{}) },
		"stop_sessions": func() error { return SendStopSessions("node-1", &ipcpb.StopSessionsRequest{}) },
		"stop_claimed_sessions": func() error {
			return SendClaimedStopSessionsContext(t.Context(), "node-1", &ipcpb.StopSessionsRequest{TenantId: "tenant", StreamNames: []string{"stream"}, Targets: []*ipcpb.StopSessionsTarget{{InternalName: "stream", SourceGeneration: "10000000-0000-4000-8000-000000000001", ConnectorPid: 123, FenceAdmission: true}}})
		},
		"invalidate_sessions": func() error { return SendInvalidateSessions("node-1", &ipcpb.InvalidateSessionsRequest{}) },
		"deactivate_push_targets": func() error {
			return SendDeactivatePushTargets(context.Background(), "node-1", &ipcpb.DeactivatePushTargets{})
		},
		"processing_job": func() error { return SendProcessingJob("node-1", &ipcpb.ProcessingJobRequest{}) },
		"freeze":         func() error { return SendFreezeRequest("node-1", &ipcpb.FreezeRequest{}) },
		"processing_memory_reservation": func() error {
			return SendProcessingMemoryReservation(context.Background(), "node-1", &ipcpb.ProcessingMemoryReservation{})
		},
		"apply_managed_stream":   func() error { return SendApplyManagedStream("node-1", &ipcpb.ApplyManagedStream{Name: "demo"}) },
		"retract_managed_stream": func() error { return SendRetractManagedStream("node-1", &ipcpb.RetractManagedStream{Name: "demo"}) },
		"drain_stream": func() error {
			return SendDrainStream(context.Background(), "node-1", &ipcpb.DrainStreamRequest{RuntimeName: "live+demo"})
		},
		"reclaim_dvr_segment": func() error { return SendReclaimDVRSegment("node-1", &ipcpb.ReclaimDVRSegment{}) },
		"dvr_repair_list":     func() error { return SendDVRRepairList("node-1", &ipcpb.DVRRepairListRequest{}) },
	}

	oneofFields := foghornrelaypb.File_foghorn_relay_proto.Messages().ByName("ForwardCommandRequest").Oneofs().ByName("command").Fields()
	fieldsFromProto := make(map[string]struct{}, oneofFields.Len())
	for i := 0; i < oneofFields.Len(); i++ {
		fieldsFromProto[string(oneofFields.Get(i).Name())] = struct{}{}
	}
	// Only older replicas relay an update; TestUpdatesAreNeverRelayed covers it.
	delete(fieldsFromProto, "desired_state_update")

	if !maps.Equal(fieldsFromProto, toSet(sendByField)) {
		t.Fatalf("send relay coverage mismatch: proto=%v senders=%v", sortedKeys(fieldsFromProto), sortedKeys(toSet(sendByField)))
	}

	for field, send := range sendByField {
		t.Run(field, func(t *testing.T) {
			fakeRelay.last = nil
			if err := send(); err != nil {
				t.Fatalf("send command %s: %v", field, err)
			}
			if fakeRelay.last == nil || fakeRelay.last.GetCommand() == nil {
				t.Fatalf("send command %s: expected forwarded command", field)
			}
			got := string(fakeRelay.last.ProtoReflect().WhichOneof(fakeRelay.last.ProtoReflect().Descriptor().Oneofs().ByName("command")).Name())
			if got != field {
				t.Fatalf("send command mismatch: expected=%s got=%s", field, got)
			}
		})
	}
}

// Staging rc10: the chapter reclaim sweep runs on every Foghorn replica, and
// the replica that claimed a chapter (eu-2, eu-3) did not hold the recording
// edge's control stream, so each tick logged "Helmsman send failed; node not
// connected" and retried. The delete order reaches the edge through the
// replica that owns its connection.
func TestSendReclaimDVRSegmentRelaysToConnOwnerReplica(t *testing.T) {
	ensureRegistry(t)
	store, _ := newTestStore(t)
	if ok, err := store.AcquireConnOwnerFenced(context.Background(), "fw-stg-edge-eu", "foghorn-eu-1", "10.0.0.17:18019", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}
	fakeRelay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true, StopEffectConfirmed: true}}
	setCommandRelay(t, buildRelay(t, store, "foghorn-eu-2", "10.0.0.18:18019", &mockRelayPool{client: &mockRelayClient{relay: fakeRelay}}))

	req := &ipcpb.ReclaimDVRSegment{RequestId: "chapter-reclaim-c1-0", DvrHash: "dvr1", SegmentNames: []string{"42_1.ts"}}
	if err := SendReclaimDVRSegment("fw-stg-edge-eu", req); err != nil {
		t.Fatalf("reclaim from a replica without the edge's stream: %v", err)
	}
	if fakeRelay.last == nil || fakeRelay.last.GetTargetNodeId() != "fw-stg-edge-eu" {
		t.Fatalf("reclaim was not forwarded to the connection owner: %+v", fakeRelay.last)
	}
	command := fakeRelay.last.ProtoReflect().WhichOneof(fakeRelay.last.ProtoReflect().Descriptor().Oneofs().ByName("command"))
	if command == nil || command.Name() != "reclaim_dvr_segment" {
		t.Fatalf("forwarded command = %v, want reclaim_dvr_segment", command)
	}
}

func toSet[V any](m map[string]V) map[string]struct{} {
	out := make(map[string]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

func sortedKeys(m map[string]struct{}) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}

func TestSendWithRelay_LocalSendErrorDoesNotRelay(t *testing.T) {
	ensureRegistry(t)

	sendErr := fmt.Errorf("stream write failed")
	registry.mu.Lock()
	registry.conns["node-1"] = &conn{stream: &fakeControlStream{err: sendErr}}
	registry.mu.Unlock()

	store, _ := newTestStore(t)
	poolCalled := false
	pool := &trackingRelayPool{called: &poolCalled}
	r := buildRelay(t, store, "self-instance", "10.0.0.1:9090", pool)
	setCommandRelay(t, r)

	tests := []struct {
		name string
		fn   func() error
	}{
		{"DVRStart", func() error { return SendDVRStart("node-1", &ipcpb.DVRStartRequest{}) }},
		{"DVRStop", func() error { return SendDVRStop("node-1", &ipcpb.DVRStopRequest{}) }},
		{"ClipDelete", func() error { return SendClipDelete("node-1", &ipcpb.ClipDeleteRequest{}) }},
		{"DVRDelete", func() error { return SendDVRDelete("node-1", &ipcpb.DVRDeleteRequest{}) }},
		{"VodDelete", func() error { return SendVodDelete("node-1", &ipcpb.VodDeleteRequest{}) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fn()
			if !errors.Is(err, sendErr) {
				t.Fatalf("expected local send error to be returned, got %v", err)
			}
		})
	}

	if poolCalled {
		t.Fatal("relay pool should not be called when local stream send fails")
	}
}

func TestDeleteConnOwnerIfMatch(t *testing.T) {
	store, mr := newTestStore(t)
	ctx := context.Background()

	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-1", "inst-old", "10.0.0.1:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}

	deleted, err := store.DeleteConnOwnerIfMatch(ctx, "node-1", "inst-other", "10.0.0.9:9090", 0)
	if err != nil {
		t.Fatalf("DeleteConnOwnerIfMatch mismatch: %v", err)
	}
	if deleted {
		t.Fatal("expected mismatch cleanup to skip delete")
	}
	if !mr.Exists("{test-cluster}:conn_owner:node-1") {
		t.Fatal("expected conn_owner key to remain after mismatch")
	}

	deleted, err = store.DeleteConnOwnerIfMatch(ctx, "node-1", "inst-old", "10.0.0.1:9090", 1)
	if err != nil {
		t.Fatalf("DeleteConnOwnerIfMatch match: %v", err)
	}
	if !deleted {
		t.Fatal("expected matching cleanup to delete key")
	}
	if mr.Exists("{test-cluster}:conn_owner:node-1") {
		t.Fatal("expected conn_owner key to be deleted")
	}
}

func TestDeleteConnOwnerIfMatch_PreventsStaleCleanupRace(t *testing.T) {
	store, mr := newTestStore(t)
	ctx := context.Background()

	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-race", "inst-old", "10.0.0.1:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced old: ok=%v err=%v", ok, err)
	}
	// The reconnect supersedes with a strictly higher fence.
	if ok, err := store.AcquireConnOwnerFenced(ctx, "node-race", "inst-new", "10.0.0.2:9090", 2); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced new: ok=%v err=%v", ok, err)
	}

	// The old connection's disconnect cleanup carries its own (lower) fence and must not match.
	deleted, err := store.DeleteConnOwnerIfMatch(ctx, "node-race", "inst-old", "10.0.0.1:9090", 1)
	if err != nil {
		t.Fatalf("DeleteConnOwnerIfMatch stale: %v", err)
	}
	if deleted {
		t.Fatal("stale cleanup should not delete ownership of newer connection")
	}

	owner, err := store.GetConnOwner(ctx, "node-race")
	if err != nil {
		t.Fatalf("GetConnOwner: %v", err)
	}
	if owner.InstanceID != "inst-new" || owner.GRPCAddr != "10.0.0.2:9090" {
		t.Fatalf("unexpected owner after stale cleanup: %+v", owner)
	}
	if !mr.Exists("{test-cluster}:conn_owner:node-race") {
		t.Fatal("expected conn_owner key to remain for new owner")
	}
}

func TestRelayKeepsOwnerWhenPeerCannotConfirmSeedOwnership(t *testing.T) {
	ensureRegistry(t)
	store, _ := newTestStore(t)
	if ok, err := store.AcquireConnOwnerFenced(t.Context(), "node-1", "inst-peer", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	peer := &mockRelayClient{relay: &fakeFoghornRelayClient{err: errConnAuthorityUnconfirmed}}
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", &mockRelayPool{client: peer}))
	if err := SendConfigSeed("node-1", &ipcpb.ConfigSeed{NodeId: "node-1"}); err == nil {
		t.Fatal("unconfirmed peer refusal was reported as delivered")
	}
	if owner, err := store.GetConnOwner(t.Context(), "node-1"); err != nil || owner.InstanceID != "inst-peer" {
		t.Fatalf("unconfirmed seed refusal evicted the owner: %+v %v", owner, err)
	}
}

func TestRelayPeerOrigin(t *testing.T) {
	cases := []struct {
		name string
		base string
		want string
		ok   bool
	}{
		{"strips playback path", "https://edge-1.example.com/view", "https://edge-1.example.com", true},
		{"bare host", "https://edge-1.example.com", "https://edge-1.example.com", true},
		{"with port", "http://helmsman:18007", "http://helmsman:18007", true},
		{"trailing slash", "https://edge-1.example.com/", "https://edge-1.example.com", true},
		{"empty", "", "", false},
		{"no scheme", "edge-1.example.com/view", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := RelayPeerOrigin(tc.base)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("RelayPeerOrigin(%q) = (%q, %v), want (%q, %v)", tc.base, got, ok, tc.want, tc.ok)
			}
		})
	}
}
