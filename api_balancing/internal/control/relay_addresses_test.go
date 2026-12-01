package control

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Address decisions in these tests do not use a real resolver: every name has a
// public address, unless a test sets its own lookup.
func init() {
	SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
	})
}

func relayTestGrant(cluster, owner, class, cell string) *mediaauthoritypb.TenantClusterGrant {
	return &mediaauthoritypb.TenantClusterGrant{ClusterId: cluster, OwnerTenantId: owner, ClusterClass: class, ControlCellId: cell}
}

func TestDecideRelay(t *testing.T) {
	const platform, private = "platform_official", "tenant_private"
	official := func(ids ...string) []*quartermasterpb.InfrastructureCluster {
		var clusters []*quartermasterpb.InfrastructureCluster
		for _, id := range ids {
			clusters = append(clusters, &quartermasterpb.InfrastructureCluster{ClusterId: id, ClusterClass: platform, IsPlatformOfficial: true, IsActive: true})
		}
		return clusters
	}
	expired := relayTestGrant("dest", "owner", private, "here")
	expired.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
	remote := RelaySource{ClusterID: "source", ControlCellID: "there"}
	for name, test := range map[string]struct {
		source       RelaySource
		sourceGrant  *mediaauthoritypb.TenantClusterGrant
		destGrant    *mediaauthoritypb.TenantClusterGrant
		official     []*quartermasterpb.InfrastructureCluster
		stale        bool
		unregistered bool
		allowed      bool
	}{
		"same owner":               {remote, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, false, true},
		"same owner, stale list":   {remote, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, true, false, true},
		"same owner, local source": {RelaySource{ClusterID: "source"}, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, false, true},
		"different owners":         {remote, relayTestGrant("source", "other", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, false, false},
		"no owners":                {remote, relayTestGrant("source", "", private, "there"), relayTestGrant("dest", "", private, "here"), nil, false, false, false},
		"platform clusters":        {remote, relayTestGrant("source", "", platform, "there"), relayTestGrant("dest", "", platform, "here"), official("source", "dest"), false, false, true},
		"platform, stale list":     {remote, relayTestGrant("source", "", platform, "there"), relayTestGrant("dest", "", platform, "here"), official("source", "dest"), true, false, false},
		"platform, one unlisted":   {remote, relayTestGrant("source", "", platform, "there"), relayTestGrant("dest", "", platform, "here"), official("dest"), false, false, false},
		"customer to platform":     {remote, relayTestGrant("source", "customer", private, "there"), relayTestGrant("dest", "ours", platform, "here"), official("dest"), false, false, false},
		"list names another class": {remote, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), official("source"), false, false, false},
		"another cell":             {RelaySource{ClusterID: "source", ControlCellID: "elsewhere"}, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, false, false},
		"no source cluster":        {RelaySource{}, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, false, false},
		"source not granted":       {RelaySource{ClusterID: "unknown"}, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, false, false},
		"expired grant":            {remote, relayTestGrant("source", "owner", private, "there"), expired, nil, false, false, false},
		"unregistered destination": {remote, relayTestGrant("source", "owner", private, "there"), relayTestGrant("dest", "owner", private, "here"), nil, false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			if !test.unregistered {
				sm.SetNodeConnectionInfo(t.Context(), "edge", "", "", "dest", nil)
			}
			previous := relayOfficial.Load()
			t.Cleanup(func() { relayOfficial.Store(previous) })
			storeRelayOfficialClusters(test.official)
			if test.stale {
				relayOfficial.Load().readAt = time.Now().Add(-platformSharedDerivedTTL - time.Second)
			}
			t.Cleanup(SetupTestRelayAddresses(func(tenantID string) *mediaauthoritypb.TenantAuthority {
				if tenantID != "tenant" {
					return nil
				}
				return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{test.sourceGrant, test.destGrant}}
			}, nil))
			decision := DecideRelay(t.Context(), "tenant", test.source, "edge")
			if decision.PrivateAllowed != test.allowed {
				t.Fatalf("private addresses allowed = %v, want %v", decision.PrivateAllowed, test.allowed)
			}
			if left := time.Until(decision.ValidUntil); test.allowed && (left <= 0 || left > relayDecisionLifetime) {
				t.Errorf("decision is valid for %v, want at most %v", left, relayDecisionLifetime)
			}
			if DecideRelay(t.Context(), "another-tenant", test.source, "edge").PrivateAllowed {
				t.Error("a tenant without authority allowed private addresses")
			}
		})
	}
}

// The decision must not outlive the facts behind it.
func TestRelayDecisionEndsWithItsFacts(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(t.Context(), "edge", "", "", "dest", nil)
	soon := time.Now().Add(time.Minute)
	source, dest := relayTestGrant("source", "owner", "tenant_private", "here"), relayTestGrant("dest", "owner", "tenant_private", "here")
	source.ExpiresAt = timestamppb.New(soon)
	t.Cleanup(SetupTestRelayAddresses(func(string) *mediaauthoritypb.TenantAuthority {
		return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{source, dest}}
	}, nil))
	decision := DecideRelay(t.Context(), "tenant", RelaySource{ClusterID: "source"}, "edge")
	if !decision.PrivateAllowed || decision.ValidUntil.After(soon) {
		t.Fatalf("decision = %+v, want it to end at %v", decision, soon)
	}
}

func TestRelaySourceURLKeepsUnresolvedPrivateName(t *testing.T) {
	const raw = "dtsc://edge-a:4200/native?token=fwsrc.x"
	t.Cleanup(SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) { return nil, errors.New("lookup failed") }))
	if got, err := RelaySourceURL(t.Context(), raw, RelayDecision{PrivateAllowed: true}, true); err != nil || got != raw {
		t.Fatalf("same-owner source = %q, %v; want it unchanged", got, err)
	}
	if got, err := RelaySourceURL(t.Context(), raw, RelayDecision{}, true); !errors.Is(err, noderelay.ErrUnavailable) || got != "" {
		t.Fatalf("public-only source = %q, %v; want it unavailable", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := RelaySourceURL(ctx, raw, RelayDecision{PrivateAllowed: true}, true); err == nil {
		t.Fatalf("source for a caller that left = %q", got)
	}
}
