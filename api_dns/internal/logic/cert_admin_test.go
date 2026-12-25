package logic

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_dns/internal/store"

	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/challenge"
	"github.com/go-acme/lego/v4/lego"
	"github.com/stretchr/testify/require"
)

const (
	adminTestBundle = "cluster:media-eu-1"
	adminTestTenant = "tenant-1"
)

// inventoryStore keeps certificates like the SQL store does: saving another
// certificate for a subject keeps the previous one.
type inventoryStore struct {
	*fakeStore
	bundles    map[string]*store.TLSBundle
	certs      map[string]*store.Certificate
	superseded []store.HeldCertificate
	keys       map[string]string
	markErr    error
}

func newInventoryStore() *inventoryStore {
	s := &inventoryStore{bundles: map[string]*store.TLSBundle{}, certs: map[string]*store.Certificate{}, keys: map[string]string{}}
	account := map[string]*store.ACMEAccount{}
	s.fakeStore = &fakeStore{
		getTLSBundleFunc: func(_ context.Context, id string) (*store.TLSBundle, error) {
			if bundle, ok := s.bundles[id]; ok {
				held := *bundle
				return &held, nil
			}
			return nil, store.ErrNotFound
		},
		saveTLSBundleFunc: func(_ context.Context, bundle *store.TLSBundle) error {
			if old, ok := s.bundles[bundle.BundleID]; ok && old.CertPEM != bundle.CertPEM {
				s.supersede(store.HeldCertificate{Kind: store.HeldTLSBundle, Subject: old.BundleID, Domains: old.Domains, CertPEM: old.CertPEM, IssuerCA: old.IssuerCA, ExpiresAt: old.ExpiresAt}, old.KeyPEM)
			}
			held := *bundle
			s.bundles[bundle.BundleID] = &held
			return nil
		},
		getCertFunc: func(_ context.Context, tenantID, domain string) (*store.Certificate, error) {
			if cert, ok := s.certs[tenantID+"/"+domain]; ok {
				return cert, nil
			}
			return nil, store.ErrNotFound
		},
		saveCertFunc: func(_ context.Context, tenantID string, cert *store.Certificate) error {
			if old, ok := s.certs[tenantID+"/"+cert.Domain]; ok && old.CertPEM != cert.CertPEM {
				s.supersede(store.HeldCertificate{Kind: store.HeldSingleCertificate, Subject: old.Domain, TenantID: tenantID, Domains: []string{old.Domain}, CertPEM: old.CertPEM, IssuerCA: old.IssuerCA, ExpiresAt: old.ExpiresAt}, old.KeyPEM)
			}
			s.certs[tenantID+"/"+cert.Domain] = cert
			return nil
		},
		getAccountFunc: func(_ context.Context, _, _, ca string) (*store.ACMEAccount, error) {
			if acc, ok := account[ca]; ok {
				return acc, nil
			}
			return nil, store.ErrNotFound
		},
		saveAccountFunc: func(_ context.Context, _ string, acc *store.ACMEAccount) error {
			account[acc.CA] = acc
			return nil
		},
		getTenantAliasFunc: func(_ context.Context, tenantID string) (*store.TenantAlias, error) {
			return &store.TenantAlias{TenantID: tenantID, Subdomain: "acme", Status: "cert_issued", AuthorityVersion: 1}, nil
		},
		listTenantCustomDomainsFunc: func(context.Context, string) ([]store.TenantCustomDomain, error) {
			return []store.TenantCustomDomain{{TenantID: adminTestTenant, Domain: "media.example.net", Status: "cert_issued"}}, nil
		},
	}
	return s
}

func (s *inventoryStore) supersede(held store.HeldCertificate, key string) {
	held.ID = "superseded-" + publicKeySHA256(held.CertPEM)
	held.SupersededAt = sql.NullTime{Time: time.Now(), Valid: true}
	s.superseded = append(s.superseded, held)
	s.keys[held.ID] = key
}

func (s *inventoryStore) ListHeldCertificates(context.Context) ([]store.HeldCertificate, error) {
	var held []store.HeldCertificate
	for _, bundle := range s.bundles {
		held = append(held, store.HeldCertificate{Kind: store.HeldTLSBundle, Subject: bundle.BundleID, Domains: bundle.Domains, CertPEM: bundle.CertPEM, IssuerCA: bundle.IssuerCA, ExpiresAt: bundle.ExpiresAt})
	}
	for key, cert := range s.certs {
		tenantID, _, _ := strings.Cut(key, "/")
		held = append(held, store.HeldCertificate{Kind: store.HeldSingleCertificate, Subject: cert.Domain, TenantID: tenantID, Domains: []string{cert.Domain}, CertPEM: cert.CertPEM, IssuerCA: cert.IssuerCA, ExpiresAt: cert.ExpiresAt})
	}
	return append(held, s.superseded...), nil
}

func (s *inventoryStore) GetSupersededCertificateKey(_ context.Context, id string) (string, error) {
	return s.keys[id], nil
}

func (s *inventoryStore) MarkSupersededCertificateRevoked(_ context.Context, id string) error {
	if s.markErr != nil {
		return s.markErr
	}
	for i := range s.superseded {
		if s.superseded[i].ID == id {
			s.superseded[i].RevokedAt = sql.NullTime{Time: time.Now(), Valid: true}
			s.keys[id] = ""
		}
	}
	return nil
}

// adminTopology is a Quartermaster with one official media cluster, a private
// one, and one ingress site.
type adminTopology struct{}

func (adminTopology) ListClusters(context.Context, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	return &quartermasterpb.ListClustersResponse{Clusters: []*quartermasterpb.InfrastructureCluster{
		{ClusterId: "media-eu-1", ClusterName: "media-eu-1", IsActive: true, IsPlatformOfficial: true},
		{ClusterId: "private-1", ClusterName: "private-1", IsActive: true},
	}}, nil
}

func (adminTopology) ListNodes(_ context.Context, clusterID, _, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	ip := map[string]string{"media-eu-1": "192.0.2.1", "private-1": "192.0.2.2"}[clusterID]
	gone := "192.0.2.99"
	return &quartermasterpb.ListNodesResponse{Nodes: []*quartermasterpb.InfrastructureNode{
		{NodeId: "edge-" + clusterID, ClusterId: clusterID, NodeType: "edge", ExternalIp: &ip, Status: "active"},
		{NodeId: "edge-gone-" + clusterID, ClusterId: clusterID, NodeType: "edge", ExternalIp: &gone, Status: "evicted"},
	}}, nil
}

func (adminTopology) ListHealthyNodesForDNSForCluster(_ context.Context, _ int, _, clusterID string) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	ip := "192.0.2.10"
	if clusterID != "media-eu-1" {
		return &quartermasterpb.ListHealthyNodesForDNSResponse{}, nil
	}
	return &quartermasterpb.ListHealthyNodesForDNSResponse{Nodes: []*quartermasterpb.InfrastructureNode{{NodeId: "core-1", ExternalIp: &ip}}}, nil
}

func (adminTopology) ListIngressSites(context.Context, string, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListIngressSitesResponse, error) {
	return &quartermasterpb.ListIngressSitesResponse{Sites: []*quartermasterpb.IngressSite{{NodeId: "core-1", Domains: []string{"app.example.com"}, TlsBundleId: "wildcard-example"}}}, nil
}

func (adminTopology) GetNode(context.Context, string) (*quartermasterpb.NodeResponse, error) {
	ip := "192.0.2.10"
	return &quartermasterpb.NodeResponse{Node: &quartermasterpb.InfrastructureNode{NodeId: "core-1", ExternalIp: &ip}}, nil
}

func (s *inventoryStore) ListTenantAliasAuthorizedClusters(context.Context, string) ([]string, error) {
	return []string{"media-eu-1"}, nil
}

type adminHarness struct {
	acme   *acmeTestServer
	store  *inventoryStore
	admin  *CertificateAdmin
	served map[string]string // address to served key; empty refuses the name
	down   map[string]bool
}

func newAdminHarness(t *testing.T) *adminHarness {
	t.Helper()
	h := &adminHarness{acme: newACMETestServer(t), store: newInventoryStore(), served: map[string]string{}, down: map[string]bool{}}
	manager := NewCertManager(h.store)
	manager.dnsProviderFactory = func() (challenge.Provider, error) { return &fakeDNSProvider{}, nil }
	manager.bunnyDNSProviderFactory = manager.dnsProviderFactory
	manager.acmeHTTPClient = h.acme.client
	manager.acmeClientFactory = func(config *lego.Config) (acmeClient, error) {
		config.HTTPClient = h.acme.client
		return newLegoClient(config)
	}
	manager.SetIssuanceSettings(func() IssuanceSettings {
		return IssuanceSettings{CAOrder: "google-trust", GoogleTrustDirectoryURL: h.acme.url + "/directory", GoogleTrustEABKeyID: "kid", GoogleTrustEABHMACKey: strings.Repeat("a", 43), RootDomain: "example.com"}
	})
	h.admin = NewCertificateAdmin(manager, h.store, adminTopology{}, "example.com", "ops@example.com")
	h.admin.probe = func(_ context.Context, address, _ string) (string, error) {
		if h.down[address] {
			return "", errors.New("connection refused")
		}
		if h.served[address] == "" {
			return "", errNameRefused
		}
		return h.served[address], nil
	}
	return h
}

func (h *adminHarness) issue(t *testing.T) CertificateRef {
	t.Helper()
	_, err := h.admin.certs.EnsureTLSBundle(t.Context(), adminTestBundle, []string{"media-eu-1.example.com", "*.media-eu-1.example.com"}, "ops@example.com")
	require.NoError(t, err)
	return CertificateRef{Kind: store.HeldTLSBundle, Subject: adminTestBundle, PublicKeySHA256: publicKeySHA256(h.store.bundles[adminTestBundle].CertPEM)}
}

func (h *adminHarness) serve(key string) {
	for _, address := range []string{"192.0.2.1:443", "192.0.2.10:18029"} {
		h.served[address] = key
	}
}

func TestReplaceCertificateIssuesOnNewKeyOnce(t *testing.T) {
	h := newAdminHarness(t)
	old := h.issue(t)
	oldCert := h.store.bundles[adminTestBundle].CertPEM

	current, replaced, err := h.admin.Replace(t.Context(), old)
	require.NoError(t, err)
	require.True(t, replaced)
	require.NotEqual(t, old.PublicKeySHA256, current.Ref.PublicKeySHA256)
	stored := h.store.bundles[adminTestBundle]
	require.Equal(t, publicKeySHA256(stored.CertPEM), current.Ref.PublicKeySHA256)
	_, err = tls.X509KeyPair([]byte(stored.CertPEM), []byte(stored.KeyPEM))
	require.NoError(t, err, "the stored key must belong to the new certificate")
	require.Equal(t, "google-trust", current.IssuerCA)
	require.Len(t, h.store.superseded, 1)
	require.Equal(t, oldCert, h.store.superseded[0].CertPEM)

	again, replaced, err := h.admin.Replace(t.Context(), old)
	require.NoError(t, err)
	require.False(t, replaced)
	require.Equal(t, current.Ref, again.Ref)
	require.Equal(t, 2, h.acme.orders, "a rerun must not order another certificate")
}

func TestReplaceCertificateKeepsCurrentOneOnFailure(t *testing.T) {
	h := newAdminHarness(t)
	old := h.issue(t)
	before := h.store.bundles[adminTestBundle].CertPEM

	h.acme.rateLimited = true
	_, _, err := h.admin.Replace(t.Context(), old)
	require.ErrorIs(t, err, ErrCertificateRateLimited)
	require.Equal(t, before, h.store.bundles[adminTestBundle].CertPEM)

	h.acme.rateLimited = false
	h.store.issuanceLeaseHeld = true
	_, _, err = h.admin.Replace(t.Context(), old)
	require.ErrorIs(t, err, store.ErrIssuanceInProgress)
	require.Equal(t, before, h.store.bundles[adminTestBundle].CertPEM)
	require.Empty(t, h.store.superseded)
}

func TestReplaceCertificateRefusesReusedKey(t *testing.T) {
	h := newAdminHarness(t)
	old := h.issue(t)
	bundle := h.store.bundles[adminTestBundle]
	h.admin.certs.acmeClientFactory = func(*lego.Config) (acmeClient, error) {
		return &fakeACMEClient{resource: &certificate.Resource{Certificate: []byte(bundle.CertPEM), PrivateKey: []byte(bundle.KeyPEM)}}, nil
	}
	_, _, err := h.admin.Replace(t.Context(), old)
	require.ErrorContains(t, err, "same key")
	require.Empty(t, h.store.superseded)
}

func TestReplaceTenantBundleKeepsAliasAndCustomDomains(t *testing.T) {
	h := newAdminHarness(t)
	_, err := h.admin.certs.EnsureTenantWildcardCertificate(t.Context(), adminTestTenant, "acme", "cdn", "example.com", "ops@example.com")
	require.NoError(t, err)
	subject := "tenant:" + adminTestTenant
	old := CertificateRef{Kind: store.HeldTLSBundle, Subject: subject, PublicKeySHA256: publicKeySHA256(h.store.bundles[subject].CertPEM)}
	current, replaced, err := h.admin.Replace(t.Context(), old)
	require.NoError(t, err)
	require.True(t, replaced)
	require.ElementsMatch(t, []string{"acme.cdn.example.com", "*.acme.cdn.example.com", "media.example.net"}, current.Domains)
	require.Equal(t, 2, h.store.servedCertificateRefreshes)
}

func TestReplaceSingleCertificate(t *testing.T) {
	h := newAdminHarness(t)
	_, _, _, err := h.admin.certs.IssueCertificate(t.Context(), "", "node.example.com", "ops@example.com")
	require.NoError(t, err)
	old := CertificateRef{Kind: store.HeldSingleCertificate, Subject: "node.example.com", PublicKeySHA256: publicKeySHA256(h.store.certs["/node.example.com"].CertPEM)}
	current, replaced, err := h.admin.Replace(t.Context(), old)
	require.NoError(t, err)
	require.True(t, replaced)
	require.NotEqual(t, old.PublicKeySHA256, current.Ref.PublicKeySHA256)
}

func TestListCertificatesDescribesEveryState(t *testing.T) {
	h := newAdminHarness(t)
	old := h.issue(t)
	_, _, err := h.admin.Replace(t.Context(), old)
	require.NoError(t, err)
	listed, err := h.admin.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 2)
	states := map[string]CertificateInfo{}
	for _, info := range listed {
		states[info.State] = info
	}
	require.Equal(t, old, states[CertificateSuperseded].Ref)
	require.Equal(t, "3e8", states[CertificateSuperseded].Serial)
	require.Equal(t, "CN=ACME test CA", states[CertificateCurrent].Issuer)
	require.False(t, states[CertificateCurrent].ExpiresAt.IsZero())
	require.False(t, states[CertificateSuperseded].SupersededAt.IsZero())
}

func TestRevokeWaitsForReplacementToBeServed(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(h *adminHarness, oldKey, newKey string)
		blocker string
	}{
		"an edge serves the old key":         {func(h *adminHarness, oldKey, newKey string) { h.serve(newKey); h.served["192.0.2.1:443"] = oldKey }, "edge-media-eu-1"},
		"another cluster serves the old key": {func(h *adminHarness, oldKey, newKey string) { h.serve(newKey); h.served["192.0.2.2:443"] = oldKey }, "edge-private-1"},
		"an expected edge is unreachable":    {func(h *adminHarness, _, newKey string) { h.serve(newKey); h.down["192.0.2.1:443"] = true }, "edge-media-eu-1"},
		"nothing serves the new key":         {func(*adminHarness, string, string) {}, "does not serve the replacement"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newAdminHarness(t)
			old := h.issue(t)
			current, _, err := h.admin.Replace(t.Context(), old)
			require.NoError(t, err)
			tc.prepare(h, old.PublicKeySHA256, current.Ref.PublicKeySHA256)
			_, err = h.admin.Revoke(t.Context(), old, false)
			require.ErrorIs(t, err, ErrCertificateNotRevocable)
			require.ErrorContains(t, err, tc.blocker)
			require.Empty(t, h.acme.revoked)

			info, err := h.admin.Revoke(t.Context(), old, true)
			require.NoError(t, err)
			require.Equal(t, CertificateRevoked, info.State)
		})
	}
}

func TestRevokeUsesCertificateKeyAndSurvivesRerun(t *testing.T) {
	h := newAdminHarness(t)
	old := h.issue(t)
	_, err := h.admin.Revoke(t.Context(), old, true)
	require.ErrorIs(t, err, ErrCertificateNotRevocable, "a current certificate is never revoked")

	current, _, err := h.admin.Replace(t.Context(), old)
	require.NoError(t, err)
	h.serve(current.Ref.PublicKeySHA256)
	h.down["192.0.2.2:443"] = true // An edge that does not serve this bundle.

	// The CA revokes, but Navigator ends before it records that.
	h.store.markErr = errors.New("database unavailable")
	_, err = h.admin.Revoke(t.Context(), old, false)
	require.Error(t, err)
	require.Equal(t, map[string]int{"3e8": 1}, h.acme.revoked, "reason 1 is keyCompromise")

	h.store.markErr = nil
	info, err := h.admin.Revoke(t.Context(), old, false)
	require.NoError(t, err)
	require.Equal(t, CertificateRevoked, info.State)
	require.Empty(t, h.store.keys[h.store.superseded[0].ID], "a revoked certificate needs no key")
	info, err = h.admin.Revoke(t.Context(), old, false)
	require.NoError(t, err)
	require.Equal(t, CertificateRevoked, info.State)

	_, err = h.admin.Revoke(t.Context(), current.Ref, true)
	require.ErrorIs(t, err, ErrCertificateNotRevocable)
}

func TestServingReportsOnlyRelevantEndpoints(t *testing.T) {
	h := newAdminHarness(t)
	for subject, tc := range map[string]struct {
		domains []string
		want    []string
	}{
		adminTestBundle:             {[]string{"*.media-eu-1.example.com", "media-eu-1.example.com"}, []string{"core-1/foghorn/192.0.2.10:18029/foghorn.media-eu-1.example.com", "edge-media-eu-1/edge/192.0.2.1:443/edge.media-eu-1.example.com"}},
		BundleIDPlatformEdgeGlobal:  {[]string{"edge.example.com", "edge-ingest.example.com"}, []string{"edge-media-eu-1/edge/192.0.2.1:443/edge.example.com"}},
		"tenant:" + adminTestTenant: {[]string{"*.acme.cdn.example.com", "acme.cdn.example.com"}, []string{"core-1/ingress/192.0.2.10:443/foghorn.acme.cdn.example.com", "edge-media-eu-1/edge/192.0.2.1:443/edge.acme.cdn.example.com"}},
		"wildcard-example":          {[]string{"*.example.com"}, []string{"core-1/ingress/192.0.2.10:443/app.example.com"}},
	} {
		t.Run(subject, func(t *testing.T) {
			certPEM, keyPEM := buildTestCert(t, time.Now().Add(80*24*time.Hour))
			h.store.bundles = map[string]*store.TLSBundle{subject: {BundleID: subject, Domains: tc.domains, CertPEM: string(certPEM), KeyPEM: string(keyPEM), ExpiresAt: time.Now().Add(80 * 24 * time.Hour)}}
			report, err := h.admin.Serving(t.Context(), CertificateRef{Kind: store.HeldTLSBundle, Subject: subject, PublicKeySHA256: publicKeySHA256(string(certPEM))})
			require.NoError(t, err)
			var got []string
			for _, endpoint := range report.Endpoints {
				require.True(t, endpoint.Expected)
				got = append(got, endpoint.Name+"/"+endpoint.Role+"/"+endpoint.Address+"/"+endpoint.ServerName)
			}
			slices.Sort(got)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestProbeServedKeyReadsLeafWithoutTrustingIt(t *testing.T) {
	certPEM, keyPEM := buildTestCert(t, time.Now().Add(time.Hour))
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	config := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if hello.ServerName != "edge.example.com" {
			return nil, errors.New("unknown name")
		}
		return &pair, nil
	}}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_ = tls.Server(conn, config).HandshakeContext(context.Background())
			_ = conn.Close()
		}
	}()
	key, err := probeServedKey(t.Context(), listener.Addr().String(), "edge.example.com")
	require.NoError(t, err)
	require.Equal(t, publicKeySHA256(string(certPEM)), key)
	_, err = probeServedKey(t.Context(), listener.Addr().String(), "other.example.com")
	require.ErrorIs(t, err, errNameRefused)
	_ = listener.Close()
	_, err = probeServedKey(t.Context(), listener.Addr().String(), "edge.example.com")
	require.Error(t, err)
	require.NotErrorIs(t, err, errNameRefused)
}
