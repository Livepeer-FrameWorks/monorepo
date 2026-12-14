package control

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// clusterAccessCache memoizes the tenant entitlement envelope so serve-path authorization (the hot playback
// path) reads neither the local authority store nor Quartermaster on every check. Short TTL so revocations propagate quickly; a definitive
// miss is cached only briefly (NegativeTTL) while still failing closed. A transient lookup failure is not
// cached at all: it says nothing about the tenant, and caching it would deny every placement and DVR start
// for the tenant until it expired. Quartermaster's client circuit breaker bounds the load during an outage.
// A package var so tests can install a fresh cache for isolation.
const (
	clusterAccessCacheTTL     = 30 * time.Second
	clusterAccessLookupBudget = 500 * time.Millisecond
)

var clusterAccessCache = newClusterAccessCache(10000)

func newClusterAccessCache(maxEntries int) *cache.Cache {
	return cache.New(cache.Options{
		TTL:                  clusterAccessCacheTTL,
		StaleWhileRevalidate: 0,
		NegativeTTL:          5 * time.Second,
		MaxEntries:           maxEntries,
		ValueLifetime:        clusterAccessValueLifetime,
		SkipNegative:         func(_ string, err error) bool { return transientEntitlementLookupError(err) },
	}, cache.MetricsHooks{})
}

// clusterAccessValueLifetime caps an envelope from signed authority at the
// instant it stops being true, so an expired grant is never served from cache.
func clusterAccessValueLifetime(_ string, value interface{}) (time.Duration, time.Duration) {
	routing, ok := value.(tenantStorageRouting)
	if !ok || routing.validUntil.IsZero() {
		return clusterAccessCacheTTL, 0
	}
	return max(min(clusterAccessCacheTTL, time.Until(routing.validUntil)), 0), 0
}

// transientEntitlementLookupError reports whether a failed lookup may succeed
// on retry. Only answers about the request itself (unknown tenant, refused
// caller, malformed request) are definitive.
func transientEntitlementLookupError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	switch status.Code(err) {
	case codes.NotFound, codes.InvalidArgument, codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition, codes.OutOfRange, codes.Unimplemented:
		return false
	default:
		return true
	}
}

// entitlementLookupLogInterval bounds the failure log to one line per tenant
// per interval, so an outage that fails every placement stays readable.
const entitlementLookupLogInterval = 30 * time.Second

var entitlementLookupLogged = struct {
	mu   sync.Mutex
	last map[string]time.Time
}{last: make(map[string]time.Time)}

func entitlementLookupLogDue(tenantID string, now time.Time) bool {
	entitlementLookupLogged.mu.Lock()
	defer entitlementLookupLogged.mu.Unlock()
	if last, ok := entitlementLookupLogged.last[tenantID]; ok && now.Sub(last) < entitlementLookupLogInterval {
		return false
	}
	if len(entitlementLookupLogged.last) >= 10000 {
		clear(entitlementLookupLogged.last)
	}
	entitlementLookupLogged.last[tenantID] = now
	return true
}

// logEntitlementLookupFailure makes a failed Quartermaster entitlement read
// visible: the gate fails closed, so without this line a lookup failure looks
// exactly like a tenant that is not entitled to the cluster.
func logEntitlementLookupFailure(tenantID, clusterID string, err error) {
	if !entitlementLookupLogDue(tenantID, time.Now()) {
		return
	}
	controlLogger().WithError(err).WithFields(logging.Fields{
		"tenant_id":  tenantID,
		"cluster_id": clusterID,
		"grpc_code":  status.Code(err).String(),
	}).Warn("Tenant cluster entitlement lookup failed; workload gate fails closed")
}

// localEntitlementOutcome says whether this cell's signed tenant authority
// answered the entitlement question.
type localEntitlementOutcome int

const (
	// localEntitlementAbsent: no authority store, a tenant this cell has never
	// received, or authority not yet marked ready. The connected read answers.
	localEntitlementAbsent localEntitlementOutcome = iota
	// localEntitlementAnswered: ready signed authority decided, including a
	// denial for a hard-expired or inactive tenant.
	localEntitlementAnswered
	// localEntitlementUnreadable: the local read failed. Only an answer this
	// cell already holds may be used; Quartermaster is not asked.
	localEntitlementUnreadable
)

// errLocalAuthorityUnreadable is the load error for a failed local read. It is
// transient, so the cache does not store the denial it causes.
var errLocalAuthorityUnreadable = errors.New("local tenant authority unreadable")

// localTenantEntitlementFn reads the tenant's entitlement from the signed
// tenant authority in this cell's database. Seam for tests.
var localTenantEntitlementFn = readLocalTenantEntitlement

func readLocalTenantEntitlement(ctx context.Context, tenantID string) (tenantStorageRouting, bool, localEntitlementOutcome) {
	store := LocalMediaAuthorityStore()
	if store == nil || tenantID == "" {
		return tenantStorageRouting{}, false, localEntitlementAbsent
	}
	readCtx, cancel := context.WithTimeout(ctx, clusterAccessLookupBudget)
	defer cancel()
	snapshot, err := store.Tenant(readCtx, tenantID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return tenantStorageRouting{}, false, localEntitlementAbsent
	case err != nil:
		if entitlementLookupLogDue("local:"+tenantID, time.Now()) {
			controlLogger().WithError(err).WithField("tenant_id", tenantID).
				Warn("Local tenant authority read failed; cluster entitlement answers only from what this cell already holds")
		}
		return tenantStorageRouting{}, false, localEntitlementUnreadable
	case !snapshot.Ready:
		return tenantStorageRouting{}, false, localEntitlementAbsent
	}
	routing, ok := localTenantEntitlement(snapshot, time.Now())
	return routing, ok, localEntitlementAnswered
}

// localTenantEntitlement derives the entitlement envelope from signed
// authority: the tenant's unexpired cluster grants, with the official cluster
// kept only while its own grant is among them. A hard-expired or inactive
// tenant is entitled to nothing. The envelope is valid until the authority's
// hard expiry or the earliest included grant expiry, whichever comes first.
func localTenantEntitlement(snapshot localauthority.TenantSnapshot, now time.Time) (tenantStorageRouting, bool) {
	authority := snapshot.Authority
	if authority == nil || snapshot.Freshness == localauthority.FreshnessHardExpired ||
		authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
		return tenantStorageRouting{}, false
	}
	official := strings.TrimSpace(authority.GetOfficialClusterId())
	routing := tenantStorageRouting{validUntil: snapshot.ValidUntil}
	for _, grant := range authority.GetEffectiveClusterGrants() {
		clusterID := strings.TrimSpace(grant.GetClusterId())
		if clusterID == "" {
			continue
		}
		if grant.GetExpiresAt() != nil {
			expiresAt := grant.GetExpiresAt().AsTime()
			if !now.Before(expiresAt) {
				continue
			}
			if routing.validUntil.IsZero() || expiresAt.Before(routing.validUntil) {
				routing.validUntil = expiresAt
			}
		}
		if clusterID == official {
			routing.officialCluster = official
		}
		routing.peers = append(routing.peers, &clusterpeerpb.TenantClusterPeer{ClusterId: clusterID})
	}
	return routing, true
}

// A missing or failed entitlement lookup denies access. Every answer comes
// through the per-tenant cache, which collapses concurrent misses into one
// load. The load reads ready signed tenant authority first and asks
// Quartermaster only for a tenant whose authority is absent or not ready. A
// failed local read denies without asking Quartermaster and is not cached, so
// only an envelope the cache already held answers during it. A definitive miss
// is cached briefly; a transient failure is returned as the load error, which
// the cache leaves unstored. clusterID names the cluster the triggering check
// asked about, for the log.
func cachedClusterRoutingContext(ctx context.Context, tenantID, clusterID string) (tenantStorageRouting, bool) {
	// A shared cache load can outlive the caller waiting for its result.
	localLookup, routingLookup := localTenantEntitlementFn, tenantStorageRoutingFn
	v, ok, err := clusterAccessCache.Get(ctx, "access:"+tenantID, func(loadCtx context.Context, _ string) (interface{}, bool, error) {
		switch routing, rok, outcome := localLookup(loadCtx, tenantID); outcome {
		case localEntitlementAnswered:
			return routing, rok, nil
		case localEntitlementUnreadable:
			return nil, false, errLocalAuthorityUnreadable
		}
		lookupCtx, cancel := context.WithTimeout(loadCtx, clusterAccessLookupBudget)
		defer cancel()
		routing, rok, lookupErr := routingLookup(lookupCtx, tenantID)
		if lookupErr != nil {
			logEntitlementLookupFailure(tenantID, clusterID, lookupErr)
			if transientEntitlementLookupError(lookupErr) {
				return nil, false, lookupErr
			}
		}
		if !rok {
			return tenantStorageRouting{}, false, nil
		}
		return routing, true, nil
	})
	if err != nil || !ok {
		return tenantStorageRouting{}, false
	}
	r, rok := v.(tenantStorageRouting)
	return r, rok
}

// ClusterAccessibleForTenant reports whether a physical node's virtual cluster is entitled to run a tenant's
// media workload, per cluster↔tenant entitlement. It reads RAW grants: unlike the cluster-peer
// envelope Commodore returns on a resolve, it applies neither the tenant's plan classes nor cluster health, so
// paths that have a freshly-resolved envelope (playback, ingest endpoint selection) authorize against that
// instead. This is for the paths that have no such envelope — storage placement, freeze, job routing. It is the
// GENERIC access predicate the authority model is built on: the security boundary is the authenticated node→cluster binding plus this
// entitlement, NOT any NodeState.TenantID string. The cluster must be the tenant's official cluster or a member of its active, unexpired
// cluster_cluster_access peer set. Ready signed tenant authority in this cell's database answers from its
// unexpired grants; otherwise Quartermaster's GetClusterRouting → ClusterPeers (already filtered to active
// clusters + unexpired grants) answers. Fail CLOSED: an empty cluster/tenant, an unreadable local authority
// with no envelope already held, or a Quartermaster that cannot be reached, yields false — an unproven
// cluster never runs a tenant's media.
//
// Operation policy (serve / store-durable / process) layers SEPARATELY on top of this predicate; the
// predicate itself carries no operation scope. Node capability/capacity (CapProcessing, CanRunClass, slots)
// remain scheduler input, never authorization.
func ClusterAccessibleForTenant(clusterID, tenantID string) bool {
	return ClusterAccessibleForTenantContext(context.Background(), clusterID, tenantID)
}

// ClusterAccessibleForTenantContext applies the same workload authority gate
// within the caller's deadline. Cancellation cannot grant cluster access.
func ClusterAccessibleForTenantContext(ctx context.Context, clusterID, tenantID string) bool {
	if ctx.Err() != nil {
		return false
	}
	clusterID = strings.TrimSpace(clusterID)
	tenantID = strings.TrimSpace(tenantID)
	// FAIL CLOSED on unresolved authority: an empty tenant is NOT "all tenants".
	if clusterID == "" || tenantID == "" {
		return false
	}
	// Reuse the tenant entitlement envelope (the tenant's official cluster + active, unexpired peer set)
	// — the "storage" naming is incidental; the peer membership IS the generic cluster↔tenant entitlement
	// with no per-operation scope. Ready local authority answers it; the connected read goes through the
	// short-TTL cache so repeated checks don't hit Quartermaster per request.
	routing, ok := cachedClusterRoutingContext(ctx, tenantID, clusterID)
	if !ok {
		return false
	}
	return routing.entitles(clusterID)
}

// entitles reports whether the cluster is the official cluster or one of the
// active peers of this entitlement envelope.
func (r tenantStorageRouting) entitles(clusterID string) bool {
	if clusterID == strings.TrimSpace(r.officialCluster) {
		return true
	}
	for _, peer := range r.peers {
		if strings.TrimSpace(peer.GetClusterId()) == clusterID {
			return true
		}
	}
	return false
}

// sourceEntitlement names the outcome of the workload entitlement gate for a
// node, telling a failed Quartermaster lookup apart from a cluster outside the
// tenant's set.
func sourceEntitlement(nodeID, tenantID string) string {
	ns := state.DefaultManager().GetNodeState(nodeID)
	if ns == nil {
		return "unknown_node"
	}
	clusterID := strings.TrimSpace(ns.ClusterID)
	if clusterID == "" {
		return "no_cluster"
	}
	routing, ok := cachedClusterRoutingContext(context.Background(), strings.TrimSpace(tenantID), clusterID)
	switch {
	case !ok:
		return "lookup_failed cluster=" + clusterID
	case routing.entitles(clusterID):
		return "entitled cluster=" + clusterID
	default:
		return "not_entitled cluster=" + clusterID
	}
}

// ClusterServeAccessibleForTenant applies the operation-scoped platform-shared
// playback policy. It must not be used for ingest, processing, or storage.
func ClusterServeAccessibleForTenant(clusterID, tenantID string) bool {
	clusterID = strings.TrimSpace(clusterID)
	tenantID = strings.TrimSpace(tenantID)
	if clusterID == "" || tenantID == "" {
		return false
	}
	if IsPlatformSharedCluster(clusterID) {
		return true
	}
	return ClusterAccessibleForTenant(clusterID, tenantID)
}

// ClusterServeAccessibleForTenantEnvelope evaluates playback authority from a
// freshly resolved Commodore/Quartermaster envelope. It is the final-trigger
// form: no cache lookup and no synchronous control-plane RPC are permitted.
func ClusterServeAccessibleForTenantEnvelope(clusterID, tenantID, officialCluster string, peers []*clusterpeerpb.TenantClusterPeer) bool {
	return ClusterServeAccessibleForTenantEnvelopeWithPolicy(clusterID, tenantID, officialCluster, peers, true)
}

// ClusterServeAccessibleForTenantEnvelopeWithPolicy evaluates a signed
// playback envelope without silently restoring the connected-mode default for
// platform-shared cells.
func ClusterServeAccessibleForTenantEnvelopeWithPolicy(clusterID, tenantID, officialCluster string, peers []*clusterpeerpb.TenantClusterPeer, allowPlatformShared bool) bool {
	clusterID = strings.TrimSpace(clusterID)
	tenantID = strings.TrimSpace(tenantID)
	if clusterID == "" || tenantID == "" {
		return false
	}
	if IsPlatformSharedCluster(clusterID) {
		return allowPlatformShared
	}
	if officialCluster = strings.TrimSpace(officialCluster); officialCluster != "" && clusterID == officialCluster {
		return true
	}
	for _, peer := range peers {
		if peer != nil && strings.TrimSpace(peer.GetClusterId()) == clusterID {
			return true
		}
	}
	return false
}

// NewClusterServeScope converts the control-plane playback envelope into the
// value-only form consumed by the balancer.
func NewClusterServeScope(tenantID, officialCluster string, peers []*clusterpeerpb.TenantClusterPeer, allowPlatformShared ...bool) ctxkeys.ClusterServeScope {
	allowShared := true // Connected envelopes historically authorize platform-shared cells.
	if len(allowPlatformShared) > 0 {
		allowShared = allowPlatformShared[0]
	}
	scope := ctxkeys.ClusterServeScope{
		TenantID:                    strings.TrimSpace(tenantID),
		OfficialClusterID:           strings.TrimSpace(officialCluster),
		AllowPlatformSharedPlayback: allowShared,
		PeerClusterIDs:              make([]string, 0, len(peers)),
	}
	for _, peer := range peers {
		if peer != nil {
			if id := strings.TrimSpace(peer.GetClusterId()); id != "" {
				scope.PeerClusterIDs = append(scope.PeerClusterIDs, id)
			}
		}
	}
	return scope
}

// ClusterServeAccessibleForScope evaluates playback authority without I/O.
func ClusterServeAccessibleForScope(clusterID string, scope ctxkeys.ClusterServeScope) bool {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" || strings.TrimSpace(scope.TenantID) == "" {
		return false
	}
	if (IsPlatformSharedCluster(clusterID) && scope.AllowPlatformSharedPlayback) || clusterID == strings.TrimSpace(scope.OfficialClusterID) {
		return true
	}
	for _, peerID := range scope.PeerClusterIDs {
		if clusterID == strings.TrimSpace(peerID) {
			return true
		}
	}
	return false
}
