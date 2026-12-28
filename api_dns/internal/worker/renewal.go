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

	"github.com/sirupsen/logrus"
)

// RenewalWorker handles background certificate renewal
type RenewalWorker struct {
	store       renewalStore
	certManager certIssuer
	qm          tlsScopeClient
	logger      logging.Logger
	interval    time.Duration
	acmeEmail   string
	rootDomain  string

	platformOrders *orderLane
	tenantOrders   *orderLane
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
	DeleteStaleCertificateOrderRetries(ctx context.Context) (int64, error)
}

type certIssuer interface {
	EnsureTLSBundle(ctx context.Context, bundleID string, domains []string, email string) (*store.TLSBundle, error)
	EnsureTenantWildcardCertificate(ctx context.Context, tenantID, subdomain, tenantZone, rootDomain, email string) (*store.TLSBundle, error)
}

// NewRenewalWorker creates a new renewal worker
func NewRenewalWorker(s renewalStore, cm certIssuer, qm tlsScopeClient, l logging.Logger, rootDomain, acmeEmail string) *RenewalWorker {
	return &RenewalWorker{
		store:       s,
		certManager: cm,
		qm:          qm,
		logger:      l,
		interval:    time.Hour,
		acmeEmail:   strings.TrimSpace(acmeEmail),
		rootDomain:  strings.Trim(strings.ToLower(strings.TrimSpace(rootDomain)), "."),

		platformOrders: newOrderLane(platformOrderLimit),
		tenantOrders:   newOrderLane(tenantOrderLimit),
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
	if _, err := w.store.DeleteStaleCertificateOrderRetries(ctx); err != nil {
		w.logger.WithError(err).Warn("Failed to clean stale certificate order retries")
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
		if tenantAlias != nil {
			w.tenantOrders.submit(bundle.BundleID, func() {
				_, renewErr := w.certManager.EnsureTenantWildcardCertificate(
					ctx, tenantAlias.TenantID, tenantAlias.Subdomain, pkgdns.TenantAliasZoneLabel, w.rootDomain, w.acmeEmail,
				)
				w.finishRenewal(ctx, log, tenantAlias, renewErr)
			})
			continue
		}
		w.platformOrders.submit(bundle.BundleID, func() {
			_, renewErr := w.certManager.EnsureTLSBundle(ctx, bundle.BundleID, bundle.Domains, w.acmeEmail)
			w.finishRenewal(ctx, log, nil, renewErr)
		})
	}
}

// finishRenewal reports one renewal. A failed one is ordered again by a later
// pass once its retry time has come.
func (w *RenewalWorker) finishRenewal(ctx context.Context, log *logrus.Entry, tenantAlias *store.TenantAlias, err error) {
	switch {
	case err == nil:
		log.Info("TLS bundle renewed successfully")
	case errors.Is(err, store.ErrIssuanceInProgress):
		log.Info("Skipped TLS bundle renewal because another order for its domains is running")
	case errors.Is(err, logic.ErrOrderDeferred):
		log.WithError(err).Debug("Skipped TLS bundle renewal until its retry time")
	case errors.Is(err, store.ErrAuthorityLost):
		log.Info("Skipped TLS bundle renewal because tenant authority changed")
	default:
		log.WithError(err).Error("Failed to renew tls bundle")
		if tenantAlias == nil {
			return
		}
		// The previous bundle is still valid and keeps serving every
		// custom SAN, so the failure is surfaced without demoting any
		// domain or removing it from the next bundle order.
		if _, recordErr := w.store.RecordTenantCustomDomainRenewalFailure(ctx, tenantAlias.TenantID, logic.CertificateOrderFailureText(err)); recordErr != nil {
			log.WithError(recordErr).Warn("Failed to record tenant bundle renewal failure on custom domains")
		}
	}
}

// Log messages of the renewal decisions for platform bundles that are no
// longer declared.
const (
	undeclaredBundleMessage        = "Not renewing TLS bundle that no active cluster or Quartermaster bundle declares; it is served until it expires"
	expiredUndeclaredBundleMessage = "Expired TLS bundle is no longer declared"
	unreadableScopeMessage         = "Skipping platform TLS bundle renewal because the declared bundles could not be read from Quartermaster"
)
