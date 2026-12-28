package logic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"frameworks/api_dns/internal/store"

	"github.com/go-acme/lego/v4/acme"
	"github.com/go-acme/lego/v4/acme/api"
	"github.com/go-acme/lego/v4/challenge"
	"github.com/go-acme/lego/v4/challenge/dns01"
)

const (
	// certificateOrderTimeout bounds one order at one CA. The lego client has
	// no limit of its own: it polls a silent CA or an unpropagated record for
	// minutes per domain. Two orders and their cleanup fit in
	// certificateIssuanceLeaseTTL.
	certificateOrderTimeout = 5 * time.Minute
	// certificateOrderCleanup is how long after its end an order may still
	// remove its challenge records.
	certificateOrderCleanup = time.Minute

	// A failed set of domains is ordered again after the first delay, which
	// doubles per failure up to the last.
	certificateOrderFirstRetry = time.Minute
	certificateOrderLastRetry  = 6 * time.Hour
	// certificateAuthorityHold applies when a CA refuses every order of the
	// account without saying until when.
	certificateAuthorityHold = time.Hour
	// longestRateLimitWait caps the retry time a CA asks for.
	longestRateLimitWait = 7 * 24 * time.Hour
)

// ErrOrderDeferred means no order was placed because an earlier one failed and
// its retry is not due.
var ErrOrderDeferred = errors.New("certificate order waits for its retry time")

// OrderRetryError is a failed or deferred order and when the next is allowed.
type OrderRetryError struct {
	Err     error
	RetryAt time.Time
}

func (e *OrderRetryError) Error() string {
	return fmt.Sprintf("%v (next order after %s)", e.Err, e.RetryAt.UTC().Format(time.RFC3339))
}

func (e *OrderRetryError) Unwrap() error { return e.Err }

// orderRetryKey names the exact set of domains, so a changed set is ordered at
// once.
func orderRetryKey(domains []string) string {
	digest := sha256.Sum256([]byte(strings.Join(normalizeDomains(domains), "\n")))
	return "domains:" + hex.EncodeToString(digest[:])
}

func authorityHoldKey(ca CAProvider, accountTenantID string) string {
	return "ca:" + string(ca) + ":" + accountTenantID
}

func orderRetryDelay(failures int) time.Duration {
	delay := certificateOrderFirstRetry
	for range failures {
		if delay *= 2; delay >= certificateOrderLastRetry {
			return certificateOrderLastRetry
		}
	}
	return delay
}

// rateLimitWait returns how long the CA asked to wait, or zero.
func rateLimitWait(err error) time.Duration {
	limited := (*acme.RateLimitedError)(nil)
	if !errors.As(err, &limited) {
		return 0
	}
	wait, parseErr := api.ParseRetryAfter(limited.RetryAfter)
	if parseErr != nil || wait <= 0 {
		return 0
	}
	return min(wait, longestRateLimitWait)
}

// limitsWholeAccount reports a rate limit on the account's orders, whatever
// their domains.
func limitsWholeAccount(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "too many new orders")
}

type issuedCertificate struct {
	certPEM, keyPEM string
	expiresAt       time.Time
	issuer          CAProvider
}

// orderCertificate places the order at the first CA that is not rate limited.
// After a failure the same domains are not ordered again before their retry
// time, unless an operator replaces the certificate. The caller holds the
// leases of the domains.
func (m *CertManager) orderCertificate(ctx context.Context, accountTenantID string, domains []string, email string, cas []CAProvider, providerFactory func() (challenge.Provider, error), replacing bool) (*issuedCertificate, error) {
	key := orderRetryKey(domains)
	keys := []string{key}
	for _, ca := range cas {
		keys = append(keys, authorityHoldKey(ca, accountTenantID))
	}
	retries, err := m.store.CertificateOrderRetries(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("read certificate order retries: %w", err)
	}
	previous := retries[key]
	if previous.Waiting && !replacing {
		return nil, &OrderRetryError{Err: ErrOrderDeferred, RetryAt: previous.NextAttemptAt}
	}

	var orderErr error
	var heldUntil time.Time
	for _, ca := range cas {
		holdKey := authorityHoldKey(ca, accountTenantID)
		if hold := retries[holdKey]; hold.Waiting {
			if heldUntil.IsZero() || hold.NextAttemptAt.Before(heldUntil) {
				heldUntil = hold.NextAttemptAt
			}
			continue
		}
		certPEM, keyPEM, expiresAt, obtainErr := m.obtainCertificateWith(ctx, accountTenantID, domains, email, ca, providerFactory)
		if obtainErr == nil {
			if previous.Failures > 0 {
				if clearErr := m.store.ClearCertificateOrderRetry(ctx, key); clearErr != nil {
					m.warn(clearErr, "Failed to clear the retry time of an issued certificate")
				}
			}
			return &issuedCertificate{certPEM: certPEM, keyPEM: keyPEM, expiresAt: expiresAt, issuer: ca}, nil
		}
		orderErr = obtainErr
		if limitsWholeAccount(obtainErr) {
			wait := rateLimitWait(obtainErr)
			if wait == 0 {
				wait = certificateAuthorityHold
			}
			if saveErr := m.store.SaveCertificateOrderRetry(ctx, holdKey, 0, wait); saveErr != nil {
				m.warn(saveErr, "Failed to record the rate limit of a certificate authority")
			}
		}
		if !isRateLimitError(obtainErr) {
			break
		}
	}
	if orderErr == nil {
		return nil, &OrderRetryError{Err: ErrOrderDeferred, RetryAt: heldUntil}
	}
	if ctx.Err() != nil {
		// The caller went away; that says nothing about the domains.
		return nil, orderErr
	}
	delay := max(orderRetryDelay(previous.Failures), rateLimitWait(orderErr))
	if saveErr := m.store.SaveCertificateOrderRetry(ctx, key, previous.Failures+1, delay); saveErr != nil {
		m.warn(saveErr, "Failed to record a failed certificate order")
	}
	return nil, &OrderRetryError{Err: orderErr, RetryAt: time.Now().Add(delay)}
}

func (m *CertManager) warn(err error, message string) {
	if m.logger != nil {
		m.logger.WithError(err).Warn(message)
	}
}

// orderTransport ends an order's CA requests when the order's time is up; the
// lego client takes no context.
type orderTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t *orderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	release := func() {
		stop()
		cancel()
	}
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		release()
		if t.ctx.Err() != nil {
			return nil, t.ctx.Err()
		}
		return nil, err
	}
	resp.Body = &orderResponseBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

type orderResponseBody struct {
	io.ReadCloser
	release func()
}

func (b *orderResponseBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

// orderPreCheck ends the wait for DNS propagation when the order's time is up.
func orderPreCheck(ctx context.Context) dns01.WrapPreCheckFunc {
	return func(_, fqdn, value string, check dns01.PreCheckFunc) (bool, error) {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		return check(fqdn, value)
	}
}

// orderDNSProvider adds no challenge record after the order's time is up and
// stops removing them shortly after.
type orderDNSProvider struct {
	challenge.Provider
	ctx          context.Context
	cleanupUntil time.Time
}

func (p *orderDNSProvider) Present(domain, token, keyAuth string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	return p.Provider.Present(domain, token, keyAuth)
}

func (p *orderDNSProvider) CleanUp(domain, token, keyAuth string) error {
	if time.Now().After(p.cleanupUntil) {
		return context.DeadlineExceeded
	}
	return p.Provider.CleanUp(domain, token, keyAuth)
}

// acquireOrderLeases takes the lease of a stored certificate and one per
// domain name. Different bundles can name the same domain, and two orders for
// one name would write and remove each other's challenge records.
func (m *CertManager) acquireOrderLeases(ctx context.Context, leaseKey string, domains []string) (string, func(), error) {
	owner, releaseKey, err := m.acquireIssuanceLease(ctx, leaseKey)
	if err != nil {
		return "", nil, err
	}
	releases := []func(){releaseKey}
	releaseAll := func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
	names := make([]string, 0, len(domains))
	for _, domain := range domains {
		names = append(names, strings.TrimPrefix(domain, "*."))
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		_, release, nameErr := m.acquireIssuanceLease(ctx, "domain:"+name)
		if nameErr != nil {
			releaseAll()
			return "", nil, nameErr
		}
		releases = append(releases, release)
	}
	return owner, releaseAll, nil
}

var _ certOrderStore = (*store.Store)(nil)

// certOrderStore keeps the retry times of failed orders.
type certOrderStore interface {
	CertificateOrderRetries(ctx context.Context, keys []string) (map[string]store.CertificateOrderRetry, error)
	SaveCertificateOrderRetry(ctx context.Context, key string, failures int, delay time.Duration) error
	ClearCertificateOrderRetry(ctx context.Context, key string) error
}
