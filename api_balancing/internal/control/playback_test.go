package control

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

func TestExtractPublicHostFromOutputs(t *testing.T) {
	tests := []struct {
		name     string
		outputs  map[string]any
		expected string
	}{
		{
			name: "hls_protocol_relative",
			outputs: map[string]any{
				"HLS": "//localhost:18090/view/stream/index.m3u8",
			},
			expected: "localhost:18090",
		},
		{
			name: "http_array",
			outputs: map[string]any{
				"HTTP": []any{"http://media.example.com:8080/live/stream/index.m3u8"},
			},
			expected: "media.example.com:8080",
		},
		{
			name: "no_matches",
			outputs: map[string]any{
				"WHEP": "https://example.com/webrtc/stream",
			},
			expected: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := ExtractPublicHostFromOutputs(test.outputs)
			if actual != test.expected {
				t.Fatalf("expected %q, got %q", test.expected, actual)
			}
		})
	}
}

func TestCalculateGeoDistance(t *testing.T) {
	tests := []struct {
		name     string
		lat1     float64
		lon1     float64
		lat2     float64
		lon2     float64
		expected float64
		maxDelta float64
	}{
		{
			name:     "same_point",
			lat1:     0,
			lon1:     0,
			lat2:     0,
			lon2:     0,
			expected: 0,
			maxDelta: 0.0001,
		},
		{
			name:     "one_degree_equator",
			lat1:     0,
			lon1:     0,
			lat2:     0,
			lon2:     1,
			expected: 111.195,
			maxDelta: 0.1,
		},
		{
			name:     "half_earth",
			lat1:     0,
			lon1:     0,
			lat2:     0,
			lon2:     180,
			expected: 20015.086,
			maxDelta: 0.5,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := CalculateGeoDistance(test.lat1, test.lon1, test.lat2, test.lon2)
			delta := math.Abs(actual - test.expected)
			if delta > test.maxDelta {
				t.Fatalf("expected %v +/- %v, got %v", test.expected, test.maxDelta, actual)
			}
		})
	}
}

func TestDeriveMistHTTPBase(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			// Production edges advertise https://<edge domain>/view; Caddy
			// serves it on 443 and routes /view to Mist's loopback listener.
			name:     "edge_public_url_keeps_tls_origin_and_view_path",
			input:    "https://edge-a.media.example.com/view",
			expected: "https://edge-a.media.example.com/view",
		},
		{
			name:     "trailing_slash_trimmed",
			input:    "https://edge-a.media.example.com/view/",
			expected: "https://edge-a.media.example.com/view",
		},
		{
			name:     "preserve_custom_port",
			input:    "http://edge:8082",
			expected: "http://edge:8082",
		},
		{
			name:     "query_dropped",
			input:    "https://edge.example.com/view?x=1#f",
			expected: "https://edge.example.com/view",
		},
		{name: "no_scheme", input: "example.com", expected: ""},
		{name: "non_http_scheme", input: "dtsc://edge.example.com:4200", expected: ""},
		{name: "userinfo", input: "https://u:p@edge.example.com/view", expected: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := DeriveMistHTTPBase(test.input)
			if actual != test.expected {
				t.Fatalf("expected %q, got %q", test.expected, actual)
			}
		})
	}
}

func TestRemoteArtifactFiltering_ExcludesUnauthorizedPeers(t *testing.T) {
	remoteHits := []*RemoteArtifactInfo{
		{PeerCluster: "authorized-1", BaseURL: "https://a.example.com", GeoLat: 0, GeoLon: 0},
		{PeerCluster: "unauthorized", BaseURL: "https://b.example.com", GeoLat: 0, GeoLon: 0},
	}
	allowedClusters := []*clusterpeerpb.TenantClusterPeer{{ClusterId: "authorized-1"}}

	var authorizedHits []*RemoteArtifactInfo
	for _, h := range remoteHits {
		if isAuthorizedPeerCluster(h.PeerCluster, allowedClusters) {
			authorizedHits = append(authorizedHits, h)
		}
	}

	if len(authorizedHits) != 1 {
		t.Fatalf("expected 1 authorized hit, got %d", len(authorizedHits))
	}
	if authorizedHits[0].PeerCluster != "authorized-1" {
		t.Fatalf("expected authorized-1, got %s", authorizedHits[0].PeerCluster)
	}
}

func TestRemoteArtifactFiltering_AllUnauthorizedYieldsNoHits(t *testing.T) {
	remoteHits := []*RemoteArtifactInfo{
		{PeerCluster: "unauthorized-1", BaseURL: "https://a.example.com"},
		{PeerCluster: "unauthorized-2", BaseURL: "https://b.example.com"},
	}
	allowedClusters := []*clusterpeerpb.TenantClusterPeer{{ClusterId: "some-other-cluster"}}

	var authorizedHits []*RemoteArtifactInfo
	for _, h := range remoteHits {
		if isAuthorizedPeerCluster(h.PeerCluster, allowedClusters) {
			authorizedHits = append(authorizedHits, h)
		}
	}

	if len(authorizedHits) != 0 {
		t.Fatalf("expected 0 authorized hits, got %d", len(authorizedHits))
	}
}

type stubPeerResolver struct{}

func (s stubPeerResolver) GetPeerAddr(clusterID string) string { return "foghorn.example:18029" }

type stubFedClient struct{}

func (s stubFedClient) PrepareArtifact(ctx context.Context, clusterID, addr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error) {
	return &foghornfederationpb.PrepareArtifactResponse{Ready: true, Url: "https://s3.example.com/artifact-1.mp4?sig=x", InternalName: "stream-a", StreamInternalName: "source-stream-a", Format: "mp4", TracksJson: `[{"type":"video","codec":"H264"},{"type":"audio","codec":"AAC"}]`}, nil
}

func TestResolveRemoteArtifact_RejectsUnauthorizedOriginCluster(t *testing.T) {
	deps := &PlaybackDependencies{
		FedClient:      stubFedClient{},
		PeerResolver:   stubPeerResolver{},
		LocalClusterID: "cluster-local",
	}

	_, err := resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "cluster-other", "clip", "tenant-1", []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-allowed"}}, nil)
	if err == nil {
		t.Fatal("expected unauthorized origin cluster error")
	}
	if !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("expected not authorized error, got %v", err)
	}
}

// An origin the tenant is entitled to, but that this cell cannot reach right
// now, is a retryable outage; only an origin outside the grants is a refusal.
func TestResolveRemoteArtifact_EntitledButUnreachableOriginIsRetryable(t *testing.T) {
	deps := &PlaybackDependencies{
		FedClient:      stubFedClient{},
		PeerResolver:   stubPeerResolver{},
		LocalClusterID: "staging-media-eu",
	}
	resp := &commodorepb.ResolveArtifactPlaybackIDResponse{
		AuthorityClusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "staging-media-eu"}, {ClusterId: "staging-media-us"}},
	}
	routing := []*clusterpeerpb.TenantClusterPeer{{ClusterId: "staging-media-eu"}}

	_, err := resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "staging-media-us", "vod", "tenant-1", routing, resp)
	if !errors.Is(err, ErrOriginClusterUnreachable) {
		t.Fatalf("err = %v, want ErrOriginClusterUnreachable", err)
	}
	if grpcstatus.Code(err) == codes.PermissionDenied {
		t.Fatal("a reachability gap must not be reported as a permission refusal")
	}

	_, err = resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "cluster-foreign", "vod", "tenant-1", routing, resp)
	if grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("origin outside the grants: code = %v (%v), want PermissionDenied", grpcstatus.Code(err), err)
	}
}

type notFoundFedClient struct{}

func (notFoundFedClient) PrepareArtifact(context.Context, string, string, *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error) {
	return &foghornfederationpb.PrepareArtifactResponse{Error: PrepareArtifactNotFoundRefusal}, nil
}

// A clip, VOD or DVR chapter deleted in its origin cell is not found there; the
// asking cell answers the same not-found instead of a generic origin error.
func TestResolveRemoteArtifact_OriginNotFoundIsContentNotFound(t *testing.T) {
	deps := &PlaybackDependencies{FedClient: notFoundFedClient{}, PeerResolver: stubPeerResolver{}, LocalClusterID: "cluster-local"}
	for _, contentType := range []string{"clip", "vod"} {
		_, err := resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "cluster-origin", contentType, "tenant-1",
			[]*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-origin"}}, nil)
		if !errors.Is(err, ErrPlaybackContentNotFound) {
			t.Fatalf("%s deleted at origin: err=%v, want ErrPlaybackContentNotFound", contentType, err)
		}
	}
}

func TestResolveRemoteArtifact_RejectsWhenTenantPeerDataMissing(t *testing.T) {
	deps := &PlaybackDependencies{
		FedClient:      stubFedClient{},
		PeerResolver:   stubPeerResolver{},
		LocalClusterID: "cluster-local",
	}

	_, err := resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "cluster-origin", "clip", "tenant-1", nil, nil)
	if err == nil {
		t.Fatal("expected authorization error when peer list is unavailable")
	}
	if !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("expected not authorized error, got %v", err)
	}
}

func TestResolveRemoteArtifact_AdoptionUpsertHealsMissingOriginMetadata(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO foghorn.artifacts").
		WithArgs("artifact-1", "clip", "tenant-1", "stream-a", "source-stream-a", "mp4", "synced", "cluster-origin", sql.NullString{}, `[{"type":"video","codec":"H264"},{"type":"audio","codec":"AAC"}]`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE foghorn.artifacts").
		WithArgs("artifact-1", "tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	deps := &PlaybackDependencies{
		DB:             mockDB,
		FedClient:      stubFedClient{},
		PeerResolver:   stubPeerResolver{},
		LocalClusterID: "cluster-local",
	}

	_, err = resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "cluster-origin", "clip", "tenant-1", []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-origin"}}, nil)
	if err == nil {
		t.Fatal("expected error from recursed resolution after adoption (artifactResp nil)")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
}

// peerRelayFedClient simulates an origin that returns a hot-but-unsynced
// peer-relay response: Ready=true, a peer_relay_url, and NO S3 url.
type peerRelayFedClient struct{}

func (peerRelayFedClient) PrepareArtifact(ctx context.Context, clusterID, addr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error) {
	return &foghornfederationpb.PrepareArtifactResponse{
		Ready:            true,
		PeerRelayUrl:     "https://edge-b.example.com/internal/artifact/vod/artifact-1.mp4",
		PeerRelayGrantId: "grant-xyz",
		TracksJson:       `[{"type":"video","codec":"H264"}]`,
		InternalName:     "stream-a",
		Format:           "mp4",
	}, nil
}

// A hot-but-unsynced peer-relay response must still adopt a local pointer row
// (so the recursion terminates instead of re-federating forever), but with
// sync_status='pending' — never a false 'synced'.
func TestResolveRemoteArtifact_PeerRelayAdoptsPendingNotSynced(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO foghorn.artifacts").
		WithArgs("artifact-1", "clip", "tenant-1", "stream-a", "", "mp4", "pending", "cluster-origin", sql.NullString{}, `[{"type":"video","codec":"H264"}]`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE foghorn.artifacts").
		WithArgs("artifact-1", "tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	deps := &PlaybackDependencies{
		DB:             mockDB,
		FedClient:      peerRelayFedClient{},
		PeerResolver:   stubPeerResolver{},
		LocalClusterID: "cluster-local",
	}

	// artifactResp nil makes the post-adoption recursion return immediately
	// (content not found) instead of needing a full re-query mock — we're
	// asserting the adoption shape, and that it does NOT loop.
	_, err = resolveRemoteArtifact(context.Background(), deps, "playback-1", "artifact-1", "cluster-origin", "clip", "tenant-1", []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-origin"}}, nil)
	if err == nil {
		t.Fatal("expected error from recursed resolution after adoption (artifactResp nil)")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations (peer-relay must adopt pending): %v", err)
	}
}

// redirectFedClient simulates an origin cluster that redirects PrepareArtifact
// to a different storage cluster. The first call (to origin) returns a
// redirect; the second (to the redirect target) returns ready=true.
type redirectFedClient struct {
	originCluster   string
	redirectCluster string
	calls           int
}

func (s *redirectFedClient) PrepareArtifact(ctx context.Context, clusterID, addr string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error) {
	s.calls++
	if clusterID == s.originCluster {
		return &foghornfederationpb.PrepareArtifactResponse{RedirectClusterId: s.redirectCluster}, nil
	}
	return &foghornfederationpb.PrepareArtifactResponse{
		Ready:              true,
		Url:                "https://s3.example.com/artifact-1.mp4?sig=x",
		InternalName:       "stream-a",
		StreamInternalName: "source-stream-a",
		Format:             "mp4",
	}, nil
}

// TestResolveRemoteArtifact_RedirectPreservesOriginCluster asserts that when
// PrepareArtifact returns redirect_cluster_id, the local adoption row keeps
// the original origin_cluster_id (provenance) and writes the redirect target
// to storage_cluster_id (where the bytes live). Without this distinction,
// later read sites cannot tell origin and storage apart.
func TestResolveRemoteArtifact_RedirectPreservesOriginCluster(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer mockDB.Close()

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO foghorn.artifacts").
		WithArgs(
			"artifact-1", "clip", "tenant-1",
			"stream-a", "source-stream-a", "mp4",
			"synced",         // origin returned an S3 URL
			"cluster-origin", // origin_cluster_id stays original
			sql.NullString{String: "cluster-storage", Valid: true}, // storage_cluster_id captures redirect
			"", // storage peer omitted track metadata
		).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE foghorn.artifacts").
		WithArgs("artifact-1", "tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	deps := &PlaybackDependencies{
		DB: mockDB,
		FedClient: &redirectFedClient{
			originCluster:   "cluster-origin",
			redirectCluster: "cluster-storage",
		},
		PeerResolver:   stubPeerResolver{},
		LocalClusterID: "cluster-local",
	}

	_, err = resolveRemoteArtifact(context.Background(), deps, "playback-1",
		"artifact-1", "cluster-origin", "clip", "tenant-1",
		[]*clusterpeerpb.TenantClusterPeer{
			{ClusterId: "cluster-origin"},
			{ClusterId: "cluster-storage"},
		}, nil)
	if err == nil {
		t.Fatal("expected error from recursed resolution after adoption (artifactResp nil)")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
}

func TestBuildThumbnailAssets(t *testing.T) {
	tests := []struct {
		name         string
		chandlerBase string
		assetKey     string
		want         *sharedpb.ThumbnailAssets
	}{
		{
			name:         "live stream",
			chandlerBase: "https://chandler.example.com",
			assetKey:     "stream-uuid-123",
			want: &sharedpb.ThumbnailAssets{
				PosterUrl:    "https://chandler.example.com/assets/stream-uuid-123/poster.jpg",
				SpriteVttUrl: "https://chandler.example.com/assets/stream-uuid-123/sprite.vtt",
				SpriteJpgUrl: "https://chandler.example.com/assets/stream-uuid-123/sprite.jpg",
				AssetKey:     "stream-uuid-123",
			},
		},
		{
			name:         "DVR artifact with trailing slash",
			chandlerBase: "https://chandler.example.com/",
			assetKey:     "abc123hash",
			want: &sharedpb.ThumbnailAssets{
				PosterUrl:    "https://chandler.example.com/assets/abc123hash/poster.jpg",
				SpriteVttUrl: "https://chandler.example.com/assets/abc123hash/sprite.vtt",
				SpriteJpgUrl: "https://chandler.example.com/assets/abc123hash/sprite.jpg",
				AssetKey:     "abc123hash",
			},
		},
		{
			name:         "empty base returns nil",
			chandlerBase: "",
			assetKey:     "key",
			want:         nil,
		},
		{
			name:         "empty asset key returns nil",
			chandlerBase: "https://chandler.example.com",
			assetKey:     "",
			want:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildThumbnailAssets(tt.chandlerBase, tt.assetKey)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected non-nil, got nil")
			}
			if got.PosterUrl != tt.want.PosterUrl {
				t.Errorf("PosterUrl: got %q, want %q", got.PosterUrl, tt.want.PosterUrl)
			}
			if got.SpriteVttUrl != tt.want.SpriteVttUrl {
				t.Errorf("SpriteVttUrl: got %q, want %q", got.SpriteVttUrl, tt.want.SpriteVttUrl)
			}
			if got.SpriteJpgUrl != tt.want.SpriteJpgUrl {
				t.Errorf("SpriteJpgUrl: got %q, want %q", got.SpriteJpgUrl, tt.want.SpriteJpgUrl)
			}
			if got.AssetKey != tt.want.AssetKey {
				t.Errorf("AssetKey: got %q, want %q", got.AssetKey, tt.want.AssetKey)
			}
		})
	}
}

func TestBuildPosterThumbnailAssets(t *testing.T) {
	got := buildPosterThumbnailAssets("https://chandler.example.com/", "stream-uuid-123")
	if got == nil {
		t.Fatal("expected poster thumbnail assets")
	}
	if got.PosterUrl != "https://chandler.example.com/assets/stream-uuid-123/poster.jpg" {
		t.Fatalf("PosterUrl: got %q", got.PosterUrl)
	}
	if got.AssetKey != "stream-uuid-123" {
		t.Fatalf("AssetKey: got %q", got.AssetKey)
	}
	if got.SpriteVttUrl != "" || got.SpriteJpgUrl != "" {
		t.Fatalf("expected poster-only assets, got spriteVtt=%q spriteJpg=%q", got.SpriteVttUrl, got.SpriteJpgUrl)
	}
}

// ResolveAndAdoptRemoteArtifact must reject an origin cluster outside the
// tenant's peer allowlist before any federation — the direct-edge security gate.
func TestResolveAndAdoptRemoteArtifact_RejectsUnauthorizedOrigin(t *testing.T) {
	prev := GetLocalClusterID()
	SetLocalClusterID("cluster-local")
	t.Cleanup(func() { SetLocalClusterID(prev) })

	_, err := ResolveAndAdoptRemoteArtifact(
		context.Background(),
		"artifact-1", "clip", "internal-1",
		"cluster-evil", "tenant-1",
		[]*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-allowed"}},
	)
	if err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("expected not-authorized error for origin outside allowlist, got %v", err)
	}
}
