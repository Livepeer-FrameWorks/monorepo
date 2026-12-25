package worker

import (
	"context"
	"errors"
	"strings"
	"time"

	"frameworks/api_dns/internal/logic"
	"frameworks/api_dns/internal/store"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// RenewalWorker handles background certificate renewal
type RenewalWorker struct {
	store       renewalStore
	certManager certIssuer
	qm          tlsScopeClient
	logger      logging.Logger
	interval    time.Duration
	sleep       sleepFunc
	acmeEmail   string
	rootDomain  string
}

// renewalStore lists TLS bundles, never certificate rows: a certificate row
// is the cache behind IssueCertificate, which reissues it on the next request
// once it is within 30 days of expiry, and nothing else reads it.
type renewalStore interface {
	ListExpiringTLSBundles(ctx context.Context, threshold time.Duration) ([]store.TLSBundle, error)
	GetTenantAlias(ctx context.Context, tenantID string) (*store.TenantAlias, error)
	RecordTenantCustomDomainRenewalFailure(ctx context.Context, tenantID, errMsg string) (int64, error)
	DeleteExpiredCertificateIssuanceLeases(ctx context.Context) (int64, error)
	DeleteExpiredSupersededCertificates(ctx context.Context) (int64, error)
}

type certIssuer interface {
	EnsureTLSBundle(ctx context.Context, bundleID string, domains []string, email string) (*store.TLSBundle, error)
	EnsureTenantWildcardCertificate(ctx context.Context, tenantID, subdomain, tenantZone, rootDomain, email string) (*store.TLSBundle, error)
}

type sleepFunc func(ctx context.Context, duration time.Duration) error

func defaultSleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NewRenewalWorker creates a new renewal worker
func NewRenewalWorker(s renewalStore, cm certIssuer, qm tlsScopeClient, l logging.Logger, rootDomain, acmeEmail string) *RenewalWorker {
	return &RenewalWorker{
		store:       s,
		certManager: cm,
		qm:          qm,
		logger:      l,
		interval:    24 * time.Hour, // Check daily
		sleep:       defaultSleep,
		acmeEmail:   strings.TrimSpace(acmeEmail),
		rootDomain:  strings.Trim(strings.ToLower(strings.TrimSpace(rootDomain)), "."),
	}
}

// Start starts the renewal loop
func (w *RenewalWorker) Start(ctx context.Context) {
	w.logger.Info("Starting certificate renewal worker")
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	// Run immediately on start
	w.renewCertificates(ctx)

	for {
		select {
		case <-ctx.Done():
			w.logger.Info("Stopping renewal worker")
			return
		case <-ticker.C:
			w.renewCertificates(ctx)
		}
	}
}

func (w *RenewalWorker) renewCertificates(ctx context.Context) {
	if _, err := w.store.DeleteExpiredCertificateIssuanceLeases(ctx); err != nil {
		w.logger.WithError(err).Warn("Failed to clean expired certificate issuance leases")
	}
	if _, err := w.store.DeleteExpiredSupersededCertificates(ctx); err != nil {
		w.logger.WithError(err).Warn("Failed to clean expired superseded certificates")
	}
	// Renew bundles expiring in the next 30 days
	threshold := 30 * 24 * time.Hour
	bundles, err := w.store.ListExpiringTLSBundles(ctx, threshold)
	if err != nil {
		w.logger.WithError(err).Error("Failed to list expiring tls bundles")
		return
	}

	if len(bundles) == 0 {
		w.logger.Debug("No tls bundles need renewal")
		return
	}

	w.logger.WithField("count", len(bundles)).Info("Found tls bundles expiring soon")
	now := time.Now()
	var declared declaredTLSBundles
	var scopeErr error
	scopeRead := false
	for _, bundle := range bundles {
		log := w.logger.WithField("bundle_id", bundle.BundleID).WithField("domains", bundle.Domains)
		var tenantAlias *store.TenantAlias
		if tenantID, tenantBundle := strings.CutPrefix(bundle.BundleID, "tenant:"); tenantBundle {
			alias, aliasErr := w.store.GetTenantAlias(ctx, tenantID)
			if aliasErr != nil {
				if !errors.Is(aliasErr, store.ErrNotFound) {
					log.WithError(aliasErr).Warn("Skipping TLS bundle renewal because tenant authority could not be read")
				} else {
					log.Warn("Skipping TLS bundle renewal without tenant alias authority")
				}
				continue
			}
			if alias.Status != "cert_issued" {
				log.WithField("alias_status", alias.Status).Warn("Skipping TLS bundle renewal without issued tenant alias authority")
				continue
			}
			tenantAlias = alias
		} else {
			if !scopeRead {
				declared, scopeErr = readDeclaredTLSBundles(ctx, w.qm)
				scopeRead = true
				if scopeErr != nil {
					w.logger.WithError(scopeErr).Warn(unreadableScopeMessage)
				}
			}
			if scopeErr != nil {
				continue
			}
			if !declared.declares(bundle.BundleID) {
				log = log.WithField("expires_at", bundle.ExpiresAt.UTC().Format(time.RFC3339))
				if bundle.ExpiresAt.After(now) {
					log.Info(undeclaredBundleMessage)
				} else {
					log.Debug(expiredUndeclaredBundleMessage)
				}
				continue
			}
		}
		email := w.acmeEmail

		var lastErr error
		for attempt := 1; attempt <= 3; attempt++ {
			var err error
			if tenantAlias != nil {
				_, err = w.certManager.EnsureTenantWildcardCertificate(
					ctx, tenantAlias.TenantID, tenantAlias.Subdomain, pkgdns.TenantAliasZoneLabel, w.rootDomain, email,
				)
			} else {
				_, err = w.certManager.EnsureTLSBundle(ctx, bundle.BundleID, bundle.Domains, email)
			}
			if err == nil {
				lastErr = nil
				break
			}
			lastErr = err
			if !isRetryableACMEError(err) {
				break
			}

			backoff := time.Duration(30<<uint(attempt-1)) * time.Second
			if err := w.sleep(ctx, backoff); err != nil {
				log.WithError(err).Warn("TLS bundle renewal interrupted")
				return
			}
		}
		if lastErr != nil {
			if errors.Is(lastErr, store.ErrIssuanceInProgress) {
				log.Info("Skipped TLS bundle renewal because another Navigator owns the issuance lease")
				continue
			}
			if errors.Is(lastErr, store.ErrAuthorityLost) {
				log.Info("Skipped TLS bundle renewal because tenant authority changed")
				continue
			}
			log.WithError(lastErr).Error("Failed to renew tls bundle")
			if tenantAlias != nil {
				// The previous bundle is still valid and keeps serving every
				// custom SAN, so the failure is surfaced without demoting any
				// domain or removing it from the next bundle order.
				if _, recordErr := w.store.RecordTenantCustomDomainRenewalFailure(ctx, tenantAlias.TenantID, logic.CertificateOrderFailureText(lastErr)); recordErr != nil {
					log.WithError(recordErr).Warn("Failed to record tenant bundle renewal failure on custom domains")
				}
			}
			continue
		}
		log.Info("TLS bundle renewed successfully")
	}
}

func isRetryableACMEError(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())
	retrySignals := []string{
		"timeout",
		"temporar",
		"rate limit",
		"429",
		"connection reset",
		"connection refused",
		"service unavailable",
		"server error",
	}
	for _, signal := range retrySignals {
		if strings.Contains(msg, signal) {
			return true
		}
	}
	return false
}

// Log messages of the renewal decisions for platform bundles that are no
// longer declared.
const (
	undeclaredBundleMessage        = "Not renewing TLS bundle that no active cluster or Quartermaster bundle declares; it is served until it expires"
	expiredUndeclaredBundleMessage = "Expired TLS bundle is no longer declared"
	unreadableScopeMessage         = "Skipping platform TLS bundle renewal because the declared bundles could not be read from Quartermaster"
)
