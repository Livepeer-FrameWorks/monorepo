package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"frameworks/api_dns/internal/bunnyrecords"
	"frameworks/api_dns/internal/provider/bunny"
	"frameworks/api_dns/internal/store"

	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// EdgeAddressResolver maps a Foghorn-reported node_id to one or more
// public IPv4/IPv6 addresses. The worker uses this to populate Bunny
// smart records for the tenant's geo-DNS pool. Caller wires this from
// Quartermaster, where node-to-address lookup lives.
type EdgeAddressResolver interface {
	ResolveEdgeAddresses(ctx context.Context, nodeID string) (ipv4 []string, ipv6 []string, err error)
}

type ServiceAddress struct {
	NodeID    string
	IP        string
	Latitude  *float64
	Longitude *float64
	// Unhealthy marks a registered, active node without a fresh healthy
	// report. It joins no record set; while no member of a set is healthy it
	// only keeps the record it already has.
	Unhealthy bool
}

type tenantAliasAddr struct {
	ip        string
	nodeID    string
	geography bunnyrecords.GeoCoordinates
}

// TenantServiceAddressResolver lists every registered, active node of a
// service, healthy or not. A node missing from the list was removed or taken
// out of service, and its records go. An implementation that cannot name the
// unhealthy nodes returns an error instead of an incomplete list.
type TenantServiceAddressResolver interface {
	ResolveServiceAddressesForClusters(ctx context.Context, serviceType string, clusterIDs []string, staleThresholdSeconds int) ([]ServiceAddress, error)
}

// ClusterControlCellHealth answers whether the cluster's owning Foghorn
// control cell is currently healthy enough to be in tenant alias DNS.
// Implemented by the Quartermaster-backed eligibility resolver.
type ClusterControlCellHealth interface {
	ClusterControlCellHealthy(ctx context.Context, clusterID string) (bool, error)
}

type tenantAliasDNSProvider interface {
	FindZone(ctx context.Context, domain string) (*bunny.Zone, bool, error)
	ListRecords(ctx context.Context, zoneID int64) ([]bunny.Record, error)
	ReconcileRecordSet(ctx context.Context, zoneID int64, name string, recordType int, desired []bunny.Record) error
}

// legacyContinuityMaxAge bounds how long a versionless (pre-upgrade) in_dns
// row may ride as a grandfathered DNS member without a revision-bearing ACK.
// Past it the edge is demoted like any stale row: an edge whose Helmsman never
// upgrades must not keep DNS continuity forever.
const legacyContinuityMaxAge = 30 * 24 * time.Hour

var (
	// dnsWriteBackCASMisses makes a pathological write-back loop visible: a
	// lost CAS is normal once, a sustained rate means something keeps moving
	// rows under the publisher.
	dnsWriteBackCASMisses = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navigator_dns_write_back_cas_misses_total",
		Help: "DNS worker in_dns write-backs skipped because an ACK advanced the row mid-publish",
	})
	// legacyContinuityRides increments once per continuity member per publish
	// pass; a sustained non-zero rate after a rollout completes means edges
	// never re-ACKed with a bundle revision.
	legacyContinuityRides = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navigator_dns_legacy_continuity_rides_total",
		Help: "Publish-pass occurrences of versionless in_dns rows retained as rolling-upgrade continuity members",
	})
	// legacyContinuityExpired counts continuity members demoted by the age
	// bound.
	legacyContinuityExpired = promauto.NewCounter(prometheus.CounterOpts{
		Name: "navigator_dns_legacy_continuity_expired_total",
		Help: "Versionless in_dns rows demoted because they exceeded the rolling-upgrade continuity age bound",
	})
)

// AliasApplyStateWorker reconciles Bunny smart record sets in cdn.{root}
// from Navigator's durable per-edge ACK state.
type AliasApplyStateWorker struct {
	store                  tenantAliasStore
	bunny                  tenantAliasDNSProvider
	edges                  EdgeAddressResolver
	logger                 logging.Logger
	interval               time.Duration
	rootDomain             string
	tenantZoneLabel        string
	healthStaleSeconds     int
	dnsRecordsDisabled     bool
	hostedCertificateReady func(context.Context, store.TenantAlias, ServiceAddress) error
	wakeMu                 sync.Mutex
	wakes                  chan string
	pending                map[string]struct{}
}

// tenantAliasStore is the subset of store.Store this worker uses.
type tenantAliasStore interface {
	ListPendingTenantAliases(ctx context.Context) ([]store.TenantAlias, error)
	ListTenantAliasesByStatus(ctx context.Context, statuses []string) ([]store.TenantAlias, error)
	GetTenantAlias(ctx context.Context, tenantID string) (*store.TenantAlias, error)
	MarkTenantEdgeInDNS(ctx context.Context, st *store.TenantEdgeApplyState) (bool, error)
	MarkTenantEdgeNotInDNS(ctx context.Context, st *store.TenantEdgeApplyState) (bool, error)
	ListTenantEdgeApplyState(ctx context.Context, tenantID, stateFilter string) ([]store.TenantEdgeApplyState, error)
	TenantAliasHasDNS(ctx context.Context, tenantID string) (bool, error)
	DeleteTenantAlias(ctx context.Context, tenantID string) (bool, error)
	ListTenantAliasRetirements(ctx context.Context) ([]store.TenantAliasRetirement, error)
	DeleteTenantAliasRetirement(ctx context.Context, tenantID, subdomain string) error
	RecordTenantAliasRetirementFailure(ctx context.Context, tenantID, subdomain, errMsg string) error
}

func NewAliasApplyStateWorker(s tenantAliasStore, bunnyClient *bunny.Client, edges EdgeAddressResolver, logger logging.Logger, interval time.Duration, rootDomain, tenantZoneLabel string, healthStaleSeconds int) *AliasApplyStateWorker {
	if healthStaleSeconds <= 0 {
		healthStaleSeconds = 300
	}
	w := &AliasApplyStateWorker{
		store:              s,
		wakes:              make(chan string, 256),
		pending:            make(map[string]struct{}),
		edges:              edges,
		logger:             logger,
		interval:           interval,
		rootDomain:         rootDomain,
		tenantZoneLabel:    tenantZoneLabel,
		healthStaleSeconds: healthStaleSeconds,
	}
	// A nil *bunny.Client stored in the interface would pass the provider nil
	// checks and dereference on the first call.
	if bunnyClient != nil {
		w.bunny = bunnyClient
	}
	return w
}

// SetDNSRecordsEnabled controls whether the worker calls the DNS provider.
// Disabled, it still runs: teardowns and label retirements complete against
// local state only, and publishing is skipped, because Navigator owns no
// provider records to add or remove.
func (w *AliasApplyStateWorker) SetDNSRecordsEnabled(enabled bool) {
	w.dnsRecordsDisabled = !enabled
}

// WakeTenant hints that durable alias state changed. A lost or coalesced hint
// is repaired by the periodic scan; the caller never waits for the DNS provider.
func (w *AliasApplyStateWorker) WakeTenant(tenantID string) {
	w.enqueueTenant(context.Background(), tenantID, false)
}

func (w *AliasApplyStateWorker) enqueueTenant(ctx context.Context, tenantID string, wait bool) bool {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return true
	}
	w.wakeMu.Lock()
	if w.wakes == nil {
		w.wakes = make(chan string, 256)
		w.pending = make(map[string]struct{})
	}
	if _, exists := w.pending[tenantID]; exists {
		w.wakeMu.Unlock()
		return true
	}
	w.pending[tenantID] = struct{}{}
	queue := w.wakes
	if !wait {
		select {
		case queue <- tenantID:
			w.wakeMu.Unlock()
			return true
		default:
			delete(w.pending, tenantID)
			w.wakeMu.Unlock()
			return false
		}
	}
	w.wakeMu.Unlock()
	// The durable scan must visit the full inventory. Only RPC hints may drop
	// on overflow; holding the mutex while waiting would block worker completion.
	select {
	case queue <- tenantID:
		return true
	case <-ctx.Done():
		w.wakeMu.Lock()
		delete(w.pending, tenantID)
		w.wakeMu.Unlock()
		return false
	}
}

// Start reconciles accepted durable state with bounded per-tenant concurrency.
func (w *AliasApplyStateWorker) Start(ctx context.Context) {
	w.wakeMu.Lock()
	if w.wakes == nil {
		w.wakes = make(chan string, 256)
		w.pending = make(map[string]struct{})
	}
	queue := w.wakes
	w.wakeMu.Unlock()
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case tenantID := <-queue:
					jobCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
					alias, err := w.store.GetTenantAlias(jobCtx, tenantID)
					if err == nil {
						w.reconcileTenantAlias(jobCtx, *alias)
					} else if ctx.Err() == nil && !errors.Is(err, store.ErrNotFound) {
						w.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to load pending tenant alias")
					}
					cancel()
					w.wakeMu.Lock()
					delete(w.pending, tenantID)
					w.wakeMu.Unlock()
				}
			}
		}()
	}
	defer workers.Wait()
	interval := w.interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	w.runOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.runOnce(ctx)
		}
	}
}

func (w *AliasApplyStateWorker) runOnce(ctx context.Context) {
	scanCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	aliases, err := w.listAllAliasesForReconcile(scanCtx)
	if err != nil {
		w.logger.WithError(err).Warn("Failed to list tenant aliases for apply state worker")
		return
	}
	w.processRetirements(scanCtx)
	for _, alias := range aliases {
		if !w.enqueueTenant(ctx, alias.TenantID, true) {
			return
		}
	}
}

// listAllAliasesForReconcile returns aliases the DNS worker needs to act
// on: cert_issued (DNS publishing path) and tearing_down
// (cleanup path). cert_issuing/cert_failed are owned by the
// ProcessPendingTenantAliases worker and not handled here.
func (w *AliasApplyStateWorker) listAllAliasesForReconcile(ctx context.Context) ([]store.TenantAlias, error) {
	return w.store.ListTenantAliasesByStatus(ctx, []string{"cert_issued", "tearing_down"})
}

func (w *AliasApplyStateWorker) reconcileTenantAlias(ctx context.Context, alias store.TenantAlias) {
	log := w.logger.WithField("tenant_id", alias.TenantID).WithField("status", alias.Status)

	if alias.Status == "tearing_down" {
		w.teardown(ctx, alias)
		return
	}
	if alias.Status != "cert_issued" {
		return
	}
	if err := w.PublishTenantAlias(ctx, alias.TenantID); err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		log.WithError(err).Warn("Failed to publish tenant smart record set")
	}
}

// PublishTenantAlias reconciles one tenant's Bunny smart record sets from
// currently applied/in_dns edge rows. Wakes and periodic repair both run it
// from the worker lifecycle, independently of the ACK request context.
func (w *AliasApplyStateWorker) PublishTenantAlias(ctx context.Context, tenantID string) error {
	if w.dnsRecordsDisabled {
		return nil
	}
	alias, err := w.store.GetTenantAlias(ctx, tenantID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if alias.Status != "cert_issued" {
		return nil
	}
	rows, err := w.store.ListTenantEdgeApplyState(ctx, tenantID, "")
	if err != nil {
		return err
	}
	eligible := make([]store.TenantEdgeApplyState, 0, len(rows))
	stale := make([]store.TenantEdgeApplyState, 0)
	var cellHealth ClusterControlCellHealth
	if checker, ok := w.edges.(ClusterControlCellHealth); ok {
		cellHealth = checker
	}
	for _, row := range rows {
		if row.State != "applied" && row.State != "in_dns" {
			continue
		}
		// Expand migrations cannot reconstruct the certificate revision that an
		// already-published edge loaded. Keep those versionless in_dns rows as
		// continuity members during a rolling upgrade, but never admit a merely
		// applied versionless row. A non-empty mismatch is positive evidence that
		// the edge serves stale material and must be removed.
		legacyContinuity := row.BundleVersion == "" && row.State == "in_dns" && row.CurrentBundlePresent
		if legacyContinuity && time.Since(row.UpdatedAt) > legacyContinuityMaxAge {
			legacyContinuityExpired.Inc()
			w.logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"node_id":   row.NodeID,
			}).Warn("Demoting versionless DNS continuity member past the rolling-upgrade age bound")
			legacyContinuity = false
		}
		if legacyContinuity {
			legacyContinuityRides.Inc()
		}
		if !legacyContinuity && (row.BundleVersion == "" || row.CurrentBundleVersion == "" || row.BundleVersion != row.CurrentBundleVersion) {
			stale = append(stale, row)
			continue
		}
		if cellHealth != nil {
			healthy, healthErr := cellHealth.ClusterControlCellHealthy(ctx, row.ClusterID)
			if healthErr != nil {
				w.logger.WithError(healthErr).WithFields(logging.Fields{
					"tenant_id":  tenantID,
					"cluster_id": row.ClusterID,
				}).Warn("Control-cell health check failed; preserving current tenant DNS")
				return healthErr
			}
			if !healthy {
				stale = append(stale, row)
				continue
			}
		}
		eligible = append(eligible, row)
	}
	return w.publishTenantSmartRecords(ctx, *alias, eligible, stale)
}

func (w *AliasApplyStateWorker) teardown(ctx context.Context, alias store.TenantAlias) {
	log := w.logger.WithField("tenant_id", alias.TenantID)
	// The row may have been reactivated since listAllAliasesForReconcile took
	// its snapshot. Re-read immediately before the external mutation; the final
	// database delete remains independently fenced as well.
	current, err := w.store.GetTenantAlias(ctx, alias.TenantID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.WithError(err).Warn("Failed to recheck tenant alias teardown authority")
		}
		return
	}
	if current.Status != "tearing_down" || current.Subdomain != alias.Subdomain {
		log.Info("Skipped tenant alias DNS teardown because alias authority changed")
		return
	}
	// Clear the label's records first; local state is deleted only after
	// Bunny accepts the DNS removal.
	if w.dnsRecordsDisabled {
		log.WithField("subdomain", alias.Subdomain).Info("Public DNS records are disabled; removing tenant alias without clearing provider records")
	} else if clearErr := w.clearTenantAliasRecords(ctx, alias.Subdomain); clearErr != nil {
		log.WithError(clearErr).Warn("Failed to clear tenant alias records during teardown")
		return
	}
	// The alias delete atomically removes alias credentials and cascades its
	// per-edge apply rows. Custom-domain credentials with an active independent
	// intent remain intact.
	deleted, err := w.store.DeleteTenantAlias(ctx, alias.TenantID)
	switch {
	case err != nil && !errors.Is(err, store.ErrNotFound):
		log.WithError(err).Warn("Failed to delete tenant alias during teardown")
	case !deleted:
		log.Info("Skipped tenant alias teardown because alias authority changed")
	default:
		log.WithField("subdomain", alias.Subdomain).Info("Completed tenant alias teardown")
	}
}

// clearTenantAliasRecords removes the apex + per-service Bunny records for
// one alias label. Shared by teardown (the active label) and the retirement
// pass (a retired label after a rename). No-op when no Bunny client or the
// tenant zone is absent.
func (w *AliasApplyStateWorker) clearTenantAliasRecords(ctx context.Context, subdomain string) error {
	if w.bunny == nil {
		return nil
	}
	zoneFQDN := w.tenantZoneLabel + "." + w.rootDomain
	zone, found, err := w.bunny.FindZone(ctx, zoneFQDN)
	if err != nil {
		return fmt.Errorf("find tenant alias zone: %w", err)
	}
	if !found {
		return nil
	}
	names := make([]string, 0, 1+len(pkgdns.TenantAliasableServiceTypes()))
	for _, serviceType := range pkgdns.TenantAliasableServiceTypes() {
		label, ok := pkgdns.PublicSubdomain(serviceType)
		if !ok || label == "" {
			continue
		}
		names = append(names, label+"."+subdomain)
	}
	names = append(names, retiredTenantAliasRecordNames(subdomain)...)
	names = append(names, subdomain) // apex last
	for _, name := range names {
		if reconcileErr := w.bunny.ReconcileRecordSet(ctx, zone.ID, name, bunny.RecordTypeA, nil); reconcileErr != nil {
			return fmt.Errorf("clear record set %s: %w", name, reconcileErr)
		}
	}
	return nil
}

// processRetirements clears Bunny records for retired alias labels — the old
// label after a subdomain rename. tenant_aliases overwrites subdomain in
// place, so each retirement row is Navigator's only memory of an old label.
func (w *AliasApplyStateWorker) processRetirements(ctx context.Context) {
	retirements, err := w.store.ListTenantAliasRetirements(ctx)
	if err != nil {
		w.logger.WithError(err).Warn("Failed to list tenant alias retirements")
		return
	}
	for _, r := range retirements {
		w.processRetirement(ctx, r)
	}
}

func (w *AliasApplyStateWorker) processRetirement(ctx context.Context, r store.TenantAliasRetirement) {
	log := w.logger.WithFields(logging.Fields{"tenant_id": r.TenantID, "subdomain": r.Subdomain})

	active, err := w.store.GetTenantAlias(ctx, r.TenantID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		log.WithError(err).Warn("Failed to look up active alias for retirement")
		return
	}

	// When the retired label equals the tenant's current active alias, the
	// label is live again — never clear its records.
	if active != nil && active.Subdomain == r.Subdomain {
		if active.UpdatedAt.After(r.RequestedAt) {
			// Re-pointed back AFTER the retirement was requested (a -> b -> a):
			// the retirement is stale. Drop it without touching live records.
			if delErr := w.store.DeleteTenantAliasRetirement(ctx, r.TenantID, r.Subdomain); delErr != nil {
				log.WithError(delErr).Warn("Failed to delete stale tenant alias retirement")
			}
			return
		}
		// active == retired label but not superseded: a retire was requested
		// for an already-active label, which the QM transition helper never
		// does (it only retires old != new). Surface it and keep pending.
		log.WithFields(logging.Fields{
			"requested_at": r.RequestedAt,
			"updated_at":   active.UpdatedAt,
		}).Error("Tenant alias retirement targets the active label but was not superseded; leaving pending (upstream logic bug)")
		return
	}

	if w.dnsRecordsDisabled {
		// No label is served from provider records Navigator published, so the
		// replacement has no DNS readiness to wait for.
		if delErr := w.store.DeleteTenantAliasRetirement(ctx, r.TenantID, r.Subdomain); delErr != nil {
			log.WithError(delErr).Warn("Failed to delete tenant alias retirement")
			return
		}
		log.Info("Public DNS records are disabled; retired tenant alias label without clearing provider records")
		return
	}

	// A rename is cut over only after the replacement alias is issued and an
	// edge has ACKed the exact replacement bundle revision into DNS. Until then
	// the retired label and last-good certificate are the tenant's live path.
	if active != nil {
		if active.Status != "cert_issued" {
			return
		}
		ready, readyErr := w.store.TenantAliasHasDNS(ctx, r.TenantID)
		if readyErr != nil {
			log.WithError(readyErr).Warn("Failed to verify replacement alias DNS readiness")
			return
		}
		if !ready {
			return
		}
	}

	if clearErr := w.clearTenantAliasRecords(ctx, r.Subdomain); clearErr != nil {
		log.WithError(clearErr).Warn("Failed to clear retired tenant alias records")
		if recErr := w.store.RecordTenantAliasRetirementFailure(ctx, r.TenantID, r.Subdomain, clearErr.Error()); recErr != nil {
			log.WithError(recErr).Warn("Failed to record tenant alias retirement failure")
		}
		return
	}
	if delErr := w.store.DeleteTenantAliasRetirement(ctx, r.TenantID, r.Subdomain); delErr != nil {
		log.WithError(delErr).Warn("Failed to delete completed tenant alias retirement")
	}
}

// publishTenantSmartRecords publishes one Bunny record set per customer-facing
// tenant alias. Each paying tenant gets:
//
//   - {subdomain}.{tenantZone}                      (apex)
//   - {service-label}.{subdomain}.{tenantZone}      one per service
//
// where {service-label} iterates pkgdns.TenantAliasableServiceTypes()
// (foghorn, edge, edge-ingest, edge-egress, edge-storage, edge-processing).
func (w *AliasApplyStateWorker) publishTenantSmartRecords(ctx context.Context, alias store.TenantAlias, applied, stale []store.TenantEdgeApplyState) error {
	if w.bunny == nil || w.edges == nil {
		return nil
	}
	if w.tenantZoneLabel == "" || w.rootDomain == "" {
		return fmt.Errorf("tenant zone label and root domain are required for DNS publishing")
	}
	zoneFQDN := w.tenantZoneLabel + "." + w.rootDomain
	zone, found, err := w.bunny.FindZone(ctx, zoneFQDN)
	if err != nil {
		return fmt.Errorf("find zone %s: %w", zoneFQDN, err)
	}
	if !found {
		return fmt.Errorf("tenant zone %s not delegated to Bunny yet; see DNSManager.EnsureBunnyZone", zoneFQDN)
	}

	appliedNodeIDs := make(map[string]struct{}, len(applied))
	clusterIDs := make([]string, 0, len(applied))
	seenClusters := map[string]struct{}{}
	for _, edge := range applied {
		appliedNodeIDs[edge.NodeID] = struct{}{}
		if edge.ClusterID == "" {
			continue
		}
		if _, seen := seenClusters[edge.ClusterID]; seen {
			continue
		}
		seenClusters[edge.ClusterID] = struct{}{}
		clusterIDs = append(clusterIDs, edge.ClusterID)
	}

	var publishedRecords []bunny.Record
	publishedRead := false
	// publishedMembers returns the addresses recordName serves now.
	publishedMembers := func(recordName string) (map[string]bool, error) {
		if !publishedRead {
			records, readErr := w.bunny.ListRecords(ctx, zone.ID)
			if readErr != nil {
				return nil, fmt.Errorf("read published tenant alias members: %w", readErr)
			}
			publishedRecords, publishedRead = records, true
		}
		members := map[string]bool{}
		for _, record := range publishedRecords {
			if record.Type == bunny.RecordTypeA && record.Name == recordName {
				members[record.Value] = true
			}
		}
		return members, nil
	}

	resolveByService := func(serviceType, recordName string) ([]tenantAliasAddr, error) {
		if resolver, ok := w.edges.(TenantServiceAddressResolver); ok {
			registered, err := resolver.ResolveServiceAddressesForClusters(ctx, serviceType, clusterIDs, w.healthStaleSeconds)
			if err != nil {
				return nil, err
			}
			serviceAddrs := make([]ServiceAddress, 0, len(registered))
			var unhealthy []ServiceAddress
			for _, a := range registered {
				if a.Unhealthy {
					unhealthy = append(unhealthy, a)
				} else {
					serviceAddrs = append(serviceAddrs, a)
				}
			}
			ready := w.hostedCertificateReady
			published := map[string]bool{}
			if serviceType == "foghorn" && len(serviceAddrs) > 0 {
				if published, err = publishedMembers(recordName); err != nil {
					return nil, err
				}
			}
			if serviceType == "foghorn" && len(serviceAddrs) > 0 && ready == nil {
				ready, err = w.hostedCertificateChecker(ctx, alias)
				if err != nil {
					return nil, err
				}
			}
			out := make([]tenantAliasAddr, 0, len(serviceAddrs))
			seen := map[string]struct{}{}
			// Probe concurrently within a fixed bound so one unreachable host does
			// not consume the tenant's entire reconciliation window serially.
			probeErrors := make([]error, len(serviceAddrs))
			if serviceType == "foghorn" {
				var probes sync.WaitGroup
				limit := make(chan struct{}, 4)
				for i, a := range serviceAddrs {
					if a.IP == "" {
						continue
					}
					if _, duplicate := seen[a.IP]; duplicate {
						continue
					}
					seen[a.IP] = struct{}{}
					probes.Add(1)
					go func(i int, a ServiceAddress) {
						defer probes.Done()
						select {
						case limit <- struct{}{}:
							defer func() { <-limit }()
						case <-ctx.Done():
							probeErrors[i] = ctx.Err()
							return
						}
						probeErrors[i] = ready(ctx, alias, a)
					}(i, a)
				}
				probes.Wait()
				clear(seen)
			}
			for i, a := range serviceAddrs {
				if a.IP == "" {
					continue
				}
				key := a.IP
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				if serviceType == "foghorn" {
					if probeErr := probeErrors[i]; probeErr != nil {
						if published[a.IP] && !hostedCertificateRejected(probeErr) {
							// Renewal lag and failed observations do not revoke a
							// published member. A verified invalid certificate does.
							w.logger.WithError(probeErr).WithField("node_id", a.NodeID).Debug("Retaining published playback member")
						} else {
							w.logger.WithFields(logging.Fields{"tenant_id": alias.TenantID, "node_id": a.NodeID, "error": probeErr}).
								Warn("Withholding hosted playback DNS until the current alias certificate is served")
							continue
						}
					}
				}
				if isTenantEdgeServiceType(serviceType) {
					if _, applied := appliedNodeIDs[a.NodeID]; !applied {
						continue
					}
				}
				out = append(out, tenantAliasAddr{ip: a.IP, nodeID: a.NodeID, geography: bunnyrecords.GeoCoordinates{Latitude: a.Latitude, Longitude: a.Longitude}})
			}
			if len(out) > 0 || len(unhealthy) == 0 {
				return out, nil
			}
			// No member can be confirmed healthy, which is as likely a missed
			// health report as an outage. Emptying the record set would take the
			// tenant's name offline either way, so registered members that are
			// published now stay published.
			if published, err = publishedMembers(recordName); err != nil {
				return nil, err
			}
			for _, a := range unhealthy {
				if !published[a.IP] {
					continue
				}
				if _, isApplied := appliedNodeIDs[a.NodeID]; !isApplied && isTenantEdgeServiceType(serviceType) {
					continue
				}
				if _, dup := seen[a.IP]; dup {
					continue
				}
				seen[a.IP] = struct{}{}
				out = append(out, tenantAliasAddr{ip: a.IP, nodeID: a.NodeID, geography: bunnyrecords.GeoCoordinates{Latitude: a.Latitude, Longitude: a.Longitude}})
			}
			if len(out) > 0 {
				w.logger.WithFields(logging.Fields{"tenant_id": alias.TenantID, "record_name": recordName, "retained": len(out)}).
					Warn("No healthy member for tenant record set; retaining published members")
			}
			return out, nil
		}
		if serviceType != "edge" {
			return nil, nil
		}
		return w.resolveAppliedEdgeAddresses(ctx, applied)
	}

	recordsByName := map[string][]tenantAliasAddr{}
	edgeAddrs, edgeErr := resolveByService("edge", alias.Subdomain)
	if edgeErr != nil {
		return fmt.Errorf("resolve tenant edge addresses: %w", edgeErr)
	}
	recordsByName[alias.Subdomain] = edgeAddrs
	if edgeLabel, ok := pkgdns.PublicSubdomain("edge"); ok && edgeLabel != "" {
		recordsByName[edgeLabel+"."+alias.Subdomain] = edgeAddrs
	}
	for _, serviceType := range pkgdns.TenantAliasableServiceTypes() {
		if serviceType == "edge" {
			continue
		}
		label, ok := pkgdns.PublicSubdomain(serviceType)
		if !ok || label == "" {
			continue
		}
		addrs, resolveErr := resolveByService(serviceType, label+"."+alias.Subdomain)
		if resolveErr != nil {
			return fmt.Errorf("resolve tenant %s addresses: %w", serviceType, resolveErr)
		}
		recordsByName[label+"."+alias.Subdomain] = addrs
	}

	publishedNodes := make(map[string]struct{}, len(applied))
	for _, a := range edgeAddrs {
		publishedNodes[a.nodeID] = struct{}{}
	}

	for name, addrs := range recordsByName {
		desired := make([]bunny.Record, 0, len(addrs))
		for _, a := range addrs {
			desired = append(desired, bunnyrecords.ARecord(bunnyrecords.ARecordInput{
				Name:      name,
				Value:     a.ip,
				TTL:       60,
				FQDN:      bunnyRecordFQDN(name, zoneFQDN),
				Geography: a.geography,
			}))
		}
		if err := w.bunny.ReconcileRecordSet(ctx, zone.ID, name, bunny.RecordTypeA, desired); err != nil {
			w.logger.WithError(err).WithField("record_name", name).Warn("Failed to reconcile tenant smart record set")
			return err
		}
	}

	for _, name := range retiredTenantAliasRecordNames(alias.Subdomain) {
		if err := w.bunny.ReconcileRecordSet(ctx, zone.ID, name, bunny.RecordTypeA, nil); err != nil {
			w.logger.WithError(err).WithField("record_name", name).Warn("Failed to clear non-customer tenant alias record set")
			return err
		}
	}

	// Keep the durable state aligned with edge aggregate DNS. Edges without
	// addresses, or no longer eligible, are downgraded out of in_dns so API
	// readiness reflects DNS reality.
	for _, edge := range applied {
		if _, ok := publishedNodes[edge.NodeID]; !ok {
			if edge.State == "in_dns" {
				w.markEdgeNotInDNS(ctx, edge)
			}
			continue
		}
		if edge.State == "in_dns" {
			continue
		}
		advanced, markErr := w.store.MarkTenantEdgeInDNS(ctx, &edge)
		if markErr != nil {
			w.logger.WithError(markErr).WithField("node_id", edge.NodeID).Debug("Failed to mark edge in_dns")
		} else if !advanced {
			dnsWriteBackCASMisses.Inc()
			w.logger.WithField("node_id", edge.NodeID).Debug("Skipped stale edge in_dns write-back")
		}
	}
	for _, edge := range stale {
		if edge.State == "in_dns" {
			w.markEdgeNotInDNS(ctx, edge)
		}
	}
	return nil
}

func (w *AliasApplyStateWorker) resolveAppliedEdgeAddresses(ctx context.Context, applied []store.TenantEdgeApplyState) ([]tenantAliasAddr, error) {
	var addrs []tenantAliasAddr
	for _, edge := range applied {
		ipv4s, _, addrErr := w.edges.ResolveEdgeAddresses(ctx, edge.NodeID)
		if addrErr != nil {
			// An unread address is not a missing one: publishing without it
			// would remove the edge from DNS.
			return nil, fmt.Errorf("resolve address of edge %s: %w", edge.NodeID, addrErr)
		}
		for _, ip := range ipv4s {
			addrs = append(addrs, tenantAliasAddr{ip: ip, nodeID: edge.NodeID})
		}
	}
	return addrs, nil
}

func isTenantEdgeServiceType(serviceType string) bool {
	return serviceType == "edge" || strings.HasPrefix(serviceType, "edge-")
}

func retiredTenantAliasRecordNames(subdomain string) []string {
	out := []string{}
	for _, serviceType := range []string{"chandler", "livepeer-gateway"} {
		label, ok := pkgdns.PublicSubdomain(serviceType)
		if !ok || label == "" {
			continue
		}
		out = append(out, label+"."+subdomain)
	}
	return out
}

func bunnyRecordFQDN(recordName, zoneDomain string) string {
	if recordName == "" {
		return zoneDomain
	}
	return recordName + "." + zoneDomain
}

func (w *AliasApplyStateWorker) markEdgeNotInDNS(ctx context.Context, edge store.TenantEdgeApplyState) {
	advanced, markErr := w.store.MarkTenantEdgeNotInDNS(ctx, &edge)
	if markErr != nil {
		w.logger.WithError(markErr).WithField("node_id", edge.NodeID).Debug("Failed to mark edge out of DNS")
	} else if !advanced {
		dnsWriteBackCASMisses.Inc()
		w.logger.WithField("node_id", edge.NodeID).Debug("Skipped stale edge out-of-DNS write-back")
	}
}
