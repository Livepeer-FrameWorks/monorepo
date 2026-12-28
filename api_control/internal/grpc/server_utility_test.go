package grpc

import (
	"database/sql"
	"net"
	"testing"
	"time"

	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

func TestValidateBehavior_AllValid(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		PhoneNumber: "",
		HumanCheck:  "human",
		Behavior: &commodorepb.BehaviorData{
			FormShownAt: 1000,
			SubmittedAt: 10000,
			Mouse:       true,
			Typed:       true,
		},
	}
	if !validateBehavior(req) {
		t.Fatal("expected valid")
	}
}

func TestPosterOnlyThumbnailAssets(t *testing.T) {
	got := posterOnlyThumbnailAssets(&sharedpb.ThumbnailAssets{
		PosterUrl:    "http://localhost:18090/assets/stream/poster.jpg",
		SpriteVttUrl: "http://localhost:18090/assets/stream/sprite.vtt",
		SpriteJpgUrl: "http://localhost:18090/assets/stream/sprite.jpg",
		AssetKey:     "stream",
	})
	if got == nil {
		t.Fatal("expected poster-only thumbnail assets")
	}
	if got.GetPosterUrl() != "http://localhost:18090/assets/stream/poster.jpg" {
		t.Fatalf("poster URL = %q", got.GetPosterUrl())
	}
	if got.GetAssetKey() != "stream" {
		t.Fatalf("asset key = %q", got.GetAssetKey())
	}
	if got.GetSpriteVttUrl() != "" || got.GetSpriteJpgUrl() != "" {
		t.Fatalf("expected no sprite URLs, got vtt=%q jpg=%q", got.GetSpriteVttUrl(), got.GetSpriteJpgUrl())
	}
}

func TestValidateBehavior_HoneypotFilled(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		PhoneNumber: "555-1234",
		HumanCheck:  "human",
		Behavior:    &commodorepb.BehaviorData{FormShownAt: 1000, SubmittedAt: 10000, Mouse: true},
	}
	if validateBehavior(req) {
		t.Fatal("honeypot filled should be invalid")
	}
}

func TestValidateBehavior_WrongHumanCheck(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "bot",
		Behavior:   &commodorepb.BehaviorData{FormShownAt: 1000, SubmittedAt: 10000, Mouse: true},
	}
	if validateBehavior(req) {
		t.Fatal("wrong human check should be invalid")
	}
}

func TestValidateBehavior_NilBehavior(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "human",
		Behavior:   nil,
	}
	if validateBehavior(req) {
		t.Fatal("nil behavior should be invalid")
	}
}

func TestValidateBehavior_TooFast(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "human",
		Behavior:   &commodorepb.BehaviorData{FormShownAt: 1000, SubmittedAt: 2000, Mouse: true},
	}
	if validateBehavior(req) {
		t.Fatal("too fast (1s) should be invalid")
	}
}

func TestValidateBehavior_TooSlow(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "human",
		Behavior: &commodorepb.BehaviorData{
			FormShownAt: 0,
			SubmittedAt: 31 * 60 * 1000, // 31 minutes
			Mouse:       true,
		},
	}
	if validateBehavior(req) {
		t.Fatal("too slow (31min) should be invalid")
	}
}

func TestValidateBehavior_NoInteraction(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "human",
		Behavior:   &commodorepb.BehaviorData{FormShownAt: 1000, SubmittedAt: 10000, Mouse: false, Typed: false},
	}
	if validateBehavior(req) {
		t.Fatal("no mouse/typed interaction should be invalid")
	}
}

func TestValidateBehavior_MouseOnly(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "human",
		Behavior:   &commodorepb.BehaviorData{FormShownAt: 1000, SubmittedAt: 10000, Mouse: true, Typed: false},
	}
	if !validateBehavior(req) {
		t.Fatal("mouse-only interaction should be valid")
	}
}

func TestValidateBehavior_TypedOnly(t *testing.T) {
	req := &commodorepb.RegisterRequest{
		HumanCheck: "human",
		Behavior:   &commodorepb.BehaviorData{FormShownAt: 1000, SubmittedAt: 10000, Mouse: false, Typed: true},
	}
	if !validateBehavior(req) {
		t.Fatal("typed-only interaction should be valid")
	}
}

func TestMaskTargetURI_RTMPWithKey(t *testing.T) {
	masked := maskTargetURI("rtmp://live.twitch.tv/app/live_abc123def456")
	if masked == "rtmp://live.twitch.tv/app/live_abc123def456" {
		t.Fatal("key should be masked")
	}
	if masked != "rtmp://live.twitch.tv/redacted" {
		t.Fatalf("unexpected mask: %q", masked)
	}
}

func TestMaskTargetURI_ShortLastSegment(t *testing.T) {
	masked := maskTargetURI("rtmp://host/app/key")
	if masked != "rtmp://host/redacted" {
		t.Fatalf("short key should be fully masked, got %q", masked)
	}
}

func TestMaskTargetURI_SRTWithQuery(t *testing.T) {
	masked := maskTargetURI("srt://host:9710?streamid=test&passphrase=secret")
	if masked == "" {
		t.Fatal("should not be empty")
	}
	// Query params should be stripped
	if contains(masked, "passphrase") || contains(masked, "secret") {
		t.Fatalf("query params should be stripped, got %q", masked)
	}
}

func TestMaskTargetURI_WithCredentials(t *testing.T) {
	masked := maskTargetURI("rtmp://user:pass@host/app/key")
	if contains(masked, "user") || contains(masked, "pass") {
		t.Fatalf("credentials should be stripped, got %q", masked)
	}
}

func TestMaskTargetURI_InvalidURI(t *testing.T) {
	masked := maskTargetURI("://invalid")
	if masked != "****" {
		t.Fatalf("expected '****' for invalid URI, got %q", masked)
	}
}

func TestMaskTargetURI_NoPath(t *testing.T) {
	masked := maskTargetURI("rtmp://host")
	if masked == "" {
		t.Fatal("should not be empty")
	}
}

func TestValidatePushTargetURI_Valid(t *testing.T) {
	for _, uri := range []string{
		"rtmp://live.twitch.tv/app/key",
		"rtmps://secure.example.com/live/stream",
		"srt://srt.host:9710",
	} {
		if err := validatePushTargetURI(uri); err != nil {
			t.Errorf("%s: unexpected error: %v", uri, err)
		}
	}
}

// Names that lead to the edge itself or its network are refused when the
// target is saved, on every port; a public server may use any port.
func TestValidatePushTargetURI_HostNames(t *testing.T) {
	for uri, ok := range map[string]bool{
		"rtmp://receiver.example.com:80/app/key":   true,
		"rtmp://receiver.example.com:4242/app/key": true,
		"rtmp://localhost:4242/app/key":            false,
		"rtmp://localhost./app/key":                false,
		"rtmp://a.localhost/app/key":               false,
		"rtmp://service.internal:80/app/key":       false,
		"srt://box.local:9000":                     false,
		"rtmps://nas.home.arpa/app/key":            false,
	} {
		if err := validatePushTargetURI(uri); (err == nil) != ok {
			t.Errorf("%s: err = %v, want accepted=%v", uri, err, ok)
		}
	}
	if err := validatePushTargetURIWithPolicy("rtmp://service.internal/app/key", restream.DestinationPolicy{AllowPrivate: true}); err != nil {
		t.Errorf("a private name with private destinations allowed: %v", err)
	}
}

func TestValidatePushTargetURI_InvalidScheme(t *testing.T) {
	for _, uri := range []string{
		"http://example.com/stream",
		"https://example.com/stream",
		"ftp://files.example.com",
	} {
		if err := validatePushTargetURI(uri); err == nil {
			t.Errorf("%s: expected error for invalid scheme", uri)
		}
	}
}

// Mist's push output listens on the edge when an SRT target is not a plain
// caller, and Mist's resolver reads a numeric last label or a zoned literal as
// an address, so each of these would leave the edge with a port open for the
// tenant or a connection to a host the policy never judged.
func TestValidatePushTargetURI_RefusesTargetsMistWouldNotDialAsJudged(t *testing.T) {
	for _, uri := range []string{
		"srt://1.1.1.1:9000?mode=listener",
		"srt://srt.host:9000?mode=server",
		"srt://srt.host:9000?mode=rendezvous",
		"srt://srt.host:9000?MODE=listener",
		"srt://srt.host:9000?mode=caller&mode=listener",
		"srt://srt.host:9000?adapter=0.0.0.0",
		"srt://user@1.1.1.1@srt.host:9000",
		"rtmp://2130706433/live/key",
		"rtmp://127.1/live/key",
		"rtmp://0x7f000001/live/key",
		"rtmps://169.254.43518/live/key",
		"rtmp://[fe80::1%25eth0]/live/key",
	} {
		if err := validatePushTargetURI(uri); err == nil {
			t.Errorf("%s: accepted, want refusal", uri)
		}
	}
	for _, uri := range []string{
		"srt://srt.host:9000?mode=caller",
		"srt://srt.host:9000?streamid=abc&latency=200",
		"rtmp://a.rtmp.youtube.com/live2/key",
	} {
		if err := validatePushTargetURI(uri); err != nil {
			t.Errorf("%s: unexpected error: %v", uri, err)
		}
	}
}

func TestValidatePushTargetURI_NoHost(t *testing.T) {
	if err := validatePushTargetURI("rtmp:///app/key"); err == nil {
		t.Fatal("expected error for missing host")
	}
}

func TestValidatePushTargetURI_RedactsOperatorPolicyDetails(t *testing.T) {
	_, denied, err := net.ParseCIDR("203.0.113.0/24")
	if err != nil {
		t.Fatal(err)
	}
	err = validatePushTargetURIWithPolicy("rtmp://203.0.113.7/live/key", restream.DestinationPolicy{DeniedCIDRs: []*net.IPNet{denied}})
	if err == nil {
		t.Fatal("expected operator-policy rejection")
	}
	if got := err.Error(); got != "destination is not allowed: it must be a public RTMP, RTMPS or SRT address, not a private, reserved or blocked one" {
		t.Fatalf("unexpected tenant-facing policy error: %q", got)
	}
}

func TestValidatePushTargetURI_UsesStartupSnapshotInsteadOfEnvironment(t *testing.T) {
	t.Setenv("RESTREAM_DENIED_CIDRS", "operator-secret-not-a-cidr")
	if err := validatePushTargetURIWithPolicy("rtmp://public.example.test/live/key", restream.DestinationPolicy{}); err != nil {
		t.Fatalf("request validation re-read operator environment: %v", err)
	}
}

func TestSelectActiveIngestCluster_Fresh(t *testing.T) {
	now := time.Now()
	id, ok := selectActiveIngestCluster(
		sql.NullString{String: "cluster-1", Valid: true},
		sql.NullTime{Time: now.Add(-30 * time.Second), Valid: true},
		now,
	)
	if !ok || id != "cluster-1" {
		t.Fatalf("expected (cluster-1, true), got (%q, %v)", id, ok)
	}
}

func TestSelectActiveIngestCluster_Stale(t *testing.T) {
	now := time.Now()
	_, ok := selectActiveIngestCluster(
		sql.NullString{String: "cluster-1", Valid: true},
		sql.NullTime{Time: now.Add(-5 * time.Minute), Valid: true},
		now,
	)
	if ok {
		t.Fatal("stale cluster should return false")
	}
}

func TestSelectActiveIngestCluster_NullClusterID(t *testing.T) {
	_, ok := selectActiveIngestCluster(
		sql.NullString{Valid: false},
		sql.NullTime{Time: time.Now(), Valid: true},
		time.Now(),
	)
	if ok {
		t.Fatal("null cluster ID should return false")
	}
}

func TestSelectActiveIngestCluster_EmptyClusterID(t *testing.T) {
	_, ok := selectActiveIngestCluster(
		sql.NullString{String: "", Valid: true},
		sql.NullTime{Time: time.Now(), Valid: true},
		time.Now(),
	)
	if ok {
		t.Fatal("empty cluster ID should return false")
	}
}

func TestSelectActiveIngestCluster_NullUpdatedAt(t *testing.T) {
	_, ok := selectActiveIngestCluster(
		sql.NullString{String: "cluster-1", Valid: true},
		sql.NullTime{Valid: false},
		time.Now(),
	)
	if ok {
		t.Fatal("null updatedAt should return false")
	}
}

func TestClusterInPeers_Found(t *testing.T) {
	peers := []*clusterpeerpb.TenantClusterPeer{
		{ClusterId: "c1"},
		{ClusterId: "c2"},
		{ClusterId: "c3"},
	}
	if !clusterInPeers(peers, "c2") {
		t.Fatal("expected true for c2")
	}
}

func TestClusterInPeers_NotFound(t *testing.T) {
	peers := []*clusterpeerpb.TenantClusterPeer{
		{ClusterId: "c1"},
	}
	if clusterInPeers(peers, "c99") {
		t.Fatal("expected false")
	}
}

func TestClusterInPeers_Empty(t *testing.T) {
	if clusterInPeers(nil, "c1") {
		t.Fatal("expected false for nil peers")
	}
}

func TestBuildClusterFanoutTargets_NilRoute(t *testing.T) {
	targets := buildClusterFanoutTargets(nil)
	if targets != nil {
		t.Fatal("expected nil for nil route")
	}
}

func TestBuildClusterFanoutTargets_Dedup(t *testing.T) {
	route := &clusterRoute{
		clusterID:               "c1",
		foghornAddr:             "addr1",
		officialClusterID:       "c1",
		officialFoghornGrpcAddr: "addr1",
		foghornAddrsByCluster: map[string][]string{
			"c1": []string{"addr1", "addr1b"},
		},
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{
			{ClusterId: "c1", FoghornGrpcAddr: "addr1"},
			{ClusterId: "c2", FoghornGrpcAddr: "addr2"},
		},
	}
	targets := buildClusterFanoutTargets(route)
	if len(targets) != 2 {
		t.Fatalf("expected 2 deduplicated cluster targets, got %d", len(targets))
	}
}

func TestFoghornCandidatesFromRoute_DedupesAllSources(t *testing.T) {
	route := &clusterRoute{
		clusterID:   "c1",
		foghornAddr: "addr1",
		foghornAddrsByCluster: map[string][]string{
			"c1": []string{"addr1", "addr2"},
		},
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{
			{ClusterId: "c1", FoghornGrpcAddr: "addr2"},
			{ClusterId: "c1", FoghornGrpcAddr: "addr3"},
		},
	}

	got := foghornCandidatesFromRoute(route, "c1")
	want := []string{"addr1", "addr2", "addr3"}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
}

func TestNextFoghornAddr_RotatesPerCluster(t *testing.T) {
	s := &CommodoreServer{foghornCandidateNext: map[string]int{}}
	candidates := []string{"addr1", "addr2"}

	if got := s.nextFoghornAddr("c1", candidates); got != "addr1" {
		t.Fatalf("first candidate=%q, want addr1", got)
	}
	if got := s.nextFoghornAddr("c1", candidates); got != "addr2" {
		t.Fatalf("second candidate=%q, want addr2", got)
	}
	if got := s.nextFoghornAddr("c1", candidates); got != "addr1" {
		t.Fatalf("third candidate=%q, want addr1", got)
	}

	if got := s.nextFoghornAddr("c2", candidates); got != "addr1" {
		t.Fatalf("separate cluster first candidate=%q, want addr1", got)
	}
}

func TestBuildClusterFanoutTargets_SkipsEmptyAddr(t *testing.T) {
	route := &clusterRoute{
		clusterID:   "c1",
		foghornAddr: "",
		clusterPeers: []*clusterpeerpb.TenantClusterPeer{
			{ClusterId: "c2", FoghornGrpcAddr: "addr2"},
		},
	}
	targets := buildClusterFanoutTargets(route)
	if len(targets) != 1 {
		t.Fatalf("expected 1 target (empty addr skipped), got %d", len(targets))
	}
	if targets[0].clusterID != "c2" {
		t.Fatalf("expected c2, got %s", targets[0].clusterID)
	}
}

func TestBuildClusterFanoutTargets_DistinctOfficial(t *testing.T) {
	route := &clusterRoute{
		clusterID:               "c1",
		foghornAddr:             "addr1",
		officialClusterID:       "c2",
		officialFoghornGrpcAddr: "addr2",
	}
	targets := buildClusterFanoutTargets(route)
	if len(targets) != 2 {
		t.Fatalf("expected 2 targets (primary + official), got %d", len(targets))
	}
}

func TestFilterPeersByPolicy_UsesGrantProvenance(t *testing.T) {
	peers := []*clusterpeerpb.TenantClusterPeer{
		{ClusterId: "official", ClusterClass: "platform_official", AccessActive: true, SubscriptionStatus: "active", AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PLATFORM_TIER},
		{ClusterId: "byo-owner", ClusterClass: "tenant_private", AccessActive: true, SubscriptionStatus: "active", AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OWNER},
		{ClusterId: "invited-private", ClusterClass: "tenant_private", AccessActive: true, SubscriptionStatus: "active", AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PRIVATE_INVITE},
		{ClusterId: "forged-marketplace-invite", ClusterClass: "third_party_marketplace", AccessActive: true, SubscriptionStatus: "active", AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PRIVATE_INVITE},
		{ClusterId: "marketplace", ClusterClass: "third_party_marketplace", AccessActive: true, SubscriptionStatus: "active", AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION},
		{ClusterId: "unknown", ClusterClass: "platform_official", AccessActive: true, SubscriptionStatus: "active"},
		{ClusterId: "inactive", ClusterClass: "platform_official", SubscriptionStatus: "active", AccessSource: clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PLATFORM_TIER},
	}
	filtered := filterPeersByPolicy(peers, map[string]struct{}{"platform_official": {}})
	if len(filtered) != 3 {
		t.Fatalf("expected official, owner, and invited peers, got %d", len(filtered))
	}
	got := []string{filtered[0].GetClusterId(), filtered[1].GetClusterId(), filtered[2].GetClusterId()}
	want := []string{"official", "byo-owner", "invited-private"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unexpected peers: %v", got)
		}
	}
}

func TestFilterHealthyPeers_DropsEveryNonHealthyState(t *testing.T) {
	peers := []*clusterpeerpb.TenantClusterPeer{
		{ClusterId: "healthy", HealthStatus: " healthy "},
		{ClusterId: "self-hosted", ClusterClass: "tenant_private", ClusterType: "self-hosted", HealthStatus: "offline"},
		{ClusterId: "degraded", HealthStatus: "degraded"},
		{ClusterId: "unknown", HealthStatus: "unknown"},
		{ClusterId: "empty"},
	}
	filtered := filterHealthyPeers(peers)
	if len(filtered) != 1 || filtered[0].GetClusterId() != "healthy" {
		t.Fatalf("expected only the explicitly healthy peer, got %+v", filtered)
	}
}

func TestFilterOfficialClusterByAdmission(t *testing.T) {
	newRoute := func() *clusterRoute {
		return &clusterRoute{
			officialClusterID:       "official",
			officialClusterSlug:     "official-slug",
			officialBaseURL:         "example.test",
			officialClusterName:     "Official",
			officialFoghornGrpcAddr: "foghorn:5000",
		}
	}

	t.Run("retains entitled official peer regardless of health", func(t *testing.T) {
		route := newRoute()
		route.admissionPeers = []*clusterpeerpb.TenantClusterPeer{{ClusterId: "official", HealthStatus: "degraded"}}
		filterOfficialClusterByAdmission(route)
		if route.officialClusterID != "official" || route.officialFoghornGrpcAddr == "" {
			t.Fatalf("entitled official identity was cleared: %+v", route)
		}
	})

	for _, test := range []struct {
		name  string
		peers []*clusterpeerpb.TenantClusterPeer
	}{
		{name: "missing peer"},
		{name: "different peer", peers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "other"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			route := newRoute()
			route.admissionPeers = test.peers
			filterOfficialClusterByAdmission(route)
			if route.officialClusterID != "" || route.officialClusterSlug != "" || route.officialBaseURL != "" || route.officialClusterName != "" || route.officialFoghornGrpcAddr != "" {
				t.Fatalf("unentitled official identity survived: %+v", route)
			}
		})
	}
}

func TestClusterAdmissionPeer_DistinguishesEntitlementFromHealth(t *testing.T) {
	route := &clusterRoute{admissionPeers: []*clusterpeerpb.TenantClusterPeer{
		{ClusterId: "healthy", ClusterType: "edge", HealthStatus: "healthy"},
		{ClusterId: "degraded", ClusterType: "edge", HealthStatus: "degraded"},
		{ClusterId: "unknown", ClusterType: "edge"},
		{ClusterId: "control", ClusterType: "central", HealthStatus: "healthy"},
	}}
	tests := []struct {
		clusterID string
		want      commodorepb.StreamKeyRejectionReason
	}{
		{clusterID: "healthy", want: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_UNSPECIFIED},
		{clusterID: "degraded", want: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY},
		{clusterID: "unknown", want: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY},
		{clusterID: "control", want: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH},
		{clusterID: "not-entitled", want: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED},
	}
	for _, test := range tests {
		t.Run(test.clusterID, func(t *testing.T) {
			_, got := clusterAdmissionPeer(route, test.clusterID)
			if got != test.want {
				t.Fatalf("clusterAdmissionPeer(%q) = %v, want %v", test.clusterID, got, test.want)
			}
		})
	}
}

func TestFoghornPoolKey_WithClusterID(t *testing.T) {
	if foghornPoolKey("c1", "addr1") != "c1" {
		t.Fatal("should prefer clusterID")
	}
}

func TestFoghornPoolKey_FallbackToAddr(t *testing.T) {
	if foghornPoolKey("", "addr1") != "addr1" {
		t.Fatal("should fallback to addr")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && searchStr(s, sub)
}

func searchStr(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
