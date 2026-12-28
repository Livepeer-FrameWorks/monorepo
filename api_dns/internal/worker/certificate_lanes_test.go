package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_dns/internal/logic"
	"frameworks/api_dns/internal/store"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/stretchr/testify/require"
)

// silentIssuer never answers for a tenant certificate until release closes.
type silentIssuer struct {
	platform chan string
	release  chan struct{}
}

func (s *silentIssuer) EnsureTLSBundle(_ context.Context, bundleID string, _ []string, _ string) (*store.TLSBundle, error) {
	s.platform <- bundleID
	return &store.TLSBundle{BundleID: bundleID}, nil
}

func (s *silentIssuer) EnsureTenantWildcardCertificate(_ context.Context, tenantID, _, _, _, _ string) (*store.TLSBundle, error) {
	<-s.release
	return &store.TLSBundle{BundleID: "tenant:" + tenantID}, nil
}

func TestPlatformRenewalDoesNotWaitForTenantOrders(t *testing.T) {
	renewStore := &fakeRenewStore{aliases: map[string]*store.TenantAlias{}}
	for _, tenantID := range []string{"t1", "t2", "t3", "t4", "t5", "t6"} {
		renewStore.bundles = append(renewStore.bundles, store.TLSBundle{BundleID: "tenant:" + tenantID})
		renewStore.aliases[tenantID] = &store.TenantAlias{TenantID: tenantID, Subdomain: tenantID, Status: "cert_issued"}
	}
	renewStore.bundles = append(renewStore.bundles, store.TLSBundle{BundleID: logic.BundleIDPlatformEdgeGlobal})
	issuer := &silentIssuer{platform: make(chan string, 1), release: make(chan struct{})}
	defer close(issuer.release)
	worker := NewRenewalWorker(renewStore, issuer, &fakeScopeQM{}, logging.NewLogger(), "example.com", "ops@example.com")
	go worker.renewCertificates(t.Context())
	select {
	case bundleID := <-issuer.platform:
		require.Equal(t, logic.BundleIDPlatformEdgeGlobal, bundleID)
	case <-time.After(3 * time.Second):
		t.Fatal("the platform certificate waits behind tenant orders that never answer")
	}
}

// silentCA is an ACME server that never answers a new order for a tenant's
// names and reports the names of every other order.
func silentCA(t *testing.T) (url string, orders <-chan string) {
	t.Helper()
	seen := make(chan string, 64)
	release := make(chan struct{})
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "bm9uY2U")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/directory":
			_ = json.NewEncoder(w).Encode(map[string]string{"newNonce": server.URL + "/nonce", "newAccount": server.URL + "/account", "newOrder": server.URL + "/order"})
		case "/account":
			w.Header().Set("Location", server.URL+"/account/1")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"status":"valid"}`)
		case "/order":
			var jws struct {
				Payload string `json:"payload"`
			}
			_ = json.NewDecoder(r.Body).Decode(&jws)
			payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
			if strings.Contains(string(payload), ".cdn.example.com") {
				select {
				case <-release:
				case <-r.Context().Done():
				}
			} else {
				seen <- string(payload)
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"type":"urn:ietf:params:acme:error:unauthorized","detail":"refused","status":403}`)
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	t.Setenv("LEGO_CA_CERTIFICATES", ca)
	return server.URL + "/directory", seen
}

// laneStore answers the reads and writes of certificate orders in memory; any
// other call fails on the nil Store.
type laneStore struct {
	*store.Store
	aliases []store.TenantAlias
}

func (s *laneStore) ListPendingTenantAliases(context.Context) ([]store.TenantAlias, error) {
	return s.aliases, nil
}
func (s *laneStore) GetTenantAlias(_ context.Context, tenantID string) (*store.TenantAlias, error) {
	i := slices.IndexFunc(s.aliases, func(a store.TenantAlias) bool { return a.TenantID == tenantID })
	return &s.aliases[i], nil
}
func (s *laneStore) SetTenantAliasStatus(context.Context, string, string, int64, string, string) (bool, error) {
	return true, nil
}
func (s *laneStore) ListTenantCustomDomains(context.Context, string) ([]store.TenantCustomDomain, error) {
	return nil, nil
}
func (s *laneStore) ExpireTenantCustomDomainVerifications(context.Context, time.Duration) (int, error) {
	return 0, nil
}
func (s *laneStore) ListTenantCustomDomainsByStatus(context.Context, []string) ([]store.TenantCustomDomain, error) {
	return nil, nil
}
func (s *laneStore) GetTLSBundleForIssuance(context.Context, string) (*store.TLSBundle, error) {
	return nil, store.ErrNotFound
}
func (s *laneStore) TryAcquireCertificateIssuanceLease(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (s *laneStore) ReleaseCertificateIssuanceLease(context.Context, string, string) error {
	return nil
}
func (s *laneStore) GetACMEAccount(context.Context, string, string, string) (*store.ACMEAccount, error) {
	return nil, store.ErrNotFound
}
func (s *laneStore) SaveACMEAccount(context.Context, string, *store.ACMEAccount) error { return nil }

func (s *laneStore) CertificateOrderRetries(context.Context, []string) (map[string]store.CertificateOrderRetry, error) {
	return nil, nil
}
func (s *laneStore) SaveCertificateOrderRetry(context.Context, string, int, time.Duration) error {
	return nil
}

type declaredBundleQM struct {
	trackingQMClient
	bundles []*quartermasterpb.TLSBundle
}

func (q *declaredBundleQM) ListTLSBundles(context.Context, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	return &quartermasterpb.ListTLSBundlesResponse{Bundles: q.bundles}, nil
}

func TestReconcilePassAndPlatformOrdersDoNotWaitForTenantOrders(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", "test")
	t.Setenv("CLOUDFLARE_DNS_API_TOKEN", "test")
	directory, orders := silentCA(t)
	laneStore := &laneStore{}
	for _, tenant := range []string{"t1", "t2", "t3", "t4", "t5", "t6"} {
		laneStore.aliases = append(laneStore.aliases, store.TenantAlias{TenantID: tenant, Subdomain: tenant, Status: "cert_issuing", AuthorityVersion: 1})
	}
	certs := logic.NewCertManager(laneStore)
	certs.SetIssuanceSettings(func() logic.IssuanceSettings {
		return logic.IssuanceSettings{
			CAOrder: "google-trust", GoogleTrustDirectoryURL: directory, GoogleTrustEABKeyID: "kid",
			GoogleTrustEABHMACKey: base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")), RootDomain: "example.com",
		}
	})
	qm := &declaredBundleQM{bundles: []*quartermasterpb.TLSBundle{{BundleId: "wildcard-example-com", ClusterId: "core", Domains: []string{"*.example.com"}}}}
	logger := logging.NewLogger()
	dnsManager := logic.NewDNSManager(nil, qm, logger, "example.com", 60, 60, 5*time.Minute, logic.MonitorConfig{})
	reconciler := NewDNSReconciler(dnsManager, certs, qm, logger, time.Hour, "example.com", "ops@example.com", nil, 300)

	passed := make(chan struct{})
	go func() {
		reconciler.processPendingTenantAliases(t.Context())
		reconciler.ensureTLSBundles(t.Context(), nil)
		close(passed)
	}()
	deadline := time.After(3 * time.Second)
	select {
	case names := <-orders:
		require.Contains(t, names, "*.example.com")
	case <-deadline:
		t.Fatal("the platform certificate order waits behind tenant orders that never answer")
	}
	select {
	case <-passed:
	case <-deadline:
		t.Fatal("the reconcile pass, which also publishes DNS records, waits for tenant orders")
	}
}

// waitIdle returns once a lane has no waiting or running work.
func waitIdle(t *testing.T, lanes ...*orderLane) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, lane := range lanes {
			lane.mu.Lock()
			busy := len(lane.known) > 0 || lane.running > 0
			lane.mu.Unlock()
			if busy {
				return false
			}
		}
		return true
	}, 10*time.Second, time.Millisecond)
}

func TestOrderLaneRunsInOrderWithinItsLimitAndOncePerKey(t *testing.T) {
	lane := newOrderLane(2)
	started := make(chan string, 10)
	release := make(chan struct{})
	for _, key := range []string{"a", "b", "a", "c", "b", "d"} {
		lane.submit(key, func() {
			started <- key
			<-release
		})
	}
	first := []string{<-started, <-started}
	slices.Sort(first)
	require.Equal(t, []string{"a", "b"}, first)
	select {
	case key := <-started:
		t.Fatalf("%s runs above the limit", key)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	waitIdle(t, lane)
	require.Len(t, started, 2, "c and d, and no second a or b")
	lane.submit("a", func() { started <- "a" })
	waitIdle(t, lane)
	require.Len(t, started, 3, "finished work can be submitted again")
}
