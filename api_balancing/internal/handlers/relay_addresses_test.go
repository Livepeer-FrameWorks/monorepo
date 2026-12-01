package handlers

import (
	"context"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

// Address decisions in these tests do not use a real resolver: every name has a
// public address, unless a test sets its own lookup.
func init() {
	control.SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
	})
}

func relayTestAuthority(source, sourceOwner, cell string) func(string) *mediaauthoritypb.TenantAuthority {
	return func(string) *mediaauthoritypb.TenantAuthority {
		return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			{ClusterId: source, OwnerTenantId: sourceOwner, ClusterClass: "tenant_private", ControlCellId: cell},
			{ClusterId: "caller-cluster", OwnerTenantId: "owner", ClusterClass: "tenant_private", ControlCellId: "here"},
		}}
	}
}

// Both a plain reply and a redirect give the caller the address of another node.
func TestGetSourceChecksLocalNodeAddress(t *testing.T) {
	for _, stream := range []string{"live+tenanta", "tenanta"} {
		for owner, want := range map[string]string{"owner": "dtsc://10.1.2.3:4200", "other": control.OfflineUnavailable, "": control.OfflineUnavailable} {
			for _, redirect := range []bool{false, true} {
				sm := withSeededBalancer(t)
				withLoggerGetSource(t)
				withSourceAuthorizationGetSource(t, "tenant-a", true)
				lb.SetClusterServeAuthorizer(control.ClusterServeAccessibleForScope)
				seedNodeWithStream(t, sm, seedNode{nodeID: "origin", host: "http://10.1.2.3:8080", active: true, tags: []string{"edge"}, ramMax: 100, ramCur: 10, cpu: 50}, stream, 0, 0, 0)
				sm.SetNodeConnectionInfo(t.Context(), "caller", "", "", "caller-cluster", nil)
				restore := control.SetupTestRelayAddresses(relayTestAuthority("cluster-1", owner, "here"), nil)
				query := url.Values{}
				if redirect {
					query.Set("redirect", "1")
				}
				c, w := newSourceRequestGetSource(sourceByNodePathPrefix+"caller", query)
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyAuthenticatedNodeCluster, "cluster-edge-a"))
				handleGetSource(c, stream, query)
				restore()
				got := w.Body.String()
				if redirect && want != control.OfflineUnavailable {
					got = w.Header().Get("Location")
				}
				if got != want || (want == control.OfflineUnavailable && w.Header().Get("Location") != "") {
					t.Errorf("%s from owner %q, redirect %v = %q (Location %q), want %q", stream, owner, redirect, got, w.Header().Get("Location"), want)
				}
			}
		}
	}
}

func TestActiveReplicationSourceChecksAddress(t *testing.T) {
	sm := withSeededBalancer(t)
	sm.SetNodeConnectionInfo(t.Context(), "caller", "", "", "caller-cluster", nil)
	previous := control.StreamRegistryInstance
	registry := control.NewStreamRegistry(nil, "here", time.Minute)
	control.SetStreamRegistry(registry)
	t.Cleanup(func() { control.SetStreamRegistry(previous) })
	const source = "dtsc://10.1.2.3:4200/live+show"
	if _, err := registry.RecordInboundPull(t.Context(), "live+show", control.InboundPull{
		TenantID: "tenant", SourceClusterID: "there", SourceMediaClusterID: "source", SourceNodeID: "origin",
		DestClusterID: "caller-cluster", DestNodeID: "caller", DTSCURL: source,
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ owner, cell, want string }{
		{"owner", "there", source},
		{"owner", "elsewhere", control.OfflineUnavailable},
		{"other", "there", control.OfflineUnavailable},
		{"", "there", control.OfflineUnavailable},
	} {
		restore := control.SetupTestRelayAddresses(relayTestAuthority("source", test.owner, test.cell), nil)
		got, handled := activeReplicationSource(t.Context(), "live+show", "caller")
		restore()
		if !handled || got != test.want {
			t.Errorf("source of owner %q in cell %s = %q, %v; want %q", test.owner, test.cell, got, handled, test.want)
		}
	}
}

// A new pull and the federated branch of pull+ both use what the other cell
// answered. That answer names no cluster here, so only public addresses pass.
func TestGetSourceChecksArrangedPullAddress(t *testing.T) {
	for host, want := range map[string]string{"10.1.2.3": "push://", "9.9.9.9": "dtsc://9.9.9.9:4200"} {
		withSeededBalancer(t)
		withLoggerGetSource(t)
		answer := "dtsc://" + host + ":4200"
		setupFedArmsStack(t, &foghornfederationpb.QueryStreamResponse{
			OriginClusterId: fedArmsOriginCluster,
			Candidates:      []*foghornfederationpb.EdgeCandidate{{NodeId: "origin-node-1", IsOrigin: true, DtscUrl: answer}},
		}, &foghornfederationpb.OriginPullAck{Accepted: true, DtscUrl: answer})
		fedArmsCommodore(t, "tenant-fed", fedArmsOriginCluster, peerEnvelopeFedArms(fedArmsOriginCluster))
		c, w := newSourceRequestGetSource(sourceByNodePathPrefix+"edge-caller-1", url.Values{})
		handleGetSource(c, "live+show", c.Request.URL.Query())
		if got := w.Body.String(); got != want {
			t.Errorf("answer %s = %q, want %q", answer, got, want)
		}
	}
}
