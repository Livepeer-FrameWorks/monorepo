package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"frameworks/api_dns/internal/logic"
	"frameworks/api_dns/internal/store"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"

	"github.com/stretchr/testify/require"
)

type fakeRenewStore struct {
	certs           []store.Certificate
	bundles         []store.TLSBundle
	aliases         map[string]*store.TenantAlias
	renewalFailures []renewalFailure
	err             error
}

type renewalFailure struct {
	tenantID string
	errMsg   string
}

func (f *fakeRenewStore) ListExpiringCertificates(ctx context.Context, threshold time.Duration) ([]store.Certificate, error) {
	return f.certs, f.err
}

func (f *fakeRenewStore) ListExpiringTLSBundles(ctx context.Context, threshold time.Duration) ([]store.TLSBundle, error) {
	return f.bundles, f.err
}

func (f *fakeRenewStore) GetTenantAlias(_ context.Context, tenantID string) (*store.TenantAlias, error) {
	alias := f.aliases[tenantID]
	if alias == nil {
		return nil, store.ErrNotFound
	}
	return alias, nil
}

func (f *fakeRenewStore) RecordTenantCustomDomainRenewalFailure(_ context.Context, tenantID, errMsg string) (int64, error) {
	f.renewalFailures = append(f.renewalFailures, renewalFailure{tenantID: tenantID, errMsg: errMsg})
	return 1, nil
}

func (f *fakeRenewStore) DeleteExpiredSupersededCertificates(context.Context) (int64, error) {
	return 0, nil
}

func (f *fakeRenewStore) DeleteExpiredCertificateIssuanceLeases(context.Context) (int64, error) {
	return 0, nil
}

type fakeIssuer struct {
	results       []error
	calls         []string
	bundles       []string
	tenantBundles []tenantBundleCall
}

type tenantBundleCall struct {
	tenantID  string
	subdomain string
}

func (f *fakeIssuer) IssueCertificate(ctx context.Context, tenantID, domain, email string) (string, string, time.Time, error) {
	f.calls = append(f.calls, domain)
	if len(f.results) == 0 {
		return "", "", time.Time{}, nil
	}
	err := f.results[0]
	f.results = f.results[1:]
	return "", "", time.Time{}, err
}

func (f *fakeIssuer) EnsureTLSBundle(ctx context.Context, bundleID string, domains []string, email string) (*store.TLSBundle, error) {
	f.bundles = append(f.bundles, bundleID)
	if len(f.results) == 0 {
		return &store.TLSBundle{BundleID: bundleID, Domains: domains}, nil
	}
	err := f.results[0]
	f.results = f.results[1:]
	if err != nil {
		return nil, err
	}
	return &store.TLSBundle{BundleID: bundleID, Domains: domains}, nil
}

func (f *fakeIssuer) EnsureTenantWildcardCertificate(_ context.Context, tenantID, subdomain, _, _, _ string) (*store.TLSBundle, error) {
	f.tenantBundles = append(f.tenantBundles, tenantBundleCall{tenantID: tenantID, subdomain: subdomain})
	if len(f.results) == 0 {
		return &store.TLSBundle{BundleID: "tenant:" + tenantID}, nil
	}
	err := f.results[0]
	f.results = f.results[1:]
	if err != nil {
		return nil, err
	}
	return &store.TLSBundle{BundleID: "tenant:" + tenantID}, nil
}

// fakeScopeQM serves Quartermaster's cluster and TLS bundle lists one page per
// slice entry, with cursors "page-<n>".
type fakeScopeQM struct {
	clusterPages [][]*quartermasterpb.InfrastructureCluster
	bundlePages  [][]*quartermasterpb.TLSBundle
	err          error
	// stuckCursor makes every cluster page claim a next page without
	// advancing its cursor.
	stuckCursor bool
}

func fakePageIndex(p *commonpb.CursorPaginationRequest) int {
	if p == nil || p.After == nil {
		return 0
	}
	var idx int
	_, _ = fmt.Sscanf(p.GetAfter(), "page-%d", &idx)
	return idx
}

func fakePageInfo(idx, pages int, stuck bool) *commonpb.CursorPaginationResponse {
	if stuck {
		cursor := "page-0"
		return &commonpb.CursorPaginationResponse{HasNextPage: true, EndCursor: &cursor}
	}
	cursor := fmt.Sprintf("page-%d", idx+1)
	return &commonpb.CursorPaginationResponse{HasNextPage: idx+1 < pages, EndCursor: &cursor}
}

func (f *fakeScopeQM) ListClusters(_ context.Context, p *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	idx := fakePageIndex(p)
	resp := &quartermasterpb.ListClustersResponse{Pagination: fakePageInfo(idx, len(f.clusterPages), f.stuckCursor)}
	if idx < len(f.clusterPages) {
		resp.Clusters = f.clusterPages[idx]
	}
	return resp, nil
}

func (f *fakeScopeQM) ListTLSBundles(_ context.Context, _ string, p *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	idx := fakePageIndex(p)
	resp := &quartermasterpb.ListTLSBundlesResponse{Pagination: fakePageInfo(idx, len(f.bundlePages), false)}
	if idx < len(f.bundlePages) {
		resp.Bundles = f.bundlePages[idx]
	}
	return resp, nil
}

func logEntries(hook *logrustest.Hook, message string) []*logrus.Entry {
	var out []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == message {
			out = append(out, entry)
		}
	}
	return out
}

func TestRenewalWorkerRetriesWithBackoff(t *testing.T) {
	retryErr := errors.New("rate limit: 429")
	renewStore := &fakeRenewStore{
		bundles: []store.TLSBundle{{BundleID: logic.BundleIDPlatformEdgeGlobal, Domains: []string{"edge.example.com"}}},
	}
	issuer := &fakeIssuer{
		results: []error{retryErr, retryErr, nil},
	}
	var sleeps []time.Duration

	worker := &RenewalWorker{
		store:       renewStore,
		certManager: issuer,
		qm:          &fakeScopeQM{},
		logger:      logging.NewLogger(),
		acmeEmail:   "ops@example.com",
		sleep: func(ctx context.Context, duration time.Duration) error {
			sleeps = append(sleeps, duration)
			return nil
		},
	}

	worker.renewCertificates(context.Background())

	require.Equal(t, []string{logic.BundleIDPlatformEdgeGlobal, logic.BundleIDPlatformEdgeGlobal, logic.BundleIDPlatformEdgeGlobal}, issuer.bundles)
	require.Equal(t, []time.Duration{30 * time.Second, 60 * time.Second}, sleeps)
}

func TestRenewalWorkerSkipsRetriesOnNonRetryableErrorAndContinues(t *testing.T) {
	nonRetryErr := errors.New("invalid response")
	renewStore := &fakeRenewStore{
		bundles: []store.TLSBundle{
			{BundleID: logic.BundleIDPlatformEdgeGlobal, Domains: []string{"edge.example.com"}},
			{BundleID: logic.BundleIDPoolAssignedGlobal, Domains: []string{"foghorn.example.com"}},
		},
	}
	issuer := &fakeIssuer{
		results: []error{nonRetryErr, nil},
	}

	worker := &RenewalWorker{
		store:       renewStore,
		certManager: issuer,
		qm:          &fakeScopeQM{},
		logger:      logging.NewLogger(),
		acmeEmail:   "ops@example.com",
		sleep: func(ctx context.Context, duration time.Duration) error {
			return nil
		},
	}

	worker.renewCertificates(context.Background())

	require.Equal(t, []string{logic.BundleIDPlatformEdgeGlobal, logic.BundleIDPoolAssignedGlobal}, issuer.bundles)
}

// Certificate rows are the cache behind IssueCertificate, which reissues a
// row itself once it is within 30 days of expiry; nothing else reads them.
// Production renewed *.media-central-primary.frameworks.network, cached by an
// edge provision with --fetch-cert, every day after its cluster was removed.
func TestRenewalWorkerDoesNotRenewCertificateRows(t *testing.T) {
	tenantID := "10000000-0000-0000-0000-000000000001"
	renewStore := &fakeRenewStore{
		certs: []store.Certificate{
			{Domain: "*.media-central-primary.frameworks.network"},
			{Domain: "edge-1.media-eu-1.frameworks.network"},
			{Domain: "custom.example.test", TenantID: sql.NullString{String: tenantID, Valid: true}},
		},
	}
	issuer := &fakeIssuer{}
	worker := NewRenewalWorker(renewStore, issuer, &fakeScopeQM{}, logging.NewLogger(), "frameworks.network", "ops@example.com")
	worker.renewCertificates(context.Background())

	require.Empty(t, issuer.calls)
}

func TestRenewalWorkerRenewsTenantTLSOnlyThroughIssuedAliasBundles(t *testing.T) {
	tenantID := "10000000-0000-0000-0000-000000000001"
	pendingTenantID := "10000000-0000-0000-0000-000000000002"
	renewStore := &fakeRenewStore{
		bundles: []store.TLSBundle{
			{BundleID: "tenant:" + tenantID, Domains: []string{"alias.example.test"}},
			{BundleID: "tenant:" + pendingTenantID, Domains: []string{"pending.example.test"}},
			{BundleID: logic.BundleIDPoolAssignedGlobal, Domains: []string{"platform.example.test"}},
		},
		aliases: map[string]*store.TenantAlias{
			tenantID:        {TenantID: tenantID, Subdomain: "alias", Status: "cert_issued"},
			pendingTenantID: {TenantID: pendingTenantID, Status: "cert_issuing"},
		},
	}
	issuer := &fakeIssuer{}
	worker := NewRenewalWorker(renewStore, issuer, &fakeScopeQM{}, logging.NewLogger(), "frameworks.network", "ops@example.com")
	worker.renewCertificates(context.Background())

	require.Equal(t, []tenantBundleCall{{tenantID: tenantID, subdomain: "alias"}}, issuer.tenantBundles)
	require.Equal(t, []string{logic.BundleIDPoolAssignedGlobal}, issuer.bundles)
	require.Empty(t, renewStore.renewalFailures)
}

func TestTenantBundleRenewalFailureRecordsCustomDomainRenewalError(t *testing.T) {
	failingTenant := "10000000-0000-0000-0000-000000000011"
	leasedTenant := "10000000-0000-0000-0000-000000000012"
	fencedTenant := "10000000-0000-0000-0000-000000000013"
	renewStore := &fakeRenewStore{
		bundles: []store.TLSBundle{
			{BundleID: "tenant:" + failingTenant},
			{BundleID: "tenant:" + leasedTenant},
			{BundleID: "tenant:" + fencedTenant},
			{BundleID: logic.BundleIDPoolAssignedGlobal, Domains: []string{"platform.example.test"}},
		},
		aliases: map[string]*store.TenantAlias{
			failingTenant: {TenantID: failingTenant, Subdomain: "failing", Status: "cert_issued"},
			leasedTenant:  {TenantID: leasedTenant, Subdomain: "leased", Status: "cert_issued"},
			fencedTenant:  {TenantID: fencedTenant, Subdomain: "fenced", Status: "cert_issued"},
		},
	}
	issuer := &fakeIssuer{results: []error{
		errors.New("acme: order rejected"),
		store.ErrIssuanceInProgress,
		store.ErrAuthorityLost,
		errors.New("acme: platform order rejected"),
	}}
	worker := NewRenewalWorker(renewStore, issuer, &fakeScopeQM{}, logging.NewLogger(), "frameworks.network", "ops@example.com")
	worker.renewCertificates(context.Background())

	require.Len(t, issuer.tenantBundles, 3)
	require.Equal(t, []string{logic.BundleIDPoolAssignedGlobal}, issuer.bundles)
	require.Equal(t, []renewalFailure{{tenantID: failingTenant, errMsg: "the certificate could not be issued and the order will be retried"}}, renewStore.renewalFailures)
}

func TestRenewalWorkerChecksBundlesWhenNoCertificatesExpire(t *testing.T) {
	renewStore := &fakeRenewStore{bundles: []store.TLSBundle{{BundleID: logic.BundleIDPoolAssignedGlobal, Domains: []string{"platform.example.test"}}}}
	issuer := &fakeIssuer{}
	worker := NewRenewalWorker(renewStore, issuer, &fakeScopeQM{}, logging.NewLogger(), "frameworks.network", "ops@example.com")
	worker.renewCertificates(context.Background())
	require.Equal(t, []string{logic.BundleIDPoolAssignedGlobal}, issuer.bundles)
}

// A cluster removed from Quartermaster takes its Quartermaster TLS bundle rows
// with it (ON DELETE CASCADE), but Navigator's own copy of the issued bundle
// stays. The renewal pass renews only bundles that are still declared: listed
// by Quartermaster on any page, the cluster wildcard of an active cluster, or
// a code-owned platform bundle. Production renewed
// wildcard-media-central-primary-frameworks-network every day after its
// cluster and its Bunny zone were gone.
func TestRenewalWorkerRenewsOnlyDeclaredPlatformBundles(t *testing.T) {
	tenantID := "10000000-0000-0000-0000-000000000021"
	activeCluster := &quartermasterpb.InfrastructureCluster{ClusterId: "mac-mini-m2-edge-b1d32e0d", ClusterType: "edge", IsActive: true}
	inactiveCluster := &quartermasterpb.InfrastructureCluster{ClusterId: "decommissioned-edge", ClusterType: "edge", IsActive: false}
	activeBundle := logic.ClusterBundleID(logic.ClusterSlug(activeCluster))
	inactiveBundle := logic.ClusterBundleID(logic.ClusterSlug(inactiveCluster))
	const removedClusterBundle = "wildcard-media-central-primary-frameworks-network"
	const secondPageBundle = "wildcard-media-eu-1-frameworks-network"
	now := time.Now()

	renewStore := &fakeRenewStore{
		bundles: []store.TLSBundle{
			{BundleID: removedClusterBundle, Domains: []string{"*.media-central-primary.frameworks.network", "media-central-primary.frameworks.network"}, ExpiresAt: now.Add(19 * 24 * time.Hour)},
			{BundleID: "wildcard-gone-long-ago-frameworks-network", Domains: []string{"*.gone-long-ago.frameworks.network"}, ExpiresAt: now.Add(-24 * time.Hour)},
			{BundleID: secondPageBundle, Domains: []string{"*.media-eu-1.frameworks.network"}, ExpiresAt: now.Add(10 * 24 * time.Hour)},
			{BundleID: activeBundle, ExpiresAt: now.Add(10 * 24 * time.Hour)},
			{BundleID: inactiveBundle, ExpiresAt: now.Add(10 * 24 * time.Hour)},
			{BundleID: logic.BundleIDPlatformEdgeGlobal, ExpiresAt: now.Add(10 * 24 * time.Hour)},
			{BundleID: "tenant:" + tenantID, ExpiresAt: now.Add(10 * 24 * time.Hour)},
		},
		aliases: map[string]*store.TenantAlias{
			tenantID: {TenantID: tenantID, Subdomain: "alias", Status: "cert_issued"},
		},
	}
	qm := &fakeScopeQM{
		clusterPages: [][]*quartermasterpb.InfrastructureCluster{{activeCluster, inactiveCluster}},
		bundlePages: [][]*quartermasterpb.TLSBundle{
			{{BundleId: "wildcard-frameworks-network", ClusterId: "core-central-primary"}},
			{{BundleId: secondPageBundle, ClusterId: "media-eu-1"}},
		},
	}
	issuer := &fakeIssuer{}
	logger := logging.NewLogger()
	logger.SetLevel(logrus.DebugLevel)
	hook := logrustest.NewLocal(logger)
	worker := NewRenewalWorker(renewStore, issuer, qm, logger, "frameworks.network", "ops@example.com")
	worker.renewCertificates(context.Background())

	require.Equal(t, []string{secondPageBundle, activeBundle, logic.BundleIDPlatformEdgeGlobal}, issuer.bundles)
	require.Equal(t, []tenantBundleCall{{tenantID: tenantID, subdomain: "alias"}}, issuer.tenantBundles)
	require.Empty(t, logEntries(hook, "Failed to renew tls bundle"))

	undeclared := logEntries(hook, undeclaredBundleMessage)
	require.Len(t, undeclared, 2, "both still-valid undeclared bundles are reported")
	require.Equal(t, removedClusterBundle, undeclared[0].Data["bundle_id"])
	require.Equal(t, logrus.InfoLevel, undeclared[0].Level)
	require.Equal(t, inactiveBundle, undeclared[1].Data["bundle_id"])
	expired := logEntries(hook, expiredUndeclaredBundleMessage)
	require.Len(t, expired, 1)
	require.Equal(t, logrus.DebugLevel, expired[0].Level)
}

// When Quartermaster cannot say which bundles are declared, the pass renews
// no platform bundle rather than every stored one; the reconciler re-ensures
// declared bundles on its own tick, and tenant bundles follow tenant alias
// authority alone.
func TestRenewalWorkerSkipsPlatformBundlesWhenDeclaredScopeIsUnreadable(t *testing.T) {
	tenantID := "10000000-0000-0000-0000-000000000031"
	for name, qm := range map[string]*fakeScopeQM{
		"quartermaster error": {err: errors.New("quartermaster unavailable")},
		"inconsistent cursor": {clusterPages: [][]*quartermasterpb.InfrastructureCluster{{}}, stuckCursor: true},
	} {
		t.Run(name, func(t *testing.T) {
			renewStore := &fakeRenewStore{
				bundles: []store.TLSBundle{
					{BundleID: logic.BundleIDPlatformEdgeGlobal},
					{BundleID: "wildcard-media-central-primary-frameworks-network"},
					{BundleID: "tenant:" + tenantID},
				},
				aliases: map[string]*store.TenantAlias{
					tenantID: {TenantID: tenantID, Subdomain: "alias", Status: "cert_issued"},
				},
			}
			issuer := &fakeIssuer{}
			logger := logging.NewLogger()
			hook := logrustest.NewLocal(logger)
			worker := NewRenewalWorker(renewStore, issuer, qm, logger, "frameworks.network", "ops@example.com")
			worker.renewCertificates(context.Background())

			require.Empty(t, issuer.bundles)
			require.Equal(t, []tenantBundleCall{{tenantID: tenantID, subdomain: "alias"}}, issuer.tenantBundles)
			require.Len(t, logEntries(hook, unreadableScopeMessage), 1)
		})
	}
}
