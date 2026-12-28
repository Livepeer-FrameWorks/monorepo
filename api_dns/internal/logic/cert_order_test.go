package logic

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"frameworks/api_dns/internal/store"

	"github.com/go-acme/lego/v4/acme"
	"github.com/go-acme/lego/v4/lego"
	"github.com/stretchr/testify/require"
)

// makeDue lets the recorded retries pass without waiting for them.
func (f *fakeStore) makeDue() {
	for key, retry := range f.orderRetries {
		retry.NextAttemptAt = time.Now().Add(-time.Second)
		f.orderRetries[key] = retry
	}
}

func (f *fakeStore) retryDelay(domains ...string) time.Duration {
	return time.Until(f.orderRetries[orderRetryKey(domains)].NextAttemptAt)
}

func TestFailedOrderWaitsLongerAfterEveryFailure(t *testing.T) {
	h := newCustomDomainHarness(t, "cert_issuing")
	h.store.pendingAliases = []store.TenantAlias{*h.alias}
	h.acme.obtainErr = errors.New("acme: refused")
	names := []string{"acme." + TenantAliasZoneLabel + "." + customDomainTestRoot, "*.acme." + TenantAliasZoneLabel + "." + customDomainTestRoot}
	pass := func() {
		require.NoError(t, h.manager.ProcessPendingTenantAliases(t.Context(), customDomainTestRoot, customDomainTestEmail, runNow))
	}
	for range 10 {
		pass()
	}
	require.Equal(t, 1, h.acme.obtainCalled, "a failed order was repeated before its retry time")
	require.InDelta(t, time.Minute, h.store.retryDelay(names...), float64(5*time.Second))

	for _, minutes := range []float64{2, 4, 8, 16, 32, 64, 128, 256, 360, 360} {
		h.store.makeDue()
		pass()
		require.InDelta(t, minutes, h.store.retryDelay(names...).Minutes(), 0.1)
	}

	h.acme.obtainErr = nil
	h.store.makeDue()
	pass()
	require.Len(t, h.saved, 1)
	require.Empty(t, h.store.orderRetries, "an issued certificate forgets the failures before it")
}

// One broken custom domain leaves the tenant's other domains free, because the
// retry time belongs to the exact set of names that failed.
func TestBrokenDomainDoesNotDeferTheTenantsOtherDomains(t *testing.T) {
	h := newCustomDomainHarness(t, "cert_issued", store.TenantCustomDomain{Domain: "broken.example.com", Status: "verified"})
	h.acme.obtainErr = errors.New("acme: refused")
	require.Error(t, h.manager.IssueCustomDomainCertificate(t.Context(), *h.row("broken.example.com"), customDomainTestRoot, customDomainTestEmail))
	h.acme.obtainErr = nil
	h.store.customDomains["good.example.com"] = &store.TenantCustomDomain{TenantID: "tenant-1", Domain: "good.example.com", Status: "verified"}
	h.reconcile(t, func(context.Context, string) (string, error) { return "acme", nil })
	require.Equal(t, "cert_issued", h.row("good.example.com").Status)
	require.Equal(t, "cert_failed", h.row("broken.example.com").Status)
}

// A domain whose order another process runs, or whose process stopped, stays
// cert_issuing without a failure and is continued by the next pass.
func TestInterruptedCustomDomainOrderIsContinued(t *testing.T) {
	h := newCustomDomainHarness(t, "cert_issued", store.TenantCustomDomain{Domain: "media.example.com", Status: "verified"})
	lookup := func(context.Context, string) (string, error) { return "acme", nil }
	h.store.issuanceLeaseHeld = true
	h.reconcile(t, lookup)
	require.Equal(t, "cert_issuing", h.row("media.example.com").Status)
	require.Zero(t, h.acme.obtainCalled)
	h.store.issuanceLeaseHeld = false
	h.reconcile(t, lookup)
	require.Equal(t, "cert_issued", h.row("media.example.com").Status)
}

// Two bundles that name the same domain are never ordered at the same time.
func TestOrdersOfBundlesThatShareADomainExcludeEachOther(t *testing.T) {
	h := newCustomDomainHarness(t, "cert_issued")
	_, release, err := h.manager.acquireOrderLeases(t.Context(), "tls-bundle:cluster:media", []string{"*.media.example.com", "media.example.com"})
	require.NoError(t, err)
	_, err = h.manager.EnsureTLSBundle(t.Context(), "wildcard-media", []string{"*.media.example.com"}, "ops@example.com")
	require.ErrorIs(t, err, store.ErrIssuanceInProgress)
	require.Zero(t, h.acme.obtainCalled)
	release()
	require.Empty(t, h.store.issuanceLeases)
	_, err = h.manager.EnsureTLSBundle(t.Context(), "wildcard-media", []string{"*.media.example.com"}, "ops@example.com")
	require.NoError(t, err)
	require.Empty(t, h.store.issuanceLeases)
}

func TestRateLimitsOfTheAuthorityAreRespected(t *testing.T) {
	limited := func(detail, retryAfter string) error {
		return &acme.RateLimitedError{ProblemDetails: &acme.ProblemDetails{Type: acme.RateLimitedErr, Detail: detail, HTTPStatus: 429}, RetryAfter: retryAfter}
	}
	order := func(h *customDomainHarness, name string) error {
		_, err := h.manager.EnsureTLSBundle(t.Context(), "bundle-"+name, []string{name}, "ops@example.com")
		return err
	}
	t.Run("limit of a domain", func(t *testing.T) {
		h := newCustomDomainHarness(t, "cert_issued")
		h.acme.obtainErr = limited("too many certificates (5) already issued for this exact set of domains", "7200")
		require.Error(t, order(h, "a.example.com"))
		require.InDelta(t, 2*time.Hour, h.store.retryDelay("a.example.com"), float64(5*time.Second))
		h.acme.obtainErr = nil
		require.NoError(t, order(h, "b.example.com"))
	})
	t.Run("limit of the account", func(t *testing.T) {
		h := newCustomDomainHarness(t, "cert_issued")
		h.acme.obtainErr = limited("too many new orders (300) from this account in the last 3h0m0s", "1800")
		require.Error(t, order(h, "a.example.com"))
		h.acme.obtainErr = nil
		err := order(h, "b.example.com")
		require.ErrorIs(t, err, ErrOrderDeferred)
		retry := (*OrderRetryError)(nil)
		require.ErrorAs(t, err, &retry)
		require.WithinDuration(t, time.Now().Add(30*time.Minute), retry.RetryAt, 5*time.Second)
		require.Equal(t, 1, h.acme.obtainCalled, "the authority was asked again while it refuses the account")
		require.Zero(t, h.store.orderRetries[orderRetryKey([]string{"b.example.com"})].Failures, "a domain that was not ordered has not failed")
		h.store.makeDue()
		require.NoError(t, order(h, "b.example.com"))
	})
}

func TestOrderEndsAtItsTimeLimit(t *testing.T) {
	h := newCustomDomainHarness(t, "cert_issued")
	server := newACMETestServer(t)
	server.silent = make(chan struct{})
	t.Cleanup(func() { close(server.silent) })
	h.manager.SetIssuanceSettings(func() IssuanceSettings {
		return IssuanceSettings{CAOrder: "google-trust", GoogleTrustDirectoryURL: server.url + "/directory", GoogleTrustEABKeyID: "kid", GoogleTrustEABHMACKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}
	})
	h.manager.orderTimeout = 300 * time.Millisecond
	h.manager.acmeClientFactory = func(config *lego.Config) (acmeClient, error) {
		config.HTTPClient.Transport.(*orderTransport).base = server.client.Transport
		return newLegoClient(config)
	}
	started := time.Now()
	_, err := h.manager.EnsureTLSBundle(t.Context(), "bundle", []string{"a.example.com"}, "ops@example.com")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(started), 5*time.Second)
	_, err = h.manager.EnsureTLSBundle(t.Context(), "bundle", []string{"a.example.com"}, "ops@example.com")
	require.ErrorIs(t, err, ErrOrderDeferred)
	require.Empty(t, h.store.issuanceLeases)
}

func TestEndedOrderStopsWaitingForDNSAndAddsNoRecord(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	checks := 0
	check := func(string, string) (bool, error) { checks++; return false, nil }
	stop, err := orderPreCheck(ctx)("a.example.com", "_acme-challenge.a.example.com.", "v", check)
	require.False(t, stop)
	require.NoError(t, err)
	records := &fakeDNSProvider{}
	provider := &orderDNSProvider{Provider: records, ctx: ctx, cleanupUntil: time.Now().Add(time.Hour)}
	require.NoError(t, provider.Present("a.example.com", "", ""))
	cancel()
	stop, err = orderPreCheck(ctx)("a.example.com", "_acme-challenge.a.example.com.", "v", check)
	require.True(t, stop)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, checks)
	require.Error(t, provider.Present("b.example.com", "", ""))
	require.NoError(t, provider.CleanUp("a.example.com", "", ""), "an ended order still removes its record")
	provider.cleanupUntil = time.Now().Add(-time.Second)
	require.Error(t, provider.CleanUp("a.example.com", "", ""))
	require.Equal(t, 1, records.presentCalls)
	require.Equal(t, 1, records.cleanupCalls)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://ca.example.com/", http.NoBody)
	require.NoError(t, err)
	response, err := (&http.Client{Transport: &orderTransport{ctx: ctx, base: http.DefaultTransport}}).Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
	require.ErrorIs(t, err, context.Canceled)
}
