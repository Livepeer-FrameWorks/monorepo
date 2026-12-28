package worker

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_dns/internal/provider/bunny"
	"frameworks/api_dns/internal/store"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestPublishTenantAliasDowngradesUnpublishedInDNSRows(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	st.rows = []store.TenantEdgeApplyState{
		tenantEdge("tenant-1", "cluster-a", "node-a", "in_dns"),
		tenantEdge("tenant-1", "cluster-b", "node-b", "in_dns"),
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	resolver := &fakeTenantEdgeResolver{
		addrs: map[string][]string{"node-a": {"203.0.113.10"}},
		serviceAddrs: map[string][]ServiceAddress{
			"foghorn": {{NodeID: "foghorn-a", IP: "198.51.100.20"}},
		},
	}
	worker := newTestAliasWorker(st, dns, resolver)

	if err := worker.PublishTenantAlias(ctx, "tenant-1"); err != nil {
		t.Fatalf("PublishTenantAlias: %v", err)
	}

	if got := st.stateFor("node-a"); got != "in_dns" {
		t.Fatalf("node-a state = %q, want in_dns", got)
	}
	if got := st.stateFor("node-b"); got != "applied" {
		t.Fatalf("node-b state = %q, want applied", got)
	}
	for _, name := range []string{"acme", "edge.acme", "edge-ingest.acme", "edge-egress.acme", "edge-storage.acme", "edge-processing.acme"} {
		records := dns.records[name]
		if len(records) != 1 || records[0].Value != "203.0.113.10" {
			t.Fatalf("record %s = %#v, want only node-a address", name, records)
		}
		if records[0].SmartRoutingType != bunny.SmartRoutingNone {
			t.Fatalf("record %s SmartRoutingType = %d, want none without coordinates", name, records[0].SmartRoutingType)
		}
		if records[0].GeolocationLatitude != nil || records[0].GeolocationLongitude != nil {
			t.Fatalf("record %s has unexpected coordinates: %#v", name, records[0])
		}
	}
	if records := dns.records["foghorn.acme"]; len(records) != 1 || records[0].Value != "198.51.100.20" {
		t.Fatalf("foghorn.acme = %#v, want Foghorn service address", records)
	}
	for _, name := range []string{"chandler.acme", "livepeer.acme"} {
		if records := dns.records[name]; len(records) != 0 {
			t.Fatalf("%s = %#v, want retired tenant alias label cleared", name, records)
		}
	}
}

func TestPublishTenantAliasDoesNotReplaySnapshotAdvancedDuringDNSWrite(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	snapshot := tenantEdge("tenant-1", "cluster-a", "node-a", "applied")
	snapshot.LastSeedVersion = sql.NullInt64{Int64: 7, Valid: true}
	snapshot.LastDeliverySequence = 11
	st.rows = []store.TenantEdgeApplyState{snapshot}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	dns.onReconcile = func() {
		// A newer failure ACK lands while the worker is reconciling external DNS.
		// The subsequent promotion must compare against the old snapshot and lose.
		st.rows[0].State = "pending_apply"
		st.rows[0].LastDeliverySequence = 12
		st.rows[0].InDNSAt = sql.NullTime{}
	}
	resolver := &fakeTenantEdgeResolver{
		addrs: map[string][]string{"node-a": {"203.0.113.10"}},
	}
	worker := newTestAliasWorker(st, dns, resolver)

	if err := worker.PublishTenantAlias(ctx, "tenant-1"); err != nil {
		t.Fatalf("PublishTenantAlias: %v", err)
	}
	got := st.rows[0]
	if got.State != "pending_apply" || got.LastSeedVersion != snapshot.LastSeedVersion || got.LastDeliverySequence != 12 || got.InDNSAt.Valid {
		t.Fatalf("newer failure ACK was overwritten by stale DNS write-back: %#v", got)
	}
}

func TestPublishTenantAliasDoesNotShrinkDNSOnIncompleteTenantListView(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	st.rows = []store.TenantEdgeApplyState{
		tenantEdge("tenant-1", "cluster-a", "node-a", "in_dns"),
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	resolver := &fakeTenantEdgeResolver{
		addrs: map[string][]string{"node-a": {"203.0.113.10"}},
	}
	worker := newTestAliasWorker(st, dns, resolver)

	if err := worker.PublishTenantAlias(ctx, "tenant-1"); err != nil {
		t.Fatalf("PublishTenantAlias: %v", err)
	}
	if records := dns.records["acme"]; len(records) != 1 || records[0].Value != "203.0.113.10" {
		t.Fatalf("incomplete control-plane tenant list shrank DNS: %#v", records)
	}
	if got := st.stateFor("node-a"); got != "in_dns" {
		t.Fatalf("node-a state = %q, want in_dns", got)
	}
}

func TestPublishTenantAliasDowngradesInDNSRowWithoutAddresses(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	st.rows = []store.TenantEdgeApplyState{
		tenantEdge("tenant-1", "cluster-a", "node-a", "in_dns"),
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	resolver := &fakeTenantEdgeResolver{
		addrs: map[string][]string{"node-a": nil},
	}
	worker := newTestAliasWorker(st, dns, resolver)

	if err := worker.PublishTenantAlias(ctx, "tenant-1"); err != nil {
		t.Fatalf("PublishTenantAlias: %v", err)
	}
	if got := st.stateFor("node-a"); got != "applied" {
		t.Fatalf("node-a state = %q, want applied", got)
	}
	for name, records := range dns.records {
		if len(records) != 0 {
			t.Fatalf("record %s = %#v, want cleared", name, records)
		}
	}
}

func TestPublishTenantAliasExcludesVersionlessAndStaleBundleACKs(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	versionless := tenantEdge("tenant-1", "cluster-a", "node-a", "applied")
	versionless.BundleVersion = ""
	staleRevision := tenantEdge("tenant-1", "cluster-a", "node-b", "in_dns")
	staleRevision.BundleVersion = "revision-old"
	grandfathered := tenantEdge("tenant-1", "cluster-a", "node-c", "in_dns")
	grandfathered.BundleVersion = ""
	// Expand precedes the data backfill, so the current bundle can exist while
	// its compatibility revision is still empty. Presence, not revision text,
	// preserves an already-published row through that bounded window.
	grandfathered.CurrentBundleVersion = ""
	st.rows = []store.TenantEdgeApplyState{versionless, staleRevision, grandfathered}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	resolver := &fakeTenantEdgeResolver{
		addrs: map[string][]string{
			"node-a": {"203.0.113.10"},
			"node-b": {"203.0.113.11"},
			"node-c": {"203.0.113.12"},
		},
	}
	worker := newTestAliasWorker(st, dns, resolver)

	if err := worker.PublishTenantAlias(ctx, "tenant-1"); err != nil {
		t.Fatalf("PublishTenantAlias: %v", err)
	}
	if records := dns.records["acme"]; len(records) != 1 || records[0].Value != "203.0.113.12" {
		t.Fatalf("entry gate or rolling-upgrade continuity is wrong: %#v", records)
	}
	if got := st.stateFor("node-a"); got != "applied" {
		t.Fatalf("versionless node state=%q, want applied but DNS-ineligible", got)
	}
	if got := st.stateFor("node-b"); got != "applied" {
		t.Fatalf("stale-revision in_dns node state=%q, want applied", got)
	}
	if got := st.stateFor("node-c"); got != "in_dns" {
		t.Fatalf("versionless established node state=%q, want grandfathered in_dns", got)
	}
}

func TestTeardownKeepsLocalStateWhenDNSClearFails(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"}
	dns := &fakeTenantAliasDNS{
		zoneFound: true,
		failName:  "foghorn.acme",
	}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.teardown(ctx, store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"})

	if st.deletedAlias {
		t.Fatal("alias deleted after DNS failure")
	}
}

func TestTeardownDeletesLocalStateAfterDNSClearSucceeds(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.teardown(ctx, store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"})

	if !st.deletedAlias {
		t.Fatal("alias was not deleted after DNS teardown")
	}
}

func TestTeardownWithoutBunnyClientDeletesLocalState(t *testing.T) {
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"}
	logger := logging.NewLogger()
	logger.SetOutput(io.Discard)
	worker := NewAliasApplyStateWorker(st, nil, &fakeTenantEdgeResolver{}, logger, time.Second, "frameworks.network", "cdn", 300)

	worker.teardown(context.Background(), *st.alias)

	if !st.deletedAlias {
		t.Fatal("alias was not deleted without a Bunny client")
	}
}

func TestTeardownRechecksAuthorityBeforeClearingDNS(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"}
	st.getAliasHook = func() { st.alias.Status = "cert_issuing" }
	dns := &fakeTenantAliasDNS{zoneFound: true}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.teardown(ctx, store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "tearing_down"})

	if dns.reconcileCalls != 0 || st.deletedAlias {
		t.Fatalf("reactivated alias teardown touched DNS=%d deleted=%v", dns.reconcileCalls, st.deletedAlias)
	}
}

func TestRetirementPassClearsRetiredLabel(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	// Active alias is the NEW label; the OLD label is retired.
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "newlabel", Status: "cert_issued", UpdatedAt: time.Now()}
	st.dnsReady = true
	st.retirements = []store.TenantAliasRetirement{
		{TenantID: "tenant-1", Subdomain: "oldlabel", RequestedAt: time.Now()},
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.processRetirements(ctx)

	if dns.reconcileCalls == 0 {
		t.Fatal("expected old-label records to be cleared")
	}
	for name := range dns.records {
		if name == "newlabel" || name == "foghorn.newlabel" {
			t.Fatalf("active label %q must not be touched", name)
		}
	}
	if len(st.deletedRetirements) != 1 || st.deletedRetirements[0] != "oldlabel" {
		t.Fatalf("deletedRetirements = %v, want [oldlabel]", st.deletedRetirements)
	}
	if len(st.retirementFailures) != 0 {
		t.Fatalf("retirementFailures = %v, want none", st.retirementFailures)
	}
}

func TestRetirementPassWaitsForReplacementBundleInDNS(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   string
		dnsReady bool
	}{
		{name: "certificate pending", status: "cert_issuing", dnsReady: false},
		{name: "certificate failed", status: "cert_failed", dnsReady: false},
		{name: "edge apply pending", status: "cert_issued", dnsReady: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := newFakeTenantAliasStore()
			st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "newlabel", Status: test.status}
			st.dnsReady = test.dnsReady
			st.retirements = []store.TenantAliasRetirement{{TenantID: "tenant-1", Subdomain: "oldlabel"}}
			dns := &fakeTenantAliasDNS{zoneFound: true}
			worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

			worker.processRetirements(context.Background())

			if dns.reconcileCalls != 0 || len(st.deletedRetirements) != 0 {
				t.Fatalf("replacement not ready but DNS calls=%d deleted=%v", dns.reconcileCalls, st.deletedRetirements)
			}
		})
	}
}

func TestRetirementPassDropsStaleRepointedLabel(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	// a -> b -> a: the label is active again, re-pointed AFTER the retirement
	// was requested. The retirement is stale: drop it without clearing live
	// records.
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued", UpdatedAt: time.Now()}
	st.retirements = []store.TenantAliasRetirement{
		{TenantID: "tenant-1", Subdomain: "acme", RequestedAt: time.Now().Add(-time.Hour)},
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.processRetirements(ctx)

	if dns.reconcileCalls != 0 {
		t.Fatalf("reconcile calls = %d, want 0 (live label must not be cleared)", dns.reconcileCalls)
	}
	if len(st.deletedRetirements) != 1 || st.deletedRetirements[0] != "acme" {
		t.Fatalf("deletedRetirements = %v, want [acme] (stale retirement dropped)", st.deletedRetirements)
	}
}

func TestRetirementPassKeepsUnsupersededActiveLabel(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	// R == active but NOT superseded (alias updated before the retirement was
	// requested): an upstream bug. Keep pending, never clear the live label.
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued", UpdatedAt: time.Now().Add(-time.Hour)}
	st.retirements = []store.TenantAliasRetirement{
		{TenantID: "tenant-1", Subdomain: "acme", RequestedAt: time.Now()},
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.processRetirements(ctx)

	if dns.reconcileCalls != 0 {
		t.Fatalf("reconcile calls = %d, want 0", dns.reconcileCalls)
	}
	if len(st.deletedRetirements) != 0 {
		t.Fatalf("deletedRetirements = %v, want none (kept pending)", st.deletedRetirements)
	}
	if len(st.retirements) != 1 {
		t.Fatalf("retirements length = %d, want 1 (still pending)", len(st.retirements))
	}
}

func TestRetirementPassRecordsFailureOnBunnyError(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "newlabel", Status: "cert_issued", UpdatedAt: time.Now()}
	st.dnsReady = true
	st.retirements = []store.TenantAliasRetirement{
		{TenantID: "tenant-1", Subdomain: "oldlabel", RequestedAt: time.Now()},
	}
	dns := &fakeTenantAliasDNS{zoneFound: true, failName: "foghorn.oldlabel"}
	worker := newTestAliasWorker(st, dns, &fakeTenantEdgeResolver{})

	worker.processRetirements(ctx)

	if len(st.retirementFailures) != 1 || st.retirementFailures[0] != "oldlabel" {
		t.Fatalf("retirementFailures = %v, want [oldlabel]", st.retirementFailures)
	}
	if len(st.deletedRetirements) != 0 {
		t.Fatalf("deletedRetirements = %v, want none (failed clear stays pending)", st.deletedRetirements)
	}
}

func newTestAliasWorker(st *fakeTenantAliasStore, dns *fakeTenantAliasDNS, resolver *fakeTenantEdgeResolver) *AliasApplyStateWorker {
	logger := logging.NewLogger()
	logger.SetOutput(io.Discard)
	return &AliasApplyStateWorker{
		store:                  st,
		hostedCertificateReady: func(context.Context, store.TenantAlias, ServiceAddress) error { return nil },
		bunny:                  dns,
		edges:                  resolver,
		logger:                 logger,
		interval:               time.Second,
		rootDomain:             "frameworks.network",
		tenantZoneLabel:        "cdn",
		healthStaleSeconds:     300,
	}
}

func TestPublishTenantAliasDemotesExpiredLegacyContinuityMember(t *testing.T) {
	ctx := context.Background()
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	expired := tenantEdge("tenant-1", "cluster-a", "node-a", "in_dns")
	expired.BundleVersion = ""
	expired.CurrentBundleVersion = ""
	expired.UpdatedAt = time.Now().Add(-legacyContinuityMaxAge - time.Hour)
	current := tenantEdge("tenant-1", "cluster-a", "node-b", "in_dns")
	st.rows = []store.TenantEdgeApplyState{expired, current}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	resolver := &fakeTenantEdgeResolver{
		addrs: map[string][]string{
			"node-a": {"203.0.113.10"},
			"node-b": {"203.0.113.11"},
		},
	}
	worker := newTestAliasWorker(st, dns, resolver)

	if err := worker.PublishTenantAlias(ctx, "tenant-1"); err != nil {
		t.Fatalf("PublishTenantAlias: %v", err)
	}
	if records := dns.records["acme"]; len(records) != 1 || records[0].Value != "203.0.113.11" {
		t.Fatalf("expired continuity member kept DNS membership: %#v", records)
	}
	if got := st.stateFor("node-a"); got != "applied" {
		t.Fatalf("expired continuity node state=%q, want demoted to applied", got)
	}
}

// tenantEdge mirrors a persisted row: updated_at is always set by the store.
func tenantEdge(tenantID, clusterID, nodeID, state string) store.TenantEdgeApplyState {
	return store.TenantEdgeApplyState{
		TenantID:             tenantID,
		ClusterID:            clusterID,
		NodeID:               nodeID,
		BundleID:             "tenant:" + tenantID,
		BundleVersion:        "revision-1",
		CurrentBundleVersion: "revision-1",
		CurrentBundlePresent: true,
		State:                state,
		UpdatedAt:            time.Now(),
	}
}

type fakeTenantAliasStore struct {
	alias              *store.TenantAlias
	rows               []store.TenantEdgeApplyState
	deletedAlias       bool
	retirements        []store.TenantAliasRetirement
	deletedRetirements []string
	retirementFailures []string
	dnsReady           bool
	getAliasHook       func()
}

func newFakeTenantAliasStore() *fakeTenantAliasStore {
	return &fakeTenantAliasStore{}
}

func (s *fakeTenantAliasStore) ListPendingTenantAliases(context.Context) ([]store.TenantAlias, error) {
	return nil, nil
}

func (s *fakeTenantAliasStore) ListTenantAliasesByStatus(context.Context, []string) ([]store.TenantAlias, error) {
	if s.alias == nil {
		return nil, nil
	}
	return []store.TenantAlias{*s.alias}, nil
}

func (s *fakeTenantAliasStore) GetTenantAlias(context.Context, string) (*store.TenantAlias, error) {
	if s.getAliasHook != nil {
		hook := s.getAliasHook
		s.getAliasHook = nil
		hook()
	}
	if s.alias == nil {
		return nil, store.ErrNotFound
	}
	return s.alias, nil
}

func (s *fakeTenantAliasStore) TenantAliasHasDNS(context.Context, string) (bool, error) {
	return s.dnsReady, nil
}

func (s *fakeTenantAliasStore) MarkTenantEdgeInDNS(_ context.Context, st *store.TenantEdgeApplyState) (bool, error) {
	for i := range s.rows {
		if sameTenantEdgeSnapshot(s.rows[i], *st) && s.rows[i].State == "applied" {
			s.rows[i].State = "in_dns"
			s.rows[i].InDNSAt = sql.NullTime{Time: time.Now(), Valid: true}
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeTenantAliasStore) MarkTenantEdgeNotInDNS(_ context.Context, st *store.TenantEdgeApplyState) (bool, error) {
	for i := range s.rows {
		if sameTenantEdgeSnapshot(s.rows[i], *st) && s.rows[i].State == "in_dns" {
			s.rows[i].State = "applied"
			s.rows[i].InDNSAt = sql.NullTime{}
			return true, nil
		}
	}
	return false, nil
}

func sameTenantEdgeSnapshot(current, snapshot store.TenantEdgeApplyState) bool {
	return current.TenantID == snapshot.TenantID &&
		current.NodeID == snapshot.NodeID &&
		current.BundleID == snapshot.BundleID &&
		current.BundleVersion == snapshot.BundleVersion &&
		current.LastSeedVersion == snapshot.LastSeedVersion &&
		current.LastDeliverySequence == snapshot.LastDeliverySequence
}

func (s *fakeTenantAliasStore) ListTenantEdgeApplyState(_ context.Context, _ string, stateFilter string) ([]store.TenantEdgeApplyState, error) {
	out := make([]store.TenantEdgeApplyState, 0, len(s.rows))
	for _, row := range s.rows {
		if stateFilter == "" || row.State == stateFilter {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *fakeTenantAliasStore) DeleteTenantAlias(context.Context, string) (bool, error) {
	s.deletedAlias = true
	return true, nil
}

func (s *fakeTenantAliasStore) ListTenantAliasRetirements(context.Context) ([]store.TenantAliasRetirement, error) {
	return s.retirements, nil
}

func (s *fakeTenantAliasStore) DeleteTenantAliasRetirement(_ context.Context, _, subdomain string) error {
	s.deletedRetirements = append(s.deletedRetirements, subdomain)
	for i := range s.retirements {
		if s.retirements[i].Subdomain == subdomain {
			s.retirements = append(s.retirements[:i], s.retirements[i+1:]...)
			break
		}
	}
	return nil
}

func (s *fakeTenantAliasStore) RecordTenantAliasRetirementFailure(_ context.Context, _, subdomain, _ string) error {
	s.retirementFailures = append(s.retirementFailures, subdomain)
	return nil
}

func (s *fakeTenantAliasStore) stateFor(nodeID string) string {
	for _, row := range s.rows {
		if row.NodeID == nodeID {
			return row.State
		}
	}
	return ""
}

type fakeTenantEdgeResolver struct {
	addrs        map[string][]string
	serviceAddrs map[string][]ServiceAddress
	serviceErr   error
}

func (r *fakeTenantEdgeResolver) ResolveEdgeAddresses(_ context.Context, nodeID string) ([]string, []string, error) {
	return r.addrs[nodeID], nil, nil
}

func (r *fakeTenantEdgeResolver) ResolveServiceAddressesForClusters(_ context.Context, serviceType string, _ []string, _ int) ([]ServiceAddress, error) {
	if r.serviceErr != nil {
		return nil, r.serviceErr
	}
	if addrs, ok := r.serviceAddrs[serviceType]; ok {
		return addrs, nil
	}
	if !isTenantEdgeServiceType(serviceType) {
		return nil, nil
	}
	var out []ServiceAddress
	for nodeID, ips := range r.addrs {
		for _, ip := range ips {
			out = append(out, ServiceAddress{NodeID: nodeID, IP: ip})
		}
	}
	return out, nil
}

type fakeTenantAliasDNS struct {
	zoneFound      bool
	findErr        error
	failName       string
	onReconcile    func()
	reconcileCalls int
	records        map[string][]bunny.Record
	listErr        error
}

func (d *fakeTenantAliasDNS) ListRecords(context.Context, int64) ([]bunny.Record, error) {
	var records []bunny.Record
	for name, set := range d.records {
		for _, record := range set {
			record.Name = name
			records = append(records, record)
		}
	}
	return records, d.listErr
}

func (d *fakeTenantAliasDNS) FindZone(context.Context, string) (*bunny.Zone, bool, error) {
	if d.findErr != nil {
		return nil, false, d.findErr
	}
	if !d.zoneFound {
		return nil, false, nil
	}
	return &bunny.Zone{ID: 123, Domain: "cdn.frameworks.network"}, true, nil
}

func (d *fakeTenantAliasDNS) ReconcileRecordSet(_ context.Context, _ int64, name string, _ int, desired []bunny.Record) error {
	d.reconcileCalls++
	if d.onReconcile != nil {
		onReconcile := d.onReconcile
		d.onReconcile = nil
		onReconcile()
	}
	if name == d.failName {
		return errors.New("bunny failed")
	}
	if d.records == nil {
		d.records = map[string][]bunny.Record{}
	}
	d.records[name] = append([]bunny.Record(nil), desired...)
	return nil
}

type scheduledAliasStore struct {
	tenantAliasStore
	listed    []store.TenantAlias
	arrived   chan string
	slow      chan struct{}
	slowCalls atomic.Int64
}

func (s *scheduledAliasStore) ListTenantAliasesByStatus(context.Context, []string) ([]store.TenantAlias, error) {
	return s.listed, nil
}
func (s *scheduledAliasStore) ListTenantAliasRetirements(context.Context) ([]store.TenantAliasRetirement, error) {
	return nil, nil
}
func (s *scheduledAliasStore) GetTenantAlias(ctx context.Context, id string) (*store.TenantAlias, error) {
	select {
	case s.arrived <- id:
	default:
	}
	if id == "slow" {
		s.slowCalls.Add(1)
		select {
		case <-s.slow:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &store.TenantAlias{TenantID: id, Status: "cert_failed"}, nil
}

func TestAliasWorkerSlowTenantDoesNotStarveWakeAndShutdown(t *testing.T) {
	st := &scheduledAliasStore{arrived: make(chan string, 8), slow: make(chan struct{})}
	w := NewAliasApplyStateWorker(st, nil, nil, logging.NewLogger(), time.Hour, "example.com", "cdn", 300)
	w.WakeTenant("slow")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { w.Start(ctx); close(done) }()
	select {
	case id := <-st.arrived:
		if id != "slow" {
			t.Fatalf("first tenant=%s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("accepted wake was lost")
	}
	for range 1000 {
		w.WakeTenant("slow")
	}
	w.WakeTenant("fast")
	select {
	case id := <-st.arrived:
		if id != "fast" {
			t.Fatalf("duplicate in-flight tenant was scheduled: %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("slow tenant starved healthy tenant")
	}
	if st.slowCalls.Load() != 1 {
		t.Fatal("in-flight tenant was not coalesced")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker ignored lifecycle shutdown")
	}
}

func TestAliasWorkerPeriodicScanRepairsLostWakeAfterRestart(t *testing.T) {
	st := &scheduledAliasStore{listed: []store.TenantAlias{{TenantID: "persisted", Status: "cert_issued"}}, arrived: make(chan string, 8)}
	w := NewAliasApplyStateWorker(st, nil, nil, logging.NewLogger(), time.Hour, "example.com", "cdn", 300)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { w.Start(ctx); close(done) }()
	select {
	case id := <-st.arrived:
		if id != "persisted" {
			t.Fatalf("repaired tenant=%s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("durable state depended on a retained wake")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
}

type overflowAliasStore struct{ scheduledAliasStore }

func (s *overflowAliasStore) GetTenantAlias(ctx context.Context, id string) (*store.TenantAlias, error) {
	timer := time.NewTimer(time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.arrived <- id
	return &store.TenantAlias{TenantID: id, Status: "cert_failed"}, nil
}

func TestAliasWorkerDurableScanVisitsTenantsBeyondWakeQueueCapacity(t *testing.T) {
	st := &overflowAliasStore{scheduledAliasStore: scheduledAliasStore{arrived: make(chan string, 1024)}}
	for i := range 600 {
		st.listed = append(st.listed, store.TenantAlias{TenantID: fmt.Sprintf("tenant-%04d", i), Status: "cert_issued"})
	}
	w := NewAliasApplyStateWorker(st, nil, nil, logging.NewLogger(), time.Hour, "example.com", "cdn", 300)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { w.Start(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	seen := map[string]bool{}
	for len(seen) < 600 {
		select {
		case id := <-st.arrived:
			seen[id] = true
		case <-deadline.C:
			t.Fatalf("durable scan dropped tenants beyond queue capacity: visited=%d want=600", len(seen))
		}
	}
}

func TestTenantPlaybackDNSRequiresEachHostsCurrentCertificate(t *testing.T) {
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	st.rows = []store.TenantEdgeApplyState{tenantEdge("tenant-1", "cluster", "edge", "in_dns")}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	resolver := &fakeTenantEdgeResolver{addrs: map[string][]string{"edge": {"192.0.2.1"}}, serviceAddrs: map[string][]ServiceAddress{
		"foghorn": {{NodeID: "ready", IP: "192.0.2.2"}, {NodeID: "reload-failed", IP: "192.0.2.3"}},
	}}
	w := newTestAliasWorker(st, dns, resolver)
	w.hostedCertificateReady = func(_ context.Context, alias store.TenantAlias, a ServiceAddress) error {
		if alias.TenantID != "tenant-1" {
			t.Fatal("wrong tenant certificate checked")
		}
		if a.NodeID == "reload-failed" {
			return errors.New("old certificate still served")
		}
		return nil
	}
	if err := w.PublishTenantAlias(t.Context(), "tenant-1"); err != nil {
		t.Fatal(err)
	}
	got := dns.records["foghorn.acme"]
	if len(got) != 1 || got[0].Value != "192.0.2.2" {
		t.Fatalf("unready host published: %+v", got)
	}
	if len(dns.records["edge.acme"]) != 1 {
		t.Fatal("playback readiness removed a healthy ingest endpoint")
	}
}

func TestTenantPlaybackDNSPreservesPublishedHostsThroughRenewalAndOutage(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	leaf := server.Certificate()
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	for _, tc := range []struct {
		name  string
		probe func(context.Context) error
		keep  bool
	}{
		{"valid previous revision", func(ctx context.Context) error {
			return verifyHostedCertificate(ctx, server.Listener.Addr().String(), leaf.DNSNames[0], []byte("renewed certificate"), roots)
		}, true},
		{"probe timed out", func(context.Context) error { return context.DeadlineExceeded }, true},
		{"verified wrong hostname", func(ctx context.Context) error {
			return verifyHostedCertificate(ctx, server.Listener.Addr().String(), "wrong.example", leaf.Raw, roots)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeTenantAliasStore()
			st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
			st.rows = []store.TenantEdgeApplyState{tenantEdge("tenant-1", "cluster", "edge", "in_dns")}
			dns := &fakeTenantAliasDNS{zoneFound: true, records: map[string][]bunny.Record{
				"foghorn.acme": {{Type: bunny.RecordTypeA, Value: "192.0.2.2"}},
			}}
			resolver := &fakeTenantEdgeResolver{addrs: map[string][]string{"edge": {"192.0.2.1"}}, serviceAddrs: map[string][]ServiceAddress{
				"foghorn": {{NodeID: "published", IP: "192.0.2.2"}, {NodeID: "new", IP: "192.0.2.3"}},
			}}
			w := newTestAliasWorker(st, dns, resolver)
			w.hostedCertificateReady = func(ctx context.Context, _ store.TenantAlias, _ ServiceAddress) error { return tc.probe(ctx) }
			if err := w.PublishTenantAlias(t.Context(), "tenant-1"); err != nil {
				t.Fatal(err)
			}
			got := dns.records["foghorn.acme"]
			if tc.keep && (len(got) != 1 || got[0].Value != "192.0.2.2") {
				t.Fatalf("existing member lost or unverified new member added: %+v", got)
			}
			if !tc.keep && len(got) != 0 {
				t.Fatalf("known invalid certificate retained: %+v", got)
			}
		})
	}
}

// Losing every fresh health report must not take a tenant's names offline: the
// published members stay while their nodes are registered, and only then.
func TestPublishTenantAliasKeepsRecordsWhenNoHealthIsFresh(t *testing.T) {
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	st.rows = []store.TenantEdgeApplyState{
		tenantEdge("tenant-1", "cluster-a", "node-a", "in_dns"),
		tenantEdge("tenant-1", "cluster-a", "node-b", "in_dns"),
		tenantEdge("tenant-1", "cluster-a", "node-new", "applied"),
	}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	members := func(unhealthy bool, nodes ...string) map[string][]ServiceAddress {
		out := map[string][]ServiceAddress{}
		for _, service := range []string{"edge", "edge-ingest", "edge-egress", "edge-storage", "edge-processing", "foghorn"} {
			out[service] = []ServiceAddress{}
			for _, node := range nodes {
				ip := map[string]string{"node-a": "203.0.113.10", "node-b": "203.0.113.11", "node-new": "203.0.113.12"}[node]
				out[service] = append(out[service], ServiceAddress{NodeID: node, IP: ip, Unhealthy: unhealthy})
			}
		}
		return out
	}
	resolver := &fakeTenantEdgeResolver{serviceAddrs: members(false, "node-a", "node-b")}
	worker := newTestAliasWorker(st, dns, resolver)
	names := []string{"acme", "edge.acme", "edge-ingest.acme", "edge-egress.acme", "edge-storage.acme", "edge-processing.acme", "foghorn.acme"}
	expect := func(step string, want ...string) {
		t.Helper()
		if err := worker.PublishTenantAlias(t.Context(), "tenant-1"); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		for _, name := range names {
			got := []string{}
			for _, record := range dns.records[name] {
				got = append(got, record.Value)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %s serves %v, want %v", step, name, got, want)
			}
		}
	}
	expect("healthy", "203.0.113.10", "203.0.113.11")

	resolver.serviceAddrs = members(true, "node-a", "node-b", "node-new")
	expect("every report stale", "203.0.113.10", "203.0.113.11")
	if st.stateFor("node-a") != "in_dns" || st.stateFor("node-new") != "applied" {
		t.Fatalf("states = %s, %s; a retained edge is in DNS and an unpublished one is not", st.stateFor("node-a"), st.stateFor("node-new"))
	}

	resolver.serviceAddrs = members(true, "node-b")
	expect("node-a removed while health is stale", "203.0.113.11")

	resolver.serviceAddrs = members(false)
	expect("every node removed")
}

func TestPublishTenantAliasKeepsRecordsWhenAnEdgeAddressIsUnreadable(t *testing.T) {
	st := newFakeTenantAliasStore()
	st.alias = &store.TenantAlias{TenantID: "tenant-1", Subdomain: "acme", Status: "cert_issued"}
	st.rows = []store.TenantEdgeApplyState{tenantEdge("tenant-1", "cluster-a", "node-a", "in_dns")}
	dns := &fakeTenantAliasDNS{zoneFound: true}
	worker := newTestAliasWorker(st, dns, nil)
	worker.edges = unreadableEdgeAddresses{}
	if err := worker.PublishTenantAlias(t.Context(), "tenant-1"); err == nil {
		t.Fatal("an unreadable edge address was published as a removed edge")
	}
	if dns.reconcileCalls != 0 {
		t.Fatalf("%d record sets were rewritten without the edge's address", dns.reconcileCalls)
	}
}

type unreadableEdgeAddresses struct{}

func (unreadableEdgeAddresses) ResolveEdgeAddresses(context.Context, string) ([]string, []string, error) {
	return nil, nil, errors.New("quartermaster unavailable")
}
