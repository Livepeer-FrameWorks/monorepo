package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	mediapb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
)

func privateSourceSetup(t *testing.T) {
	t.Helper()
	withSeededBalancer(t)
	withLoggerSourceRes(t)
	t.Cleanup(control.SetupTestRegistry("", nil))
	seedSourceNodeCluster("edgeA", "cluster-local")
	previous := admitPullUpstreamFn
	t.Cleanup(func() { admitPullUpstreamFn = previous })
	admitPullUpstreamFn = func(context.Context, string, string, string, string, string, int32) (bool, error) { return true, nil }
}

func servePrivateSource(t *testing.T, lookup pullSourceLookup, node string) (string, string) {
	t.Helper()
	c, w := newSourceCtxSourceRes("source=pull%2Bcam1")
	servePullSourceLookup(c, "pull+cam1", lookup, 0, 0, nil, node, "203.0.113.5", c.Request.Context(), time.Now())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if values := w.Header().Values(pullsource.PrivateSourceNamesHeader); len(values) > 1 {
		t.Fatalf("header sent more than once: %v", values)
	}
	return w.Body.String(), w.Header().Get(pullsource.PrivateSourceNamesHeader)
}

func signedPrivateLookup(upstream, tenant, owner, class string, flag bool) pullSourceLookup {
	lookup := nodePolicyPullLookup(upstream, "edgeA")
	lookup.response.TenantId = tenant
	lookup.response.AllowedClusterIds = []string{"cluster-local"}
	lookup.snapshot.Tenant.Authority.TenantId = tenant
	lookup.snapshot.Object.Authority.TenantId = tenant
	grant := lookup.snapshot.Tenant.Authority.EffectiveClusterGrants[0]
	grant.OwnerTenantId, grant.ClusterClass, grant.AllowPrivatePullSources = owner, class, flag
	return lookup
}

var privateSourceCases = []struct {
	name, tenant, owner, class string
	flag, allowed              bool
}{
	{"owner with the flag", "tenant-a", "tenant-a", "tenant_private", true, true},
	{"owner without the flag", "tenant-a", "tenant-a", "tenant_private", false, false},
	{"owner ID in another format", "tenant-a", " TENANT-A ", "tenant_private", true, true},
	{"guest with the flag", "tenant-a", "tenant-b", "tenant_private", true, true},
	{"guest without the flag", "tenant-a", "tenant-b", "tenant_private", false, false},
	{"marketplace guest with the flag", "tenant-a", "tenant-b", "third_party_marketplace", true, true},
	{"customer on a flagged platform cluster", "tenant-a", "system", "platform_official", true, false},
	{"system tenant on a flagged platform cluster", "system", "system", "platform_official", true, true},
	{"system tenant without the flag", "system", "system", "platform_official", false, false},
	{"guest on a classless cluster", "tenant-a", "tenant-b", "", true, false},
	{"no owner", "tenant-a", "", "tenant_private", true, false},
}

// A hostname is returned on every granted cluster, but is approved for private
// addresses only where the stream's tenant may use private sources.
func TestSignedPullHeaderFollowsPrivateSourceRule(t *testing.T) {
	for _, tc := range privateSourceCases {
		t.Run(tc.name, func(t *testing.T) {
			privateSourceSetup(t)
			const upstream = "rtsp://camera.example.com/live"
			body, header := servePrivateSource(t, signedPrivateLookup(upstream, tc.tenant, tc.owner, tc.class, tc.flag), "edgeA")
			want := ""
			if tc.allowed {
				want = "1"
			}
			// Placement refuses a grant without an owner or class before the header is decided.
			returned := tc.owner != "" && tc.class != ""
			if returned != (body == upstream) || header != want {
				t.Fatalf("body=%q header=%q, want the upstream and header %q", body, header, want)
			}
		})
	}
}

// A customer-owned cluster declared in a manifest has the shared deployment
// model. With a class and the flag, it serves its owner's private source.
func TestSignedPullServesOwnerOfManifestClusterWithClass(t *testing.T) {
	privateSourceSetup(t)
	const upstream = "rtsp://192.168.10.50/live"
	lookup := signedPrivateLookup(upstream, "tenant-a", "tenant-a", "tenant_private", true)
	lookup.snapshot.Tenant.Authority.EffectiveClusterGrants[0].DeploymentModel = "shared"
	if body, header := servePrivateSource(t, lookup, "edgeA"); body != upstream || header != "1" {
		t.Fatalf("body=%q header=%q, want the owner's source", body, header)
	}
}

func TestSignedPullPrivateClassFollowsRuleAndLocation(t *testing.T) {
	for _, upstream := range []string{"rtsp://10.1.2.3/live", "tsudp://feed.example.com:9000", "srt://feed.example.com:9000?mode=listener", "rist://@feed.example.com:8000"} {
		for _, tc := range privateSourceCases {
			t.Run(upstream+"/"+tc.name, func(t *testing.T) {
				privateSourceSetup(t)
				lookup := signedPrivateLookup(upstream, tc.tenant, tc.owner, tc.class, tc.flag)
				body, header := servePrivateSource(t, lookup, "edgeA")
				if tc.allowed != (body == upstream) || tc.allowed != (header == "1") {
					t.Fatalf("body=%q header=%q, allowed=%v", body, header, tc.allowed)
				}
				lookup.response.AllowedClusterIds = nil
				if body, header = servePrivateSource(t, lookup, "edgeA"); body == upstream || header != "" {
					t.Fatalf("unrestricted source: body=%q header=%q", body, header)
				}
			})
		}
	}
}

func TestSignedPullOwnershipAndAccessChangesApplyToNextLookup(t *testing.T) {
	const literal, name = "rtsp://10.1.2.3/live", "rtsp://camera.example.com/live"
	check := func(step, upstream string, lookup pullSourceLookup, allowed bool) {
		t.Helper()
		body, header := servePrivateSource(t, lookup, "edgeA")
		if upstream == literal && allowed != (body == upstream) || allowed != (header == "1") {
			t.Fatalf("%s: body=%q header=%q, allowed=%v", step, body, header, allowed)
		}
	}
	privateSourceSetup(t)
	for _, upstream := range []string{literal, name} {
		check("owner", upstream, signedPrivateLookup(upstream, "tenant-a", "tenant-a", "platform_official", true), true)
		check("moved away", upstream, signedPrivateLookup(upstream, "tenant-a", "tenant-b", "platform_official", true), false)
		check("new owner", upstream, signedPrivateLookup(upstream, "tenant-b", "tenant-b", "platform_official", true), true)
		check("flag off", upstream, signedPrivateLookup(upstream, "tenant-b", "tenant-b", "platform_official", false), false)
		for _, class := range []string{"tenant_private", "third_party_marketplace"} {
			check("transferred in "+class, upstream, signedPrivateLookup(upstream, "tenant-a", "tenant-b", class, true), true)
			check("transferred in "+class+", flag off", upstream, signedPrivateLookup(upstream, "tenant-a", "tenant-b", class, false), false)
		}
		removed := signedPrivateLookup(upstream, "tenant-a", "tenant-a", "tenant_private", true)
		removed.snapshot.Tenant.Authority.EffectiveClusterGrants = nil
		if body, header := servePrivateSource(t, removed, "edgeA"); body != control.OfflineNotPlaced || header != "" {
			t.Fatalf("removed access: body=%q header=%q", body, header)
		}
	}
}

// The caller's cluster decides, not another cluster the stream may use.
func TestSignedPullHeaderUsesCallerCluster(t *testing.T) {
	privateSourceSetup(t)
	seedSourceNodeCluster("edgeB", "cluster-other")
	const upstream = "rtsp://camera.example.com/live"
	lookup := signedPrivateLookup(upstream, "tenant-a", "tenant-a", "tenant_private", true)
	lookup.response.AllowedClusterIds = []string{"cluster-local", "cluster-other"}
	authority := lookup.snapshot.Tenant.Authority
	authority.MediaPlacement.Ingest.Constraints.Allow.Any = []*pb.Selector{{ClusterIds: []string{"cluster-local", "cluster-other"}}}
	authority.EffectiveClusterGrants = append(authority.EffectiveClusterGrants, &mediapb.TenantClusterGrant{
		ClusterId: "cluster-other", ControlCellId: "cell-a", ClusterClass: "platform_official", OwnerTenantId: "system", AllowPrivatePullSources: true,
		SubscriptionStatus: "active", MediaConsent: &pb.CapacityConsent{AllowIngest: true, AllowServe: true},
	})
	if body, header := servePrivateSource(t, lookup, "edgeA"); body != upstream || header != "1" {
		t.Fatalf("allowed cluster: body=%q header=%q", body, header)
	}
	if body, header := servePrivateSource(t, lookup, "edgeB"); body != upstream || header != "" {
		t.Fatalf("other cluster: body=%q header=%q", body, header)
	}
	for _, node := range []string{"", "unknown-node"} {
		if body, header := servePrivateSource(t, lookup, node); body == upstream || header != "" {
			t.Fatalf("caller %q without a known cluster: body=%q header=%q", node, body, header)
		}
	}
}

// A reply that is not the customer's own URI never approves private names.
func TestPullHeaderIsAbsentFromOfflineReplies(t *testing.T) {
	privateSourceSetup(t)
	const upstream = "rtsp://camera.example.com/live"
	allowed := func() pullSourceLookup {
		return signedPrivateLookup(upstream, "tenant-a", "tenant-a", "tenant_private", true)
	}
	disabled := allowed()
	disabled.offline = control.OfflineDisabled
	blocked := allowed()
	blocked.response.SourceUri = "rtsp://127.0.0.1/live"
	for _, lookup := range []pullSourceLookup{disabled, blocked} {
		if body, header := servePrivateSource(t, lookup, "edgeA"); body == upstream || header != "" {
			t.Fatalf("offline reply: body=%q header=%q", body, header)
		}
	}
	admitPullUpstreamFn = func(context.Context, string, string, string, string, string, int32) (bool, error) { return false, nil }
	if body, header := servePrivateSource(t, allowed(), "edgeA"); body != control.OfflineStreamCap || header != "" {
		t.Fatalf("refused admission: body=%q header=%q", body, header)
	}
}
