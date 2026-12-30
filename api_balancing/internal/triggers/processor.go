package triggers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/artifactoutbox"
	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/domainevents"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/geo"
	"frameworks/api_balancing/internal/identity"
	"frameworks/api_balancing/internal/ingesterrors"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/pushstatusoutbox"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklistcache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/cache"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	meteringpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/metering_contract"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/resourcelimits"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// streamContext holds cached tenant and user information for a stream
type streamContext struct {
	TenantID              string
	UserID                string
	StreamID              string
	ArtifactHash          string // content identity of a clip, DVR or VOD; empty for live streams
	Source                string
	UpdatedAt             time.Time
	LastError             string
	BillingModel          string                             // "postpaid" or "prepaid" - affects cache TTL
	IsSuspended           bool                               // true if tenant is suspended (balance < -$10)
	IsBalanceNegative     bool                               // true if prepaid balance <= 0 (should return 402)
	AccountUnverified     bool                               // true while the owner's account is unverified: owner preview only
	OfficialClusterID     string                             // billing-tier cluster for coverage routing
	OriginClusterID       string                             // cluster where stream was originally ingested (for federation attribution)
	ClusterPeers          []*clusterpeerpb.TenantClusterPeer // tenant's full cluster context for demand-driven peering
	AuthorityClusterPeers []*clusterpeerpb.TenantClusterPeer // stable tenant grants used for local-authority comparison
	ProcessesJSON         string                             // MistServer process config for STREAM_PROCESS trigger
	RequiresAuth          bool                               // true when this playback object has a protected playback policy
	RequiresAuthKnown     bool                               // false means the local marker could not be resolved
	DVRPolicy             *sharedpb.DVRPolicy                // tier DVR policy bundle (live window, segment, max entries)
	// Broadcaster billing-allowance state, cached at PUSH_REWRITE so USER_NEW
	// can apply the viewer-side load gate without a fresh Commodore round-trip.
	// IsFreeTier is the tier-identity flag from Purser (tier_name == 'free'),
	// not derived from per-meter unit_price. AllowanceExhausted is true when
	// any free-tier metered allowance is past its included_quantity.
	IsFreeTier         bool
	AllowanceExhausted bool
	// Per-tenant runtime caps from Quartermaster, cached so USER_NEW can
	// enforce max_viewers without re-fetching. 0 means "unlimited" for that
	// dimension.
	MaxStreams int32
	MaxViewers int32
}

// PeerNotifier is the single federation interface for the trigger processor.
// Covers peer discovery, stream tracking, and cross-cluster ingest dedup.
// Implemented by PeerManager which delegates reads to Redis internally.
type PeerNotifier interface {
	TrackStream(ctx context.Context, streamName, tenantID, sourceGeneration string, sourceRevision int64, peerHints []control.AdmissionPeerHint) (bool, error)
	UntrackStream(ctx context.Context, streamName, tenantID, sourceGeneration string, sourceRevision int64) error
	BroadcastStreamLifecycle(ctx context.Context, internalName, tenantID string, sourceRevision int64, isLive bool) error
	IsStreamLiveOnPeer(ctx context.Context, internalName, tenantID string) (clusterID string, ok bool)
	// IsLeader reports whether this replica holds PeerManager leadership — only the leader has open
	// peer channels, so lifecycle broadcasts from a non-leader reach zero peers.
	IsLeader() bool
	// LeaderInstanceID identifies the current leader ("" when unknown), for routing leader-affine
	// durable obligations to the replica that can execute them.
	LeaderInstanceID() string
}

// DVRStarter handles DVR recording orchestration.
// Implemented by FoghornGRPCServer to allow direct internal DVR start without Commodore hop.
type DVRStarter interface {
	StartDVR(ctx context.Context, req *sharedpb.StartDVRRequest) (*sharedpb.StartDVRResponse, error)
}

type DVRStarterWithSourceHint interface {
	StartDVRWithSourceHint(ctx context.Context, req *sharedpb.StartDVRRequest, sourceNodeID string) (*sharedpb.StartDVRResponse, error)
}

type tenantAdmissionClient interface {
	ValidateTenant(ctx context.Context, tenantID, userID string) (*quartermasterpb.ValidateTenantResponse, error)
}

// MediaAdmissionTimeout bounds synchronous authority work on media hot paths.
const MediaAdmissionTimeout = 500 * time.Millisecond

const (
	billingCacheTTL       = 10 * time.Minute
	billingDeniedCacheTTL = 30 * time.Second
)

// Processor implements the MistTriggerProcessor interface for handling MistServer triggers
type Processor struct {
	logger                   logging.Logger
	commodoreClient          *commodore.GRPCClient
	commodoreOutage          atomic.Pointer[federation.CentralOutageBackoff]
	quartermasterClient      *qmclient.GRPCClient
	quartermasterOutage      atomic.Pointer[federation.CentralOutageBackoff]
	tenantAdmission          tenantAdmissionClient
	decklogClient            *decklog.BatchedClient
	lostEndsApplied          sync.Map // ingest session ids endStreamsLostAcrossReconnect ended, with when
	nodeConnectedSince       func(nodeID string) (time.Time, bool)
	loadBalancer             *balancer.LoadBalancer
	geoipClient              *geoip.Reader
	geoipCache               *cache.Cache
	dvrService               DVRStarter // Internal DVR orchestration (FoghornGRPCServer)
	metrics                  *ProcessorMetrics
	nodeID                   string
	clusterID                string
	systemTenantID           uuid.UUID
	ownerTenantID            string
	viewerClusterAccess      func(clusterID, tenantID, officialClusterID string, peers []*clusterpeerpb.TenantClusterPeer) bool
	reportEntitled           sync.Map // scope/cluster/tenant -> time.Time a positive report entitlement is held until
	snapshotDecisions        snapshotDecisions
	mediaAuthorityStore      *localauthority.Store
	publisherAdmissions      *control.PublisherAdmissionRepository
	viewerPlacementRequired  bool
	viewerPlacementAdmission ViewerPlacementAdmission
	ingestPlacementRequired  bool
	ingestPlacementAdmission IngestPlacementAdmission
	preparedSourceRequired   bool
	preparedSourceRegistry   *control.StreamRegistry
	preparedSourceAdmission  PreparedSourceAdmission
	signingKeyUse            SigningKeyUseRecorder
	playbackGrants           PlaybackGrantDelivery
	playbackAuthorityBus     PlaybackAuthorityBus
	// playbackWebhookDestinations replaces the process-wide playback webhook
	// destination policy when set; tests use it to reach a local receiver.
	playbackWebhookDestinations *restream.DestinationPolicy
	// webhookDecisions holds customer webhook answers that PLAY_REWRITE
	// requests reuse; nil disables reuse.
	webhookDecisions *playbackWebhookDecisionCache

	streamCache  *cache.Cache // Cache stream context (tenant + user)
	billingCache *cache.Cache // Cache tenant billing authority independently of stream identity.
	// trustMemory and knownTrust hold the last trust level each tenant's
	// billing read returned; knownTrust is the in-process copy of trustMemory.
	trustMemory        TenantTrustMemory
	knownTrust         sync.Map // tenant ID -> bool account unverified
	streamCacheMetaMu  sync.Mutex
	streamCacheHits    uint64
	streamCacheMisses  uint64
	streamCacheResInt  uint64
	streamCacheResPb   uint64
	streamCacheResErr  uint64
	streamCacheLastAt  time.Time
	streamCacheLastErr string

	nodeUUIDCache     *cache.Cache // Cache node_id (logical) -> UUID
	nodeClusterCache  *cache.Cache // Cache node_id (logical) -> cluster_id
	clusterOwnerCache *cache.Cache // Cache cluster_id -> owner_tenant_id
	peerNotifier      PeerNotifier // demand-driven peer discovery (nil when federation disabled)

	// admissionPeerWarnedAt holds, per media peer cluster, when admission
	// last reported it as missing a Foghorn address.
	admissionPeerWarnMu   sync.Mutex
	admissionPeerWarnedAt map[string]time.Time

	gatewayMu         sync.RWMutex
	gatewayURLs       map[string]gatewayCacheEntry // cluster_id -> resolved gateway URLs (empty = no gateway), gatewayCacheTTL each
	gatewayDiscoverer livepeerGatewayDiscoverer    // override for tests; falls back to quartermasterClient when nil

	// Hold-down so an in-flight ResolveIdentifier cannot repopulate stale
	// stream-context entries between InvalidatePlaybackAuthCache and the
	// next USER_NEW. Keyed by canonical resource cache key or
	// tenant_id; the latter blocks any new key for that tenant.
	streamCacheHoldsMu     sync.Mutex
	streamCacheKeyHolds    map[string]time.Time
	streamCacheTenantHolds map[string]time.Time

	// clientBatcher coalesces enriched ClientLifecycleUpdate samples per
	// (tenant, stream, node) before forwarding to Decklog as
	// CLIENT_LIFECYCLE_BATCH triggers. Lazily started on first use after
	// SetMetrics so the drop counter is available to the batcher.
	clientBatcher   *clientLifecycleBatcher
	clientBatcherMu sync.Mutex

	// ingestRefusals counts refused publishes for ingest_refusal_batch.
	ingestRefusals   *ingestRefusalRecorder
	ingestRefusalsMu sync.Mutex

	// blockedPublishLog bounds the log lines of an encoder that keeps
	// publishing from a blocked network.
	blockedPublishLog repeatedLog

	// blocklist holds the platform blocklist's publisher networks and
	// destination hosts. Nil enforces nothing.
	blocklist *blocklistcache.Cache

	// drainStream dispatches a DrainStreamRequest to the named owner node
	// over the long-lived Connect(stream ControlMessage) channel. Set by
	// the gRPC server bootstrap once the Helmsman control stream router
	// is available. A missing dispatcher is reported as a bootstrap failure.
	drainStream func(ctx context.Context, nodeID, runtimeName, reason, sourceGeneration, priorOwnerSourceGeneration, tenantID string) error
	// nodeOwnedLocally overrides control.NodeConnOwnedLocally for the node-affine admission legs
	// (tests inject ownership; production leaves it nil).
	nodeOwnedLocally func(nodeID string) bool
	// sendActivateLocal overrides the local-only activation dispatch (tests; production nil).
	sendActivateLocal func(ctx context.Context, nodeID string, req *ipcpb.ActivatePushTargets) error
	// restreamAttemptSupport overrides sidecar capability lookup (tests; production nil).
	restreamAttemptSupport     func(nodeID string) error
	restreamTrackPolicySupport func(nodeID string, req *ipcpb.ActivatePushTargets) error
	// marshalAdmissionEffect is the serialization boundary for the durable admission obligation.
	// Tests inject failures here to prove a post-mint denial releases its pending generation.
	marshalAdmissionEffect func(proto.Message) ([]byte, error)

	// sendDeactivatePushTargets is the durable offline worker's node-dispatch boundary.
	sendDeactivatePushTargets func(ctx context.Context, nodeID string, req *ipcpb.DeactivatePushTargets) error
}

func (p *Processor) SetMediaAuthorityStore(store *localauthority.Store) {
	if p != nil {
		p.mediaAuthorityStore = store
	}
}

func (p *Processor) SetPublisherAdmissionRepository(repository *control.PublisherAdmissionRepository) {
	if p != nil {
		p.publisherAdmissions = repository
	}
}

// HandleMediaAuthorityApply turns a committed live-stream authority version
// into an updated durable desired-state obligation for every active publisher.
func (p *Processor) HandleMediaAuthorityApply(ctx context.Context, result localauthority.ApplyResult) error {
	if p == nil {
		return nil
	}
	// ResolveInternalName responses include tenant serve policy. Evict them as
	// soon as either a tenant or media-object authority commits so a policy
	// change cannot remain widened or denied until the generic cache TTL.
	if p.commodoreClient != nil && strings.TrimSpace(result.TenantID) != "" {
		p.commodoreClient.InvalidateTenantCacheKeys(result.TenantID)
	}
	p.onPlaybackAuthorityApplied(result)
	if p.mediaAuthorityStore == nil || result.Kind != "media_object" ||
		strings.TrimSpace(result.InternalName) == "" || result.Version == 0 {
		return nil
	}
	snapshot, err := p.mediaAuthorityStore.MediaObjectByInternalName(ctx, result.InternalName)
	if err != nil {
		return fmt.Errorf("load applied live-stream authority: %w", err)
	}
	if snapshot.Authority.GetLiveStream() == nil {
		return nil
	}
	streamID := strings.TrimSpace(result.StreamID)
	if streamID == "" {
		streamID = snapshot.Authority.GetLiveStream().GetStreamId()
	}
	// StreamName stays empty: each live generation publishes into its own
	// runtime buffer, and the reconciler names every obligation from that
	// generation's session binding.
	desired := &ipcpb.ActivatePushTargets{
		TenantId: result.TenantID, StreamId: streamID, TargetRevision: snapshot.Version, ActivationAttempt: uuid.NewString(),
	}
	// Tombstones and suspended/inactive stream authorities intentionally carry
	// no sealed target set. Reconcile that authenticated revocation to an empty
	// desired set so a publisher that remains connected after stream deletion
	// cannot keep an external push alive.
	if snapshot.Authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
		_, err = control.ReconcileActivePushTargetAuthority(ctx, result.TenantID, result.InternalName, desired)
		return err
	}
	if snapshot.Freshness == localauthority.FreshnessHardExpired {
		p.mediaAuthorityStore.RefreshAuthorityAsync(localauthority.AuthorityLookup{AuthorityID: snapshot.AuthorityID})
		return errors.New("object authority unavailable for live restream reconciliation")
	}
	tenant, err := p.mediaAuthorityStore.TenantForObject(ctx, snapshot)
	if err != nil {
		return fmt.Errorf("load tenant authority for live restream reconciliation: %w", err)
	}
	if tenant.Authority == nil || tenant.Freshness == localauthority.FreshnessHardExpired {
		p.mediaAuthorityStore.RefreshAuthorityAsync(localauthority.AuthorityLookup{AuthorityID: snapshot.AuthorityID})
		return errors.New("tenant authority unavailable for live restream reconciliation")
	}
	if tenant.Authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE {
		_, err = control.ReconcileActivePushTargetAuthority(ctx, result.TenantID, result.InternalName, desired)
		return err
	}
	limits := localTenantResourceLimits(tenant.Authority, snapshot.Authority.GetOriginClusterId())
	desired.MaxViewers = limits.GetMaxViewers()
	secret, secretErr := p.mediaAuthorityStore.OpenLiveStreamSecret(snapshot)
	if secretErr != nil {
		// A cell without a local seal key/grant is not an authority recipient.
		// Preserve its existing desired state and acknowledge delivery. A matching
		// box that fails authentication/decoding returns a different error and must
		// remain retryable rather than being mistaken for an empty target set.
		if errors.Is(secretErr, localauthority.ErrSecretUnavailable) {
			return nil
		}
		return fmt.Errorf("open applied push-target authority: %w", secretErr)
	} else if !tenant.Authority.GetAccountUnverified() {
		// An unverified account restreams nothing: its desired target set
		// stays empty until it verifies.
		for _, target := range secret.GetPushTargets() {
			desired.Targets = append(desired.Targets, &ipcpb.PushTargetSpec{
				TargetId: target.GetTargetId(), TargetUri: target.GetTargetUri(),
				Name: target.GetName(), Platform: target.GetPlatform(), VideoChoice: target.GetVideoChoice(),
			})
		}
	}
	_, err = control.ReconcileActivePushTargetAuthority(ctx, result.TenantID, result.InternalName, desired)
	return err
}

func (p *Processor) SetSigningKeyUseRecorder(recorder SigningKeyUseRecorder) {
	if p != nil {
		p.signingKeyUse = recorder
	}
}

// SetDrainStreamDispatcher wires the command used to clear a replaced publisher's lingering
// buffer and viewer sessions. The gRPC bootstrap installs it after constructing the Helmsman
// control-stream router.
func (p *Processor) SetDrainStreamDispatcher(fn func(ctx context.Context, nodeID, runtimeName, reason, sourceGeneration, priorOwnerSourceGeneration, tenantID string) error) {
	if p == nil {
		return
	}
	p.drainStream = fn
}

// streamCacheHoldDuration is how long writes to the stream-context cache are
// suppressed after an invalidation. Picked to comfortably outlast an in-flight
// gRPC call to Commodore (typical p99 ~200ms) without retaining stale state.
const streamCacheHoldDuration = 2 * time.Second

// gatewayCacheEntry caches the per-cluster Livepeer gateway URLs (one per
// healthy instance, for broadcaster failover) with their resolution time. An
// empty slice is a valid cached negative result.
type gatewayCacheEntry struct {
	urls []string
	// cells are the physical clusters the resolved gateway instances run in,
	// which is where their auth webhook lands.
	cells      []string
	resolvedAt time.Time
}

// livepeerGatewayDiscoverer is the narrow service-discovery surface the gateway
// resolver depends on, scoped to a single Quartermaster method so tests can
// substitute an in-memory stub without spinning up a gRPC server.
type livepeerGatewayDiscoverer interface {
	DiscoverServices(ctx context.Context, serviceType, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ServiceDiscoveryResponse, error)
}

// NewProcessor creates a new MistServer trigger processor
func NewProcessor(logger logging.Logger, commodoreClient *commodore.GRPCClient, decklogClient *decklog.BatchedClient, loadBalancer *balancer.LoadBalancer, geoipClient *geoip.Reader) *Processor {
	p := &Processor{
		logger:                    logger,
		commodoreClient:           commodoreClient,
		decklogClient:             decklogClient,
		loadBalancer:              loadBalancer,
		geoipClient:               geoipClient,
		nodeID:                    appconfig.Current().NodeID,
		clusterID:                 appconfig.Current().ClusterID,
		systemTenantID:            appconfig.Current().SystemTenantUUID(),
		viewerClusterAccess:       control.ClusterServeAccessibleForTenantEnvelope,
		sendDeactivatePushTargets: control.SendDeactivatePushTargets,
		marshalAdmissionEffect:    proto.Marshal,
		webhookDecisions:          newPlaybackWebhookDecisionCache(),
	}

	p.streamCache = cache.New(cache.Options{
		TTL:                  10 * time.Minute,
		StaleWhileRevalidate: streamCacheSWR(),
		NegativeTTL:          0,
		MaxEntries:           50000,
		SkipStore:            p.streamCacheHeld,
		SkipStoreValue:       p.streamCacheOwnerHeld,
	}, cache.MetricsHooks{
		OnHit:  func(_ map[string]string) { atomic.AddUint64(&p.streamCacheHits, 1) },
		OnMiss: func(_ map[string]string) { atomic.AddUint64(&p.streamCacheMisses, 1) },
	})
	p.billingCache = cache.New(cache.Options{
		TTL:                  billingCacheTTL,
		StaleWhileRevalidate: billingCacheSWR(),
		NegativeTTL:          0,
		MaxEntries:           10000,
		// An expired denial still decides admission through PeekHardExpired.
		RetainHardExpired: true,
		ValueLifetime: func(_ string, value interface{}) (time.Duration, time.Duration) {
			status, ok := value.(*BillingStatus)
			if ok && status != nil && status.State == BillingStatusDenied {
				return billingDeniedTTL(), 0
			}
			return billingCacheTTL, billingCacheSWR()
		},
	}, cache.MetricsHooks{
		OnHit:   func(_ map[string]string) { p.observeBillingCache("hit") },
		OnMiss:  func(_ map[string]string) { p.observeBillingCache("miss") },
		OnStale: func(_ map[string]string) { p.observeBillingCache("stale_served") },
		OnError: func(_ map[string]string) { p.observeBillingCache("refresh_error") },
	})

	p.nodeUUIDCache = cache.New(cache.Options{
		TTL:                  1 * time.Hour,
		StaleWhileRevalidate: 15 * time.Minute,
		NegativeTTL:          0,
		MaxEntries:           50000,
	}, cache.MetricsHooks{})

	p.nodeClusterCache = cache.New(cache.Options{
		TTL:                  1 * time.Hour,
		StaleWhileRevalidate: 15 * time.Minute,
		NegativeTTL:          0,
		MaxEntries:           50000,
	}, cache.MetricsHooks{})

	p.clusterOwnerCache = cache.New(cache.Options{
		TTL:                  1 * time.Hour,
		StaleWhileRevalidate: 15 * time.Minute,
		NegativeTTL:          0,
		MaxEntries:           50000,
	}, cache.MetricsHooks{})

	return p
}

func (p *Processor) marshalAdmissionEffectMessage(message proto.Message) ([]byte, error) {
	if p.marshalAdmissionEffect != nil {
		return p.marshalAdmissionEffect(message)
	}
	return proto.Marshal(message)
}

// CacheProcessConfig stores process config for STREAM_PROCESS trigger lookup.
// Called by the ProcessingDispatcher before dispatching a job to a node.
func (p *Processor) CacheProcessConfig(internalName, processesJSON string) {
	if p.streamCache != nil && processesJSON != "" {
		p.streamCache.Set("process:"+internalName, processesJSON, 30*time.Minute)
	}
}

// gatewayCacheTTL is how long a NON-EMPTY per-cluster Livepeer gateway URL set
// stays cached before re-resolving via Quartermaster — bounds discovery load when
// gateways exist; a stale-but-present URL is failover-tolerant in the broadcaster
// list. gatewayEmptyCacheTTL is much shorter because an empty set means
// "no gateway → fall back to local AV", and a newly-provisioned gateway must be
// picked up in seconds (DNS is now event-driven), not held off for a full minute;
// the short window still avoids a per-trigger hot-loop for clusters that genuinely
// have no gateway. (Discovery errors are never cached — see below.)
const (
	gatewayCacheTTL      = 60 * time.Second
	gatewayEmptyCacheTTL = 5 * time.Second
	// gatewayLastKnownMaxAge bounds how long a last known answer serves when Quartermaster cannot
	// be asked: Navigator's default DNS health freshness window, past which Quartermaster would no
	// longer publish a gateway that stopped reporting either.
	gatewayLastKnownMaxAge = 5 * time.Minute
)

// lastKnownGateways is a cached answer to use when Quartermaster cannot be asked: the gateways it
// last assigned while that answer is younger than gatewayLastKnownMaxAge, otherwise none.
func lastKnownGateways(entry gatewayCacheEntry) (urls, cells []string) {
	if entry.resolvedAt.IsZero() || time.Since(entry.resolvedAt) > gatewayLastKnownMaxAge {
		return nil, nil
	}
	return entry.urls, entry.cells
}

// getLivepeerGatewayURLsForCluster returns the cached Livepeer gateway URLs for
// the given cluster — one per healthy assigned instance, in discovery order, so
// they can form the MistProcLivepeer broadcaster failover set — and the
// physical cells those instances run in. A media cluster (including a virtual
// one served by another cell's Foghorn) can be assigned gateways that live in a
// different cell, so the cells are not the requested cluster. Refreshes from
// Quartermaster once per TTL per cluster. Returns an empty slice when no
// gateway is registered for that cluster; negative results are cached only
// briefly (gatewayEmptyCacheTTL) so a (re)appearing gateway converges in seconds
// while still avoiding a per-trigger hot-loop.
//
// The refresh is one attempt bounded to federation.AdmissionCallTimeout behind
// the Quartermaster outage backoff, and never asked when ask is false. When it
// cannot be made or fails, the last answer for the cluster is used while it is
// younger than gatewayLastKnownMaxAge: Quartermaster is the only writer of
// gateway assignments, so an outage freezes them, but an older answer may name a
// gateway that died since and is no gateway. unreachable reports that
// Quartermaster gave no answer.
func (p *Processor) getLivepeerGatewayURLsForCluster(ctx context.Context, clusterID string, ask bool) (urls, cells []string, unreachable bool) {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return nil, nil, false
	}

	p.gatewayMu.RLock()
	entry, known := p.gatewayURLs[clusterID]
	p.gatewayMu.RUnlock()
	if known {
		ttl := gatewayCacheTTL
		if len(entry.urls) == 0 {
			ttl = gatewayEmptyCacheTTL // converge fast when a gateway (re)appears
		}
		if time.Since(entry.resolvedAt) < ttl {
			return entry.urls, entry.cells, false
		}
	}

	disc := p.gatewayDiscoverer
	if disc == nil && p.quartermasterClient != nil {
		disc = p.quartermasterClient
	}
	if disc == nil || !ask {
		urls, cells = lastKnownGateways(entry)
		return urls, cells, false
	}

	var resp *quartermasterpb.ServiceDiscoveryResponse
	err := p.QuartermasterOutageBackoff().Call(ctx, func(callCtx context.Context) error {
		var discoverErr error
		resp, discoverErr = disc.DiscoverServices(callCtx, "livepeer-gateway", clusterID, nil)
		return discoverErr
	})
	if err != nil {
		// A discovery error is not evidence that the cluster has no gateway.
		// Caching nil here would force local-AV fallback for the whole TTL; let
		// the next stream re-resolve instead.
		urls, cells = lastKnownGateways(entry)
		p.logger.WithError(err).WithFields(logging.Fields{"cluster_id": clusterID, "last_known_gateways": len(entry.urls), "used_gateways": len(urls)}).
			Debug("Livepeer gateway discovery failed; using the last known answer while it is fresh")
		return urls, cells, federation.CentralUnreachable(err) || ctx.Err() != nil
	}

	seen := map[string]struct{}{}
	seenCells := map[string]struct{}{}
	var resolved []string
	for _, inst := range resp.GetInstances() {
		// DiscoverServices scopes to the gateways assigned to this media cluster
		// but returns starting/unhealthy instances too; only a healthy gateway
		// belongs in the broadcaster failover set.
		if inst.GetHealthStatus() != "healthy" {
			continue
		}
		cell := strings.TrimSpace(inst.GetMetadata()[servicedefs.LivepeerGatewayMetadataAuthControlCellID])
		// Gateway auth reads the owning Foghorn cell's durable job/session.
		// A healthy gateway in another cell cannot authorize this cell's job.
		if cell == "" || cell != p.livepeerJobCellID() {
			continue
		}
		// Physical-only: livepeerGatewayURLFromInstance returns "" for instances
		// without a concrete physical endpoint (a pooled name can't pin an
		// instance for failover), so they are skipped; an empty list falls back
		// to local MistProcAV.
		url := livepeerGatewayURLFromInstance(inst)
		if url == "" {
			continue
		}
		if _, dup := seen[url]; dup {
			continue
		}
		seen[url] = struct{}{}
		resolved = append(resolved, url)
		if _, dup := seenCells[cell]; !dup {
			seenCells[cell] = struct{}{}
			cells = append(cells, cell)
		}
	}

	p.gatewayMu.Lock()
	if p.gatewayURLs == nil {
		p.gatewayURLs = map[string]gatewayCacheEntry{}
	}
	p.gatewayURLs[clusterID] = gatewayCacheEntry{urls: resolved, cells: cells, resolvedAt: time.Now()}
	p.gatewayMu.Unlock()

	return resolved, cells, false
}

func (p *Processor) livepeerJobCellID() string {
	if cell := strings.TrimSpace(appconfig.Current().MediaAuthorityCellID); cell != "" {
		return cell
	}
	return p.clusterID
}

// livepeerGatewayURLFromInstance returns the broadcaster URL for a gateway
// instance. It is PHYSICAL-ONLY by contract: the broadcaster fanout is a
// per-instance failover list, so an instance is addressed solely by its
// physical endpoint (public_instance_host, nginx-terminated on 443). Instances
// without a physical endpoint return "" and are skipped — a pooled name cannot
// pin an instance for failover, and falling back to it would silently defeat
// the contract.
func livepeerGatewayURLFromInstance(inst *quartermasterpb.ServiceInstance) string {
	if inst == nil {
		return ""
	}
	host := strings.TrimSpace(inst.GetMetadata()[servicedefs.LivepeerGatewayMetadataPublicInstanceHost])
	if host == "" {
		return ""
	}
	return "https://" + host
}

// ApplyLivepeerBroadcasters resolves gateway replicas in the cell that owns
// this processor's admitted sessions and assigned jobs. Media placement has
// already selected that owner; gateway discovery does not choose another one.
func (p *Processor) ApplyLivepeerBroadcasters(processesJSON string) string {
	return p.ApplyLivepeerBroadcastersContext(context.Background(), processesJSON)
}

// ApplyLivepeerBroadcastersContext preserves the caller's admission deadline.
// Unavailable discovery uses the last known owner-cell gateways, or local AV
// when no eligible gateway is known.
func (p *Processor) ApplyLivepeerBroadcastersContext(ctx context.Context, processesJSON string) string {
	if !mist.HasLivepeerProcesses(processesJSON) {
		return processesJSON
	}
	ownerCell := p.livepeerJobCellID()
	urls, cells, unreachable := p.getLivepeerGatewayURLsForCluster(ctx, p.clusterID, true)
	if len(urls) > 0 {
		withBroadcasters := mist.SetLivepeerBroadcasters(processesJSON, urls)
		return mist.SetLivepeerGatewayClusters(withBroadcasters, cells)
	}
	p.logger.WithFields(logging.Fields{"job_cell_id": ownerCell, "discovery_unreachable": unreachable}).Warn(
		"No gateway can authorize this cell's transcode job; falling back to local MistProcAV",
	)
	if p.metrics != nil && p.metrics.ServiceResolutionRejected != nil {
		p.metrics.ServiceResolutionRejected.WithLabelValues("service_unavailable", "livepeer-gateway").Inc()
	}
	return mist.ReplaceLivepeerWithLocal(processesJSON)
}

// ApplyLivepeerWorkload stamps the workload-aware transcode contract onto every
// Livepeer process entry so the go-livepeer gateway owns deadline/selection/
// retry policy. vod carries a generous per-segment response budget and tolerates
// sub-realtime throughput (warmup-friendly, fail-late); live carries only the
// workload tag and leaves the gateway's existing live timeout untouched
// (fail-fast). Retention must supply the requested codec; live playback also
// excludes reordering, including when discovery selected local AV encoders.
func (p *Processor) ApplyLivepeerWorkload(processesJSON, workload string) string {
	processesJSON = mist.ConstrainRenditionRetention(processesJSON, workload)
	if !mist.HasLivepeerProcesses(processesJSON) {
		return processesJSON
	}
	if workload == mist.WorkloadVOD {
		return mist.SetLivepeerWorkload(processesJSON, mist.WorkloadVOD, livepeerVODDeadlineMs(), livepeerVODMinSpeed())
	}
	return mist.SetLivepeerWorkload(processesJSON, mist.WorkloadLive, 0, 0)
}

// livepeerVODDeadlineMs is the per-segment gateway response budget stamped onto
// vod Livepeer configs, overridable via LIVEPEER_VOD_DEADLINE_MS so operators
// can retune without a code deploy when gateway/orchestrator behavior shifts.
func livepeerVODDeadlineMs() int {
	if raw := appconfig.Current().LivepeerVODDeadlineMS; raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return mist.LivepeerVODSegmentDeadlineMs
}

// livepeerVODMinSpeed is the minimum sustained speed factor stamped onto vod
// Livepeer configs, overridable via LIVEPEER_VOD_MIN_SPEED.
func livepeerVODMinSpeed() float64 {
	if raw := appconfig.Current().LivepeerVODMinSpeed; raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
			return v
		}
	}
	return mist.LivepeerVODMinSpeed
}

func streamCacheSWR() time.Duration {
	swr := 30 * time.Second
	if raw := appconfig.Current().StreamCacheSWR; raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			return parsed
		}
	}
	return swr
}

func billingCacheSWR() time.Duration {
	swr := 5 * time.Minute
	if raw := appconfig.Current().BillingCacheSWR; raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			return parsed
		}
	}
	return swr
}

func billingDeniedTTL() time.Duration {
	if raw := appconfig.Current().BillingDeniedCacheTTL; raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	return billingDeniedCacheTTL
}

func (p *Processor) observeBillingCache(outcome string) {
	if p != nil && p.metrics != nil && p.metrics.BillingCacheEvents != nil {
		p.metrics.BillingCacheEvents.WithLabelValues(outcome).Inc()
	}
}

// StreamContextCacheEntry is a single cached mapping used for tenant/user enrichment.
type StreamContextCacheEntry struct {
	Key       string    `json:"key"`
	TenantID  string    `json:"tenant_id"`
	UserID    string    `json:"user_id"`
	StreamID  string    `json:"stream_id"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
	LastError string    `json:"last_error,omitempty"`
}

// StreamContextCacheSnapshot is a point-in-time view of the stream context cache + basic health stats.
type StreamContextCacheSnapshot struct {
	GeneratedAt time.Time                 `json:"generated_at"`
	Size        int                       `json:"size"`
	Hits        uint64                    `json:"hits"`
	Misses      uint64                    `json:"misses"`
	ResInternal uint64                    `json:"resolves_internal_name"`
	ResPlayback uint64                    `json:"resolves_playback_id"`
	ResErrors   uint64                    `json:"resolve_errors"`
	LastResolve time.Time                 `json:"last_resolve_at,omitempty"`
	LastError   string                    `json:"last_error,omitempty"`
	Entries     []StreamContextCacheEntry `json:"entries"`
}

func (p *Processor) StreamContextCacheSnapshot() StreamContextCacheSnapshot {
	var entries []StreamContextCacheEntry
	if p.streamCache != nil {
		for _, e := range p.streamCache.Snapshot() {
			info, ok := e.Value.(streamContext)
			if !ok {
				continue
			}
			lastErr := info.LastError
			if lastErr == "" && e.Err != nil {
				lastErr = e.Err.Error()
			}
			entries = append(entries, StreamContextCacheEntry{
				Key:       e.Key,
				TenantID:  info.TenantID,
				UserID:    info.UserID,
				StreamID:  info.StreamID,
				Source:    info.Source,
				UpdatedAt: info.UpdatedAt,
				LastError: lastErr,
			})
		}
	}

	p.streamCacheMetaMu.Lock()
	lastAt := p.streamCacheLastAt
	lastErr := p.streamCacheLastErr
	p.streamCacheMetaMu.Unlock()

	return StreamContextCacheSnapshot{
		GeneratedAt: time.Now(),
		Size:        len(entries),
		Hits:        atomic.LoadUint64(&p.streamCacheHits),
		Misses:      atomic.LoadUint64(&p.streamCacheMisses),
		ResInternal: atomic.LoadUint64(&p.streamCacheResInt),
		ResPlayback: atomic.LoadUint64(&p.streamCacheResPb),
		ResErrors:   atomic.LoadUint64(&p.streamCacheResErr),
		LastResolve: lastAt,
		LastError:   lastErr,
		Entries:     entries,
	}
}

type BillingStatusState string

const (
	BillingStatusHealthy     BillingStatusState = "healthy"
	BillingStatusDenied      BillingStatusState = "denied"
	BillingStatusStaleValid  BillingStatusState = "stale-valid"
	BillingStatusUnavailable BillingStatusState = "unavailable"
)

// BillingStatus contains billing status and the confidence of the local decision.
type BillingStatus struct {
	TenantID          string
	BillingModel      string // "postpaid" or "prepaid"
	IsSuspended       bool   // true if balance < -$10 (hard block)
	IsBalanceNegative bool   // true if balance <= 0 (402 warning)
	FromCache         bool   // true if status came from cache
	State             BillingStatusState
	DeniedReason      string
	// AccountUnverified holds the owner's streams to owner preview: ingest
	// is admitted, public playback, restreaming and pull sources are not.
	AccountUnverified bool
}

// tenantInactiveReason is the denial of a tenant that is closed or suspended by
// a platform operator, in Quartermaster's answer and in the signed authority.
const tenantInactiveReason = "tenant_inactive"

// viewerBillingRefusal is the refusal of a viewer that the owner's billing
// status calls for, or nil when the owner may be watched.
func viewerBillingRefusal(billing BillingStatus) error {
	switch {
	case billing.IsSuspended:
		return &control.PlaybackRefusal{Reason: "owner_suspended", Message: "stream unavailable - owner account suspended"}
	case billing.BillingModel == "prepaid" && billing.IsBalanceNegative:
		return &control.PlaybackRefusal{Reason: "payment_required", Message: "payment required - stream owner needs to top up balance"}
	case billing.DeniedReason != "":
		return &control.PlaybackRefusal{Reason: billing.DeniedReason, Message: "stream unavailable: " + billing.DeniedReason}
	case billing.State == BillingStatusDenied:
		return &control.PlaybackRefusal{Reason: "billing_denied", Message: "stream unavailable"}
	}
	return nil
}

// localTenantReadTimeout bounds the local tenant authority read in
// GetBillingStatus. A read that fails falls back to the cached decision, so a
// slow database must not spend the caller's whole deadline on it: PLAY_REWRITE
// has three seconds for billing and placement admission together.
const localTenantReadTimeout = time.Second

// GetBillingStatus looks up billing status for a stream/artifact owner.
//
// A cell that holds signed media authority answers from the tenant's ready
// local authority. When the local read itself fails (a timeout or database
// error), it answers from the decision already cached or the stream context
// recorded at ingest admission, else as unavailable, and never asks
// Quartermaster: a burst that slows the local database must not turn into
// control-plane calls. A tenant whose local authority is missing or not ready,
// and every tenant on a cell without signed media authority, takes the
// connected path: the stream cache, then the decision cache filled from
// Quartermaster.
//
// A status whose billing state cannot be read carries the tenant's remembered
// trust level, or unverified when none was ever observed, so viewer admission
// that reads AccountUnverified holds such a tenant to owner preview.
func (p *Processor) GetBillingStatus(ctx context.Context, internalName, tenantID string) *BillingStatus {
	status := p.billingStatus(ctx, internalName, tenantID)
	if tenantID == "" || status == nil {
		return status
	}
	if status.State == BillingStatusUnavailable {
		status.AccountUnverified = p.recallTenantTrust(ctx, tenantID)
	} else {
		p.rememberTenantTrust(ctx, tenantID, status.AccountUnverified)
	}
	return status
}

func (p *Processor) billingStatus(ctx context.Context, internalName, tenantID string) *BillingStatus {
	if tenantID == "" {
		return &BillingStatus{State: BillingStatusUnavailable}
	}
	localReadFailed := false
	if p.mediaAuthorityStore != nil {
		readCtx, stopRead := context.WithTimeout(ctx, localTenantReadTimeout)
		local, err := p.mediaAuthorityStore.Tenant(readCtx, tenantID)
		stopRead()
		if err == nil && local.Ready {
			return localBillingStatus(local)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			localReadFailed = true
			p.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Local tenant authority read failed")
		}
	}
	internalName = mist.ExtractInternalName(internalName)

	var admissionStatus *BillingStatus
	// Seed tenant-keyed authority from the stream context recorded at admission.
	if p.streamCache != nil && internalName != "" && tenantID != "" {
		cacheKey := streamContextCacheKey("live+" + internalName)
		if cached, ok := p.streamCache.Peek(cacheKey); ok {
			//nolint:errcheck // cache stores streamContext values; enforced on write
			info := cached.(streamContext)
			if info.TenantID != tenantID {
				return &BillingStatus{TenantID: tenantID, State: BillingStatusUnavailable}
			}
			if info.BillingModel == "postpaid" || info.BillingModel == "prepaid" {
				status := &BillingStatus{
					TenantID:          info.TenantID,
					BillingModel:      info.BillingModel,
					IsSuspended:       info.IsSuspended,
					IsBalanceNegative: info.IsBalanceNegative,
					AccountUnverified: info.AccountUnverified,
					FromCache:         true,
					State:             billingState(info.BillingModel, info.IsSuspended, info.IsBalanceNegative),
				}
				admissionStatus = status
				if p.billingCache != nil {
					_, exists, _ := p.billingCache.PeekWithFreshness(tenantID)
					if !exists {
						p.billingCache.SetDefault(tenantID, status)
					}
				}
			}
		}
	}
	if localReadFailed {
		return p.knownBillingStatus(tenantID, admissionStatus)
	}
	if p.billingCache == nil {
		if admissionStatus != nil {
			return admissionStatus
		}
		status, err := p.loadBillingStatus(ctx, tenantID)
		if err != nil {
			return &BillingStatus{TenantID: tenantID, State: BillingStatusUnavailable}
		}
		return status
	}

	_, cachedBefore, staleBefore := p.billingCache.PeekWithFreshness(tenantID)
	deniedExpired := false
	if !cachedBefore {
		if expired, exists := p.billingCache.PeekHardExpired(tenantID); exists {
			status, valid := expired.(*BillingStatus)
			deniedExpired = valid && status != nil && status.State == BillingStatusDenied
		}
	}
	value, ok, err := p.billingCache.Get(ctx, tenantID, func(loadCtx context.Context, _ string) (interface{}, bool, error) {
		status, err := p.loadBillingStatus(loadCtx, tenantID)
		return status, err == nil, err
	})
	if err != nil || !ok {
		p.logger.WithFields(logging.Fields{
			"tenant_id": tenantID, "internal_name": internalName, "error": err,
		}).Warn("Tenant billing authority unavailable")
		return &BillingStatus{TenantID: tenantID, State: BillingStatusUnavailable}
	}
	status, ok := value.(*BillingStatus)
	if !ok || status == nil {
		return &BillingStatus{TenantID: tenantID, State: BillingStatusUnavailable}
	}
	copy := *status
	copy.FromCache = cachedBefore
	if deniedExpired {
		p.observeBillingCache("deny_expired")
	}
	if copy.State == BillingStatusDenied {
		if cachedBefore {
			p.observeBillingCache("cached_deny")
		} else {
			p.observeBillingCache("fresh_deny")
		}
	}
	if staleBefore {
		copy.State = BillingStatusStaleValid
	}
	return &copy
}

// knownBillingStatus answers from what this process already holds for the
// tenant, without loading: the cached decision (stale-but-servable entries
// answer as stale-valid), else the stream's admission context, else unavailable.
func (p *Processor) knownBillingStatus(tenantID string, admissionStatus *BillingStatus) *BillingStatus {
	if p.billingCache != nil {
		value, cached, stale := p.billingCache.PeekWithFreshness(tenantID)
		if status, ok := value.(*BillingStatus); cached && ok && status != nil {
			known := *status
			known.FromCache = true
			if stale && known.State != BillingStatusDenied {
				known.State = BillingStatusStaleValid
			}
			return &known
		}
	}
	if admissionStatus != nil {
		return admissionStatus
	}
	return &BillingStatus{TenantID: tenantID, State: BillingStatusUnavailable}
}

func (p *Processor) loadBillingStatus(ctx context.Context, tenantID string) (*BillingStatus, error) {
	if p.tenantAdmission == nil {
		return nil, fmt.Errorf("quartermaster client unavailable")
	}
	qmCtx, cancel := context.WithTimeout(ctx, MediaAdmissionTimeout)
	defer cancel()
	resp, err := p.tenantAdmission.ValidateTenant(qmCtx, tenantID, "")
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.GetBillingStatusUnavailable() {
		return nil, fmt.Errorf("billing authority unavailable")
	}
	status := &BillingStatus{TenantID: tenantID, BillingModel: resp.BillingModel, IsSuspended: resp.IsSuspended, IsBalanceNegative: resp.IsBalanceNegative, AccountUnverified: resp.GetAccountUnverified()}
	if !resp.Valid || !resp.IsActive {
		status.State = BillingStatusDenied
		status.DeniedReason = tenantInactiveReason
	} else {
		status.State = billingState(resp.BillingModel, resp.IsSuspended, resp.IsBalanceNegative)
	}
	return status, nil
}

func billingState(model string, suspended, balanceNegative bool) BillingStatusState {
	if suspended || (model == "prepaid" && balanceNegative) {
		return BillingStatusDenied
	}
	return BillingStatusHealthy
}

// GetClusterPeers returns the cached cluster peers for a stream, if available.
func (p *Processor) GetClusterPeers(internalName, tenantID string) []*clusterpeerpb.TenantClusterPeer {
	if p.streamCache == nil || internalName == "" || tenantID == "" {
		return nil
	}
	cacheKey := streamContextCacheKey("live+" + internalName)
	if cached, ok := p.streamCache.Peek(cacheKey); ok {
		if info, ok := cached.(streamContext); ok && info.TenantID == tenantID {
			return info.ClusterPeers
		}
	}
	return nil
}

// GetStreamOrigin returns the owner and origin of a canonical source cache entry.
// Unlike GetClusterPeers which requires both tenantID and internalName, this only needs
// the internalName — useful when MistServer asks for source selection without tenant context.
func (p *Processor) GetStreamOrigin(internalName string) (tenantID, originClusterID string) {
	if p.streamCache == nil || internalName == "" {
		return "", ""
	}
	if value, found := p.streamCache.Peek(streamContextCacheKey("live+" + internalName)); found {
		if info, ok := value.(streamContext); ok {
			return info.TenantID, info.OriginClusterID
		}
	}
	return "", ""
}

// InvalidateTenantCache evicts all cache entries for a specific tenant.
// Called when tenant suspension status changes (e.g., after payment).
// Returns the number of entries invalidated.
func (p *Processor) InvalidateTenantCache(tenantID string) int {
	if p == nil || tenantID == "" {
		return 0
	}

	p.holdStreamCacheTenant(tenantID)
	// Get all cache entries and find those belonging to this tenant
	var keysToEvict []string
	if p.streamCache != nil {
		for _, e := range p.streamCache.Snapshot() {
			if strings.HasPrefix(e.Key, tenantID+":") {
				keysToEvict = append(keysToEvict, e.Key)
				continue
			}
			info, ok := e.Value.(streamContext)
			if ok && info.TenantID == tenantID {
				keysToEvict = append(keysToEvict, e.Key)
			}
		}
	}

	// Evict each matching entry
	for _, key := range keysToEvict {
		p.streamCache.Delete(key)
	}
	if p.billingCache != nil {
		p.billingCache.Delete(tenantID)
		p.observeBillingCache("invalidated")
	}

	if p.commodoreClient != nil {
		p.commodoreClient.InvalidateTenantCacheKeys(tenantID)
	}

	if len(keysToEvict) > 0 {
		p.logger.WithFields(logging.Fields{
			"tenant_id":           tenantID,
			"entries_invalidated": len(keysToEvict),
		}).Info("Invalidated tenant cache entries")
	}

	return len(keysToEvict)
}

// holdStreamCacheKey suppresses repopulation of cacheKey for the hold window.
// Caller passes the canonical resource cache key.
func (p *Processor) holdStreamCacheKey(cacheKey string) {
	if cacheKey == "" {
		return
	}
	p.streamCacheHoldsMu.Lock()
	defer p.streamCacheHoldsMu.Unlock()
	if p.streamCacheKeyHolds == nil {
		p.streamCacheKeyHolds = make(map[string]time.Time)
	}
	p.streamCacheKeyHolds[cacheKey] = time.Now().Add(streamCacheHoldDuration)
}

// holdStreamCacheTenant suppresses repopulation of every value owned by the tenant
// for the hold window. Used by tenant-wide invalidation.
func (p *Processor) holdStreamCacheTenant(tenantID string) {
	if tenantID == "" {
		return
	}
	p.streamCacheHoldsMu.Lock()
	defer p.streamCacheHoldsMu.Unlock()
	if p.streamCacheTenantHolds == nil {
		p.streamCacheTenantHolds = make(map[string]time.Time)
	}
	p.streamCacheTenantHolds[tenantID] = time.Now().Add(streamCacheHoldDuration)
}

// streamCacheHeld reports whether cacheKey is currently held down. Prunes
// expired entries opportunistically.
func (p *Processor) streamCacheHeld(cacheKey string) bool {
	if cacheKey == "" {
		return false
	}
	now := time.Now()
	p.streamCacheHoldsMu.Lock()
	defer p.streamCacheHoldsMu.Unlock()
	if t, ok := p.streamCacheKeyHolds[cacheKey]; ok {
		if now.Before(t) {
			return true
		}
		delete(p.streamCacheKeyHolds, cacheKey)
	}

	return false
}

// InvalidatePlaybackAuthCache evicts cached stream-context markers before
// active sessions are rechecked by MistServer.
func (p *Processor) InvalidatePlaybackAuthCache(tenantID string, internalNames []string) int {
	if p.streamCache == nil || tenantID == "" {
		return 0
	}
	if len(internalNames) == 0 {
		return p.InvalidateTenantCache(tenantID)
	}

	seen := make(map[string]struct{}, len(internalNames))
	keysToEvict := make([]string, 0, len(internalNames))
	for _, name := range internalNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		keys := []string{streamContextCacheKey(name)}
		if streamident.Parse(name).Kind == streamident.KindBare {
			for _, prefix := range []string{"vod+", "dvr+", "processing+"} {
				keys = append(keys, streamContextCacheKey(prefix+name))
			}
		}
		for _, key := range keys {
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			p.holdStreamCacheKey(tenantID + "\x1f" + key)
			if value, found := p.streamCache.Peek(key); found {
				if info, ok := value.(streamContext); ok && info.TenantID == tenantID {
					p.streamCache.Delete(key)
					keysToEvict = append(keysToEvict, key)
				}
			}
		}
	}

	if p.commodoreClient != nil {
		p.commodoreClient.InvalidateTenantCacheKeys(tenantID)
	}
	if len(keysToEvict) > 0 {
		p.logger.WithFields(logging.Fields{
			"tenant_id":           tenantID,
			"entries_invalidated": len(keysToEvict),
		}).Info("Invalidated playback auth cache entries")
	}
	return len(keysToEvict)
}

// SetQuartermasterClient configures the Quartermaster client for node UUID lookups
func (p *Processor) SetQuartermasterClient(c *qmclient.GRPCClient) {
	p.quartermasterClient = c
	p.tenantAdmission = c
}

// SetCommodoreClient configures the Commodore client for stream resolution.
func (p *Processor) SetCommodoreClient(c *commodore.GRPCClient) {
	p.commodoreClient = c
}

// SetBlocklist installs the platform blocklist cache enforced at ingest
// admission and at push and pull dispatch.
func (p *Processor) SetBlocklist(cache *blocklistcache.Cache) {
	p.blocklist = cache
}

// SetCommodoreOutageBackoff shares the process-wide Commodore outage backoff
// with the ingest-ownership fence.
func (p *Processor) SetCommodoreOutageBackoff(backoff *federation.CentralOutageBackoff) {
	p.commodoreOutage.Store(backoff)
}

// CommodoreOutageBackoff is the backoff PUSH_REWRITE admission calls run
// behind; a processor without a configured one keeps its own.
func (p *Processor) CommodoreOutageBackoff() *federation.CentralOutageBackoff {
	if backoff := p.commodoreOutage.Load(); backoff != nil {
		return backoff
	}
	p.commodoreOutage.CompareAndSwap(nil, &federation.CentralOutageBackoff{Service: "commodore"})
	return p.commodoreOutage.Load()
}

// QuartermasterOutageBackoff is the process-wide backoff every Quartermaster
// call on a media request path runs behind: Livepeer gateway discovery, node
// attribution and the placement inventory read.
func (p *Processor) QuartermasterOutageBackoff() *federation.CentralOutageBackoff {
	if backoff := p.quartermasterOutage.Load(); backoff != nil {
		return backoff
	}
	p.quartermasterOutage.CompareAndSwap(nil, &federation.CentralOutageBackoff{Service: "quartermaster"})
	return p.quartermasterOutage.Load()
}

// SetGeoIPCache configures a cache for GeoIP lookups
func (p *Processor) SetGeoIPCache(c *cache.Cache) {
	p.geoipCache = c
}

// SetDVRService configures the DVR orchestration service for auto-start recordings
func (p *Processor) SetDVRService(svc DVRStarter) {
	p.dvrService = svc
}

// SetPeerNotifier configures demand-driven peer discovery from stream validation.
func (p *Processor) SetPeerNotifier(n PeerNotifier) {
	p.peerNotifier = n
}

// SetMetrics configures optional Prometheus metrics for the trigger processor.
func (p *Processor) SetMetrics(m *ProcessorMetrics) {
	p.metrics = m
}

// getClientBatcher returns the lazily-initialised CLIENT_LIFECYCLE batcher.
// Construction is deferred so the drop-counter metric configured via
// SetMetrics is available to the batcher's send-failure path.
func (p *Processor) getClientBatcher() *clientLifecycleBatcher {
	p.clientBatcherMu.Lock()
	defer p.clientBatcherMu.Unlock()
	if p.clientBatcher != nil {
		return p.clientBatcher
	}
	var drops *prometheus.CounterVec
	if p.metrics != nil {
		drops = p.metrics.ClientLifecycleBatchDrops
	}
	p.clientBatcher = newClientLifecycleBatcher(p.sendClientLifecycleBatchToDecklog, p.logger, drops)
	return p.clientBatcher
}

// getIngestRefusals returns the lazily started refused-publish recorder, or
// nil without a Decklog client.
func (p *Processor) getIngestRefusals() *ingestRefusalRecorder {
	p.ingestRefusalsMu.Lock()
	defer p.ingestRefusalsMu.Unlock()
	if p.ingestRefusals != nil || p.decklogClient == nil {
		return p.ingestRefusals
	}
	p.ingestRefusals = newIngestRefusalRecorder(p.decklogClient.SendServiceEvent, p.nodeID, p.logger)
	p.ingestRefusals.onFlush = p.blockedPublishLog.sweep
	p.ingestRefusals.start()
	return p.ingestRefusals
}

// Shutdown drains any in-flight client-lifecycle and refused-publish batches
// before the process exits. Safe to call multiple times; further calls are
// no-ops.
func (p *Processor) Shutdown(ctx context.Context) error {
	p.ingestRefusalsMu.Lock()
	refusals := p.ingestRefusals
	p.ingestRefusalsMu.Unlock()
	var refusalsErr error
	if refusals != nil {
		refusalsErr = refusals.Shutdown(ctx)
	}
	p.clientBatcherMu.Lock()
	b := p.clientBatcher
	p.clientBatcherMu.Unlock()
	if b == nil {
		return refusalsErr
	}
	return errors.Join(refusalsErr, b.Shutdown(ctx))
}

// SetClusterID sets the emitting cluster identifier for trigger enrichment.
func (p *Processor) SetClusterID(clusterID string) {
	if strings.TrimSpace(clusterID) == "" {
		return
	}
	p.clusterID = clusterID
}

// SetOwnerTenantID sets the cluster owner tenant for infra event attribution.
func (p *Processor) SetOwnerTenantID(tenantID string) {
	if strings.TrimSpace(tenantID) == "" {
		return
	}
	p.ownerTenantID = tenantID
}

func (p *Processor) ensureTriggerTenantID(trigger *ipcpb.MistTrigger) string {
	if trigger == nil {
		return ""
	}
	if tid := trigger.GetTenantId(); strings.TrimSpace(tid) != "" {
		return tid
	}

	// Some trigger types carry tenant_id only inside the payload; accept/mirror it to the envelope
	// before enforcing the decklog send guard.
	switch tp := trigger.GetTriggerPayload().(type) {
	case *ipcpb.MistTrigger_StreamLifecycleUpdate:
		if tid := strings.TrimSpace(tp.StreamLifecycleUpdate.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_ClientLifecycleUpdate:
		if tid := strings.TrimSpace(tp.ClientLifecycleUpdate.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_ClipLifecycleData:
		if tid := strings.TrimSpace(tp.ClipLifecycleData.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_DvrLifecycleData:
		if tid := strings.TrimSpace(tp.DvrLifecycleData.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_VodLifecycleData:
		if tid := strings.TrimSpace(tp.VodLifecycleData.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_StorageLifecycleData:
		if tid := strings.TrimSpace(tp.StorageLifecycleData.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_StorageSnapshot:
		if tid := strings.TrimSpace(tp.StorageSnapshot.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_ProcessBilling:
		if tid := strings.TrimSpace(tp.ProcessBilling.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	case *ipcpb.MistTrigger_RestreamStatus:
		if tid := strings.TrimSpace(tp.RestreamStatus.GetTenantId()); tid != "" {
			trigger.TenantId = &tid
			return tid
		}
	}

	return ""
}

// assertedTenantConflicts reports whether a node-asserted tenant (from the trigger payload) conflicts with the
// server-resolved resource owner now stamped on the trigger by applyStreamContext. It is a fail-closed DROP
// condition on the payload-trust families: a node must not attribute a resource's events to a tenant that does
// not own it. An empty asserted tenant (nothing claimed) or an empty resolved tenant (resource not resolvable,
// so nothing authoritative to contradict) cannot conflict.
func assertedTenantConflicts(assertedTenant, resolvedTenant string) bool {
	assertedTenant = strings.TrimSpace(assertedTenant)
	resolvedTenant = strings.TrimSpace(resolvedTenant)
	return assertedTenant != "" && resolvedTenant != "" && assertedTenant != resolvedTenant
}

// triggerNamesContent reports whether stream context resolution gave the
// trigger the content identity Periscope keys stream reports by: a stream_id
// for a live stream, or an artifact_hash for non-live content.
func triggerNamesContent(trigger *ipcpb.MistTrigger) bool {
	return strings.TrimSpace(trigger.GetStreamId()) != "" || strings.TrimSpace(trigger.GetArtifactHash()) != ""
}

func (p *Processor) sendTriggerToDecklog(trigger *ipcpb.MistTrigger) error {
	return p.sendTriggerToDecklogContext(context.Background(), trigger)
}

func (p *Processor) sendClientLifecycleBatchToDecklog(trigger *ipcpb.MistTrigger) error {
	ctx, cancel := context.WithTimeout(context.Background(), clientBatchSendTimeout)
	defer cancel()
	return p.sendTriggerToDecklogContext(ctx, trigger)
}

func (p *Processor) sendTriggerToDecklogContext(ctx context.Context, trigger *ipcpb.MistTrigger) error {
	if trigger == nil {
		return fmt.Errorf("nil trigger")
	}

	if p.ensureTriggerTenantID(trigger) == "" {
		if p.metrics != nil && p.metrics.DecklogTriggerSends != nil {
			p.metrics.DecklogTriggerSends.WithLabelValues(control.TriggerTypeLabel(trigger.GetTriggerType()), "tenant_missing").Inc()
		}
		p.logger.WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"node_id":      trigger.GetNodeId(),
		}).Warn("Refusing to send trigger without tenant_id")
		return fmt.Errorf("tenant_id required for trigger type %s", trigger.GetTriggerType())
	}

	if p.metrics != nil && p.metrics.DecklogTriggerSends != nil {
		p.metrics.DecklogTriggerSends.WithLabelValues(control.TriggerTypeLabel(trigger.GetTriggerType()), "attempt").Inc()
	}

	if p.decklogClient == nil {
		if p.metrics != nil && p.metrics.DecklogTriggerSends != nil {
			p.metrics.DecklogTriggerSends.WithLabelValues(control.TriggerTypeLabel(trigger.GetTriggerType()), "client_nil").Inc()
		}
		return fmt.Errorf("%w: decklog client not configured", control.ErrTriggerPublish)
	}

	if err := p.decklogClient.SendTriggerContext(ctx, trigger); err != nil {
		if p.metrics != nil && p.metrics.DecklogTriggerSends != nil {
			p.metrics.DecklogTriggerSends.WithLabelValues(control.TriggerTypeLabel(trigger.GetTriggerType()), "error").Inc()
		}
		return fmt.Errorf("%w: %w", control.ErrTriggerPublish, err)
	}

	if p.metrics != nil && p.metrics.DecklogTriggerSends != nil {
		p.metrics.DecklogTriggerSends.WithLabelValues(control.TriggerTypeLabel(trigger.GetTriggerType()), "success").Inc()
	}
	return nil
}

// observeAbsentResource records a terminal discard separately from delivery errors.
func (p *Processor) observeAbsentResource(trigger *ipcpb.MistTrigger) {
	if p.metrics != nil && p.metrics.AbsentResourceReports != nil {
		p.metrics.AbsentResourceReports.Inc()
	}
	p.logger.WithFields(logging.Fields{"trigger_type": trigger.GetTriggerType(), "node_id": trigger.GetNodeId()}).
		Info("Discarding report for an authoritatively absent resource")
}

func shouldSurfaceDecklogError(trigger *ipcpb.MistTrigger) bool {
	return mist.IsDurableTriggerType(trigger.GetTriggerType())
}

// ProcessTypedTrigger processes a typed protobuf MistTrigger directly
func (p *Processor) ProcessTypedTrigger(trigger *ipcpb.MistTrigger) (string, bool, error) {
	if trigger == nil {
		return "", true, fmt.Errorf("nil trigger")
	}
	switch trigger.GetTriggerPayload().(type) {
	case *ipcpb.MistTrigger_PushRewrite:
		return p.handlePushRewrite(trigger)
	case *ipcpb.MistTrigger_PlayRewrite:
		return p.handlePlayRewrite(trigger)
	case *ipcpb.MistTrigger_StreamSource:
		return p.handleStreamSource(trigger)
	case *ipcpb.MistTrigger_StreamProcess:
		return p.handleStreamProcess(trigger)
	case *ipcpb.MistTrigger_PushOutStart:
		return p.handlePushOutStart(trigger)
	case *ipcpb.MistTrigger_PushEnd:
		return p.handlePushEnd(trigger)
	case *ipcpb.MistTrigger_RestreamStatus:
		return p.handleRestreamStatus(trigger)
	case *ipcpb.MistTrigger_PushInputClose:
		return p.handlePushInputClose(trigger)
	case *ipcpb.MistTrigger_ViewerConnect:
		return p.handleUserNew(trigger)
	case *ipcpb.MistTrigger_ViewerDisconnect:
		return p.handleUserEnd(trigger)
	case *ipcpb.MistTrigger_StreamBuffer:
		return p.handleStreamBuffer(trigger)
	case *ipcpb.MistTrigger_StreamEnd:
		return p.handleStreamEnd(trigger)
	case *ipcpb.MistTrigger_TrackList:
		return p.handleLiveTrackList(trigger)
	case *ipcpb.MistTrigger_RecordingComplete:
		return p.handleRecordingEnd(trigger)
	case *ipcpb.MistTrigger_RecordingSegment:
		return p.handleRecordingSegment(trigger)
	case *ipcpb.MistTrigger_StreamLifecycleUpdate:
		return p.handleStreamLifecycleUpdate(trigger)
	case *ipcpb.MistTrigger_IngestRuntimeAbsent:
		return p.handleIngestRuntimeAbsent(trigger)
	case *ipcpb.MistTrigger_IngestAdmissionAbandoned:
		return p.handleIngestAdmissionAbandoned(trigger)
	case *ipcpb.MistTrigger_ClientLifecycleUpdate:
		return p.handleClientLifecycleUpdate(trigger)
	case *ipcpb.MistTrigger_NodeLifecycleUpdate:
		return p.handleNodeLifecycleUpdate(trigger)
	case *ipcpb.MistTrigger_DvrLifecycleData:
		return p.handleDVRLifecycleData(trigger)
	case *ipcpb.MistTrigger_StorageLifecycleData:
		return p.handleStorageLifecycleData(trigger)
	case *ipcpb.MistTrigger_ProcessBilling:
		return p.handleProcessBilling(trigger)
	case *ipcpb.MistTrigger_RawMistWebhook:
		return p.handleRawMistWebhook(trigger)
	default:
		return "", trigger.GetBlocking(), fmt.Errorf("unsupported trigger payload type")
	}
}

func (p *Processor) handleIngestRuntimeAbsent(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload := trigger.GetIngestRuntimeAbsent()
	if payload == nil || payload.GetLifecycle() == nil || strings.TrimSpace(payload.GetIngestGeneration()) == "" || payload.GetIngestConnectorPid() <= 0 {
		return "", false, fmt.Errorf("ingest runtime absence missing exact generation identity")
	}
	forwarded, ok := proto.Clone(trigger).(*ipcpb.MistTrigger)
	if !ok {
		return "", false, fmt.Errorf("clone ingest runtime absence envelope")
	}
	lifecycle, ok := proto.Clone(payload.GetLifecycle()).(*ipcpb.StreamLifecycleUpdate)
	if !ok {
		return "", false, fmt.Errorf("clone ingest runtime absence lifecycle")
	}
	generation, connectorPID := payload.GetIngestGeneration(), payload.GetIngestConnectorPid()
	lifecycle.IngestGeneration = &generation
	lifecycle.IngestConnectorPid = &connectorPID
	forwarded.TriggerType = "STREAM_LIFECYCLE_UPDATE"
	forwarded.TriggerPayload = &ipcpb.MistTrigger_StreamLifecycleUpdate{StreamLifecycleUpdate: lifecycle}
	return p.handleStreamLifecycleUpdate(forwarded)
}

// handleIngestAdmissionAbandoned ends whatever a PUSH_REWRITE execution minted after its node answered
// it to Mist without an accept. The node is the authenticated control connection, never the payload.
// A malformed report is terminal; a database failure is retried from Helmsman's trigger WAL.
func (p *Processor) handleIngestAdmissionAbandoned(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload := trigger.GetIngestAdmissionAbandoned()
	nodeID := strings.TrimSpace(trigger.GetNodeId())
	triggerUUID := strings.TrimSpace(payload.GetTriggerUuid())
	if nodeID == "" || triggerUUID == "" || payload.GetConnectorPid() <= 0 {
		return "", false, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "abandoned ingest admission missing node, trigger identity, or connector PID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := abandonIngestAdmission(ctx, nodeID, triggerUUID, payload.GetConnectorPid(), p.logger); err != nil {
		return "", false, fmt.Errorf("abandon ingest admission: %w", err)
	}
	return "", false, nil
}

// abandonIngestAdmission is the durable abandonment; tests replace it to observe the dispatch.
var abandonIngestAdmission = control.AbandonIngestAdmission

func (p *Processor) handleRawMistWebhook(trigger *ipcpb.MistTrigger) (string, bool, error) {
	if _, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_RawMistWebhook); !ok {
		return "", false, fmt.Errorf("unexpected payload type for RawMistWebhook: %T", trigger.GetTriggerPayload())
	}
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"source_event_id": trigger.GetRequestId(),
			"error":           err,
		}).Error("Failed to send raw Mist webhook trigger to Decklog")
		if shouldSurfaceDecklogError(trigger) {
			return "", false, err
		}
	}
	return "", false, nil
}

// deliveredMediaContext resolves completed work and lifecycle reports independently
// of admission. Retained identity grants no permission to publish or play more bytes.
func (p *Processor) deliveredMediaContext(ctx context.Context, trigger *ipcpb.MistTrigger, sourceName string) (streamContext, error) {
	parsed := streamident.Parse(sourceName)
	if parsed.Concrete == "" {
		return streamContext{}, errStreamIdentifierNotFound
	}
	var sourceIdentityErr error
	if p.mediaAuthorityStore != nil {
		pair, readErr := p.mediaAuthorityStore.ReadPairByInternalName(ctx, mist.ExtractInternalName(sourceName))
		object := pair.Object.Authority
		if readErr == nil && object.GetTenantId() != "" &&
			((!parsed.IsArtifact() && object.GetLiveStream() != nil) || (parsed.IsArtifact() && object.GetArtifact() != nil)) {
			// Delivered work keeps its resource owner after deletion or expiry.
			// This identity grants no permission to ingest, process or play more bytes.
			info := streamContext{TenantID: object.GetTenantId(), UserID: object.GetUserId(), OriginClusterID: object.GetOriginClusterId(), Source: "local_accounting_identity"}
			if live := object.GetLiveStream(); live != nil {
				info.StreamID = live.GetStreamId()
			}
			if artifact := object.GetArtifact(); artifact != nil {
				info.StreamID = artifact.GetParentStreamId()
				info.ArtifactHash = artifact.GetArtifactHash()
			}
			return p.applyResolvedStreamContext(trigger, sourceName, info), nil
		}
		if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
			sourceIdentityErr = readErr
		}
	}
	var artifactErr error
	if parsed.IsArtifact() {
		if resolver := identity.Default(); resolver != nil {
			id, err := resolver.ResolveArtifact(ctx, parsed.Concrete, "")
			if err == nil && id.TenantID != "" {
				info := streamContext{TenantID: id.TenantID, StreamID: id.StreamID, ArtifactHash: id.ArtifactHash, OriginClusterID: id.OriginClusterID, Source: "identity_" + id.Source}
				return p.applyResolvedStreamContext(trigger, sourceName, info), nil
			}
			artifactErr = err
		}
	}
	info, err := p.applyStreamContextWithContextError(ctx, trigger, sourceName)
	if info.TenantID == "" && sourceIdentityErr != nil {
		return info, sourceIdentityErr
	}
	if info.TenantID == "" && errors.Is(artifactErr, identity.ErrUnavailable) {
		return info, artifactErr
	}
	return info, err
}

// finalReportContext distinguishes exhausted identity from an unavailable authority.
// Durable reports with retained ownership still run their accounting and finalizers,
// but only when the reporting node may report for the owner (see attributeReport).
// A refused report is not reportable; an unverifiable one is a retryable error.
func (p *Processor) finalReportContext(trigger *ipcpb.MistTrigger, name string, scope reportScope, sessionID string) (streamContext, bool, error) {
	sessionCluster := trigger.GetClusterId()
	info, err := p.deliveredMediaContext(context.Background(), trigger, name)
	if info.TenantID != "" {
		attributeErr := attributeNodeReport(p, context.Background(), trigger, sessionCluster, info.TenantID, name, scope, sessionID)
		if errors.Is(attributeErr, errReportRefused) {
			return info, false, nil
		}
		if attributeErr != nil {
			return info, false, attributeErr
		}
		return info, true, nil
	}
	if errors.Is(err, errStreamIdentifierNotFound) {
		p.observeAbsentResource(trigger)
		return info, false, nil
	}
	if err == nil {
		err = errors.New("stream owner unavailable")
	}
	return info, false, fmt.Errorf("resolve final report owner: %w", err)
}

// handleProcessBilling forwards ProcessBillingEvent to Decklog
func (p *Processor) handleProcessBilling(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_ProcessBilling)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for ProcessBilling: %T", trigger.GetTriggerPayload())
	}
	pbill := payload.ProcessBilling
	// Helmsman builds before this release forward the Mist process label
	// "<source>→<sink>" as the stream name.
	sourceName := mist.ProcessSourceStream(pbill.GetStreamName())
	internalName := mist.ExtractInternalName(sourceName)

	// The billing tenant is resource-bound: resolve it from the stream, ALWAYS (even when the sidecar asserted
	// one in the payload), and verify the assertion against the resolved owner. Seed the asserted value so
	// applyStreamContext can detect a conflict; a conflict is a fail-closed drop — mis-billing another tenant
	// is worse than losing one suspect event.
	assertedTenant := strings.TrimSpace(pbill.GetTenantId())
	if assertedTenant != "" {
		trigger.TenantId = &assertedTenant
	}
	sessionCluster := trigger.GetClusterId()
	info, resolveErr := p.deliveredMediaContext(context.Background(), trigger, sourceName)
	if assertedTenantConflicts(assertedTenant, trigger.GetTenantId()) {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"internal_name":   internalName,
			"asserted_tenant": assertedTenant,
			"resolved_tenant": trigger.GetTenantId(),
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping process_billing trigger: asserted tenant conflicts with resolved stream owner")
		return "", false, nil
	}
	if strings.TrimSpace(info.TenantID) == "" {
		if errors.Is(resolveErr, errStreamIdentifierNotFound) {
			p.observeAbsentResource(trigger)
			return "", false, nil
		}
		if resolveErr == nil {
			resolveErr = errors.New("stream owner unavailable")
		}
		return "", false, fmt.Errorf("resolve processing billing owner: %w", resolveErr)
	}
	if err := attributeNodeReport(p, context.Background(), trigger, sessionCluster, info.TenantID, sourceName, processReportScope(sourceName), ""); err != nil {
		if errors.Is(err, errReportRefused) {
			return "", false, nil
		}
		return "", false, err
	}
	resolved := info.TenantID
	pbill.TenantId = &resolved
	if streamID := trigger.GetStreamId(); streamID != "" && (info.StreamID != "" || pbill.StreamId == nil || *pbill.StreamId == "") {
		pbill.StreamId = &streamID
	}

	// Placement on the authenticated envelope is authoritative. The boundary
	// already removes node assertions; always mirror the resolved values so a
	// forged non-empty payload cannot bypass fill-if-empty enrichment.
	pbill.ClusterId = stringPtrIfNotEmpty(trigger.GetClusterId())
	pbill.OriginClusterId = stringPtrIfNotEmpty(trigger.GetOriginClusterId())
	pbill.ControlCellId = stringPtrIfNotEmpty(trigger.GetControlCellId())

	p.logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"process_type":  pbill.GetProcessType(),
		"duration_ms":   pbill.GetDurationMs(),
		"node_id":       trigger.GetNodeId(),
	}).Debug("Processing process_billing trigger")

	// Forward to Decklog
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"error":        err,
		}).Error("Failed to send process billing trigger to Decklog")
		if shouldSurfaceDecklogError(trigger) {
			return "", false, err
		}
	}
	return "", false, nil
}

// ProcessTrigger satisfies the interface but is not used (control server uses ProcessTypedTrigger)
func (p *Processor) ProcessTrigger(triggerType string, rawPayload []byte, nodeID string) (string, bool, error) {
	return "", true, fmt.Errorf("ProcessTrigger not implemented - use ProcessTypedTrigger for fully typed flow")
}

// handleStorageLifecycleData forwards StorageLifecycleData to Decklog
func (p *Processor) handleStorageLifecycleData(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_StorageLifecycleData)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for StorageLifecycleData: %T", trigger.GetTriggerPayload())
	}
	sld := payload.StorageLifecycleData
	sessionCluster := trigger.GetClusterId()
	// The tenant is resource-bound: seed the sidecar's asserted value for verification, then resolve the
	// authoritative owner from the resource key. A mismatch is a fail-closed drop (below).
	assertedTenant := strings.TrimSpace(sld.GetTenantId())
	if assertedTenant != "" {
		trigger.TenantId = &assertedTenant
	}
	var info streamContext
	if sld.InternalName != nil && *sld.InternalName != "" {
		info = p.applyStreamContext(trigger, *sld.InternalName)
	} else if sld.StreamId != nil && *sld.StreamId != "" {
		info = p.applyStreamContext(trigger, *sld.StreamId)
	} else if sld.AssetHash != "" {
		info = p.applyArtifactHashContext(trigger, sld.AssetHash, "")
	}
	if assertedTenantConflicts(assertedTenant, trigger.GetTenantId()) {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"asserted_tenant": assertedTenant,
			"resolved_tenant": trigger.GetTenantId(),
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping storage lifecycle trigger: asserted tenant conflicts with resolved resource owner")
		return "", false, nil
	}
	// FAIL CLOSED on an unverifiable assertion: when the node asserted a tenant but the resource owner cannot be
	// resolved, a conflict check has nothing authoritative to contradict, so the asserted value would ride
	// through unverified and attribute this event to a tenant that may not own the resource. Dropping a suspect
	// best-effort analytics sample is strictly safer than polluting another tenant's rollup (same stance as
	// process_billing). A non-asserted unresolved event carries no tenant and is dropped at send anyway.
	if assertedTenant != "" && strings.TrimSpace(info.TenantID) == "" {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"asserted_tenant": assertedTenant,
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping storage lifecycle trigger: resource owner unresolved; refusing to forward a node-asserted tenant unverified")
		return "", false, nil
	}
	// The resolved owner says nothing about the reporter: a node of a cluster that may not serve this tenant can
	// name its media too. An event that cannot be attributed is dropped like any other best-effort sample.
	if info.TenantID != "" {
		if err := attributeNodeReport(p, context.Background(), trigger, sessionCluster, info.TenantID, sld.GetInternalName(), reportServe, ""); err != nil {
			return "", false, nil //nolint:nilerr // a best-effort analytics event is dropped, not retried
		}
	}
	if sld.StreamId == nil || *sld.StreamId == "" {
		if streamID := trigger.GetStreamId(); streamID != "" {
			sld.StreamId = &streamID
		}
	}
	if info.OriginClusterID != "" {
		sld.OriginClusterId = &info.OriginClusterID
	}

	// Forward to Decklog. These node-originated transitions are edge-cache ANALYTICS
	// (ACTION_CACHED / EVICTED / EVICT_FAILED / SYNC_STARTED) reported best-effort by the sidecar
	// (SendStorageLifecycle, nolint:errcheck) and carry no durable trigger type, so they are not
	// durably-acked and there is nothing to re-drive: a Decklog outage drops only best-effort
	// analytics here. OPERATIONAL storage state (synced / frozen, which drives hasLocalCopy and
	// catalog attribution) is NOT on this path — the freeze/sync completion handlers capture it
	// DURABLY via enqueueArtifactStorageLifecycleTx. The failure is therefore logged, not surfaced.
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"error":        err,
		}).Warn("Failed to send storage lifecycle analytics trigger to Decklog (best-effort; dropped)")
	}
	return "", false, nil
}

// handleDVRLifecycleData forwards DVRLifecycleData to Decklog
func (p *Processor) handleDVRLifecycleData(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_DvrLifecycleData)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for DVRLifecycleData: %T", trigger.GetTriggerPayload())
	}
	dld := payload.DvrLifecycleData
	sessionCluster := trigger.GetClusterId()
	// The tenant is resource-bound: seed the sidecar's asserted value for verification, then resolve the
	// authoritative owner from the resource key (stream name → stream_id → DVR hash). A mismatch is a
	// fail-closed drop (below).
	assertedTenant := strings.TrimSpace(dld.GetTenantId())
	if assertedTenant != "" {
		trigger.TenantId = &assertedTenant
	}
	var info streamContext
	if dld.StreamInternalName != nil && *dld.StreamInternalName != "" {
		normalizedName := mist.ExtractInternalName(*dld.StreamInternalName)
		info = p.applyStreamContext(trigger, normalizedName)
	} else if dld.StreamId != nil && *dld.StreamId != "" {
		// Fallback: resolve tenant/user context from stream_id (UUID)
		info = p.applyStreamContext(trigger, *dld.StreamId)
	} else if dld.DvrHash != "" {
		info = p.applyArtifactHashContext(trigger, dld.DvrHash, "dvr")
	}
	if assertedTenantConflicts(assertedTenant, trigger.GetTenantId()) {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"asserted_tenant": assertedTenant,
			"resolved_tenant": trigger.GetTenantId(),
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping DVR lifecycle trigger: asserted tenant conflicts with resolved resource owner")
		return "", false, nil
	}
	// FAIL CLOSED on an unverifiable assertion (see handleStorageLifecycleData): a node-asserted tenant with an
	// unresolvable resource owner must not be forwarded, or it would attribute this event to a tenant that may
	// not own the DVR.
	if assertedTenant != "" && strings.TrimSpace(info.TenantID) == "" {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"asserted_tenant": assertedTenant,
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping DVR lifecycle trigger: resource owner unresolved; refusing to forward a node-asserted tenant unverified")
		return "", false, nil
	}
	// The resolved owner says nothing about the reporter: a node of a cluster that may not serve this tenant can
	// name its media too. An event that cannot be attributed is dropped like any other best-effort sample.
	if info.TenantID != "" {
		if err := attributeNodeReport(p, context.Background(), trigger, sessionCluster, info.TenantID, dld.GetStreamInternalName(), reportServe, ""); err != nil {
			return "", false, nil //nolint:nilerr // a best-effort analytics event is dropped, not retried
		}
	}
	if dld.StreamId == nil || *dld.StreamId == "" {
		if streamID := trigger.GetStreamId(); streamID != "" {
			dld.StreamId = &streamID
		}
	}

	// Forward to Decklog
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"trigger_type": trigger.GetTriggerType(),
			"dvr_hash":     dld.GetDvrHash(),
			"error":        err,
		}).Error("Failed to send DVR lifecycle trigger to Decklog")
	}
	return "", false, nil
}

// ingestPlacementErrorCode separates a placement policy refusal, which is
// terminal for this publisher and node, from an observation, timing or
// revalidation failure, which the publisher's reconnect resolves.
func ingestPlacementErrorCode(err error) ipcpb.IngestErrorCode {
	if errors.Is(err, mist.ErrUnsupportedIngestProtocol) || errors.Is(err, federation.ErrProtocolNotOffered) ||
		errors.Is(err, balancer.ErrPlacementAuthorityDenied) {
		return ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED
	}
	// Churn and dependency failures are not evidence that a deadline expired.
	// Joined fetch errors still retain a real context deadline when one did.
	if errors.Is(err, context.DeadlineExceeded) {
		return ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.PermissionDenied:
			return ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED
		case codes.DeadlineExceeded:
			return ipcpb.IngestErrorCode_INGEST_ERROR_TIMEOUT
		}
	}
	return ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL
}

// handlePushRewrite processes PUSH_REWRITE trigger (blocking)
func ingestErrorCodeForStreamKeyRejection(reason commodorepb.StreamKeyRejectionReason) ipcpb.IngestErrorCode {
	switch reason {
	case commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_NON_PUSH_MODE,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_PROTOCOL_NOT_SUPPORTED,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_ACCOUNT_UNVERIFIED:
		// The IPC contract has no separate policy/protocol denial codes. These are
		// terminal admission denials, so retain the terminal invalid-request code
		// while preserving Commodore's specific message.
		return ipcpb.IngestErrorCode_INGEST_ERROR_INVALID_STREAM_KEY
	case commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_USER_INACTIVE,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED:
		return ipcpb.IngestErrorCode_INGEST_ERROR_ACCOUNT_SUSPENDED
	case commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_BALANCE_NEGATIVE,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_GRANT_EXPIRED:
		return ipcpb.IngestErrorCode_INGEST_ERROR_PAYMENT_REQUIRED
	case commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_DUPLICATE_INGEST:
		return ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST
	case commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED:
		return ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED
	case commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY,
		commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_UNSPECIFIED:
		return ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL
	default:
		return ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL
	}
}

// ingestSessionPersistReserve is the part of the PUSH_REWRITE budget kept for
// the cell's own session mint and source projection, which decide admission.
const ingestSessionPersistReserve = time.Second

// admissionReserveContext derives a context that ends reserve before ctx's
// deadline, so a step that may wait on a central service leaves that much of
// the budget to the steps after it. A ctx without a deadline is not shortened.
func admissionReserveContext(ctx context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

func (p *Processor) handlePushRewrite(trigger *ipcpb.MistTrigger) (string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), mist.PublisherResponseTimeout)
	defer cancel()
	return p.ProcessPublisher(ctx, trigger)
}

// PublisherAdmissionEnabled gates the node-session capability until the cell
// database supports atomic prepare and confirm.
func (p *Processor) PublisherAdmissionEnabled() bool { return p.publisherAdmissions != nil }

// Atomic generations require schema-4 cell readiness and an edge that durably
// settles definitive post-lease denials. Older edges require synchronous cleanup.
func (p *Processor) publisherRepositoryFor(ctx context.Context, local localIngestAuthority) *control.PublisherAdmissionRepository {
	if control.PublisherSettlementRequiresCompatibility(ctx) {
		return nil
	}
	if !local.object.IngestReady || !local.tenant.IngestReady || local.object.Authority.GetSchemaVersion() < sharedauthority.PublisherAdmissionSchemaVersion || local.tenant.Authority.GetSchemaVersion() < sharedauthority.PublisherAdmissionSchemaVersion || local.object.Authority.GetLiveStream().GetPublisherConfigurationVersion() < 1 {
		return nil
	}
	return p.publisherAdmissions
}

// ProcessPublisher uses the caller's useful response lifetime for all work
// specific to this publisher. Shared authority fills own their bounded lifetime.
func (p *Processor) ProcessPublisher(ctx context.Context, trigger *ipcpb.MistTrigger) (_ string, _ bool, retErr error) {
	started := time.Now()
	defer func() { control.ObservePublisherAdmissionPhase("total", started, retErr) }()
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_PushRewrite)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for PushRewrite: %T", trigger.GetTriggerPayload())
	}
	pushRewrite := payload.PushRewrite
	// Every refusal is counted per publisher network, observed protocol and
	// reason. The tenant is named only once a stream key validated to it, so
	// a guessed or rejected key never attributes a refusal to an account.
	refusalTenantID := ""
	defer func() {
		if retErr != nil {
			p.getIngestRefusals().Record(pushRewrite.GetHostname(), pushRewrite.GetObservedConnector(), retErr, refusalTenantID)
			abuse.RecordPublishRefusal(ingestRefusalReason(retErr), refusalTenantID)
		}
	}()
	p.logger.WithFields(logging.Fields{
		// The Mist stream name on PUSH_REWRITE *is* the publishing credential,
		// so it is logged only as a stable non-reversible tag.
		"stream_key": logging.RedactSecret(pushRewrite.GetStreamName()),
		"node_id":    trigger.GetNodeId(),
		// push_url embeds the same credential as the stream name.
		"push_url": logging.RedactSecret(pushRewrite.GetPushUrl()),
		"hostname": pushRewrite.GetHostname(),
	}).Debug("Processing PUSH_REWRITE trigger")

	// Mist's X-Trigger-UUID identifies THIS TRIGGER EXECUTION — stable across
	// Mist's own retries of it, minted afresh when a publisher reconnects. That
	// is exactly the identity an admission needs: a re-delivery resolves to the
	// same session, and a reconnect is a new one. It is used here as an opaque
	// admission token and becomes the owner of the placement claim, so only an
	// attempt Commodore told "you took it" may later give it back. It is NOT a
	// connector or connection identity; nothing may treat it as one.
	//
	// Checked BEFORE validation, because validation is what takes the claim. A
	// push with no connection identity is rejected by the durable session mint
	// anyway; letting it claim first would leave placement owned by nobody, and
	// an unowned claim can only expire — it holds the stream for the rest of the
	// lease window. Mist sends X-Trigger-UUID on every trigger, so an absent one
	// is a malformed or non-Mist request.
	claimToken := strings.TrimSpace(pushRewrite.GetTriggerUuid())
	if claimToken == "" {
		p.logger.WithField("node_id", trigger.GetNodeId()).
			Error("PUSH_REWRITE has no Mist trigger UUID; denying before placement is claimed")
		return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "push rewrite missing trigger identity")
	}
	if claimToken != pushRewrite.GetTriggerUuid() {
		return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "push rewrite trigger identity must be canonical")
	}
	// A blocked publisher network is refused before the stream key is
	// resolved, so it claims no placement and reaches no tenant.
	if entryID, blocked := p.blocklist.BlockedPublisher(pushRewrite.GetHostname()); blocked {
		p.blockedPublishLog.warn(entryID+" "+sharedmw.IPAuditPrefix(pushRewrite.GetHostname()), p.logger.WithFields(logging.Fields{
			"publisher_address":  pushRewrite.GetHostname(),
			"blocklist_entry_id": entryID,
			"connector":          ingestEventProtocol(pushRewrite.GetObservedConnector()),
			"stream_key":         logging.RedactSecret(pushRewrite.GetStreamName()),
			"node_id":            trigger.GetNodeId(),
		}), "Refused publish from a blocked network")
		return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_BLOCKED, "publishing from this network is not allowed").
			WithCause(ingesterrors.CauseBlockedNetwork)
	}
	// Cold-authority fetch and admission share the trigger's overall budget,
	// not the shorter individual capacity-operation budget.
	admissionCtx := control.MediaRequestContext(ctx, "mist_push_rewrite")
	authorityStarted := time.Now()
	localValidation, localAuthority, localFound, localErr := p.resolveReadyLocalIngest(admissionCtx, pushRewrite.GetStreamName(), trigger.GetNodeId(), claimToken)
	control.ObservePublisherAdmissionPhase("authority_preflight", authorityStarted, localErr)
	if localErr != nil {
		if IsLocalAuthorityDenied(localErr) || IsLocalAuthorityExpired(localErr) {
			return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "local ingest authority unavailable")
		}
		p.logger.WithError(localErr).WithField("stream_key", logging.RedactSecret(pushRewrite.GetStreamName())).Warn("Local ingest projection unavailable; using connected admission")
		localValidation = nil
		localAuthority = localIngestAuthority{}
		localFound = false
	}

	admissionRepository := p.publisherRepositoryFor(admissionCtx, localAuthority)

	// Admission runs in three steps, in this order for two reasons that pull
	// against each other: the cluster to claim depends on the connection's
	// existing session, and reading that session must be tenant-scoped — but the
	// tenant is only known from the stream key.
	//
	//  1. Resolve the tenant WITHOUT claiming.
	//  2. Read this connection's open session, scoped to that tenant.
	//  3. Claim, under the cluster the session was admitted into.
	//
	// Reading the session before resolving the tenant would mean reading across
	// tenants, and claiming before that read could be checked — placement taken
	// under a foreign session's cluster before the mismatch is even visible.
	var identity *commodorepb.ValidateStreamKeyResponse
	var err error
	usedLocalIdentity := false
	usedOutageIdentity := false
	// Signed identity and mutable ownership have different authorities. A ready
	// pair resolves identity locally; it still needs a global placement claim.
	//
	// Each Commodore call here is one attempt of at most 1 s behind the
	// process-wide outage backoff, so an unreachable Commodore leaves most of
	// the admission budget to the signed outage owner path below.
	commodoreOutage := p.CommodoreOutageBackoff()
	if localFound && localValidation != nil && (!localValidation.GetValid() || admissionRepository != nil) {
		identity = localValidation
		usedLocalIdentity = true
	} else if p.commodoreClient != nil {
		err = commodoreOutage.Call(admissionCtx, func(callCtx context.Context) error {
			var callErr error
			identity, callErr = p.commodoreClient.ValidateStreamKeyAsService(callCtx, pushRewrite.GetStreamName())
			return callErr
		})
	}
	if err != nil || identity == nil {
		if localValidation != nil && localValidation.GetValid() {
			identity = localValidation
			usedLocalIdentity = true
			usedOutageIdentity = true
		} else {
			p.logger.WithFields(logging.Fields{
				"stream_key": logging.RedactSecret(pushRewrite.GetStreamName()),
				"error":      err,
			}).Error("Failed to validate stream key with Commodore")
			return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "failed to validate stream key")
		}
	}
	if !identity.Valid {
		message := identity.Error
		if message == "" {
			message = "invalid stream key"
		}
		return "", true, ingesterrors.New(ingestErrorCodeForStreamKeyRejection(identity.GetRejectionReason()), message)
	}
	refusalTenantID = identity.GetTenantId()
	// The control plane validated a key this cell holds no authority for: a
	// stream nobody has used for a while. Its authority is asked for now, because
	// placement admission further down decides on the local pair alone.
	//
	// The wait is one bounded Commodore call, and none inside the outage
	// backoff; a fetch that outlives it still applies for the publisher's retry.
	if !localFound && !usedLocalIdentity && !commodoreOutage.InOutage() {
		fetchCtx, cancelFetch := context.WithTimeout(admissionCtx, federation.AdmissionCallTimeout)
		p.fetchLocalIngestAuthority(fetchCtx, identity.GetStreamId())
		cancelFetch()
	}

	// An existing session's cluster outranks the node's present registration:
	// this is a re-fire of a connection already admitted somewhere, and its
	// session is permanently bound to that cluster, so claiming anywhere else
	// would record placement the session can never match.
	//
	// Only "no session exists" falls through to node attribution. A FAILED
	// lookup is not evidence of absence — falling back would claim the node's
	// current cluster for a connection bound to another. Retryable; the next
	// PUSH_REWRITE re-asks.
	sessionClusterID := localAuthority.sessionClusterID
	var sessionErr error
	if !localAuthority.sessionChecked {
		sessionClusterID, sessionErr = control.OpenIngestSessionCluster(admissionCtx, identity.GetTenantId(), trigger.GetNodeId(), claimToken)
	}
	if sessionErr != nil {
		p.logger.WithError(sessionErr).WithField("node_id", trigger.GetNodeId()).
			Error("PUSH_REWRITE: open-session cluster lookup failed; denying (retryable) rather than claiming a possibly-wrong cluster")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest session lookup unavailable")
	}
	ingestClusterID := sessionClusterID
	if ingestClusterID == "" {
		// New connection: attribution is required, because an unattributed node
		// cannot be entitlement-checked and claiming for it would name a cluster
		// the publisher is not on. Retryable — attribution recovers when
		// Quartermaster does or when the node's next heartbeat lands.
		ingestClusterID = p.ingestClusterIDForNode(admissionCtx, trigger.GetNodeId())
	}
	if ingestClusterID == "" {
		p.logger.WithField("node_id", trigger.GetNodeId()).
			Error("PUSH_REWRITE: publishing node has no attributable media cluster; denying (retryable)")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "node cluster attribution unavailable")
	}
	if sessionClusterID == "" && localValidation.GetValid() && publisherHardPolicyDenied(localAuthority, ingestClusterID, trigger.GetNodeId(), time.Now()) {
		p.logger.WithFields(logging.Fields{"node_id": trigger.GetNodeId(), "trigger_uuid": claimToken, "stream_id": identity.GetStreamId(), "phase": "preclaim", "reason": "policy_denied"}).Info("Publisher denied before lease acquisition")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED, "publisher is not permitted on this node by placement policy")
	}
	// A new publisher consumes one of this replica's guaranteed placement-renewal slots. Existing
	// sessions retry without reserving again. The in-flight reservation closes concurrent bursts before
	// the source enters LocallyPublishedStreams.
	if sessionClusterID == "" {
		releaseAdmissionSlot, reserveErr := control.ReserveLocalIngestAdmission(streamident.MaxPublishersPerFoghorn)
		if reserveErr != nil {
			p.logger.WithError(reserveErr).WithField("capacity", streamident.MaxPublishersPerFoghorn).Error("PUSH_REWRITE denied: Foghorn cannot guarantee placement renewal")
			return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest replica at publisher capacity")
		}
		defer releaseAdmissionSlot()
	}

	if admissionRepository != nil && localValidation.GetValid() {
		// Cluster-specific limits and resource attribution follow the lease's
		// actual destination, which may differ from the signed outage owner.
		localValidation.TenantResourceLimits = localTenantResourceLimits(localAuthority.tenant.Authority, ingestClusterID)
		localValidation.OriginClusterId = proto.String(ingestClusterID)
	}
	var streamValidation *commodorepb.ValidateStreamKeyResponse
	publishedLease := false
	usedLocalAdmission := usedOutageIdentity
	if !usedOutageIdentity && p.commodoreClient != nil {
		leaseStarted := time.Now()
		claimClient := publisherClaimClient{client: p.commodoreClient, backoff: commodoreOutage}
		err = func() error {
			var callErr error
			if admissionRepository != nil && localValidation.GetValid() {
				leaseRequest, requestErr := publisherLeaseRequest(localAuthority, identity, p.mediaAuthorityStore.CellID(), ingestClusterID, trigger.GetNodeId(), claimToken)
				if requestErr != nil {
					return requestErr
				}
				refresh := func(refreshCtx context.Context, pair [][]byte) (*commodorepb.PublisherLeaseRequest, *commodorepb.ValidateStreamKeyResponse, error) {
					if applyErr := p.applyPublisherAuthorityPair(refreshCtx, pair, identity.GetTenantId(), identity.GetStreamId()); applyErr != nil {
						return nil, nil, applyErr
					}
					validation, current, found, readErr := p.readReadyLocalIngest(refreshCtx, pushRewrite.GetStreamName(), trigger.GetNodeId(), claimToken)
					if readErr != nil {
						return nil, nil, readErr
					}
					if !found {
						return nil, &commodorepb.ValidateStreamKeyResponse{Valid: false, Error: "invalid stream key", RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY}, nil
					}
					if validation == nil {
						return nil, nil, control.ErrPublisherAuthorityStale
					}
					if !validation.GetValid() {
						return nil, validation, nil
					}
					if p.publisherRepositoryFor(refreshCtx, current) == nil {
						return nil, nil, control.ErrPublisherAuthorityStale
					}
					validation.TenantResourceLimits = localTenantResourceLimits(current.tenant.Authority, ingestClusterID)
					validation.OriginClusterId = proto.String(ingestClusterID)
					next, buildErr := publisherLeaseRequest(current, validation, p.mediaAuthorityStore.CellID(), ingestClusterID, trigger.GetNodeId(), claimToken)
					if buildErr != nil {
						return nil, nil, buildErr
					}
					localValidation, localAuthority = validation, current
					if sessionClusterID == "" && publisherHardPolicyDenied(current, ingestClusterID, trigger.GetNodeId(), time.Now()) {
						return nil, nil, errPublisherHardPolicyDenied
					}
					return next, validation, nil
				}
				streamValidation, callErr = control.ClaimPublishedIngestPlacement(admissionCtx, claimClient, leaseRequest, localValidation, trigger.GetNodeId(), p.logger, refresh)
				publishedLease = callErr == nil
				return callErr
			}
			if p.publisherAdmissions != nil && !control.PublisherSettlementRequiresCompatibility(admissionCtx) {
				streamValidation, callErr = control.ClaimExecutedIngestPlacement(admissionCtx, claimClient, pushRewrite.GetStreamName(), identity.GetTenantId(), identity.GetInternalName(), trigger.GetNodeId(), ingestClusterID, claimToken, trigger.GetControlCellId(), p.logger)
			} else {
				streamValidation, callErr = control.ClaimIngestPlacement(admissionCtx, claimClient, pushRewrite.GetStreamName(),
					identity.GetTenantId(), identity.GetInternalName(), trigger.GetNodeId(), ingestClusterID, claimToken, p.logger)
			}
			return callErr
		}()
		control.ObservePublisherAdmissionPhase("lease", leaseStarted, err)
	}
	if errors.Is(err, errPublisherHardPolicyDenied) {
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED, "publisher is not permitted on this node by placement policy")
	}
	if recoveryErr, incomplete := errors.AsType[*control.IngestClaimRecoveryError](err); incomplete {
		p.logger.WithError(recoveryErr).WithField("node_id", trigger.GetNodeId()).Warn("Publisher ownership recovery incomplete")
		return "", true, ingesterrors.New(ingestPlacementErrorCode(recoveryErr), "publisher ownership recovery is temporarily unavailable")
	}
	if dvrpolicy.IsRecordingPolicyPending(err) {
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "Recording settings are still being applied. Please retry shortly.")
	}
	if errors.Is(err, control.ErrPublisherAuthorityStale) {
		p.mediaAuthorityStore.RefreshAuthorityAsync(localauthority.AuthorityLookup{InternalName: identity.GetInternalName()})
		p.logger.WithFields(logging.Fields{"node_id": trigger.GetNodeId(), "trigger_uuid": claimToken, "stream_id": identity.GetStreamId(), "phase": "lease", "reason": "authority_stale", "tenant_authority_version": localAuthority.tenant.Version, "object_authority_version": localAuthority.object.Version}).Warn("Publisher authority synchronization incomplete")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "publisher authority is changing; refresh is pending")
	}
	if err != nil || streamValidation == nil {
		if localValidation == nil || !localValidation.GetValid() || (err != nil && !federation.CentralUnreachable(err)) {
			p.logger.WithFields(logging.Fields{
				"stream_key": logging.RedactSecret(pushRewrite.GetStreamName()),
				"error":      err,
			}).Error("Failed to validate stream key with Commodore and no ready local authority exists")
			return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "failed to validate stream key")
		}
		streamValidation = localValidation
		usedLocalAdmission = true
	}
	if usedLocalAdmission && !localOutageIngestAllowed(localAuthority, ingestClusterID) {
		owner := ""
		if localAuthority.object.Authority != nil && localAuthority.object.Authority.GetLiveStream() != nil {
			owner = localAuthority.object.Authority.GetLiveStream().GetOutageIngestClusterId()
		}
		p.logger.WithFields(logging.Fields{"ingest_cluster_id": ingestClusterID, "outage_owner_cluster_id": owner}).Warn("Rejecting outage ingest outside signed owner cluster")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INVALID_STREAM_KEY, "stream is not authorized for outage ingest on this cluster")
	}

	if !usedLocalAdmission && streamValidation.GetValid() && streamValidation.GetPublisherExecutionFenced() && streamValidation.GetPublisherLeaseEpoch() > 0 {
		publishedLease = true
	}

	// Compatibility admissions return their own newly acquired lease on denial.
	// Atomic admissions settle through the edge WAL and durable recovery, so an
	// unknown acquisition or confirmation cannot delay the edge response.

	admitted := false
	defer func() {
		if admissionRepository != nil || admitted || retErr == nil || !streamValidation.GetClaimAcquired() {
			return
		}
		p.releaseActiveIngestPlacement(ingestClusterID, streamValidation.GetTenantId(), streamValidation.GetInternalName(), claimToken)
	}()

	// The claiming call re-checks everything the identity call did, so a stream
	// deleted or suspended between the two is caught here.
	if !streamValidation.Valid {
		message := streamValidation.Error
		if message == "" {
			message = "invalid stream key"
		}
		return "", true, ingesterrors.New(ingestErrorCodeForStreamKeyRejection(streamValidation.GetRejectionReason()), message)
	}
	if !usedLocalAdmission && !usedLocalIdentity {
		p.promoteLocalIngestIfMatching(admissionCtx, pushRewrite.GetStreamName(), ingestClusterID, streamValidation)
	}
	// Final publisher admission runs after the claim so a policy denial releases
	// it through the deferred release above. The protocol is Mist's observed
	// connector, never the publisher-controlled push URL. Ownership this trigger
	// already proved is handed over so placement does not ask Commodore again:
	// the claim Commodore reserved for this connection on ingestClusterID, or
	// ingestClusterID verified above as the signed outage owner. A valid answer
	// without a reservation (a re-fire refreshing its own claim) proves no
	// claim by itself, so placement reads the lease once.
	var ownership federation.PlacementIngestOwnership
	switch {
	case usedLocalAdmission:
		ownership = federation.PlacementIngestOwnership{Cluster: ingestClusterID, Source: federation.PlacementIngestOwnershipOutageOwner}
	case streamValidation.GetClaimAcquired() || (publishedLease && streamValidation.GetValid()):
		ownership = federation.PlacementIngestOwnership{Cluster: ingestClusterID, Source: federation.PlacementIngestOwnershipClaim}
	}
	placementDecision, placementErr := p.checkIngestPlacement(admissionCtx, streamValidation.GetTenantId(), streamValidation.GetInternalName(), ingestClusterID, trigger.GetNodeId(),
		pushRewrite.GetObservedConnector(), pushRewrite.GetHostname(), ownership)
	if placementErr != nil {
		code := ingestPlacementErrorCode(placementErr)
		p.logger.WithError(placementErr).WithFields(logging.Fields{"node_id": trigger.GetNodeId(), "ingest_cluster_id": ingestClusterID, "error_code": code.String()}).Warn("PUSH_REWRITE refused by ingest placement")
		if errors.Is(placementErr, federation.ErrProtocolNotOffered) {
			return "", true, ingesterrors.New(code, "publishing protocol not offered by this node")
		}
		if code == ipcpb.IngestErrorCode_INGEST_ERROR_PLACEMENT_DENIED {
			return "", true, ingesterrors.New(code, "publisher is not permitted on this node by placement policy")
		}
		if errors.Is(placementErr, localauthority.ErrAuthorityFetchFailed) {
			return "", true, ingesterrors.New(code, "stream authority has not reached this cell yet; retry")
		}
		return "", true, ingesterrors.New(code, "ingest placement is temporarily unavailable; retry")
	}
	if admissionRepository != nil && localValidation.GetValid() && (placementDecision.TenantAuthorityVersion != localAuthority.tenant.Version || placementDecision.ObjectAuthorityVersion != localAuthority.object.Version || placementDecision.ObjectID != localAuthority.object.AuthorityID) {
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "publisher authority changed while checking placement; retry")
	}
	ingestBandwidthID := "ingest:" + streamValidation.InternalName
	bandwidthAllowed, bandwidthErr := state.DefaultManager().ReserveNodeBandwidth(admissionCtx, ingestBandwidthID, trigger.GetNodeId(), streamValidation.InternalName, state.BandwidthIngress, capacity.DefaultIngestEstimate)
	if bandwidthErr != nil || !bandwidthAllowed {
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "node ingress capacity exhausted; retry another node")
	}
	defer func() {
		if !admitted {
			releaseCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if releaseErr := state.DefaultManager().ReleasePendingNodeBandwidth(releaseCtx, ingestBandwidthID, trigger.GetNodeId()); releaseErr != nil {
				p.logger.WithError(releaseErr).Warn("Could not release refused ingest bandwidth")
			}
		}
	}()
	liveProcessesJSON := streamValidation.GetProcessesJson()
	if liveProcessesJSON != "" {
		// Gateway discovery never takes the budget the session mint and
		// projection below need; without an answer in time the last known
		// gateways, else local MistProcAV, process the stream.
		discoveryCtx, cancelDiscovery := admissionReserveContext(admissionCtx, ingestSessionPersistReserve)
		liveProcessesJSON = p.ApplyLivepeerBroadcastersContext(discoveryCtx, liveProcessesJSON)
		cancelDiscovery()
		liveProcessesJSON = p.ApplyLivepeerWorkload(liveProcessesJSON, mist.WorkloadLive)
	}

	// Check if tenant is suspended (prepaid balance < -$10)
	// Reject new ingests for suspended tenants
	if streamValidation.IsSuspended {
		p.logger.WithFields(logging.Fields{
			"stream_key": logging.RedactSecret(pushRewrite.GetStreamName()),
			"tenant_id":  streamValidation.TenantId,
		}).Warn("Rejecting ingest: tenant suspended due to negative balance")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_ACCOUNT_SUSPENDED, "account suspended - please top up your balance")
	}

	// Check if balance is negative (balance <= 0, but not yet suspended)
	// Return 402-style error for new ingests requiring payment
	if streamValidation.IsBalanceNegative {
		p.logger.WithFields(logging.Fields{
			"stream_key": logging.RedactSecret(pushRewrite.GetStreamName()),
			"tenant_id":  streamValidation.TenantId,
		}).Warn("Rejecting ingest: insufficient balance (402 Payment Required)")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_PAYMENT_REQUIRED, "payment required - please top up your balance")
	}

	// Load-aware free-tier admission: if the tenant has exhausted a free-tier
	// allowance (delivered_minutes today) AND the cluster is under load, deny
	// new ingest so paying tenants keep capacity. Idle clusters keep admitting
	// over-allowance free tenants — exhaustion alone is not a hard cap.
	// Active streams are never killed here; only new PUSH_REWRITE is gated.
	if reason, blocked := p.evaluateFreeTierAdmission(streamValidation, ingestClusterID); blocked {
		p.logger.WithFields(logging.Fields{
			"stream_key": logging.RedactSecret(pushRewrite.GetStreamName()),
			"tenant_id":  streamValidation.TenantId,
			"reason":     reason,
		}).Warn("Rejecting ingest: free-tier allowance exhausted under cluster load")
		return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_FREE_TIER_EXHAUSTED, reason)
	}

	// Legacy admissions use the peer hint as a duplicate backstop. A strict
	// global lease already serialized ownership across cells: an old peer
	// advertisement must not veto the publisher that now holds that lease.
	if p.peerNotifier != nil && (!publishedLease || streamValidation.GetPublisherLeaseEpoch() <= 0) {
		if remoteCluster, ok := p.peerNotifier.IsStreamLiveOnPeer(admissionCtx, streamValidation.InternalName, streamValidation.TenantId); ok {
			p.logger.WithFields(logging.Fields{
				"internal_name":  streamValidation.InternalName,
				"remote_cluster": remoteCluster,
			}).Warn("Rejecting duplicate ingest — stream already live on peer cluster")
			return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST, "stream already live on cluster "+remoteCluster)
		}
	}

	// Admission requires the shared registry projection. The database decides which publisher
	// generation is current; the registry exposes only that confirmed winner to routing and drains
	// any replaced node. A missing registry is a bootstrap failure and must deny the push.
	registry := control.StreamRegistryInstance
	if registry == nil {
		p.logger.WithFields(logging.Fields{
			"internal_name":  streamValidation.GetInternalName(),
			"candidate_node": trigger.GetNodeId(),
		}).Error("Refusing ingest: stream registry not initialized")
		return "", true, ingesterrors.New(
			ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL,
			"ingest admission unavailable",
		)
	}
	// Every accepted PUSH_REWRITE is bound to its Mist connector PID (X-PID). Mist stamps it
	// on every trigger, so a missing PID is a malformed/non-Mist push with no session
	// identity to fence source presence — fail closed before touching the registry rather
	// than admit an unfenceable publisher.
	connectorPID := pushRewrite.GetPid()
	if connectorPID <= 0 {
		p.logger.WithField("internal_name", streamValidation.GetInternalName()).
			Error("PUSH_REWRITE has no Mist connector PID; denying (fail closed)")
		return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest identity missing")
	}
	recording := streamValidation.IsRecordingEnabled
	var ingestGeneration string
	publisherRuntime := "live+" + streamValidation.GetInternalName()
	var runtimeBinding control.PublisherRuntimeBinding
	var preparedPublisher control.PreparedPublisherAdmission
	var publisherRequest control.IngestSessionRequest
	var dvrReq *sharedpb.StartDVRRequest

	// resumedProjection: this trigger's generation was already projected and confirmed — a
	// blocking-trigger retry whose first accept response was lost. The once-only admission effects
	// (push-target activation, prior-owner drain, federation live broadcast) are owned by the
	// durable per-generation obligation persisted with the confirmation and applied by the
	// admission-effects worker — never by this goroutine — so a retry has nothing to re-run or
	// skip for them. The flag only gates the fast-path DVR dispatch (the durable dvr_intent +
	// DVRIntentRecovery own the crash story) and the Decklog ingest event is re-sent on every pass
	// with a deterministic event_id (the generation), deduplicated downstream. The idempotent state
	// refreshes (inputs, capacity, identity mirror, stream cache) always re-run so a cache-cold
	// replica handling the retry still repairs its local view.
	resumedProjection := false

	// Enrich + redact the trigger BEFORE the mint: the admission's Decklog ingest event is part of
	// the durable admission-effect obligation, so its final (geo-enriched, credential-redacted)
	// bytes must exist when the projection confirmation persists the intent. Pure trigger
	// mutations — no side effects — so running them ahead of a possible deny is harmless.
	// The observed connector is attested by Mist; an encoder controls its push URL.
	protocol := ingestEventProtocol(pushRewrite.GetObservedConnector())

	// Get geographic data from node configuration
	var latitude, longitude *float64
	var location string
	var nodeBucket *ipcpb.GeoBucket
	if nodeConfig := p.getNodeConfig(trigger.GetNodeId()); nodeConfig != nil {
		if nodeConfig.Latitude != 0 {
			latitude = &nodeConfig.Latitude
		}
		if nodeConfig.Longitude != 0 {
			longitude = &nodeConfig.Longitude
		}
		if nodeConfig.Location != "" {
			location = nodeConfig.Location
		}
		if b, centLat, centLon, ok := geo.Bucket(nodeConfig.Latitude, nodeConfig.Longitude); ok {
			nodeBucket = b
			latitude = &centLat
			longitude = &centLon
		}
	}

	// Enrich the existing MistTrigger with geo data and forward to Decklog
	// The PUSH_REWRITE trigger payload already contains all the stream ingest data
	pushRewrite.Protocol = &protocol
	pushRewrite.NodeId = &trigger.NodeId
	if latitude != nil {
		pushRewrite.Latitude = latitude
	}
	if longitude != nil {
		pushRewrite.Longitude = longitude
	}
	if nodeBucket != nil {
		pushRewrite.NodeBucket = nodeBucket
	}
	if location != "" {
		pushRewrite.Location = &location
	}

	// GeoIP enrich publisher location from hostname (encoder IP)
	if p.geoipClient != nil {
		if geoData := p.geoipClient.Lookup(pushRewrite.GetHostname()); geoData != nil {
			if geoData.CountryCode != "" {
				pushRewrite.PublisherCountryCode = &geoData.CountryCode
			}
			if geoData.City != "" {
				pushRewrite.PublisherCity = &geoData.City
			}
			if b, centLat, centLon, ok := geo.Bucket(geoData.Latitude, geoData.Longitude); ok {
				pushRewrite.PublisherBucket = b
				pushRewrite.PublisherLatitude = &centLat
				pushRewrite.PublisherLongitude = &centLon
			}
		}
	}

	// Resolve the credential out of the payload before it leaves the process.
	//
	// On PUSH_REWRITE the stream name Mist reports is the publishing key (it is
	// what ValidateStreamKey above was given), and the push URL embeds it.
	// Decklog persists this payload into ClickHouse, so forwarding it verbatim
	// would write a credential into request_url and the serialized event data.
	//
	// The substituted name is the same "live+<internal>" this handler returns to
	// Mist, which is also what Periscope needs: it derives internal_name from
	// this field with ExtractInternalName, so a bare key would be recorded as
	// the stream's identity and would not match the stream's later events.
	publishedKey := pushRewrite.GetStreamName()
	pushRewrite.StreamName = "live+" + streamValidation.InternalName
	if pushURL := pushRewrite.GetPushUrl(); pushURL != "" {
		pushRewrite.PushUrl = redactStreamKeyInURL(pushURL, publishedKey)
	}

	// The admission effect owns delivery of the PUSH_REWRITE analytics event,
	// so its serialized trigger must already contain the resolved identity.
	// Enrich before minting/persisting that obligation; mutations made after
	// proto.Marshal are invisible to the durable Decklog payload.
	if streamValidation.TenantId != "" {
		trigger.TenantId = &streamValidation.TenantId
	}
	if streamValidation.UserId != "" {
		trigger.UserId = &streamValidation.UserId
	}
	if streamValidation.StreamId != "" {
		trigger.StreamId = &streamValidation.StreamId
		streamID := streamValidation.StreamId
		pushRewrite.StreamId = &streamID
	}
	if originClusterID := streamValidation.GetOriginClusterId(); originClusterID != "" {
		trigger.OriginClusterId = &originClusterID
	}
	if originClusterID := streamValidation.GetOriginClusterId(); originClusterID != "" &&
		(trigger.ClusterId == nil || strings.TrimSpace(trigger.GetClusterId()) == "" || strings.TrimSpace(trigger.GetClusterId()) == strings.TrimSpace(p.clusterID)) {
		trigger.ClusterId = &originClusterID
	} else if (trigger.ClusterId == nil || strings.TrimSpace(trigger.GetClusterId()) == "") && ingestClusterID != "" {
		clusterID := ingestClusterID
		trigger.ClusterId = &clusterID
	}

	{
		// Mandatory durable session mint = the admission decision. BEFORE any irreversible side
		// effect (input state, old-owner drain, capacity, Decklog): a push that cannot persist its
		// session identity — or that the DB rejects/finds-already-ended — is DENIED (fail closed).
		// Every admitted publisher gets a session; the source-presence fence and, for record:true,
		// the durable DVR start intent both require it.
		{
			var dvrIntent []byte
			if recording {
				dvrReq = managedStreamDVRRequest(streamValidation)
				b, mErr := protojson.Marshal(dvrReq)
				if mErr != nil {
					p.logger.WithError(mErr).WithField("internal_name", streamValidation.InternalName).
						Error("Cannot serialize DVR start intent; denying push (fail closed)")
					return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "recording could not be provisioned")
				}
				dvrIntent = b
			}
			var authoritySnapshot []control.IngestAuthoritySnapshot
			if localAuthority.object.Authority != nil && localAuthority.tenant.Authority != nil &&
				localAuthority.object.IngestReady && localAuthority.tenant.IngestReady {
				authoritySnapshot = append(authoritySnapshot, control.IngestAuthoritySnapshot{
					MediaAuthorityID:       localAuthority.object.AuthorityID,
					MediaAuthorityVersion:  localAuthority.object.Version,
					TenantAuthorityVersion: localAuthority.tenant.Version,
					ProcessesJSON:          liveProcessesJSON,
				})
			} else if strings.TrimSpace(liveProcessesJSON) != "" {
				// STREAM_PROCESS is a one-shot Mist trigger. Persist the connected
				// control-plane answer too; the durable answer must not exist only
				// for sessions admitted during an outage.
				authoritySnapshot = append(authoritySnapshot, control.IngestAuthoritySnapshot{ProcessesJSON: liveProcessesJSON})
			}
			maxStreams := streamValidation.GetTenantResourceLimits().GetMaxStreams()
			if len(authoritySnapshot) == 0 && maxStreams > 0 {
				authoritySnapshot = append(authoritySnapshot, control.IngestAuthoritySnapshot{CapacityMaxStreams: maxStreams})
			} else if len(authoritySnapshot) > 0 {
				authoritySnapshot[0].CapacityMaxStreams = maxStreams
			}
			if usedLocalAdmission && (len(authoritySnapshot) == 0 || authoritySnapshot[0].MediaAuthorityVersion <= 0 || authoritySnapshot[0].TenantAuthorityVersion <= 0) {
				p.logger.WithField("internal_name", streamValidation.InternalName).
					Error("Local outage admission has no complete signed authority snapshot; denying")
				return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "local ingest authority snapshot unavailable")
			}
			mintCtx := admissionCtx
			mintReq := control.IngestSessionRequest{
				PublisherLeaseEpoch: streamValidation.GetPublisherLeaseEpoch(),
				TenantID:            streamValidation.TenantId, NodeID: trigger.GetNodeId(), InternalName: streamValidation.InternalName,
				StreamID: streamValidation.StreamId, PlaybackID: streamValidation.GetPlaybackId(), Protocol: domainevents.IngestProtocol(protocol),
				ConnectorPID: connectorPID, TriggerUUID: pushRewrite.GetTriggerUuid(), StartedAtMillis: pushRewrite.GetTriggerUnixMillis(),
				DVRIntent: dvrIntent, IngestClusterID: ingestClusterID, StrictLeaseOwner: publishedLease, DecisionExpiresAt: placementDecision.ExpiresAt,
				PublisherAddress: pushRewrite.GetHostname(),
			}
			if publishedLease && mintReq.PublisherLeaseEpoch > 0 {
				mintReq.RuntimeLayoutVersion = control.PublisherRuntimeLayout(admissionCtx)
			}
			if len(authoritySnapshot) > 0 {
				mintReq.Authority = &authoritySnapshot[0]
			}
			var sid string
			var outcome control.IngestSessionOutcome
			var sErr error
			if admissionRepository != nil {
				publisherRequest = mintReq
				preparedPublisher, sErr = admissionRepository.Prepare(mintCtx, mintReq, p.logger)
				sid, outcome = preparedPublisher.Generation, preparedPublisher.Outcome
			} else {
				sid, outcome, sErr = control.MintIngestSession(mintCtx, mintReq, p.logger)
			}
			if sErr != nil {
				p.logger.WithError(sErr).WithFields(logging.Fields{
					"internal_name": streamValidation.InternalName,
					"connector_pid": connectorPID,
				}).Error("Cannot persist ingest session; denying push (fail closed)")
				return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest session could not be persisted")
			}
			if outcome == control.IngestSessionAuthorityChanged {
				return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "publisher configuration changed during admission; reconnect")
			}
			if outcome == control.IngestSessionAlreadyEnded {
				// This exact trigger's session already CLOSED (its own PUSH_INPUT_CLOSE won the race).
				// The connector is gone — DENY, running no admission side effect. Nothing to roll back.
				p.logger.WithFields(logging.Fields{
					"internal_name":     streamValidation.InternalName,
					"connector_pid":     connectorPID,
					"ingest_generation": sid,
				}).Warn("PUSH_REWRITE for an already-ended ingest session; denying (connector already closed)")
				return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest session already ended")
			}
			if outcome == control.IngestSessionRejectedDuplicate {
				// The DATABASE (cross-replica authority under the stream lock) reports a DIFFERENT active
				// publisher already holds this stream. DENY as a duplicate; nothing was projected here.
				p.logger.WithFields(logging.Fields{
					"internal_name": streamValidation.InternalName,
					"connector_pid": connectorPID,
				}).Warn("PUSH_REWRITE rejected by DB stream authority — another publisher holds this stream; denying (duplicate)")
				return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_DUPLICATE_INGEST, "another publisher is currently active on this stream")
			}
			if outcome == control.IngestSessionRejectedCapacity {
				maxStreams := streamValidation.GetTenantResourceLimits().GetMaxStreams()
				p.logger.WithFields(logging.Fields{
					"stream_key":  logging.RedactSecret(pushRewrite.GetStreamName()),
					"tenant_id":   streamValidation.TenantId,
					"max_streams": maxStreams,
				}).Warn("Rejecting ingest: tenant concurrent-stream cap reached")
				return "", true, ingesterrors.New(
					ipcpb.IngestErrorCode_INGEST_ERROR_TENANT_STREAM_CAP,
					fmt.Sprintf("concurrent stream cap reached (%d) — close another stream or upgrade", maxStreams),
				)
			}
			ingestGeneration = sid
			// Until projection confirmation commits, the minted row is only pending authority. Any
			// synchronous denial in this interval must retire it; otherwise a serialization gate (or
			// a future pre-projection gate) strands the stream behind an open session until the reaper.
			projectionConfirmed := false
			defer func() {
				if admissionRepository != nil || projectionConfirmed || retErr == nil || ingestGeneration == "" {
					return
				}
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cleanupCancel()
				if cleanupErr := control.AbortPendingIngestSession(cleanupCtx, streamValidation.TenantId, streamValidation.InternalName, ingestGeneration); cleanupErr != nil {
					p.logger.WithError(cleanupErr).WithFields(logging.Fields{
						"internal_name":     streamValidation.InternalName,
						"ingest_generation": ingestGeneration,
					}).Error("Cannot release pending ingest session after admission denial")
					retErr = errors.Join(retErr, fmt.Errorf("release pending ingest session: %w", cleanupErr))
				}
			}()
			if admissionRepository != nil {
				runtimeBinding = control.PublisherRuntimeBinding{TenantID: streamValidation.GetTenantId(), RuntimeName: preparedPublisher.RuntimeName, LayoutVersion: preparedPublisher.RuntimeLayoutVersion,
					LeaseEpoch: preparedPublisher.PublisherLeaseEpoch, ClusterID: ingestClusterID}
			} else if streamValidation.GetPublisherLeaseEpoch() > 0 {
				var bindingErr error
				runtimeBinding, bindingErr = control.PublisherRuntimeBindingForGeneration(admissionCtx, streamValidation.GetTenantId(), streamValidation.GetInternalName(), trigger.GetNodeId(), ingestGeneration)
				if bindingErr != nil {
					return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "publisher runtime binding unavailable")
				}
			} else {
				runtimeBinding = control.PublisherRuntimeBinding{TenantID: streamValidation.GetTenantId(), RuntimeName: publisherRuntime, ClusterID: ingestClusterID}
			}
			if runtimeBinding.LayoutVersion > control.PublisherRuntimeLayout(admissionCtx) {
				return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "edge must be upgraded to resume this publisher")
			}
			if runtimeBinding.RuntimeName != "" {
				publisherRuntime = runtimeBinding.RuntimeName
			}
			pushRewrite.StreamName = publisherRuntime
			// PROJECT the confirmed DB winner onto the registry — but ONLY if this session is STILL the
			// active one under the (tenant, stream) advisory lock. This goroutine can be descheduled
			// between MintIngestSession and here; if in that window this session's own close ended it
			// and a newer publisher was admitted + projected, projecting now would clobber the live
			// publisher and drain it as a phantom "prior owner". ProjectSourceIfCurrent drops such a
			// stale projection and reports applied=false — the connection this push belongs to is no
			// longer the live publisher, so DENY here BEFORE any admission side effect (input=1,
			// capacity, Decklog, DVR, federation). A DB error also fails closed (deny).
			if ingestGeneration != "" {
				// The once-only admission effects (push-target activation, prior-owner drain,
				// federation live broadcast) are DURABLE OBLIGATIONS: their intent is persisted in
				// the same transaction that confirms the projection, and the admission-effects
				// worker applies them under the stream lock. This goroutine never runs them inline,
				// so a crash at any point after confirmation cannot lose them and a trigger retry
				// cannot duplicate them.
				intent := control.AdmissionEffectIntent{BroadcastLive: true}
				intent.PeerHints = p.admissionPeerHints(streamValidation.InternalName, streamValidation.GetClusterPeers())
				// The admission's Decklog ingest event, with its DETERMINISTIC event_id (the
				// generation): the obligation owns delivery, so a send failure or a crash is
				// re-driven by the worker, and any duplicate collapses downstream by event_id.
				// The envelope tenant is stamped here (Decklog's send guard requires it), from the
				// validation that just admitted this publisher.
				trigger.TenantId = &streamValidation.TenantId
				trigger.EventId = ingestGeneration
				if raw, marshalErr := p.marshalAdmissionEffectMessage(trigger); marshalErr != nil {
					p.logger.WithError(marshalErr).WithField("internal_name", streamValidation.InternalName).
						Error("Cannot serialize admission Decklog event; denying push")
					return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "admission event serialization failed")
				} else {
					intent.DecklogTrigger = raw
				}
				pushTargetsComplete := streamValidation.PushTargetsComplete == nil || streamValidation.GetPushTargetsComplete()
				if streamValidation.PushTargetsComplete == nil && p.metrics != nil && p.metrics.RollingUpgradeFallbacks != nil {
					p.metrics.RollingUpgradeFallbacks.WithLabelValues("push_targets_complete_absent").Inc()
				}
				if !pushTargetsComplete {
					// Publisher admission is independent from restream credential
					// health. An incomplete set must never become a shorter desired
					// set, though, because that would tear down healthy destinations.
					p.logger.WithFields(logging.Fields{
						"tenant_id": streamValidation.GetTenantId(), "stream_id": streamValidation.GetStreamId(),
					}).Error("Admitting publisher without restream convergence because push-target credentials are incomplete")
					for _, target := range streamValidation.GetPushTargets() {
						if target.GetId() == "" || target.GetTargetUri() != "" {
							continue
						}
						message := "push-target credentials could not be decrypted"
						if statusErr := p.updatePushTargetStatusByID(target.GetId(), streamValidation.GetTenantId(), publisherRuntime, "failed", pushstatusoutbox.ReasonConfigurationError, &message, time.Now().UnixMilli()); statusErr != nil {
							p.logger.WithError(statusErr).WithField("target_id", target.GetId()).Error("Failed to persist incomplete push-target status")
						}
					}
				} else if targets := streamValidation.GetPushTargets(); len(targets) > 0 {
					specs := make([]*ipcpb.PushTargetSpec, 0, len(targets))
					for _, t := range targets {
						specs = append(specs, &ipcpb.PushTargetSpec{
							TargetId: t.GetId(), TargetUri: t.GetTargetUri(), Name: t.GetName(), Platform: t.GetPlatform(),
							VideoChoice: t.GetVideoChoice(),
						})
					}
					targetRevision := pushTargetActivationRevision(localAuthority.object.Version)
					if raw, marshalErr := p.marshalAdmissionEffectMessage(&ipcpb.ActivatePushTargets{
						StreamName: publisherRuntime, Targets: specs,
						TenantId: streamValidation.GetTenantId(), StreamId: streamValidation.GetStreamId(),
						TargetRevision: targetRevision, MaxViewers: streamValidation.GetTenantResourceLimits().GetMaxViewers(),
						ActivationAttempt: uuid.NewString(),
					}); marshalErr != nil {
						// Fail closed: admitting without the persisted activation intent would
						// silently drop multistreaming for this session.
						p.logger.WithError(marshalErr).WithField("internal_name", streamValidation.InternalName).
							Error("Cannot serialize push-target activation intent; denying push")
						return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "push-target intent serialization failed")
					} else {
						intent.PushTargets = raw
					}
				}
				var applied, resumed bool
				var projErr error
				if admissionRepository != nil {
					applied, resumed, projErr = admissionRepository.Project(admissionCtx, registry, publisherRequest, preparedPublisher, intent)
				} else {
					applied, resumed, projErr = control.ProjectSourceIfCurrent(admissionCtx, registry, streamValidation.TenantId, trigger.GetNodeId(), streamValidation.InternalName, connectorPID, pushRewrite.GetTriggerUuid(), ingestGeneration, intent, runtimeBinding)
				}
				if resumed {
					// The DB generation was already active before any repair attempt.
					// Never run pending-session cleanup against established authority,
					// including when the shared projection repair times out.
					projectionConfirmed = true
				}
				if projErr != nil {
					p.logger.WithError(projErr).WithField("internal_name", streamValidation.InternalName).
						Error("Cannot project ingest source; denying push (fail closed)")
					return "", true, ingesterrors.New(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest source projection failed")
				}
				if !applied {
					// The session ended or was superseded while this push was in flight — this connection
					// is no longer the stream's live publisher. Deny before running any side effect.
					p.logger.WithFields(logging.Fields{
						"internal_name":     streamValidation.InternalName,
						"ingest_generation": ingestGeneration,
					}).Warn("PUSH_REWRITE projection is no longer the active session; denying (superseded/ended)")
					return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "ingest session superseded before projection")
				}
				projectionConfirmed = true
				resumedProjection = resumed
				if resumed {
					p.logger.WithFields(logging.Fields{
						"internal_name":     streamValidation.InternalName,
						"ingest_generation": ingestGeneration,
					}).Info("PUSH_REWRITE retry for an already-projected session; the durable obligation owns the once-only effects")
				}
			}
			if recording && !resumedProjection {
				p.logger.WithField("internal_name", streamValidation.InternalName).Info("DVR recording enabled; ingest session minted with durable start intent")
			}
		}

		// On any accept decision, mark the new owner as having the input
		// so the balancer (rateNodeWithReason: rejects Inputs==0) picks
		// it before the first STREAM_BUFFER arrives at Foghorn. Otherwise
		// viewers landing in that ~poll-cadence window see no eligible
		// node and the balancer returns "no suitable nodes".
		if runtimeBinding.LayoutVersion == 1 {
			if !control.StreamRegistryInstance.BeginNodeRuntime(streamValidation.GetInternalName(), trigger.GetNodeId(), streamValidation.GetTenantId(), publisherRuntime) {
				return "", true, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "publisher runtime superseded before readiness projection")
			}
		} else {
			state.DefaultManager().BeginLegacyPublisherRuntime(streamValidation.GetInternalName(), trigger.GetNodeId(), streamValidation.GetTenantId())
		}
		// The prior-owner drain is NOT run here: the node the projection replaced is persisted on the
		// durable admission-effect obligation at confirmation time and drained by the
		// admission-effects worker (ApplyAdmissionEffect) — a crash between projection and drain can
		// no longer leave the replaced node serving its stale buffer, because the obligation
		// survives the crash and any replica's worker replays it.
	}

	// Mirror identity into the unified stream registry so /balance,
	// /source, clip, DVR, and diagnostics see the same TenantID/StreamID
	// the analytics cache is about to record. Single-source-of-truth for
	// identity prevents the two stores from drifting after independent
	// invalidations. ValidateStreamKey does not return ingest_mode; the
	// registry's IngestMode/RuntimeName fields fill in on the next
	// resolver hit (ResolveStreamContext) — for PUSH_REWRITE, this stream
	// is definitively push, so we set it explicitly.
	if control.StreamRegistryInstance != nil && streamValidation.GetInternalName() != "" {
		control.StreamRegistryInstance.UpsertLocalSource(control.StreamEntry{
			StreamID:        streamValidation.GetStreamId(),
			TenantID:        streamValidation.GetTenantId(),
			PlaybackID:      streamValidation.GetPlaybackId(),
			InternalName:    streamValidation.GetInternalName(),
			IngestMode:      control.IngestPush,
			OriginClusterID: streamValidation.GetOriginClusterId(),
		})
	}

	// Cache stream context (tenant + user + billing info)
	if p.streamCache != nil {
		isFree, exhausted := freeTierAllowanceState(streamValidation.GetAllowances())
		caps := streamValidation.GetTenantResourceLimits()
		info := streamContext{
			TenantID:              streamValidation.TenantId,
			UserID:                streamValidation.UserId,
			StreamID:              streamValidation.StreamId,
			Source:                "validate_stream_key",
			UpdatedAt:             time.Now(),
			BillingModel:          streamValidation.BillingModel,
			IsSuspended:           streamValidation.IsSuspended,
			IsBalanceNegative:     streamValidation.IsBalanceNegative,
			AccountUnverified:     streamValidation.GetAccountUnverified(),
			OfficialClusterID:     streamValidation.GetOfficialClusterId(),
			OriginClusterID:       streamValidation.GetOriginClusterId(),
			ClusterPeers:          streamValidation.GetClusterPeers(),
			AuthorityClusterPeers: streamValidation.GetAuthorityClusterPeers(),
			ProcessesJSON:         liveProcessesJSON,
			DVRPolicy:             streamValidation.GetDvrPolicy(),
			MaxStreams:            caps.GetMaxStreams(),
			MaxViewers:            caps.GetMaxViewers(),
			IsFreeTier:            isFree,
			AllowanceExhausted:    exhausted,
		}
		// Use shorter cache TTL for prepaid tenants (1 min vs 10 min)
		// This ensures faster enforcement of balance changes
		cacheTTL := 10 * time.Minute
		if streamValidation.BillingModel == "prepaid" {
			cacheTTL = 1 * time.Minute
		}
		if streamValidation.TenantId != "" {
			cacheKey := streamContextCacheKey("live+" + streamValidation.InternalName)
			p.streamCache.Set(cacheKey, info, cacheTTL)
		}
		// Secondary in-memory index for STREAM_PROCESS lookup (keyed by internal name only).
		// The identical resolved value is stamped onto the durable ingest-session row.
		if info.ProcessesJSON != "" {
			p.streamCache.Set("process:"+streamValidation.InternalName, info.ProcessesJSON, cacheTTL)
		}
		p.streamCacheMetaMu.Lock()
		p.streamCacheLastAt = info.UpdatedAt
		p.streamCacheLastErr = ""
		p.streamCacheMetaMu.Unlock()
	}
	if runtimeBinding.LayoutVersion == 0 && trigger.GetNodeId() != "" && streamValidation.GetInternalName() != "" {
		state.DefaultManager().UpdateNodeStats(streamValidation.GetInternalName(), trigger.GetNodeId(), 0, 1, 0, 0, false)
	}

	// The admission's Decklog ingest event is NOT sent here: it is a leg of the durable
	// admission-effect obligation (serialized at intent-build time with event_id = the generation),
	// delivered by the admission-effects worker and retried until the send succeeds. Control-plane
	// stream lifecycle is derived from Decklog events, so delivery must be owed durably rather than
	// logged away on failure.

	// Fast-path DVR dispatch. The durable obligation (the session's dvr_intent, persisted
	// atomically with the session mint above BEFORE admission side effects) already exists,
	// so DVRIntentRecovery is the crash backstop; this immediate start is the common case.
	// Dispatched here — after the registry identity mirror below is in place — so StartDVR's
	// source resolution sees a hydrated entry. Skipped on a resumed retry (the first pass
	// dispatched it; the durable intent + DVRIntentRecovery cover a first pass that died first).
	if recording && dvrReq != nil && !resumedProjection {
		dvrReq.IngestGeneration = ingestGeneration
		sourceNodeHint := trigger.GetNodeId()
		go func() {
			if p.dvrService == nil {
				p.logger.WithField("internal_name", streamValidation.InternalName).
					Error("DVR service not configured, cannot start recording (DVRIntentRecovery will retry)")
				return
			}
			dvrCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var dvrResponse *sharedpb.StartDVRResponse
			var err error
			if hinted, ok := p.dvrService.(DVRStarterWithSourceHint); ok {
				dvrResponse, err = hinted.StartDVRWithSourceHint(dvrCtx, dvrReq, sourceNodeHint)
			} else {
				dvrResponse, err = p.dvrService.StartDVR(dvrCtx, dvrReq)
			}
			if err != nil {
				p.logger.WithFields(logging.Fields{
					"internal_name": streamValidation.InternalName,
					"tenant_id":     streamValidation.TenantId,
					"error":         err,
				}).Error("Failed to start DVR recording (DVRIntentRecovery will retry from the durable intent)")
			} else {
				p.logger.WithFields(logging.Fields{
					"internal_name": streamValidation.InternalName,
					"tenant_id":     streamValidation.TenantId,
					"dvr_hash":      dvrResponse.GetDvrHash(),
					"status":        dvrResponse.GetStatus(),
				}).Info("DVR recording started")
			}
		}()
	}

	// Push-target activation is NOT dispatched here: it is part of the durable admission-effect
	// obligation (persisted with the projection confirmation, applied by the admission-effects
	// worker), so a crash cannot lose it and a retry cannot double-dispatch it.

	// Set playback_id and stream_id on stream state for federation and thumbnail S3 keying
	if streamValidation.PlaybackId != "" {
		state.DefaultManager().SetStreamPlaybackID(streamValidation.InternalName, streamValidation.PlaybackId)
	}
	if streamValidation.StreamId != "" {
		state.DefaultManager().SetStreamStreamID(streamValidation.InternalName, streamValidation.StreamId)
	}

	// The federation live broadcast is NOT sent here: it is part of the durable admission-effect
	// obligation, applied by the admission-effects worker.

	// Return wildcard stream name for MistServer routing (live+ format)
	activationCtx, cancelActivation := context.WithTimeout(context.Background(), time.Second)
	if _, err := state.DefaultManager().ActivateNodeBandwidth(activationCtx, ingestBandwidthID, trigger.GetNodeId()); err != nil {
		p.logger.WithError(err).Warn("Could not activate accepted ingest bandwidth reservation")
	}
	cancelActivation()
	admitted = true
	return publisherRuntime, false, nil
}

func pushTargetActivationRevision(localAuthorityVersion int64) int64 {
	if localAuthorityVersion > 0 {
		return localAuthorityVersion
	}
	// Connected admission can run before the local authority projection is
	// available. Revision 1 is the initial fence; later monotonic authority
	// versions can supersede it.
	return 1
}

// handlePlayRewrite processes PLAY_REWRITE trigger (blocking)
func (p *Processor) handlePlayRewrite(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_PlayRewrite)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for PlayRewrite: %T", trigger.GetTriggerPayload())
	}
	playRewrite := payload.PlayRewrite
	playbackID := playRewrite.GetRequestedStream() // This is the stream name / playback ID
	requestCtx := control.MediaRequestContext(context.Background(), "mist_play_rewrite")
	requestCtx, cancel := context.WithTimeout(requestCtx, 3*time.Second)
	defer cancel()

	p.logger.WithFields(logging.Fields{
		"requested_stream": playRewrite.GetRequestedStream(), // playback ID
		"viewer_host":      playRewrite.GetViewerHost(),
		"output_type":      playRewrite.GetOutputType(),
		"node_id":          trigger.GetNodeId(),
	}).Debug("Processing PLAY_REWRITE trigger")

	// Resolve from durable signed local authority first. An unready projection
	// remains shadow-only, and a ready denial is never bypassed by a central
	// fallback. Expiry is different: it says this cell holds no current
	// authority for the object, not that the object is refused, so the control
	// plane answers instead of the request being aborted. Returning the expiry
	// error here would abort, because a non-nil trigger error is a hard refusal
	// to Mist regardless of the abort flag.
	// Both indexes are tried for every name, as ResolveLocalContent does. Mist
	// asks with a runtime name like "live+<internal>", which is an internal name
	// and never a playback id, and MediaObjectByInternalName strips the runtime
	// prefix; restricting the second lookup to bare names would leave the
	// prefixed ones with only an index that cannot match, so the projection would
	// report absent and resolution would fall through to the control plane. That
	// is the one case where the local projection has to answer: with Commodore
	// unreachable, this cell would otherwise refuse its own peer's prepared
	// source pull rather than keep serving on the authority it already holds.
	local, localFound, localErr := p.resolveReadyLocalPlayback(requestCtx, playbackID, true)
	if !localFound && localErr == nil {
		local, localFound, localErr = p.resolveReadyLocalPlayback(requestCtx, playbackID, false)
	}
	if localErr != nil {
		if IsLocalAuthorityDenied(localErr) {
			return "", true, localAuthorityDenialRefusal(localErr)
		}
		p.logger.WithError(localErr).WithField("playback_id", playbackID).Warn("Local playback projection unusable; using connected resolver")
	}
	var target *control.StreamTarget
	var err error
	if local.target != nil {
		target = local.target
	} else {
		target, err = control.ResolveStream(requestCtx, playbackID)
	}
	if (err != nil || target == nil || target.InternalName == "") && !strings.Contains(playbackID, "+") {
		var abort bool
		target, abort, err = p.resolveBarePlayRewriteTarget(requestCtx, playbackID)
		if abort || err != nil {
			return "", abort, undecidedViewer("resolve playback target", err)
		}
	}
	if err != nil {
		// A control plane that did not answer has not said the stream is
		// missing; only an answer about the stream is an unresolved denial.
		if controlPlaneFault(err) {
			return "", false, undecidedViewer("resolve playback target", err)
		}
		p.logger.WithError(err).WithField("playback_id", playbackID).Warn("PLAY_REWRITE: resolver failed")
		return "", false, nil //nolint:nilerr // resolver-rejection is not a Mist-level error; empty rewrite = not found
	}
	if target == nil {
		p.logger.WithField("playback_id", playbackID).Debug("PLAY_REWRITE: stream not found")
		return "", false, nil
	}

	if target.InternalName == "" {
		p.logger.WithFields(logging.Fields{
			"playback_id": playbackID,
		}).Debug("PLAY_REWRITE: stream not found")
		return "", false, nil
	}
	if target.TenantID != "" {
		trigger.TenantId = &target.TenantID
	}
	if target.StreamID != "" {
		trigger.StreamId = &target.StreamID
	}
	var streamInfo streamContext
	if local.target != nil {
		streamInfo = p.applyResolvedStreamContext(trigger, target.InternalName, local.info)
	} else {
		streamInfo = p.applyStreamContextWithContext(requestCtx, trigger, target.InternalName)
	}
	if target.TenantID == "" {
		target.TenantID = streamInfo.TenantID
	}
	if target.StreamID == "" {
		target.StreamID = streamInfo.StreamID
	}

	// Check stream owner's billing status from cache (set during PUSH_REWRITE).
	// Falls back to Quartermaster when cache misses.
	// A target resolved from local authority was read together with its ready
	// tenant authority; reading that tenant again would add a database round
	// trip to the same three seconds placement admission needs.
	var billing *BillingStatus
	if local.target != nil {
		billing = localBillingStatus(local.tenant)
	} else {
		billingInternalName := control.DVRChapterPolicyInternalName(requestCtx, target.InternalName)
		billing = p.GetBillingStatus(requestCtx, billingInternalName, target.TenantID)
	}
	if billing.State == BillingStatusUnavailable {
		return "", false, &control.PlaybackUnavailable{Stage: control.PlaybackStageBilling,
			Err: fmt.Errorf("billing authority unavailable for tenant %s", target.TenantID)}
	}
	if billing.IsSuspended {
		p.logger.WithFields(logging.Fields{
			"playback_id": playbackID,
			"tenant_id":   billing.TenantID,
			"from_cache":  billing.FromCache,
		}).Warn("Rejecting viewer: stream owner suspended")
	} else if billing.BillingModel == "prepaid" && billing.IsBalanceNegative {
		p.logger.WithFields(logging.Fields{
			"playback_id":   playbackID,
			"tenant_id":     billing.TenantID,
			"billing_model": billing.BillingModel,
			"from_cache":    billing.FromCache,
		}).Warn("Rejecting viewer: stream owner balance exhausted (402)")
	}
	if refusal := viewerBillingRefusal(*billing); refusal != nil {
		return "", true, refusal
	}
	var placementValidUntil time.Time
	acceptedPull := p.acceptedSourcePull(requestCtx, target.InternalName, trigger.GetNodeId(), playRewrite.GetOutputType(), playRewrite.GetRequestUrl())
	// A processing source read is admitted like an accepted pull (no viewer
	// placement), and additionally is neither counted as a viewer nor reported
	// to analytics: it is the platform reading its own source, not an audience.
	acceptedProcessingRead := false
	if !acceptedPull {
		if _, ok := p.acceptedProcessingSourceRead(target.TenantID, mist.ExtractInternalName(target.InternalName), trigger.GetNodeId(), playRewrite.GetOutputType(), playRewrite.GetRequestUrl()); ok {
			acceptedPull, acceptedProcessingRead = true, true
		}
	}
	if !acceptedPull && !playRewrite.GetSidecarRead() {
		// An unverified account's streams play only for its owner's preview.
		if refusal := control.UnverifiedPlaybackRefusal(billing.AccountUnverified, target.TenantID, mist.OwnerPreviewToken(playRewrite.GetRequestUrl())); refusal != nil {
			p.logger.WithFields(logging.Fields{
				"playback_id": playbackID,
				"tenant_id":   target.TenantID,
				"reason":      grpcutil.TenantUnverifiedPlaybackReason,
			}).Info("Rejecting viewer: stream owner account is unverified")
			return "", true, refusal
		}
	}
	if !acceptedPull {
		// The emitting node is rebound to its authenticated control session. A
		// public request URL cannot choose the destination identity, and its
		// path only chooses among the formats of the connector Mist reported.
		viewerCluster := strings.TrimSpace(p.resolveNodeClusterIDWithContext(requestCtx, trigger.GetNodeId()))
		if viewerCluster == "" {
			viewerCluster = strings.TrimSpace(trigger.GetClusterId())
		}
		placementDecision, placementErr := p.checkPlacementConnection(requestCtx, ViewerPlacementConnection{
			TenantID: target.TenantID, InternalName: mist.ExtractInternalName(target.InternalName), ClusterID: viewerCluster, NodeID: trigger.GetNodeId(),
			Connector: playRewrite.GetOutputType(), RequestURL: playRewrite.GetRequestUrl(), ClientAddress: playRewrite.GetViewerHost(), PreSource: true})
		if placementErr != nil {
			// A source can disappear before the stream's signed tombstone
			// reaches this cell. A missing path alone is still retryable.
			if missing, ok := errors.AsType[*federation.NoSourcePathError](placementErr); ok && missing.NodeID == trigger.GetNodeId() && missing.ClusterID == viewerCluster && local.target != nil && local.object.Authority.GetLiveStream() != nil {
				p.fetchLocalAuthority(requestCtx, localauthority.AuthorityLookup{AuthorityID: local.object.AuthorityID})
				current, _, readErr := p.readReadyLocalPlayback(requestCtx, local.object.Authority.GetPlaybackId(), true)
				if current.object.AuthorityID == local.object.AuthorityID && IsLocalAuthorityDenied(readErr) {
					return "", true, localAuthorityDenialRefusal(readErr)
				}
			}
			placementErr = playbackPlacementError(playRewrite.GetOutputType(), placementErr)
			// Whatever placement answered (a starting source, exhausted capacity,
			// moved evidence, a placement denial), a request the playback policy
			// refuses is denied by the policy, so a refused viewer is never told
			// to retry nor learns the source or placement state.
			if kind := playRewriteStartingPolicyRequest(playRewrite); kind != "" {
				if refusal := p.playRewritePolicyError(requestCtx, trigger, playRewrite, target.InternalName, streamInfo, kind); isPlaybackRefusal(refusal) {
					return "", true, refusal
				}
			}
			return "", isPlaybackRefusal(placementErr), placementErr
		}
		placementValidUntil = placementDecision.ExpiresAt
		if kind := playRewritePolicyRequest(playRewrite); kind != "" {
			if policyErr := p.playRewritePolicyError(requestCtx, trigger, playRewrite, target.InternalName, streamInfo, kind); policyErr != nil {
				return "", !playbackUndecided(policyErr), policyErr
			}
		}
	}
	if localFound && local.target == nil {
		p.promoteLocalPlaybackIfMatching(requestCtx, playbackID, target, streamInfo, billing)
	}

	// Enrich with resolved internal name (UUID without prefix) for analytics correlation.
	// This ensures analytics can correlate viewer events with infrastructure events.
	resolvedName := mist.ExtractInternalName(target.InternalName)
	playRewrite.ResolvedInternalName = &resolvedName

	// Enrich the PlayRewriteTrigger (ViewerResolveTrigger) with viewer geographic data via GeoIP lookup.
	if p.geoipClient != nil && playRewrite.GetViewerHost() != "" {
		if geoData := geoip.LookupCached(requestCtx, p.geoipClient, p.geoipCache, playRewrite.GetViewerHost()); geoData != nil {
			playRewrite.CountryCode = &geoData.CountryCode
			playRewrite.City = &geoData.City
			playRewrite.Latitude = &geoData.Latitude
			playRewrite.Longitude = &geoData.Longitude

			p.logger.WithFields(logging.Fields{
				"viewer_ip":    playRewrite.GetViewerHost(),
				"country_code": geoData.CountryCode,
				"city":         geoData.City,
				"playback_id":  playbackID,
			}).Debug("Enriched PLAY_REWRITE with viewer geo data")
		}
	}

	// Enrich with node location name for analytics (e.g., "us-east-1", "Frankfurt")
	if nodeConfig := p.getNodeConfig(trigger.GetNodeId()); nodeConfig != nil {
		if nodeConfig.Location != "" {
			playRewrite.NodeLocation = &nodeConfig.Location
		}
	}
	if !acceptedPull && (requestCtx.Err() != nil || !time.Now().Before(placementValidUntil)) {
		return "", false, &control.PlaybackUnavailable{Stage: control.PlaybackStagePlacement,
			Err: errors.New("playback placement expired before source resolution completed")}
	}

	// Apply the resolved TenantID if available.
	if target.TenantID != "" {
		trigger.TenantId = &target.TenantID
	}
	if target.StreamID != "" {
		trigger.StreamId = &target.StreamID
		playRewrite.StreamId = &target.StreamID
	}
	isLivePlayback := target.ContentType == "live" || strings.HasPrefix(target.InternalName, "live+")
	if !acceptedProcessingRead && mist.IsPlaybackViewerRequest(playRewrite.GetOutputType(), playRewrite.GetRequestUrl()) {
		correlationID := mist.ViewerSessionID(playRewrite.GetRequestUrl())
		viewerID, started, startErr := state.DefaultManager().StartVirtualViewerByID(correlationID, trigger.GetNodeId(), resolvedName, playRewrite.GetViewerHost())
		if startErr != nil || viewerID == "" {
			startErr = viewerStartError(startErr)
			return "", isPlaybackRefusal(startErr), startErr
		}
		if started && isLivePlayback {
			state.DefaultManager().EnsureViewerStreamIdentity(resolvedName, trigger.GetNodeId(), target.TenantID)
			p.logger.WithFields(logging.Fields{
				"viewer_id":     viewerID,
				"internal_name": resolvedName,
				"viewer_host":   playRewrite.GetViewerHost(),
				"output_type":   playRewrite.GetOutputType(),
				"node_id":       trigger.GetNodeId(),
			}).Info("Started playback viewer from PLAY_REWRITE")
		}
	}

	// Decklog persists this payload into ClickHouse: a platform source credential
	// in request_url must not be written there, and a processing read is not
	// audience telemetry at all.
	playRewrite.RequestUrl = control.RedactSourcePullCredential(playRewrite.GetRequestUrl())
	if !acceptedProcessingRead {
		go func(tr *ipcpb.MistTrigger, requested string) {
			if err := p.sendTriggerToDecklog(tr); err != nil {
				p.logger.WithFields(logging.Fields{
					"requested_stream": requested,
					"trigger_type":     tr.GetTriggerType(),
					"error":            err,
				}).Error("Failed to send play_rewrite trigger to Decklog")
			}
		}(trigger, playbackID)
	}

	if target.ContentType == "live" && control.StreamRegistryInstance != nil {
		runtimeName, runtimeErr := playbackSourceRuntime(requestCtx, target.TenantID, target.InternalName, trigger.GetNodeId())
		if runtimeErr != nil {
			if !isPlaybackRefusal(runtimeErr) && !errors.Is(runtimeErr, control.ErrLiveSourceOffline) {
				runtimeErr = &control.PlaybackUnavailable{Stage: control.PlaybackStageSource, Err: runtimeErr}
			}
			return "", false, runtimeErr
		}
		if runtimeName != "" {
			target.InternalName = runtimeName
		}
	}

	// A viewer admitted on signed authority lets the edge answer the rest of
	// this session's requests itself; the grant goes out before this answer.
	if local.target != nil && !acceptedPull && mist.IsPlaybackViewerRequest(playRewrite.GetOutputType(), playRewrite.GetRequestUrl()) {
		p.offerPlaybackGrant(trigger.GetNodeId(), playbackID, local)
	}

	// Return the resolved fully-qualified stream name (e.g. "live+uuid") to MistServer.
	return target.InternalName, false, nil
}

// playRewritePolicyViewer is the viewer a PLAY_REWRITE request presents to
// the playback policy, for the stream Foghorn resolved it to.
func playRewritePolicyViewer(playRewrite *ipcpb.ViewerResolveTrigger, internalName string) *ipcpb.ViewerConnectTrigger {
	return &ipcpb.ViewerConnectTrigger{StreamName: internalName, Host: playRewrite.GetViewerHost(),
		Connector: playRewrite.GetOutputType(), RequestUrl: playRewrite.GetRequestUrl(),
		ViewerToken: playRewrite.GetViewerToken(), Origin: playRewrite.Origin, Referer: playRewrite.Referer,
		UserAgent: playRewrite.UserAgent}
}

// playRewritePolicyError applies the stream's playback policy to a
// PLAY_REWRITE request of the given kind: nil when it admits, an undecided
// error when the policy could not be read, or a policy_denied refusal.
//
// Players repeat these requests about once a second (stream info polling,
// retries while a source starts), so a webhook policy's answer for the same
// request is reused for playbackWebhookDecisionTTL instead of calling the
// customer on every repeat.
func (p *Processor) playRewritePolicyError(ctx context.Context, trigger *ipcpb.MistTrigger, playRewrite *ipcpb.ViewerResolveTrigger, internalName string, streamInfo streamContext, kind string) error {
	viewer := playRewritePolicyViewer(playRewrite, internalName)
	policyCtx := withPlaybackWebhookDecisionReuse(WithPlaybackDenyNode(ctx, trigger.GetNodeId()))
	decision, policyErr := p.enforcePlaybackPolicy(policyCtx, mist.ExtractInternalName(internalName), streamInfo, viewer)
	if playbackUndecided(policyErr) {
		return policyErr
	}
	if policyErr != nil || decision != "true" {
		return &control.PlaybackRefusal{Reason: "policy_denied", Message: kind + " refused by the stream's playback policy", Cause: policyErr}
	}
	return nil
}

func (p *Processor) resolveBarePlayRewriteTarget(ctx context.Context, streamName string) (*control.StreamTarget, bool, error) {
	if p.commodoreClient == nil || strings.TrimSpace(streamName) == "" {
		return nil, false, nil
	}

	streamCtx, lookupField, err := p.resolveBareManagedStreamContext(ctx, streamName)
	if err != nil {
		p.logger.WithFields(logging.Fields{
			"requested_stream": streamName,
			"error":            err,
		}).Warn("PLAY_REWRITE: bare managed stream lookup failed")
		return nil, false, err
	}
	if streamCtx == nil || streamCtx.GetInternalName() == "" {
		return nil, false, nil
	}
	if !streamCtx.GetAdmitted() {
		if streamCtx.GetAdmissionReason() == "stream not found" {
			return nil, false, nil
		}
		return nil, true, &control.PlaybackRefusal{Reason: "stream_unavailable", Message: "stream unavailable: " + streamCtx.GetAdmissionReason()}
	}

	resolvedName := control.MistSourceNameForIngestMode(streamCtx.GetInternalName(), streamCtx.GetIngestMode())
	p.logger.WithFields(logging.Fields{
		"requested_stream": streamName,
		"lookup_field":     lookupField,
		"internal_name":    streamCtx.GetInternalName(),
		"resolved_stream":  resolvedName,
		"ingest_mode":      streamCtx.GetIngestMode(),
	}).Info("PLAY_REWRITE resolved bare managed stream")

	return &control.StreamTarget{
		InternalName:          resolvedName,
		IsVod:                 false,
		TenantID:              streamCtx.GetTenantId(),
		StreamID:              streamCtx.GetStreamId(),
		ContentType:           "live",
		ClusterPeers:          streamCtx.GetClusterPeers(),
		AuthorityClusterPeers: streamCtx.GetAuthorityClusterPeers(),
	}, false, nil
}

// federationOriginPullDTSC resolves current arrangement for the exact node.
// Handled refusals use an explicit offline source: an empty response would let
// Mist execute its configured upstream instead of respecting the pull fence.
func (p *Processor) federationOriginPullDTSC(ctx context.Context, streamName, nodeID string) (string, bool) {
	if strings.TrimSpace(streamName) == "" {
		return "", false
	}
	registry := p.preparedSourceRegistry
	if registry == nil {
		registry = control.StreamRegistryInstance
	}
	if registry == nil {
		return "", false
	}
	budget := time.Second
	if p.preparedSourceRequired || p.preparedSourceAdmission != nil {
		budget = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	readCtx, stopRead := context.WithTimeout(ctx, time.Second)
	location, err := registry.CurrentSourceLocation(readCtx, streamName)
	readErr := readCtx.Err()
	stopRead()
	if readErr != nil {
		return control.OfflineUnavailable, true
	}
	if err != nil {
		return control.OfflineUnavailable, true
	}
	if strings.HasPrefix(streamName, "live+") && location.SourceActive && location.OwnerNodeID == nodeID && location.SourceGeneration != "" && location.SourceRevision > 0 && (location.SourceRuntimeName == "" || location.SourceRuntimeName == streamName) {
		return "", false
	}
	pulls := location.InboundPulls
	pull, found := pulls[nodeID]
	if pull.DestRuntimeName != "" && pull.DestRuntimeName != streamName {
		return control.OfflineNotPlaced, true
	}
	if pull.Cleared {
		return control.OfflineNotPlaced, true
	}
	if !found || pull.DTSCURL == "" {
		for _, other := range pulls {
			if !other.Cleared && other.DTSCURL != "" {
				if base := control.FoghornBalancerSourceForNode(p.resolveNodeClusterIDWithContext(ctx, nodeID), nodeID); base != "" {
					return "balance:" + base, true
				}
				return control.OfflineNotPlaced, true
			}
		}
		return "", false
	}
	if pull.DestClusterID != "" {
		node := state.DefaultManager().GetNodeState(nodeID)
		if node == nil || node.ClusterID != pull.DestClusterID {
			return control.OfflineNotPlaced, true
		}
	}
	if err = p.checkPreparedSource(ctx, streamName, nodeID, pull); err != nil {
		return control.OfflineUnavailable, true
	}
	fields := logging.Fields{
		"stream_name":    streamName,
		"node_id":        nodeID,
		"source_cluster": pull.SourceClusterID,
	}
	sourceURL, err := control.InboundPullSourceURL(ctx, streamName, nodeID, pull)
	if err != nil {
		p.logger.WithError(err).WithFields(fields).Warn("STREAM_SOURCE: origin-pull source address not usable")
		return control.OfflineUnavailable, true
	}
	p.logger.WithFields(fields).Info("STREAM_SOURCE: origin-pull returning peer DTSC URI")
	return sourceURL, true
}

// handleStreamSource processes STREAM_SOURCE trigger (blocking)
func (p *Processor) handleStreamSource(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_StreamSource)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for StreamSource: %T", trigger.GetTriggerPayload())
	}
	streamSource := payload.StreamSource
	streamName := streamSource.GetStreamName()
	requestCtx := control.MediaRequestContext(context.Background(), "mist_stream_source")
	requestCtx, cancelRequest := context.WithTimeout(requestCtx, 3*time.Second)
	defer cancelRequest()
	if binding, ok := streamident.ParseRuntimeBinding(streamName); ok {
		allowed, err := runtimeObservationAllowed(requestCtx, trigger.GetNodeId(), streamName)
		if err != nil {
			return control.OfflineUnavailable, false, nil
		}
		if !allowed {
			return control.OfflineNotPlaced, false, nil
		}
		if binding.Role == streamident.RuntimePublisher {
			return "push://", false, nil
		}
		if dtsc, handled := p.federationOriginPullDTSC(requestCtx, streamName, trigger.GetNodeId()); handled {
			return dtsc, false, nil
		}
		return control.OfflineNotPlaced, false, nil
	}

	p.logger.WithFields(logging.Fields{
		"stream_name": streamName,
		"node_id":     trigger.GetNodeId(),
	}).Debug("Processing STREAM_SOURCE trigger")

	// Live streams: reuse an already-arranged cross-cluster origin-pull when
	// present, otherwise delegate to /source — the SAME unified resolver bare
	// mist-native and pull+ use — rather than dead-ending at the local push
	// source.
	if strings.HasPrefix(streamName, "live+") {
		if dtsc, handled := p.federationOriginPullDTSC(requestCtx, streamName, trigger.GetNodeId()); handled {
			return dtsc, false, nil
		}
		// balance:<base> sends Mist's balancer to /source, which runs local
		// best-node selection, then on-demand cross-cluster origin-pull arrange
		// (arrangeRemoteOriginPullFromSource), then the live+ terminal push://
		// fallback. Returning "" here would short-circuit straight to the local
		// push input, so a viewer landing directly on an edge before /play or
		// gRPC arranged the pull would never discover the remote origin
		// (US-ingest / EU-playback). When no balancer base is resolvable we keep
		// the "" push fallback — that's the legitimate publisher path, not an
		// error. The capability is signed for the node's own virtual cluster:
		// /source selects within the authenticated cluster, and one Foghorn
		// serves several clusters, so p.clusterID is not the node's identity.
		nodeClusterID := p.resolveNodeClusterIDWithContext(requestCtx, trigger.GetNodeId())
		base := control.FoghornBalancerSourceForNode(nodeClusterID, trigger.GetNodeId())
		if base == "" {
			p.logger.WithFields(logging.Fields{
				"stream_name": streamName,
				"node_id":     trigger.GetNodeId(),
			}).Debug("STREAM_SOURCE: live stream has no Foghorn balancer base; using configured push source")
			return "", false, nil
		}
		p.logger.WithFields(logging.Fields{
			"stream_name": streamName,
			"node_id":     trigger.GetNodeId(),
			"cluster_id":  nodeClusterID,
		}).Info("STREAM_SOURCE: live+ returning balance URI for unified /source resolution")
		return "balance:" + base, false, nil
	}

	// processing+ streams: resolve to presigned S3 URL for processing input
	if strings.HasPrefix(streamName, "processing+") {
		artifactHash := strings.TrimPrefix(streamName, "processing+")
		return p.resolveProcessSource(artifactHash, trigger.GetNodeId())
	}

	// pull+ streams: when this cluster has arranged a cross-cluster
	// origin-pull (another cluster already has the upstream and we DTSC-
	// pull from them rather than dial upstream a second time), return the
	// peer DTSC URL directly. Otherwise return balance:<foghorn> so
	// MistInBalancer asks /source for the chosen origin. The upstream URI
	// itself stays server-side — we never embed it in the returned string
	// (avoid trusting query-param fallbacks at /source). /source
	// re-resolves via Commodore and scores upstream-vs-cluster.
	if strings.HasPrefix(streamName, "pull+") {
		if dtsc, handled := p.federationOriginPullDTSC(requestCtx, streamName, trigger.GetNodeId()); handled {
			return dtsc, false, nil
		}
		return p.resolvePullSource(requestCtx, streamName, trigger)
	}

	if !strings.Contains(streamName, "+") {
		// An empty answer keeps the source configured on this node, which is the
		// only way a held stream comes back: every resolver below, and /source
		// behind balance:, refuses a spent tenant.
		if p.managedSourceHeldOnNode(requestCtx, streamName, trigger.GetNodeId()) {
			return "", false, nil
		}
		nodeClusterID := p.resolveNodeClusterIDWithContext(requestCtx, trigger.GetNodeId())
		// Federation hook: if a cross-cluster origin-pull is arranged for
		// this mist-native stream, return the peer DTSC URL directly
		// instead of round-tripping through balance:<foghorn> + /source.
		if dtsc, handled := p.federationOriginPullDTSC(requestCtx, streamName, trigger.GetNodeId()); handled {
			return dtsc, false, nil
		}
		// Registry fast path: warm cache from a prior PUSH_REWRITE /
		// managed-stream apply lets STREAM_SOURCE skip the Commodore
		// round-trip entirely for the always-on case.
		if control.StreamRegistryInstance != nil {
			if entry, err := control.StreamRegistryInstance.ResolveSourceByInternalName(requestCtx, streamName); err == nil && entry.IngestMode == control.IngestMistNative {
				base := control.FoghornBalancerSourceForNode(nodeClusterID, trigger.GetNodeId())
				if base == "" {
					p.logger.WithField("stream_name", streamName).Warn("STREAM_SOURCE: mist_native stream has no Foghorn balancer base")
					return control.OfflineUnavailable, false, nil
				}
				p.logger.WithFields(logging.Fields{
					"stream_name":   streamName,
					"internal_name": entry.InternalName,
					"lookup_mode":   "registry",
					"cluster_id":    nodeClusterID,
				}).Info("STREAM_SOURCE: mist_native stream returning balance URI")
				return "balance:" + base, false, nil
			}
		}
		// What the local set says when the control plane has nothing to add. A
		// cell holds only the authorities in use, so a set that is incomplete or
		// does not list the stream is not the last word while the control plane
		// can be asked: the stream may simply not have been used for a while.
		localAnswer := ""
		if p.mediaAuthorityStore != nil && nodeClusterID != "" {
			managedSource := func() (string, bool) {
				localSet, localErr := p.mediaAuthorityStore.ManagedStreams(requestCtx, nodeClusterID)
				if !localSet.Marked {
					return "", false
				}
				if localErr != nil {
					p.logger.WithError(localErr).WithField("stream_name", streamName).Warn("STREAM_SOURCE: local managed-stream authority is incomplete")
					return control.OfflineUnavailable, false
				}
				for _, row := range localSet.Rows {
					if row.GetInternalName() != streamName && !strings.EqualFold(row.GetPlaybackId(), streamName) {
						continue
					}
					base := control.FoghornBalancerSourceForNode(nodeClusterID, trigger.GetNodeId())
					if base == "" {
						return control.OfflineUnavailable, true
					}
					return "balance:" + base, true
				}
				// A held stream is configured but refused until its tenant pays,
				// which is an outage of the source and not its absence.
				if localSet.HoldsStream(streamName) {
					return control.OfflineUnavailable, false
				}
				// Completeness protects destructive reconciliation of omitted
				// streams. Each emitted row is independently authorized, so a
				// different tenant's missing authority cannot block this source.
				if !localSet.Complete {
					return control.OfflineUnavailable, false
				}
				return control.OfflineNotConfigured, false
			}
			answer, final := managedSource()
			if !final && answer == control.OfflineNotConfigured && p.fetchLocalAuthority(requestCtx, localauthority.AuthorityLookup{InternalName: streamName}) {
				answer, final = managedSource()
			}
			if final {
				return answer, false, nil
			}
			localAnswer = answer
		}
		// Cold path: resolve via Commodore so admission decisions and
		// streamCache hydration stay in sync.
		if p.commodoreClient != nil {
			resp, lookupMode, err := p.resolveBareManagedStreamContext(requestCtx, streamName)
			if err == nil && resp != nil && resp.GetAdmitted() && resp.GetIngestMode() == "mist_native" {
				base := control.FoghornBalancerSourceForNode(nodeClusterID, trigger.GetNodeId())
				if base == "" {
					p.logger.WithField("stream_name", streamName).Warn("STREAM_SOURCE: mist_native stream has no Foghorn balancer base")
					return control.OfflineUnavailable, false, nil
				}
				p.logger.WithFields(logging.Fields{
					"stream_name":   streamName,
					"internal_name": resp.GetInternalName(),
					"lookup_mode":   lookupMode,
					"cluster_id":    nodeClusterID,
				}).Info("STREAM_SOURCE: mist_native stream returning balance URI")
				return "balance:" + base, false, nil
			}
			if err != nil {
				p.logger.WithError(err).WithFields(logging.Fields{
					"stream_name": streamName,
					"cluster_id":  nodeClusterID,
				}).Warn("STREAM_SOURCE: mist_native stream context lookup failed")
			} else if resp != nil && resp.GetAdmissionReason() != "" {
				p.logger.WithFields(logging.Fields{
					"stream_name":       streamName,
					"lookup_mode":       lookupMode,
					"ingest_mode":       resp.GetIngestMode(),
					"admission_reason":  resp.GetAdmissionReason(),
					"rejection_reason":  resp.GetRejectionReason().String(),
					"resolved_internal": resp.GetInternalName(),
				}).Debug("STREAM_SOURCE: bare stream is not an admitted mist_native source")
			}
		}
		// The control plane did not admit the stream, or could not be reached.
		// The local set then stands: not configured, or unavailable while the set
		// is incomplete.
		if localAnswer != "" {
			return localAnswer, false, nil
		}
	}

	// dvr+<dvr_internal_name>: rolling DVR surface for an actively
	// recording stream. The origin serves the local rolling manifest;
	// other edges DTSC-pull the dvr+<internal_name> stream from the
	// origin so the puller's Mist materializes the rolling view from
	// the origin's frames-with-timestamps. Chapter playback is NOT
	// served via dvr+ — finalized chapter artifacts are addressed by
	// their VOD playback ID and flow through the standard vod+ path.
	if strings.HasPrefix(streamName, "dvr+") {
		// Recording state and grants must be resolved even for a warm pull.
		// A live publisher's prepared-source receipt cannot authorize a DVR.
		token := strings.TrimPrefix(streamName, "dvr+")
		if token == "" {
			return control.OfflineInvalidToken, false, nil
		}
		localArtifact, localSnapshot, localFound, localMarked, localErr := p.localArtifactSource(requestCtx, token)
		var dispatch *control.DVRArtifactDispatch
		var dispatchErr error
		if localMarked {
			switch {
			case localErr != nil:
				dispatchErr = localErr
			case localArtifact == nil || !localArtifact.GetFound():
				if localSnapshot.Tenant.Authority == nil ||
					localSnapshot.Tenant.Authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE ||
					localSnapshot.Tenant.Authority.GetBillingDecision() != mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW {
					return control.OfflineNotAuthorized, false, nil
				}
				return control.OfflineNotRecorded, false, nil
			default:
				dispatch, dispatchErr = control.ResolveLocalDVRArtifactDispatch(
					requestCtx, localArtifact, localSnapshot.Object.Authority.GetPlaybackId(),
					localSnapshot.Tenant.Authority.GetAllowPlatformSharedPlayback(),
				)
			}
		} else if control.CommodoreClient != nil {
			artifact, artifactErr := control.CommodoreClient.ResolveArtifactInternalName(requestCtx, token)
			if artifactErr != nil {
				dispatchErr = artifactErr
			} else {
				if localFound && artifact.GetFound() {
					p.promoteLocalArtifactSourceIfMatching(requestCtx, artifact, localSnapshot)
				}
				dispatch, dispatchErr = control.ResolveConnectedDVRArtifactDispatch(requestCtx, artifact)
			}
		}
		if dispatchErr != nil {
			p.logger.WithError(dispatchErr).WithFields(logging.Fields{
				"stream_name": streamName,
				"token":       token,
			}).Warn("STREAM_SOURCE: dvr+ artifact dispatch lookup failed")
			if localMarked {
				return control.OfflineUnavailable, false, nil
			}
		}
		if dispatch == nil || dispatch.DVRHash == "" {
			p.logger.WithFields(logging.Fields{
				"stream_name": streamName,
				"token":       token,
			}).Warn("STREAM_SOURCE: dvr+ token did not resolve to a DVR artifact; chapter playback uses the chapter artifact's VOD playbackId")
			return control.OfflineNotRecorded, false, nil
		}
		if dispatch.RecordingNode == "" {
			// Commodore knows the artifact + source stream but this
			// Foghorn's local artifact_nodes has no recording entry —
			// the recording is happening on a peer cluster. Federation
			// ads carry the peer's recording_node_id on the source
			// stream's federated Location; arrange a cross-cluster
			// origin-pull for dvr+<hash> from that peer's node.
			if dtsc, ok := p.tryArrangeDVRCrossCluster(requestCtx, streamName, dispatch, trigger.GetNodeId()); ok {
				return dtsc, false, nil
			}
			p.logger.WithFields(logging.Fields{
				"stream_name": streamName,
				"dvr_hash":    dispatch.DVRHash,
			}).Warn("STREAM_SOURCE: dvr+ resolution for finalized DVR — use chapter playbackId")
			return control.OfflineNotRecorded, false, nil
		}
		if dispatch.RecordingNode == trigger.GetNodeId() {
			localPath := control.LocalRollingDVRManifestPath(dispatch.StreamID, dispatch.DVRHash, trigger.GetNodeId())
			if localPath == "" {
				p.logger.WithFields(logging.Fields{
					"stream_name": streamName,
					"dvr_hash":    dispatch.DVRHash,
					"stream_id":   dispatch.StreamID,
					"node_id":     trigger.GetNodeId(),
				}).Warn("STREAM_SOURCE: dvr+ rolling manifest path unresolved on recording origin")
				return control.OfflineNotRecorded, false, nil
			}
			p.logger.WithFields(logging.Fields{
				"stream_name": streamName,
				"dvr_hash":    dispatch.DVRHash,
				"local_path":  localPath,
			}).Debug("STREAM_SOURCE: dvr+ rolling DVR served from local manifest on recording origin")
			return localPath, false, nil
		}
		dtscURL := p.localDVRSourcePull(requestCtx, streamName, dispatch, trigger.GetNodeId())
		if dtscURL == "" {
			p.logger.WithFields(logging.Fields{
				"stream_name":    streamName,
				"recording_node": dispatch.RecordingNode,
				"viewer_node":    trigger.GetNodeId(),
			}).Warn("STREAM_SOURCE: dvr+ no DTSC output advertised on recording origin")
			return control.OfflineNotRecorded, false, nil
		}
		p.logger.WithFields(logging.Fields{
			"stream_name":    streamName,
			"recording_node": dispatch.RecordingNode,
			"viewer_node":    trigger.GetNodeId(),
			"dtsc_url":       control.SourcePullBaseURL(dtscURL),
		}).Debug("STREAM_SOURCE: dvr+ rolling DVR pulled via DTSC from recording origin")
		return dtscURL, false, nil
	}

	// Extract artifact internal name (strips vod+ or any other prefix)
	artifactInternal := mist.ExtractInternalName(streamName)

	artifactHash := ""
	contentType := ""
	originClusterID := ""
	tenantID := ""
	allowPlatformShared := true
	var clusterPeers []*clusterpeerpb.TenantClusterPeer
	localArtifact, localArtifactSnapshot, localArtifactFound, localArtifactMarked, localArtifactErr := p.localArtifactSource(requestCtx, artifactInternal)
	if localArtifactMarked {
		if localArtifactErr != nil {
			p.logger.WithError(localArtifactErr).WithField("stream_name", streamName).Warn("Marked local artifact-source authority is unusable")
			return control.OfflineUnavailable, false, nil
		}
		if localArtifact == nil || !localArtifact.GetFound() {
			if localArtifactSnapshot.Tenant.Authority == nil ||
				localArtifactSnapshot.Tenant.Authority.GetLifecycle() != mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE ||
				localArtifactSnapshot.Tenant.Authority.GetBillingDecision() != mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW {
				return control.OfflineNotAuthorized, false, nil
			}
			return control.OfflineNotUploaded, false, nil
		}
	}
	artifactResponse := localArtifact
	if !localArtifactMarked && control.CommodoreClient != nil && artifactInternal != "" {
		if resp, err := control.CommodoreClient.ResolveArtifactInternalName(requestCtx, artifactInternal); err == nil {
			artifactResponse = resp
			if localArtifactFound && resp.GetFound() {
				p.promoteLocalArtifactSourceIfMatching(requestCtx, resp, localArtifactSnapshot)
			}
		}
	}
	if artifactResponse != nil && artifactResponse.GetFound() {
		artifactHash = artifactResponse.GetArtifactHash()
		contentType = artifactResponse.GetContentType()
		originClusterID = artifactResponse.GetOriginClusterId()
		tenantID = artifactResponse.GetTenantId()
		clusterPeers = artifactResponse.GetClusterPeers()
		if localArtifactMarked && localArtifactSnapshot.Tenant.Authority != nil {
			allowPlatformShared = localArtifactSnapshot.Tenant.Authority.GetAllowPlatformSharedPlayback()
		}
	}
	if artifactHash == "" {
		// Chapter artifacts DO get a commodore.vod_assets row at finalization
		// (MintChapterPlaybackID), carrying origin_cluster_id + cluster_peers —
		// so a publicly-referenced chapter resolves cross-cluster through the
		// primary ResolveArtifactInternalName path above. This by-hash lookup
		// is the local fallback for a raw vod+<artifact_hash> reference whose
		// bare hash doesn't match a vod_assets internal_name (or arrives before
		// the row is minted): it reads this Foghorn's DB only, so on a non-origin
		// edge it returns nothing → offline (fail-safe), never a mis-serve.
		if chapter := control.ResolveChapterArtifactByHash(requestCtx, artifactInternal); chapter != nil {
			artifactHash = chapter.ArtifactHash
			contentType = "vod"
		}
	}
	if artifactHash == "" {
		p.logger.WithFields(logging.Fields{
			"internal_name": artifactInternal,
			"stream_name":   streamName,
		}).Warn("Artifact internal name not found; cannot resolve stream source")
		return control.OfflineNotUploaded, false, nil
	}

	if artifactResponse != nil {
		if tenantID != "" {
			trigger.TenantId = &tenantID
		}
		if streamID := artifactResponse.GetStreamId(); streamID != "" {
			trigger.StreamId = &streamID
			streamSource.StreamId = &streamID
		}
	}

	// Read-through relay: hand Mist a stable Helmsman URL for the artifact
	// regardless of warm state. Helmsman either serves the local file
	// (warm) or fetches from S3 via RelayResolve (cold), per admission
	// policy.
	_, artifactInfo := state.DefaultManager().FindNodeByArtifactHash(artifactHash)
	format := ""
	if artifactInfo != nil {
		format = artifactInfo.GetFormat()
		p.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"stream_name":   streamName,
			"file_path":     artifactInfo.GetFilePath(),
			"format":        format,
			"size_bytes":    artifactInfo.GetSizeBytes(),
		}).Debug("VOD artifact warm on this node; routing through relay anyway")
	}
	// Persisted descriptor — format + stream_internal_name in one DB
	// hit. The clip-writer nests as clips/<stream>/<hash>.<ext>, so
	// passing the stream name lets the relay probe the nested warm path.
	// VOD flat layout doesn't need it but the lookup is the same cost.
	// The DB format is the storage contract. Warm node state is telemetry
	// and may lag seed or processing corrections, so it only fills blanks.
	desc := lookupArtifactDescriptor(requestCtx, artifactHash)
	format = selectArtifactRelayFormat(desc, format)
	// Front-door reauthorization (mirrors /play): the authoritative byte cluster
	// — the adopted row's COALESCE(storage_cluster_id, origin_cluster_id) when we
	// already hold it, else Commodore's fresh origin_cluster_id — must be local
	// or in the tenant's current grants. Signed grants do not disappear during
	// a peer-channel reconnect. Refuse before adopting or
	// handing Mist a relay URL, so a revoked peer stops serving on the next
	// STREAM_SOURCE open. Local bytes always pass.
	authoritativeCluster := desc.AuthoritativeCluster
	if authoritativeCluster == "" {
		authoritativeCluster = originClusterID
	}
	grantPeers := artifactSourceAuthorizationPeers(artifactResponse, localArtifactMarked)
	if !control.AuthoritativeClusterServableWithPolicy(authoritativeCluster, tenantID, grantPeers, allowPlatformShared) {
		p.logger.WithFields(logging.Fields{
			"artifact_hash":         artifactHash,
			"authoritative_cluster": authoritativeCluster,
		}).Warn("STREAM_SOURCE: artifact authoritative cluster not in tenant peer set; refusing")
		return control.OfflineNotAuthorized, false, nil
	}
	// Direct-edge cross-cluster fill: viewer landed on an edge without going
	// through /play, so there's no local artifact row and no warm state.
	// STREAM_SOURCE is the front door here, so it must do the same
	// resolve→authorize→adopt as /play (one shared path): enforce the tenant
	// peer allowlist, federate, and adopt the local pointer row. RelayResolve
	// then serves from that row. xc.StreamInternalName gives clips their
	// nested relay route (clip/<stream>/<hash>.<ext>).
	// An already-adopted pointer is resolved again: the origin replaces an
	// uploaded source with its processed output in another container, and a
	// relay URL built from the adopted copy of the format names a file the
	// origin no longer serves. When the origin cannot answer, the adopted row
	// still routes the read.
	if needsOriginResolve(desc, originClusterID, tenantID) {
		if xc, err := control.ResolveAndAdoptRemoteArtifact(requestCtx, artifactHash, contentType, artifactInternal, originClusterID, tenantID, clusterPeers); err == nil && xc != nil {
			if xc.Format != "" {
				format = xc.Format
			}
			if xc.StreamInternalName != "" {
				desc.StreamInternal = xc.StreamInternalName
			}
			p.logger.WithFields(logging.Fields{
				"artifact_hash":  artifactHash,
				"origin_cluster": originClusterID,
				"format":         format,
				"peer_relay":     xc.PeerRelayURL != "",
			}).Debug("STREAM_SOURCE: cross-cluster artifact resolved + adopted from origin")
		} else if err != nil {
			p.logger.WithError(err).WithFields(logging.Fields{
				"artifact_hash":  artifactHash,
				"origin_cluster": originClusterID,
			}).Debug("STREAM_SOURCE: cross-cluster resolve/authorize failed")
		}
	}
	if format != "" {
		kind := kindFromAssetType(contentType)
		if kind == "" {
			kind = kindFromAssetType(desc.ArtifactType)
		}
		if kind == "" {
			kind = "vod"
		}
		relayURL := buildVODRelayURL(trigger.GetNodeId(), kind, artifactHash, format, desc.StreamInternal)
		if relayURL == "" {
			// No advertised relay base URL on this node — return offline so
			// Mist disconnects cleanly rather than dialing 127.0.0.1.
			p.logger.WithFields(logging.Fields{
				"artifact_hash": artifactHash,
				"stream_name":   streamName,
				"node_id":       trigger.GetNodeId(),
			}).Warn("STREAM_SOURCE: VOD artifact — no relay base URL advertised by node")
			return control.OfflineUnavailable, false, nil
		}

		go func(tr *ipcpb.MistTrigger, name string) {
			if err := p.sendTriggerToDecklog(tr); err != nil {
				p.logger.WithFields(logging.Fields{
					"stream_name":  name,
					"trigger_type": tr.GetTriggerType(),
					"error":        err,
				}).Error("Failed to send stream_source trigger to Decklog")
			}
		}(trigger, streamName)

		p.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"stream_name":   streamName,
			"format":        format,
			"relay_url":     relayURL,
		}).Info("VOD STREAM_SOURCE routed through Helmsman read-through relay")
		return relayURL, false, nil
	}

	p.logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash,
		"stream_name":   streamName,
	}).Warn("Artifact not found")

	go func(tr *ipcpb.MistTrigger, name string) {
		if err := p.sendTriggerToDecklog(tr); err != nil {
			p.logger.WithFields(logging.Fields{
				"stream_name":  name,
				"trigger_type": tr.GetTriggerType(),
				"error":        err,
			}).Error("Failed to send stream_source trigger to Decklog")
		}
	}(trigger, streamName)

	return control.OfflineNotUploaded, false, nil
}

// ValidatePullSourceURI returns true when a URI is parseable, uses a
// supported MistServer pull-input scheme, and is not in the always-blocked
// set (loopback, link-local, .internal, etc). It does NOT decide whether the
// tenant may use private sources — that needs the executing node's
// authenticated logical media-cluster binding and the tenant's signed grant
// for that cluster (placeResolvedPullSource checks both below).
func ValidatePullSourceURI(uri string) bool {
	return pullsource.IsValid(uri)
}

// resolvePullSource handles STREAM_SOURCE for pull+<internal_name> streams. We
// return balance:<foghorn-base> so MistInBalancer calls /source on this Foghorn
// to pick the actual origin (active in-cluster DTSC node vs the upstream URI).
// The stored upstream URI is never embedded in the returned string — /source
// re-resolves it server-side from Commodore.
func (p *Processor) resolvePullSource(requestCtx context.Context, streamName string, trigger *ipcpb.MistTrigger) (string, bool, error) {
	internalName := strings.TrimPrefix(streamName, "pull+")
	if internalName == "" {
		return control.OfflineInvalidToken, false, nil
	}

	ctx, cancel := context.WithTimeout(requestCtx, 5*time.Second)
	defer cancel()
	localResponse, localSnapshot, _, localMarked, localErr := p.localPullSource(ctx, internalName)
	if localMarked && localErr != nil {
		p.logger.WithError(localErr).WithField("stream_name", streamName).Warn("Marked local pull-source authority is unusable")
		return control.OfflineUnavailable, false, nil
	}
	resp := localResponse
	usedLocal := localMarked
	var err error
	if !localMarked && control.CommodoreClient != nil {
		resp, err = control.CommodoreClient.ResolvePullSourceByInternalName(ctx, internalName)
	}
	if !localMarked && (err != nil || resp == nil) {
		p.logger.WithFields(logging.Fields{
			"stream_name":   streamName,
			"internal_name": internalName,
			"error":         err,
		}).Warn("Failed to resolve pull source from Commodore")
		detail := "empty response"
		if err != nil {
			detail = err.Error()
		}
		p.recordPullSourceEvent(nil, internalName, "commodore_error", detail)
		return control.OfflineUnavailable, false, nil
	}
	if !usedLocal {
		p.promoteLocalPullSourceIfMatching(ctx, resp, localSnapshot)
	}
	if resp == nil || !resp.GetFound() {
		p.logger.WithField("stream_name", streamName).Warn("Pull source not found")
		p.recordPullSourceEvent(resp, internalName, "not_found", "")
		return control.OfflineNotConfigured, false, nil
	}
	if !resp.GetEnabled() {
		p.logger.WithField("stream_name", streamName).Info("Pull source disabled by tenant; refusing to start input")
		p.recordPullSourceEvent(resp, internalName, "disabled", "")
		return control.OfflineDisabled, false, nil
	}
	class, classErr := pullsource.Classify(resp.GetSourceUri())
	if class == pullsource.ClassBlocked {
		p.logger.WithFields(logging.Fields{
			"stream_name": streamName,
			"error":       classErr,
		}).Warn("Pull source URI is not supported; refusing")
		detail := ""
		if classErr != nil {
			detail = classErr.Error()
		}
		p.recordPullSourceEvent(resp, internalName, "blocked_uri", detail)
		return control.OfflineBlockedURI, false, nil
	}
	return p.placeResolvedPullSource(requestCtx, streamName, internalName, trigger, resp, localSnapshot, usedLocal)
}

// placeResolvedPullSource decides whether the node that fired STREAM_SOURCE may
// dial an enabled, non-blocked pull source, and returns the balance: template
// when it may. usedLocal marks a signed local source pair, whose ingest policy is
// evaluated for this exact node in addition to the cluster pin and consent.
func (p *Processor) placeResolvedPullSource(requestCtx context.Context, streamName, internalName string, trigger *ipcpb.MistTrigger, resp *commodorepb.ResolvePullSourceByInternalNameResponse, localSnapshot localauthority.SourceSnapshot, usedLocal bool) (string, bool, error) {
	// A source whose host was blocked after it was saved is never dialed.
	if entryID, blocked := p.blocklist.BlockedTarget(resp.GetSourceUri()); blocked {
		p.logger.WithFields(logging.Fields{
			"stream_name":        streamName,
			"tenant_id":          resp.GetTenantId(),
			"blocklist_entry_id": entryID,
		}).Warn("Refused pull from a blocked source host")
		abuse.RecordBlocklistRefusal(resp.GetTenantId())
		p.recordPullSourceEvent(resp, internalName, "blocked_uri", "source host is not allowed on this platform")
		return control.OfflineNotPlaced, false, nil
	}
	class, classErr := pullsource.Classify(resp.GetSourceUri())
	if classErr != nil {
		// Classify reports ClassBlocked with the error; placement below denies it.
		p.logger.WithError(classErr).WithField("stream_name", streamName).Debug("Pull source URI classification failed")
	}
	// Defensive placement check: the bootstrap/CLI layer + runtime CRUD
	// validators should have rejected misconfigured pulls upfront, but if
	// a stale row + new cluster policy / allowed_cluster_ids collide we
	// deny here rather than dial. Same shared helper as render / Commodore
	// apply / viewer routing / /source.
	triggerClusterID := p.resolveNodeClusterIDWithContext(requestCtx, trigger.GetNodeId())
	localCapability := false
	if class == pullsource.ClassPrivate {
		if usedLocal {
			localCapability = localTenantAllowsSourceCluster(localSnapshot.Tenant.Authority, triggerClusterID, true)
		} else {
			localCapability = p.clusterAllowsPrivatePullSources(requestCtx, streamName, resp.GetTenantId(), triggerClusterID)
		}
	}
	if usedLocal && !localTenantAllowsSourceCluster(localSnapshot.Tenant.Authority, triggerClusterID, false) {
		p.logger.WithFields(logging.Fields{"stream_name": streamName, "cluster_id": triggerClusterID}).Warn("Signed local pull source has no tenant grant for this cluster")
		return control.OfflineNotPlaced, false, nil
	}
	localCandidates := []pullsource.ClusterCapability{}
	if triggerClusterID != "" {
		localCandidates = append(localCandidates, pullsource.ClusterCapability{
			ID:                      triggerClusterID,
			AllowPrivatePullSources: localCapability,
		})
	}
	eligible, rejects := pullsource.FilterPlacementClusters(class, resp.GetAllowedClusterIds(), localCandidates)
	dialPlacement := control.SourceDialPermitted
	if usedLocal {
		dialPlacement = control.SourceDialNodePlacement(control.SourcePlacementPair(localSnapshot), triggerClusterID, trigger.GetNodeId(), time.Now())
	}
	if dialPlacement == control.SourceDialUnavailable {
		p.logger.WithFields(logging.Fields{"stream_name": streamName, "cluster_id": triggerClusterID, "node_id": trigger.GetNodeId()}).Warn("Signed ingest placement for this pull-source node is unavailable")
		return control.OfflineUnavailable, false, nil
	}
	if len(eligible) == 0 || dialPlacement == control.SourceDialDenied {
		detail := triggerClusterID
		if len(rejects) > 0 {
			detail = formatTriggerPlacementRejects(rejects, triggerClusterID)
		} else if dialPlacement == control.SourceDialDenied {
			detail = "ingest placement policy denies node " + trigger.GetNodeId()
		}
		// This cluster can't dial the upstream itself (allowed_cluster_ids
		// excludes it). Return "" non-abort so Mist's balance: template
		// asks /source, which falls through to resolveRemoteSource and
		// federates DTSC from an allowed cluster that's already pulling.
		p.logger.WithFields(logging.Fields{
			"stream_name": streamName,
			"cluster_id":  triggerClusterID,
			"detail":      detail,
		}).Info("Pull source not placeable here; delegating to /source for cross-cluster federation")
		p.recordPullSourceEvent(resp, internalName, "cluster_not_allowed_delegate", detail)
		return "", false, nil
	}

	if tid := resp.GetTenantId(); tid != "" {
		trigger.TenantId = &tid
	}
	if sid := resp.GetStreamId(); sid != "" {
		trigger.StreamId = &sid
	}

	// Mirror identity into the unified stream registry so pull streams
	// appear in /debug/stream-registry and registry-first source-runtime
	// resolvers (clip, DVR, federation DTSC) hit warm cache rather than
	// re-asking Commodore. ResolvePullSourceByInternalName carries no
	// playback_id or origin_cluster_id; those fill in on the next
	// ResolveStreamContext via the wire-two-writers path.
	if control.StreamRegistryInstance != nil && internalName != "" {
		control.StreamRegistryInstance.UpsertLocalSource(control.StreamEntry{
			StreamID:     resp.GetStreamId(),
			TenantID:     resp.GetTenantId(),
			InternalName: internalName,
			IngestMode:   control.IngestPull,
		})
	}

	base := control.FoghornBalancerSourceForNode(triggerClusterID, trigger.GetNodeId())
	if base == "" {
		p.logger.WithField("node_id", trigger.GetNodeId()).Error("Foghorn balancer base unresolved for pull source")
		p.recordPullSourceEvent(resp, internalName, "foghorn_base_unresolved", trigger.GetNodeId())
		return control.OfflineUnavailable, false, nil
	}

	p.logger.WithFields(logging.Fields{
		"stream_name":   streamName,
		"internal_name": internalName,
		"node_id":       trigger.GetNodeId(),
		"cluster_id":    triggerClusterID,
	}).Info("Resolved pull+ source to balance: URI; /source will pick origin")

	// The node-bound /source request admits the dial before recording the resolved
	// event that stamps its owning cluster. STREAM_SOURCE only supplies the resolver.
	return "balance:" + base, false, nil
}

func (p *Processor) resolveBareManagedStreamContext(ctx context.Context, streamName string) (*commodorepb.ResolveStreamContextResponse, string, error) {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	// Identifier-only read: declare no cluster. This Foghorn's CLUSTER_ID names
	// the process, which serves many virtual media clusters, so declaring it
	// would submit an infrastructure cluster to the entitlement gate and would
	// override the stream's actual placement in the answer.
	resp, err := p.commodoreClient.ResolveStreamContext(callCtx, "", "", streamName, "")
	cancel()
	if err != nil {
		return nil, "internal_name", err
	}
	if resp != nil && (resp.GetAdmitted() || resp.GetAdmissionReason() != "stream not found") {
		return resp, "internal_name", nil
	}

	callCtx, cancel = context.WithTimeout(ctx, 3*time.Second)
	resp, err = p.commodoreClient.ResolveStreamContext(callCtx, "", streamName, "", "")
	cancel()
	if err != nil {
		return nil, "playback_id", err
	}
	return resp, "playback_id", nil
}

// formatTriggerPlacementRejects renders FilterPlacementClusters rejections
// into a single recordPullSourceEvent detail string for STREAM_SOURCE refusals.
// Uses the executing clusterID as fallback context for empty-list rejects.
func formatTriggerPlacementRejects(rejects []pullsource.PlacementReject, triggerClusterID string) string {
	parts := make([]string, 0, len(rejects))
	for _, r := range rejects {
		switch r.Reason {
		case pullsource.PlacementRejectEmptyForPrivate:
			parts = append(parts, fmt.Sprintf("cluster=%s reason=empty_for_private", triggerClusterID))
		case pullsource.PlacementRejectUnknownCluster:
			parts = append(parts, fmt.Sprintf("cluster=%s reason=not_in_allowed_cluster_ids", r.ClusterID))
		case pullsource.PlacementRejectMissingPrivateCapability:
			parts = append(parts, fmt.Sprintf("cluster=%s reason=missing_private_capability", r.ClusterID))
		default:
			parts = append(parts, fmt.Sprintf("cluster=%s reason=%s", r.ClusterID, r.Reason))
		}
	}
	return strings.Join(parts, ";")
}

func (p *Processor) recordPullSourceEvent(resp *commodorepb.ResolvePullSourceByInternalNameResponse, internalName, kind, detail string) {
	if control.CommodoreClient == nil || internalName == "" || kind == "" {
		return
	}
	tenantID := p.systemTenantID.String()
	streamID := ""
	if resp != nil {
		if resp.GetTenantId() != "" {
			tenantID = resp.GetTenantId()
		}
		streamID = resp.GetStreamId()
	}
	go func() {
		ctx, cancel := context.WithTimeout(control.MediaRequestContext(context.Background(), "mist_stream_source"), 2*time.Second)
		defer cancel()
		if err := control.CommodoreClient.RecordPullSourceEvent(ctx, &commodorepb.RecordPullSourceEventRequest{
			TenantId:     tenantID,
			StreamId:     streamID,
			InternalName: internalName,
			EventKind:    kind,
			Detail:       detail,
		}); err != nil {
			p.logger.WithError(err).WithFields(logging.Fields{
				"internal_name": internalName,
				"event_kind":    kind,
			}).Debug("Failed to record pull-source lifecycle event")
		}
	}()
}

// resolveProcessSource returns the Mist source URL for a processing+ stream.
//
// Safe-wrapper inputs (.mp4, .mov, .mkv, .webm, .ts, .m3u8) route through
// Helmsman's /internal/artifact/upload/<hash>.<ext> relay — Mist reads via
// HTTP::URIReader and admission biases to memory-only for sequential
// one-shot reads, so a multi-GB upload doesn't double-write disk during
// processing.
//
// Unsafe wrappers (.avi, .flv, .m4v) cannot be opened by Mist over HTTP
// (FLV is fopen-only, AV input only auto-matches local paths, .m4v has
// no http source_match). For those the processing dispatcher stages the
// upload to disk before booting Mist, and Helmsman's processing+
// STREAM_SOURCE shortcut returns the local path. Foghorn should never
// be asked to resolve an unsafe-wrapper source — if we are, the stage
// is missing and handing Mist a presigned S3 URL it can't open would
// just spin the job. Abort instead so the trigger retries.
func (p *Processor) resolveProcessSource(artifactHash, nodeID string) (string, bool, error) {
	if artifactHash == "" {
		return control.OfflineInvalidToken, false, nil
	}
	db := control.GetDB()
	if db == nil {
		p.logger.Error("DB not available for process+ source resolution")
		return control.OfflineUnavailable, false, nil
	}

	queries := foghorndb.New(db)
	jobSourceURL, err := queries.LatestActiveProcessingSourceURL(context.Background(), foghorndb.LatestActiveProcessingSourceURLParams{
		ArtifactHash: sql.NullString{String: artifactHash, Valid: true}, NodeID: nodeID,
	})
	if err == nil && jobSourceURL.Valid && strings.TrimSpace(jobSourceURL.String) != "" {
		sourceURL := strings.TrimSpace(jobSourceURL.String)
		p.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"node_id":       nodeID,
		}).Info("Resolved process+ source from processing job")
		return sourceURL, false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		p.logger.WithError(err).WithField("artifact_hash", artifactHash).Warn("Failed to look up processing job source")
		return control.OfflineUnavailable, false, nil
	}

	format, err := queries.UploadedArtifactFormat(context.Background(), artifactHash)
	if err != nil {
		p.logger.WithError(err).WithField("artifact_hash", artifactHash).Warn("Failed to look up format for process+ source")
		return control.OfflineNotUploaded, false, nil
	}

	if isRelaySafeFormat(format) {
		relayURL := buildUploadRelayURL(nodeID, artifactHash, format)
		if relayURL == "" {
			// No relay base URL advertised by this node — return offline so
			// Mist disconnects cleanly rather than dialing a direct
			// presigned-S3 URL that bypasses Helmsman admission/pressure
			// handling. Foghorn can pick another node when the operator
			// fixes the missing config.
			p.logger.WithFields(logging.Fields{
				"artifact_hash": artifactHash,
				"node_id":       nodeID,
				"format":        format,
			}).Warn("process+ source: no relay base URL advertised by node")
			return control.OfflineUnavailable, false, nil
		}
		p.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"node_id":       nodeID,
			"format":        format,
			"relay_url":     relayURL,
		}).Info("Resolved process+ source to Helmsman upload relay")
		return relayURL, false, nil
	}

	p.logger.WithFields(logging.Fields{
		"artifact_hash": artifactHash,
		"node_id":       nodeID,
		"format":        format,
	}).Warn("process+ source: unsafe-wrapper input not staged locally by Helmsman")
	return control.OfflineUnavailable, false, nil
}

// managedSourceHeldOnNode reports whether a restart of streamName on nodeID is
// a running source continuing at a spent prepaid balance. Only a node whose
// sidecar still reports the configuration qualifies, so a spent tenant starts
// nothing new. Unknown billing, suspension and any other denial do not qualify.
func (p *Processor) managedSourceHeldOnNode(ctx context.Context, streamName, nodeID string) bool {
	registry := control.StreamRegistryInstance
	if registry == nil {
		return false
	}
	tenantID, applied := registry.ManagedVerifiedSource(nodeID, streamName)
	if !applied {
		return false
	}
	billing := p.GetBillingStatus(ctx, streamName, tenantID)
	return billing.BillingModel == "prepaid" && billing.IsBalanceNegative && !billing.IsSuspended &&
		(billing.DeniedReason == "" || billing.DeniedReason == sharedauthority.ReasonPrepaidBalanceUnavailable)
}

// handleStreamProcess returns cached MistServer process config for the
// STREAM_PROCESS trigger. MistServer's MistProc pipeline only runs in
// live / realtime modes — there is no VOD-mode processing. Stream-name
// support matrix:
//   - live+ / pull+   : live ingest. Config populated during
//     PUSH_REWRITE from ValidateStreamKeyResponse.
//   - dvr+<internal>  : rolling-DVR playback surface. Config resolves
//     from the dvr_processes_json snapshot stamped
//     onto foghorn.artifacts at StartDVR — that's the
//     durable authority across Foghorn restarts and
//     cache TTL, not the in-flight live cache.
//   - processing+     : simulated-live processing pipeline. Config
//     populated by ProcessingDispatcher (regular VOD
//     processing) or the chapter finalization queue
//     before job dispatch.
//   - vod+            : read-only file playback. MistProc does not
//     support VOD mode — NEVER returns config here.
func (p *Processor) handleStreamProcess(trigger *ipcpb.MistTrigger) (string, bool, error) {
	streamName := trigger.GetStreamProcess().GetStreamName()
	internalName := mist.ExtractInternalName(streamName)
	if binding, ok := streamident.ParseRuntimeBinding(streamName); ok {
		allowed, err := runtimeObservationAllowed(context.Background(), trigger.GetNodeId(), streamName)
		if err != nil {
			return "", true, err
		}
		if !allowed || binding.Role == streamident.RuntimeRelay {
			return "[]", false, nil
		}
	}
	cachedConfig := ""
	if p.streamCache != nil {
		if val, ok := p.streamCache.Peek("process:" + internalName); ok {
			if config, ok := val.(string); ok {
				cachedConfig = config
			}
		}
	}

	p.logger.WithFields(logging.Fields{
		"stream_name":   streamName,
		"internal_name": internalName,
		"node_id":       trigger.GetNodeId(),
	}).Debug("Processing STREAM_PROCESS trigger")

	// vod+ is the read-only playback path — Mist has no VOD-mode
	// MistProc. Return empty config explicitly so nothing tries to
	// boot Thumbs/sprite/Livepeer for it.
	if strings.HasPrefix(streamName, "vod+") {
		return "", false, nil
	}
	// A live publisher's accepted process config is part of its durable ingest
	// generation. Read it before the cache so a Foghorn restart, or a newer
	// authority arriving during an idempotent PUSH_REWRITE retry, cannot swap
	// policy beneath the active publisher.
	if strings.HasPrefix(streamName, "live+") || strings.HasPrefix(streamName, "pull+") {
		cfg, err := p.livepeerLiveProcessConfig(streamName, internalName, trigger.GetNodeId(), cachedConfig)
		return cfg, err != nil, err
	}
	if strings.HasPrefix(streamName, "processing+") {
		if cfg, err := p.livepeerProcessingProcessConfig(streamName, internalName, trigger.GetNodeId(), cachedConfig); cfg != "" || err != nil {
			return cfg, err != nil, err
		}
	}

	if !strings.Contains(streamName, "+") && mist.HasLivepeerProcesses(cachedConfig) {
		registry := control.StreamRegistryInstance
		if registry == nil {
			return "", true, fmt.Errorf("managed live transcode source identity unavailable")
		}
		entry, known := registry.CachedSourceByInternalName(internalName)
		if !known || entry.IngestMode != control.IngestMistNative {
			return "", true, fmt.Errorf("managed live transcode source identity unavailable")
		}
		cfg, err := p.livepeerLiveProcessConfig(streamName, internalName, trigger.GetNodeId(), cachedConfig)
		return cfg, err != nil, err
	}

	if cachedConfig != "" {
		if strings.HasPrefix(streamName, "dvr+") {
			cfg, err := safeRollingDVRProcessConfig(cachedConfig)
			return cfg, err != nil, err
		}
		return cachedConfig, false, nil
	}

	// dvr+<dvr_internal_name>: the durable answer is the dvr_processes_json
	// snapshot stamped onto foghorn.artifacts at StartDVR. The streamCache
	// only carries the in-flight live config; the snapshot is what
	// guarantees DVR-specific Thumbs/sprite tracks survive Foghorn
	// restarts and cache TTL.
	if strings.HasPrefix(streamName, "dvr+") {
		if cfg := p.resolveRollingDVRProcessConfig(internalName); cfg != "" {
			safeConfig, err := safeRollingDVRProcessConfig(cfg)
			return safeConfig, err != nil, err
		}
	}

	return "", false, nil
}

func safeRollingDVRProcessConfig(processesJSON string) (string, error) {
	if mist.HasLivepeerProcesses(processesJSON) {
		return "", fmt.Errorf("rolling DVR process config cannot contain Livepeer; transcodes require an assigned signed job")
	}
	return processesJSON, nil
}

func stampSignedLivepeerJob(processesJSON string, claims control.TranscodeJobClaims) (string, error) {
	return control.StampTranscodeJobConfigWithConfiguredSecret(processesJSON, claims, time.Now())
}

func (p *Processor) livepeerLiveProcessConfig(streamName, internalName, requestingNodeID, cachedConfig string) (string, error) {
	database := control.GetDB()
	if database != nil {
		ctx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
		defer cancel()
		row, err := foghorndb.New(database).ActiveLiveTranscodeJobContext(ctx, internalName)
		if err == nil {
			if row.NodeID != requestingNodeID {
				// A relay runs no origin-owned process. The empty answer is final;
				// it must not fall through to the shared stream's cached config.
				return "", nil
			}
			return stampSignedLivepeerJob(row.ProcessesJson, control.TranscodeJobClaims{
				ManifestID: streamName, AttemptOrGeneration: row.SessionID, Session: row.SessionID,
				NodeID: row.NodeID, ClusterID: row.ClusterID, TenantID: row.TenantID,
			})
		}
		if !errors.Is(err, sql.ErrNoRows) {
			if cachedConfig != "" && !mist.HasLivepeerProcesses(cachedConfig) {
				return cachedConfig, nil
			}
			return "", fmt.Errorf("resolve active live transcode job: %w", err)
		}
	}
	if cachedConfig == "" {
		return "", nil
	}
	if !mist.HasLivepeerProcesses(cachedConfig) {
		return cachedConfig, nil
	}

	// Managed/pull streams do not own an ingest_sessions row. Bind them to the
	// HA-replicated current stream generation instead of minting an unbounded
	// node-only bearer token.
	stream := state.DefaultManager().GetStreamState(internalName)
	if stream == nil || stream.NodeID == "" || stream.TenantID == "" || stream.StartedAt == nil || stream.Status != "live" {
		return "", fmt.Errorf("managed live transcode has no active assigned generation")
	}
	if stream.NodeID != requestingNodeID {
		return "", nil
	}
	node := state.DefaultManager().GetNodeState(requestingNodeID)
	if node == nil || node.ClusterID == "" {
		return "", fmt.Errorf("managed live transcode node has no cluster")
	}
	generation := "state:" + strconv.FormatInt(stream.StartedAt.UTC().UnixNano(), 10)
	authoritativeConfig := mist.StripLivepeerJobToken(cachedConfig)
	digest, err := mist.LivepeerJobSpecDigest(authoritativeConfig)
	if err != nil {
		return "", err
	}
	if stream.LivepeerGeneration == generation {
		if stream.LivepeerProcessesJSON == "" || stream.LivepeerSpecDigest == "" {
			return "", fmt.Errorf("managed live transcode generation has an incomplete policy binding")
		}
		authoritativeConfig = stream.LivepeerProcessesJSON
		digest = stream.LivepeerSpecDigest
	} else {
		bound, bindErr := state.DefaultManager().BindStreamLivepeerAuth(internalName, authoritativeConfig, digest, generation)
		if bindErr != nil {
			return "", bindErr
		}
		authoritativeConfig = bound.LivepeerProcessesJSON
		digest = bound.LivepeerSpecDigest
	}
	stamped, err := stampSignedLivepeerJob(authoritativeConfig, control.TranscodeJobClaims{
		ManifestID: streamName, AttemptOrGeneration: generation, Session: generation,
		NodeID: requestingNodeID, ClusterID: node.ClusterID, TenantID: stream.TenantID,
	})
	if err != nil {
		return "", err
	}
	_ = digest // stampSignedLivepeerJob independently verifies the bound digest.
	return stamped, nil
}

func (p *Processor) livepeerProcessingProcessConfig(streamName, artifactHash, requestingNodeID, cachedConfig string) (string, error) {
	database := control.GetDB()
	if database == nil {
		if cachedConfig == "" {
			return "", nil
		}
		return "", fmt.Errorf("processing transcode database unavailable")
	}
	row, err := foghorndb.New(database).ActiveProcessingTranscodeJobContext(context.Background(), artifactHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			chapter, chapterErr := foghorndb.New(database).ActiveChapterTranscodeJobContext(context.Background(), artifactHash)
			if chapterErr == nil {
				if chapter.ProcessingNodeID != requestingNodeID || chapter.ProcessesJson == "" {
					return "", fmt.Errorf("chapter transcode config requested by unassigned node")
				}
				node := state.DefaultManager().GetNodeState(requestingNodeID)
				if node == nil || node.ClusterID == "" {
					return "", fmt.Errorf("chapter transcode node has no cluster")
				}
				jobID := foghorndb.ChapterFinalizeJobID(chapter.FinalizeAttempts, chapter.ChapterID)
				return stampSignedLivepeerJob(chapter.ProcessesJson, control.TranscodeJobClaims{
					ManifestID: streamName, JobID: jobID, AttemptOrGeneration: strconv.Itoa(int(chapter.FinalizeAttempts)),
					Session: jobID, NodeID: requestingNodeID, ClusterID: node.ClusterID, TenantID: chapter.TenantID,
				})
			}
			err = chapterErr
		}
		if cachedConfig != "" && !mist.HasLivepeerProcesses(cachedConfig) {
			return cachedConfig, nil
		}
		return "", err
	}
	if row.ProcessingNodeID != requestingNodeID || !row.ProcessesJson.Valid {
		return "", fmt.Errorf("processing transcode config requested by unassigned node")
	}
	node := state.DefaultManager().GetNodeState(requestingNodeID)
	if node == nil || node.ClusterID == "" {
		return "", fmt.Errorf("processing transcode node has no cluster")
	}
	return stampSignedLivepeerJob(row.ProcessesJson.String, control.TranscodeJobClaims{
		ManifestID: streamName, JobID: row.JobID, AttemptOrGeneration: strconv.Itoa(int(row.RetryCount.Int32)),
		Session: row.JobID, NodeID: requestingNodeID, ClusterID: node.ClusterID, TenantID: row.TenantID,
	})
}

// resolveRollingDVRProcessConfig returns the DVR lifecycle processes_json
// snapshot stored on the DVR artifact row at StartDVR. The snapshot
// is the authority: it survives Foghorn restarts and cache TTL expiry
// that the PUSH_REWRITE-populated streamCache does not. The in-memory
// cache is only a fast path for live ingest — dvr+ playback must not
// depend on it.
func (p *Processor) resolveRollingDVRProcessConfig(dvrInternalName string) string {
	db := control.GetDB()
	if db == nil || dvrInternalName == "" {
		return ""
	}
	processesJSON, err := foghorndb.New(db).RollingDVRProcessConfig(context.Background(), sql.NullString{String: dvrInternalName, Valid: true})
	if err != nil {
		return ""
	}
	if !processesJSON.Valid {
		return ""
	}
	return processesJSON.String
}

// handlePushEnd processes PUSH_END trigger (non-blocking)
func (p *Processor) handlePushEnd(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_PushEnd)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for PushEnd: %T", trigger.GetTriggerPayload())
	}
	pushEnd := payload.PushEnd
	internalName := mist.ExtractInternalName(pushEnd.GetStreamName())

	// processing+ push completions are handled sidecar-side (signals job handler)
	if strings.HasPrefix(pushEnd.GetStreamName(), "processing+") {
		return "", false, nil
	}

	_, reportable, resolveErr := p.finalReportContext(trigger, pushEnd.GetStreamName(), reportServe, "")
	if resolveErr != nil || !reportable {
		return "", false, resolveErr
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		pushEnd.StreamId = &streamID
	}

	var decklogErr error

	// Raw PUSH_END fields contain destination credentials and Mist log text.
	// Preserve the operational event without exporting those secrets.
	if err := p.sendTriggerToDecklog(sanitizeRestreamTriggerForDecklog(trigger)); err != nil {
		p.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"push_id":       pushEnd.GetPushId(),
			"trigger_type":  trigger.GetTriggerType(),
			"error":         err,
		}).Error("Failed to send push end trigger to Decklog")
		decklogErr = err
	}

	// Update multistream push target status based on push result
	targetURI := pushEnd.GetTargetUriAfter()
	if targetURI == "" {
		targetURI = pushEnd.GetTargetUriBefore()
	}
	if targetURI != "" {
		status := "idle"
		var lastErr *string
		if pushEnd.GetPushStatus() != "" && pushEnd.GetPushStatus() != "0" {
			status = "failed"
			message := "restream push failed"
			lastErr = &message
		}
		p.updatePushTargetStatus(pushEnd.GetStreamName(), targetURI, status, lastErr, trigger.GetTriggerUnixMillis())
	}

	if decklogErr != nil && shouldSurfaceDecklogError(trigger) {
		return "", false, decklogErr
	}
	return "", false, nil
}

func (p *Processor) handleRestreamStatus(trigger *ipcpb.MistTrigger) (string, bool, error) {
	report := trigger.GetRestreamStatus()
	if report == nil || strings.TrimSpace(report.GetTargetId()) == "" || strings.TrimSpace(report.GetStreamName()) == "" {
		return "", false, errors.New("restream status is missing target identity")
	}
	tracked, found := lookupPushTargetID(
		report.GetStreamName(), report.GetTargetId(), report.GetSourceGeneration(), report.GetTargetRevision(), report.GetActivationAttempt(),
	)
	durablySuperseded := false
	if !found {
		lookupCtx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
		durable, err := control.ResolveAdmissionPushTargetIdentity(
			lookupCtx, report.GetTenantId(), report.GetSourceGeneration(), report.GetTargetRevision(), report.GetActivationAttempt(), report.GetTargetId(),
		)
		cancel()
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "restream status target identity is unavailable")
		}
		if err != nil {
			return "", false, fmt.Errorf("restore restream target identity: %w", err)
		}
		if durable.InternalName != mist.ExtractInternalName(report.GetStreamName()) {
			return "", false, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "restream status stream identity does not match the durable obligation")
		}
		reportedAttempt := strings.TrimSpace(report.GetActivationAttempt())
		durableAttempt := strings.TrimSpace(durable.ActivationAttempt)
		attemptConflicts := reportedAttempt != "" && durableAttempt != "" && durableAttempt != reportedAttempt
		durablySuperseded = durable.LatestRevision > durable.TargetRevision || attemptConflicts
		tracked = pushTargetInfo{
			TargetID: durable.TargetID, TenantID: durable.TenantID, StreamID: durable.StreamID,
			SourceGeneration: durable.SourceGeneration, TargetRevision: durable.TargetRevision,
			ActivationAttempt: durable.ActivationAttempt,
			Platform:          durable.Platform, NodeID: durable.NodeID, MistPushID: durable.MistPushID, MaxViewers: durable.MaxViewers,
			Current: durable.SourceLive && !durablySuperseded,
		}
	}
	if tracked.TenantID != report.GetTenantId() ||
		(tracked.StreamID != "" && tracked.StreamID != report.GetStreamId()) ||
		(tracked.SourceGeneration != "" && tracked.SourceGeneration != report.GetSourceGeneration()) ||
		(tracked.TargetRevision > 0 && tracked.TargetRevision != report.GetTargetRevision()) ||
		(tracked.NodeID != "" && tracked.NodeID != trigger.GetNodeId()) {
		return "", false, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "restream status does not match the desired-set fence")
	}
	report.NodeId = trigger.GetNodeId()
	statusValue := ""
	var lastError *string
	switch report.GetState() {
	case ipcpb.RestreamState_RESTREAM_STATE_PUSHING:
		statusValue = "pushing"
	case ipcpb.RestreamState_RESTREAM_STATE_IDLE:
		statusValue = "idle"
	case ipcpb.RestreamState_RESTREAM_STATE_FAILED:
		statusValue = "failed"
		message := "restream push failed"
		lastError = &message
	case ipcpb.RestreamState_RESTREAM_STATE_PENDING:
		statusValue = "pending"
	case ipcpb.RestreamState_RESTREAM_STATE_RETRYING:
		statusValue = "retrying"
	case ipcpb.RestreamState_RESTREAM_STATE_STOPPING:
		statusValue = "stopping"
	default:
		return "", false, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "restream status has an unsupported state")
	}
	finalReport := trigger.GetTriggerType() == string(mist.TriggerRestreamStatusFinal)
	terminalRuntimeState := report.GetState() == ipcpb.RestreamState_RESTREAM_STATE_IDLE || report.GetState() == ipcpb.RestreamState_RESTREAM_STATE_FAILED
	if finalReport && !terminalRuntimeState {
		return "", false, ingesterrors.NewTerminal(ipcpb.IngestErrorCode_INGEST_ERROR_INTERNAL, "final restream status must carry a terminal runtime state")
	}
	if !finalReport {
		return "", false, p.applyRestreamStatus(trigger, report, tracked, durablySuperseded, statusValue, lastError, finalReport)
	}
	// The final report is the restream's usage record. Its payload is already URI/log-free and carries a
	// stable source event ID, so it is safe to publish, also again on a retry. It is published before any
	// runtime or status change, so a failure there cannot hold it back, and those changes run even when it
	// cannot be published. A failed publish decides the result alone: it keeps the event whatever else failed.
	publishErr := p.sendTriggerToDecklog(trigger)
	applyErr := p.applyRestreamStatus(trigger, report, tracked, durablySuperseded, statusValue, lastError, finalReport)
	if publishErr != nil {
		if applyErr != nil {
			p.logger.WithError(applyErr).WithField("target_id", report.GetTargetId()).Warn("Restream final status was not applied")
		}
		return "", false, publishErr
	}
	return "", false, applyErr
}

// applyRestreamStatus applies a validated report to the target's runtime identity, its capacity and its
// customer-visible status, and forwards a non-final one as a live-state observation.
func (p *Processor) applyRestreamStatus(trigger *ipcpb.MistTrigger, report *ipcpb.PushTargetStatusReport, tracked pushTargetInfo, durablySuperseded bool, statusValue string, lastError *string, finalReport bool) error {
	terminalRuntimeState := report.GetState() == ipcpb.RestreamState_RESTREAM_STATE_IDLE || report.GetState() == ipcpb.RestreamState_RESTREAM_STATE_FAILED
	reportedAttempt := strings.TrimSpace(report.GetActivationAttempt())
	trackedAttempt := strings.TrimSpace(tracked.ActivationAttempt)
	attemptIdentityMatches := trackedAttempt == reportedAttempt
	// A pre-attempt-fence sidecar can still prove the runtime identity with an
	// already-bound positive Mist ID. Never adopt its first reported ID: after a
	// same-revision re-arm that report could be a replay from the prior runtime.
	legacyBoundIdentityMatches := reportedAttempt == "" && trackedAttempt != "" &&
		tracked.MistPushID > 0 && tracked.MistPushID == report.GetMistPushId()
	runtimeIdentityMatches := attemptIdentityMatches || legacyBoundIdentityMatches
	if finalReport && tracked.Current && attemptIdentityMatches && tracked.MistPushID <= 0 && report.GetMistPushId() > 0 {
		bindCtx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
		bound, bindErr := control.BindAdmissionPushTargetMistIDIfAbsent(
			bindCtx, trigger.GetNodeId(), report.GetSourceGeneration(), report.GetTargetRevision(), report.GetActivationAttempt(), report.GetTargetId(), report.GetMistPushId(),
		)
		cancel()
		if bindErr != nil {
			p.observeRestreamFinalFence("bind_failed")
			return fmt.Errorf("bind Mist push identity from restream final: %w", bindErr)
		}
		if !bound {
			lookupCtx, lookupCancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
			durable, durableErr := control.ResolveAdmissionPushTargetIdentity(
				lookupCtx, report.GetTenantId(), report.GetSourceGeneration(), report.GetTargetRevision(), report.GetActivationAttempt(), report.GetTargetId(),
			)
			lookupCancel()
			if durableErr != nil {
				p.observeRestreamFinalFence("bind_failed")
				return fmt.Errorf("verify raced Mist push identity from restream final: %w", durableErr)
			}
			tracked.MistPushID = durable.MistPushID
			if strings.TrimSpace(durable.ActivationAttempt) == reportedAttempt &&
				durable.MistPushID == report.GetMistPushId() {
				bindCurrentPushTargetMistID(report.GetStreamName(), tracked, report.GetMistPushId())
			}
		} else {
			tracked.MistPushID = report.GetMistPushId()
			if !bindCurrentPushTargetMistID(report.GetStreamName(), tracked, report.GetMistPushId()) {
				if current, currentFound := lookupPushTargetID(report.GetStreamName(), report.GetTargetId(), report.GetSourceGeneration(), report.GetTargetRevision()); currentFound {
					tracked = current
				}
			}
			if tracked.MistPushID == report.GetMistPushId() {
				p.observeRestreamFinalFence("bound_from_final")
			}
		}
	}
	if finalReport && tracked.Current && tracked.MistPushID > 0 && tracked.MistPushID != report.GetMistPushId() {
		outcome := "mist_id_mismatch"
		if report.GetMistPushId() <= 0 {
			outcome = "missing_reported_id"
		}
		p.observeRestreamFinalFence(outcome)
		p.logger.WithFields(logging.Fields{
			"stream_name": report.GetStreamName(), "target_id": report.GetTargetId(),
			"reported_mist_push_id": report.GetMistPushId(), "current_mist_push_id": tracked.MistPushID,
		}).Warn("Publishing restream final without applying current-runtime side effects")
		runtimeIdentityMatches = false
	}
	if finalReport && tracked.Current && attemptIdentityMatches && tracked.MistPushID <= 0 && report.GetMistPushId() <= 0 {
		// The activation-attempt fence uniquely owns this final even though
		// neither side learned Mist's process ID.
		p.observeRestreamFinalFence("accepted_unbound")
	}
	supersededRuntimeIdentity := durablySuperseded || (!tracked.Current && hasNewerCurrentPushTargetRevision(
		report.GetStreamName(), report.GetTargetId(), report.GetSourceGeneration(), report.GetTargetRevision(), report.GetActivationAttempt(),
	))
	applyTerminalSideEffects := runtimeIdentityMatches && !supersededRuntimeIdentity &&
		(finalReport || restreamReasonIsTerminal(report.GetReason())) && terminalRuntimeState
	if applyTerminalSideEffects {
		if !supersededRuntimeIdentity {
			if err := p.releaseRestreamCapacity(tracked); err != nil {
				return fmt.Errorf("release restream delivery capacity: %w", err)
			}
		}
		retirePushTargetID(report.GetStreamName(), report.GetTargetId(), report.GetSourceGeneration(), report.GetTargetRevision(), report.GetActivationAttempt())
	}
	rearmIdentityMatches := runtimeIdentityMatches || (attemptIdentityMatches && report.GetMistPushId() <= 0)
	if finalReport && tracked.Current && rearmIdentityMatches && !supersededRuntimeIdentity {
		switch report.GetReason() {
		case ipcpb.RestreamReason_RESTREAM_REASON_COMPLETED,
			ipcpb.RestreamReason_RESTREAM_REASON_NETWORK_ERROR,
			ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR,
			ipcpb.RestreamReason_RESTREAM_REASON_MEDIA_SELECTION_FAILED:
			rearmed, err := control.RearmAdmissionPushTargetsAfterRuntimeEnd(
				context.Background(), report.GetTenantId(), mist.ExtractInternalName(report.GetStreamName()),
				report.GetSourceGeneration(), report.GetTargetRevision(),
			)
			if err != nil {
				return err
			}
			if rearmed {
				statusValue = "retrying"
				if report.GetState() == ipcpb.RestreamState_RESTREAM_STATE_FAILED {
					message := "restream delivery interrupted"
					lastError = &message
				} else {
					lastError = nil
				}
			}
		}
	}
	// Operational status ordering uses one Foghorn clock domain. Node times
	// remain part of the immutable final fact for metering, but must not make a
	// skewed edge update older or newer than server-originated capacity states.
	eventTime := time.Now().UnixMilli()
	// A status from the latest retired identity may finish teardown truthfully,
	// but no retired generation or revision may overwrite a current successor.
	statusIdentityMatches := runtimeIdentityMatches || (attemptIdentityMatches && report.GetMistPushId() <= 0)
	statusSuperseded := supersededRuntimeIdentity || !statusIdentityMatches
	if !statusSuperseded {
		if statusErr := p.updatePushTargetStatusByID(report.GetTargetId(), report.GetTenantId(), report.GetStreamName(), statusValue, restreamReasonCode(report.GetReason()), lastError, eventTime); statusErr != nil {
			return statusErr
		}
	}
	if finalReport {
		return nil
	}
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		// Non-final status is an operational live-state observation. The next
		// edge report repairs a dropped observation, so do not make this
		// non-durable trigger retry or interfere with runtime reconciliation.
		p.logger.WithFields(logging.Fields{
			"stream_name": report.GetStreamName(), "target_id": report.GetTargetId(),
			"state": report.GetState().String(), "error": err,
		}).Warn("Failed to send restream live-state observation to Decklog")
	}
	return nil
}

func (p *Processor) observeRestreamFinalFence(outcome string) {
	if p != nil && p.metrics != nil && p.metrics.RestreamFinalFences != nil {
		p.metrics.RestreamFinalFences.WithLabelValues(outcome).Inc()
	}
}

// handlePushInputClose processes PUSH_INPUT_CLOSE (publisher source
// disconnected). This is the canonical "source_active=false" edge that lets
// the next PUSH_REWRITE resume rather than contend with a stale live source.
// Non-blocking:
// the response is ignored by Mist (this is an async trigger). Failure to
// flip registry state still forwards the trigger to Decklog for audit.
func (p *Processor) handlePushInputClose(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_PushInputClose)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for PushInputClose: %T", trigger.GetTriggerPayload())
	}
	pic := payload.PushInputClose
	internalName := mist.ExtractInternalName(pic.GetStreamName())

	// processing+ push_input_close fires when a transcoding job's input
	// process exits. That is sidecar-local job lifecycle, not publisher
	// admission state — skip the registry flip.
	if strings.HasPrefix(pic.GetStreamName(), "processing+") {
		return "", false, nil
	}

	// The close stays inside Foghorn: no analytics consumer handles it, and
	// stream_end / stream_lifecycle_update record the stream going offline.
	_, reportable, resolveErr := p.finalReportContext(trigger, pic.GetStreamName(), reportRun, "")
	if resolveErr != nil || !reportable {
		return "", false, resolveErr
	}

	// End the exact ingest generation this publisher held (event-time fenced against PID
	// reuse). Its recording keeps running through Mist's resume window, so a reconnect to
	// the same buffer continues it; Mist's buffer unload ends it otherwise (see
	// FinalizeIngestSessionClose). Requires Mist's connector PID (payload field 4). A
	// finalize error is surfaced (retryable NACK) so the durable close is re-sent rather
	// than silently acked.
	var closeFinalizeErr error
	pid := pic.GetPid()
	if pid <= 0 {
		// Fail closed: Mist supplies the connector PID on PUSH_INPUT_CLOSE (payload field 4);
		// a missing one is malformed and cannot finalize its session or fence the registry
		// flip. NACK (retryable) rather than silently ack a close that finalizes nothing.
		closeFinalizeErr = fmt.Errorf("PUSH_INPUT_CLOSE missing connector PID for stream %q", internalName)
		p.logger.WithField("internal_name", internalName).
			Error("PUSH_INPUT_CLOSE has no Mist connector PID; failing closed (retryable NACK)")
	} else {
		fin, finErr := control.FinalizeIngestSessionClose(context.Background(), trigger.GetTenantId(), trigger.GetNodeId(), pid, pic.GetTriggerUnixMillis(), internalName, p.logger)
		switch {
		case finErr != nil:
			// Finalization FAILED (e.g. DB outage): surface a retryable NACK and mutate NO
			// volatile state — do NOT flip the source inactive. Flipping here would admit
			// another publisher while the close is still unresolved.
			closeFinalizeErr = finErr
			p.logger.WithError(finErr).WithFields(logging.Fields{
				"internal_name": internalName,
				"node_id":       trigger.GetNodeId(),
				"connector_pid": pid,
			}).Error("Failed to finalize ingest session on PUSH_INPUT_CLOSE; returning retryable error (no source flip)")
		case fin.EndedSessionID == "":
			// A delayed close is fenced by event time; an idempotent retry finds the session already
			// ended. The transaction that first ended a session also persisted its offline obligation.
			p.logger.WithFields(logging.Fields{"internal_name": internalName, "connector_pid": pid}).
				Debug("PUSH_INPUT_CLOSE fenced or already finalized")
		default:
			p.logger.WithFields(logging.Fields{
				"internal_name":     internalName,
				"ingest_generation": fin.EndedSessionID,
				"binary_name":       pic.GetBinaryName(),
				"machine_reason":    pic.GetMachineReason(),
			}).Info("PUSH_INPUT_CLOSE finalized ingest session")
			// Release THIS session's placement claim whenever it was durably ended — INDEPENDENT of
			// whether this replica's local registry still holds the projection to flip. The release is
			// token-fenced (fin.ClaimToken), so it gives back only this session's claim and never a
			// replacement's; gating it on a local cache flip would strand the claim on a replica whose
			// projection was missed. The cluster/owner come from the ended session, not the node's
			// present registration, so a node reassigned mid-session still gives back the right claim.
			p.releaseActiveIngestPlacement(fin.ClusterID, trigger.GetTenantId(), internalName, fin.ClaimToken, trigger.GetNodeId(), trigger.GetControlCellId())
		}
	}

	// Surface a finalize failure as a retryable NACK so Helmsman re-sends the durable
	// close (every effect above is idempotent on the retry) rather than truncating its WAL.
	if closeFinalizeErr != nil {
		return "", false, closeFinalizeErr
	}
	return "", false, nil
}

// handlePushOutStart processes PUSH_OUT_START trigger (blocking)
func (p *Processor) handlePushOutStart(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_PushOutStart)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for PushOutStart: %T", trigger.GetTriggerPayload())
	}
	pushOutStart := payload.PushOutStart
	// nodeID is available via trigger.GetNodeId() and flows to Decklog with the full trigger
	internalName := mist.ExtractInternalName(pushOutStart.GetStreamName())

	sessionCluster := trigger.GetClusterId()
	info := p.applyStreamContext(trigger, internalName)
	// An empty answer cancels the push: this node has no business sending the
	// owner's media anywhere.
	if p.observationRefused(context.Background(), trigger, sessionCluster, info.TenantID, pushOutStart.GetStreamName()) {
		return "", false, nil
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		pushOutStart.StreamId = &streamID
	}

	// Control-plane stream lifecycle is derived from Decklog events.

	// PUSH_OUT_START's target is the full credential-bearing URI. Export a
	// sanitized clone so logs, Kafka, DLQ, and ClickHouse never receive it.
	if err := p.sendTriggerToDecklog(sanitizeRestreamTriggerForDecklog(trigger)); err != nil {
		p.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"trigger_type":  trigger.GetTriggerType(),
			"error":         err,
		}).Error("Failed to send push out start trigger to Decklog")
	}

	// Mist fires PUSH_OUT_START before the output connects, so the trigger does
	// not show the target pushing: the destination can still refuse it. A target
	// becomes pushing only from Helmsman's restream status report, sent once
	// Mist's push status shows the output sending media.

	return pushOutStart.GetPushTarget(), false, nil
}

func sanitizeRestreamTriggerForDecklog(trigger *ipcpb.MistTrigger) *ipcpb.MistTrigger {
	if trigger == nil {
		return nil
	}
	clean, ok := proto.Clone(trigger).(*ipcpb.MistTrigger)
	if !ok {
		return nil
	}
	if pushStart := clean.GetPushOutStart(); pushStart != nil {
		pushStart.PushTarget = ""
	}
	if pushEnd := clean.GetPushEnd(); pushEnd != nil {
		pushEnd.TargetUriBefore = ""
		pushEnd.TargetUriAfter = ""
		pushEnd.LogMessages = ""
	}
	return clean
}

// handleUserNew processes USER_NEW trigger (blocking)
func (p *Processor) handleUserNew(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_ViewerConnect)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for ViewerConnect: %T", trigger.GetTriggerPayload())
	}
	userNew := payload.ViewerConnect
	internalName := mist.ExtractInternalName(userNew.GetStreamName())
	requestCtx := control.MediaRequestContext(context.Background(), "mist_user_new")
	requestCtx, cancelRequest := context.WithTimeout(requestCtx, 3*time.Second)
	defer cancelRequest()
	p.logger.WithFields(logging.Fields{
		"session_id":      userNew.GetSessionId(),
		"internal_name":   internalName,
		"connection_addr": userNew.GetHost(),
		"connector":       userNew.GetConnector(),
		"node_id":         trigger.GetNodeId(),
	}).Debug("Processing USER_NEW trigger")

	if !mist.IsPlaybackViewerRequest(userNew.GetConnector(), userNew.GetRequestUrl()) {
		p.logger.WithFields(logging.Fields{
			"session_id":    userNew.GetSessionId(),
			"internal_name": internalName,
			"connector":     userNew.GetConnector(),
			"node_id":       trigger.GetNodeId(),
		}).Debug("Ignoring non-viewer USER_NEW connector")
		return "true", false, nil
	}

	info, contextErr := p.applyStreamContextWithContextError(requestCtx, trigger, userNew.GetStreamName())
	if info.TenantID == "" && controlPlaneFault(contextErr) {
		return "", true, undecidedViewer("resolve viewer stream context", contextErr)
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		userNew.StreamId = &streamID
	}
	if artifactHash := trigger.GetArtifactHash(); artifactHash != "" {
		userNew.ArtifactHash = &artifactHash
	}
	if info.OriginClusterID != "" {
		trigger.OriginClusterId = &info.OriginClusterID
		userNew.OriginClusterId = &info.OriginClusterID
	}

	// The serving cluster comes from the immutable NodeSession rebound in
	// processMistTrigger. Re-resolve from server-owned node state when available
	// so direct unit callers and reconnects cannot make a payload cluster
	// authoritative. This gate precedes every viewer-side effect.
	viewerCluster := strings.TrimSpace(p.resolveNodeClusterIDWithContext(requestCtx, trigger.GetNodeId()))
	if viewerCluster == "" {
		viewerCluster = strings.TrimSpace(trigger.GetClusterId())
	}
	acceptedPull := p.acceptedSourcePull(requestCtx, userNew.GetStreamName(), trigger.GetNodeId(), userNew.GetConnector(), userNew.GetRequestUrl())
	if !acceptedPull && info.TenantID != "" {
		// The platform staging a processing job's source on this node: not a
		// viewer, so no cluster/placement/capacity admission, no viewer session
		// and nothing reported to analytics.
		if artifactHash, ok := p.acceptedProcessingSourceRead(info.TenantID, internalName, trigger.GetNodeId(), userNew.GetConnector(), userNew.GetRequestUrl()); ok {
			p.logger.WithFields(logging.Fields{
				"session_id":    userNew.GetSessionId(),
				"internal_name": internalName,
				"node_id":       trigger.GetNodeId(),
				"artifact_hash": artifactHash,
			}).Info("Admitting processing source read on USER_NEW")
			return "true", false, nil
		}
	}
	if info.TenantID == "" || viewerCluster == "" || (!acceptedPull && (p.viewerClusterAccess == nil || !p.viewerClusterAccess(viewerCluster, info.TenantID, info.OfficialClusterID, info.ClusterPeers))) {
		p.logger.WithFields(logging.Fields{
			"session_id":    userNew.GetSessionId(),
			"internal_name": internalName,
			"tenant_id":     info.TenantID,
			"cluster_id":    viewerCluster,
		}).Warn("Rejecting viewer: serving cluster is not authorized for tenant")
		return "false", false, nil
	}

	if !acceptedPull {
		policyCtx := WithPlaybackDenyNode(requestCtx, trigger.GetNodeId())
		if mist.PlayRewriteDecidesPlayback(userNew.GetConnector()) {
			policyCtx = withPlaybackWebhookPlayDecision(policyCtx)
		}
		decision, err := p.enforcePlaybackPolicy(policyCtx, internalName, info, userNew)
		if playbackUndecided(err) {
			return "", true, err
		}
		if err != nil {
			p.logger.WithError(err).WithField("internal_name", internalName).Error("playback policy enforcement errored; denying")
			return "false", false, nil
		}
		if decision != "true" {
			return decision, false, nil
		}
		// An unverified account's streams play only for its owner's preview,
		// whose token the resolved URLs carry. A billing read that cannot
		// answer carries the remembered trust level, or unverified.
		if billing := p.GetBillingStatus(requestCtx, internalName, info.TenantID); billing != nil {
			if billing.DeniedReason == tenantInactiveReason {
				p.logger.WithFields(logging.Fields{
					"session_id":    userNew.GetSessionId(),
					"internal_name": internalName,
					"tenant_id":     info.TenantID,
					"reason":        billing.DeniedReason,
				}).Info("Rejecting viewer: stream owner is not active")
				return "false", false, nil
			}
			if refusal := control.UnverifiedPlaybackRefusal(billing.AccountUnverified, info.TenantID, mist.OwnerPreviewToken(userNew.GetRequestUrl())); refusal != nil {
				p.logger.WithFields(logging.Fields{
					"session_id":    userNew.GetSessionId(),
					"internal_name": internalName,
					"tenant_id":     info.TenantID,
					"reason":        grpcutil.TenantUnverifiedPlaybackReason,
				}).Info("Rejecting viewer: stream owner account is unverified")
				return "false", false, nil
			}
		}
	}

	// Viewer-side load gate: when the broadcaster is on free tier and the
	// serving cluster is under load, deny new viewers. Over-allowance free
	// streams are gated sooner (80%) than within-allowance free streams
	// (85% redline). Paying broadcasters' viewers are always admitted. The
	// broadcaster's allowance state was cached in streamContext at
	// PUSH_REWRITE time so no Commodore round-trip is needed here.
	//
	// Load is evaluated on the serving cluster (where the viewer hits an
	// edge) — that's where the egress bandwidth and CPU live. trigger
	// ClusterId is set by the firing edge; fall back to the local Foghorn
	// instance's cluster, then to the stream's origin cluster.
	if reason, blocked := p.evaluateViewerAdmission(info, viewerCluster); blocked {
		p.logger.WithFields(logging.Fields{
			"session_id":    userNew.GetSessionId(),
			"internal_name": internalName,
			"tenant_id":     info.TenantID,
			"cluster_id":    viewerCluster,
			"reason":        reason,
		}).Warn("Rejecting viewer: free-tier under cluster load")
		return "false", false, nil
	}

	// A peer's accepted origin pull arrives as a DTSC connection; it is the
	// prepared source path, not a viewer, so it is not placed or fenced as one.
	var placementDecision *federation.PlacementAdmissionDecision
	if !acceptedPull {
		var placementErr error
		placementDecision, placementErr = p.checkViewerPlacement(requestCtx, info.TenantID, internalName, viewerCluster, trigger.GetNodeId(), userNew)
		if placementErr != nil {
			p.logger.WithError(placementErr).WithField("internal_name", internalName).Warn("Rejecting viewer: placement admission failed")
			return "false", false, nil
		}
	}

	capacityID := viewerCapacityID(userNew.GetRequestUrl(), userNew.GetSessionId())

	// Per-tenant concurrent-viewer cap. Hard limit, independent of cluster
	// load. Set semantics on the playback session deduplicate the Mist sessions
	// one playback spans; playback that started at the edge falls back to
	// session_id. Cap value is the broadcaster's tenant max_viewers, cached in
	// streamContext at PUSH_REWRITE.
	if !acceptedPull && info.TenantID != "" && info.MaxViewers > 0 {
		tc := state.DefaultTenantCapacity()
		var allowed bool
		var current int
		var capacityErr error
		if placementDecision != nil {
			allowed, _, current, capacityErr = tc.TryRegisterViewerBefore(requestCtx, info.TenantID, trigger.GetNodeId(), userNew.GetSessionId(), capacityID, info.MaxViewers, placementDecision.ExpiresAt)
		} else {
			allowed, _, current, capacityErr = tc.TryRegisterViewer(info.TenantID, trigger.GetNodeId(), userNew.GetSessionId(), capacityID, info.MaxViewers)
		}
		if capacityErr != nil {
			p.logger.WithError(capacityErr).WithField("tenant_id", info.TenantID).Warn("Tenant viewer capacity is unavailable; failing admission closed")
			return "false", false, nil
		}
		if !allowed {
			p.logger.WithFields(logging.Fields{
				"session_id":         userNew.GetSessionId(),
				"viewer_capacity_id": capacityID,
				"tenant_id":          info.TenantID,
				"current":            current,
				"max_viewers":        info.MaxViewers,
			}).Warn("Rejecting viewer: tenant concurrent-viewer cap reached")
			return "false", false, nil
		}
	} else if placementDecision != nil && !time.Now().Before(placementDecision.ExpiresAt) {
		return "false", false, nil
	}

	if !acceptedPull {
		bandwidthID := capacityID
		if mist.ViewerSessionID(userNew.GetRequestUrl()) == "" {
			for _, viewer := range state.DefaultManager().GetVirtualViewersForNode(trigger.GetNodeId()) {
				if viewer.State == state.VirtualViewerActive && viewer.StreamName == internalName && viewer.ClientIP == userNew.GetHost() {
					bandwidthID = viewer.ID
					break
				}
			}
		}
		if bandwidthID == "" {
			bandwidthID = uuid.NewString()
		}
		if _, bandwidthErr := state.DefaultManager().HoldViewerBandwidth(requestCtx, bandwidthID, trigger.GetNodeId(), internalName); bandwidthErr != nil {
			p.logger.WithError(bandwidthErr).WithFields(logging.Fields{
				"session_id": userNew.GetSessionId(), "internal_name": internalName, "node_id": trigger.GetNodeId(),
			}).Warn("Rejecting viewer: egress could not be reserved")
			state.DefaultManager().RejectUnconfirmedVirtualViewer(bandwidthID, trigger.GetNodeId(), internalName)
			_, _, _, releaseErr := state.DefaultTenantCapacity().ReleaseViewerSession(info.TenantID, trigger.GetNodeId(), userNew.GetSessionId())
			if releaseErr != nil {
				p.logger.WithError(releaseErr).Warn("Could not release rejected viewer capacity")
			}
			return "false", false, nil
		}
	}

	// Enrich ViewerConnect payload directly
	userNew.NodeId = func() *string { s := trigger.GetNodeId(); return &s }()

	// Add viewer geographic data from GeoIP if available (bucketized)
	if p.geoipClient != nil && userNew.GetHost() != "" {
		if geoData := geoip.LookupCached(requestCtx, p.geoipClient, p.geoipCache, userNew.GetHost()); geoData != nil {
			userNew.ClientCountry = &geoData.CountryCode
			userNew.ClientCity = &geoData.City
			if bucket, centLat, centLon, ok := geo.Bucket(geoData.Latitude, geoData.Longitude); ok {
				userNew.ClientLatitude = &centLat
				userNew.ClientLongitude = &centLon
				userNew.ClientBucket = bucket
			}
			// keep node bucket if available
			if nodeCfg := p.getNodeConfig(trigger.GetNodeId()); nodeCfg != nil {
				if bucket, _, _, ok := geo.Bucket(nodeCfg.Latitude, nodeCfg.Longitude); ok {
					userNew.NodeBucket = bucket
				}
			}

			p.logger.WithFields(logging.Fields{
				"connection_ip": userNew.GetHost(),
				"country_code":  geoData.CountryCode,
				"city":          geoData.City,
				"session_id":    userNew.GetSessionId(),
			}).Debug("Enriched USER_NEW with connection geo data (bucketized)")
		}
	}
	// Note: Client IP redaction now happens at API layer (GraphQL resolvers, Signalman)
	// Raw IP in 'host' field is preserved for ClickHouse storage and future analysis

	sanitizeViewerHeaders(userNew)

	// Send enriched trigger to Decklog
	if err := p.sendTriggerToDecklogContext(requestCtx, trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"session_id":    userNew.GetSessionId(),
			"internal_name": internalName,
			"trigger_type":  trigger.GetTriggerType(),
			"error":         err,
		}).Error("Failed to send user connection trigger to Decklog")
	}

	// The admission vouches for this session's own later reports should the
	// cluster lose access mid-session. Without the record a revoked cluster's
	// reports of this session are refused, so a failure is logged, not fatal.
	if err := state.DefaultTenantCapacity().RecordViewerAdmission(requestCtx, info.TenantID, trigger.GetNodeId(), userNew.GetSessionId()); err != nil {
		p.logger.WithError(err).WithFields(logging.Fields{"session_id": userNew.GetSessionId(), "node_id": trigger.GetNodeId()}).Warn("Could not record viewer admission")
	}

	clientIP := userNew.GetHost()
	correlationID := mist.ViewerSessionID(userNew.GetRequestUrl())
	if attached := state.DefaultManager().AttachVirtualViewerSession(
		correlationID,
		trigger.GetNodeId(),
		internalName,
		clientIP,
		userNew.GetSessionId(),
	); attached {
		p.logger.WithFields(logging.Fields{
			"node_id":       trigger.GetNodeId(),
			"internal_name": internalName,
			"client_ip":     clientIP,
			"session_id":    userNew.GetSessionId(),
		}).Debug("Attached Mist session to active playback viewer")
	}

	return "true", false, nil
}

// releaseActiveIngestPlacement tells Commodore this cluster is no longer the
// stream's ingest cluster.
//
// Advisory: the claim also lapses on its own lease clock, so a failure here
// costs a stale routing answer for the rest of the window rather than
// correctness, and the close must still ack. Commodore fences the release on
// this cluster still holding the claim, so a late close cannot unpin a
// publisher who has already moved to a peer.
func (p *Processor) releaseActiveIngestPlacement(ingestClusterID, tenantID, internalName, claimToken string, execution ...string) {
	if p.commodoreClient == nil || tenantID == "" || internalName == "" || claimToken == "" {
		return
	}
	if ingestClusterID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(control.MediaRequestContext(context.Background(), "mist_ingest_release"), 5*time.Second)
	defer cancel()

	released := []*commodorepb.ActiveIngestStream{{TenantId: tenantID, InternalName: internalName, ClaimToken: claimToken}}
	if p.publisherAdmissions != nil && len(execution) == 2 {
		released[0].NodeId, released[0].ControlCellId = execution[0], execution[1]
	}
	if _, err := p.commodoreClient.SyncActiveIngestPlacement(ctx, ingestClusterID, nil, released); err != nil {
		p.logger.WithError(err).WithField("internal_name", internalName).
			Warn("Failed to release active ingest placement; it will lapse with the lease")
	}
}

// handleStreamBuffer processes STREAM_BUFFER trigger (non-blocking)
// Forwards the original StreamBufferTrigger to Decklog with full track data and health metrics.
func (p *Processor) handleStreamBuffer(trigger *ipcpb.MistTrigger) (string, bool, error) {
	// Extract StreamBuffer payload from protobuf
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_StreamBuffer)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for StreamBuffer: %T", trigger.GetTriggerPayload())
	}
	streamBuffer := payload.StreamBuffer
	if allowed, err := runtimeObservationAllowed(context.Background(), trigger.GetNodeId(), streamBuffer.GetStreamName()); err != nil || !allowed {
		return "", false, err
	}

	p.logger.WithFields(logging.Fields{
		"internal_name":    streamBuffer.GetStreamName(),
		"buffer_state":     streamBuffer.GetBufferState(),
		"track_count":      len(streamBuffer.GetTracks()),
		"stream_buffer_ms": streamBuffer.GetStreamBufferMs(),
		"stream_jitter_ms": streamBuffer.GetStreamJitterMs(),
		"mist_issues":      streamBuffer.GetMistIssues(),
		"node_id":          trigger.GetNodeId(),
	}).Debug("Processing STREAM_BUFFER trigger")

	// Control-plane stream lifecycle is derived from Decklog events.

	sessionCluster := trigger.GetClusterId()
	info := p.applyStreamContext(trigger, streamBuffer.GetStreamName())
	if p.observationRefused(context.Background(), trigger, sessionCluster, info.TenantID, streamBuffer.GetStreamName()) {
		return "", false, nil
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		streamBuffer.StreamId = &streamID
	}

	// Update state from buffer first (this sets StartedAt on first buffer event)
	// CRITICAL: Extract internal name from stream name (e.g., "live+demo_stream" -> "demo_stream")
	// to avoid creating duplicate state entries for the same logical stream
	internalName := mist.ExtractInternalName(streamBuffer.GetStreamName())
	// An edge that predates the last applied periodic level is stale: the level
	// already reflects Mist's state after this transition.
	if state.DefaultManager().PlayabilityLevelNewerThan(internalName, trigger.GetNodeId(), trigger.GetTriggerUnixMillis()) {
		p.logger.WithFields(logging.Fields{"internal_name": internalName, "node_id": trigger.GetNodeId(), "buffer_state": streamBuffer.GetBufferState()}).Debug("STREAM_BUFFER edge older than the applied buffer level; not applied")
	} else {
		if err := state.DefaultManager().UpdateStreamFromBuffer(
			streamBuffer.GetStreamName(),
			internalName,
			trigger.GetNodeId(),
			info.TenantID,
			streamBuffer.GetBufferState(),
			"", streamBuffer.GetTracks()...,
		); err != nil {
			// The observation below still records this edge, so the buffer level
			// stays current; only the union's write-through was lost.
			p.logger.WithError(err).WithFields(logging.Fields{
				"internal_name": internalName, "node_id": trigger.GetNodeId(),
			}).Warn("STREAM_BUFFER state update failed")
		}
	}

	state.DefaultManager().ObserveStreamBuffer(internalName, trigger.GetNodeId(), state.StreamBufferObservation{
		RuntimeName: streamBuffer.GetStreamName(), BufferPID: streamBuffer.GetBufferPid(),
		State: streamBuffer.GetBufferState(), EventID: trigger.GetTriggerUuid(), EventUnixMillis: trigger.GetTriggerUnixMillis(),
	})

	// stream.live: the first playable buffer of the active ingest session, matched only from the
	// session's own node. STREAM_BUFFER is best-effort, so a failed write loses this session's
	// stream.live rather than blocking the trigger.
	if state.NativeBufferStatePlayable(streamBuffer.GetBufferState()) {
		if strings.HasPrefix(streamBuffer.GetStreamName(), "pull+") {
			p.observePlayablePull(info, trigger.GetNodeId(), internalName, trigger.GetClusterId(), streamBuffer.GetBufferPid(), trigger.GetTriggerUuid(), trigger.GetTriggerUnixMillis())
		} else if binding, bound := streamident.ParseRuntimeBinding(streamBuffer.GetStreamName()); bound {
			if binding.Role == streamident.RuntimePublisher {
				p.markIngestSessionPlayable(info.TenantID, trigger.GetNodeId(), internalName, trigger.GetTriggerUnixMillis(), binding.ExecutionID)
			}
		} else {
			p.markIngestSessionPlayable(info.TenantID, trigger.GetNodeId(), internalName, trigger.GetTriggerUnixMillis())
		}
	}

	// A processing+ stream is an artifact's internal transcode input with no
	// content series of its own, and an unresolved stream names no content, so
	// Periscope has nothing to key either report by.
	if streamident.Parse(streamBuffer.GetStreamName()).Kind == streamident.KindArtifactProcessing || !triggerNamesContent(trigger) {
		return "", false, nil
	}

	// Forward original StreamBufferTrigger to Decklog (preserves all track data and health metrics)
	// Helmsman already enriched it with has_issues, issues_description, quality_tier, etc.
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"internal_name": streamBuffer.GetStreamName(),
			"trigger_type":  trigger.GetTriggerType(),
			"error":         err,
		}).Error("Failed to send stream buffer trigger to Decklog")
	}

	return "", false, nil
}

// handleStreamEnd processes STREAM_END trigger (non-blocking)
func (p *Processor) handleStreamEnd(trigger *ipcpb.MistTrigger) (string, bool, error) {
	// Extract StreamEnd payload from protobuf
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_StreamEnd)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for StreamEnd: %T", trigger.GetTriggerPayload())
	}
	streamEnd := payload.StreamEnd
	// CRITICAL: Extract internal name to match state keys
	internalName := mist.ExtractInternalName(streamEnd.GetStreamName())
	nodeID := trigger.GetNodeId()

	p.logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"node_id":       nodeID,
	}).Debug("Processing STREAM_END trigger")

	// Control-plane stream lifecycle is derived from Decklog events.

	_, reportable, resolveErr := p.finalReportContext(trigger, streamEnd.GetStreamName(), reportServe, "")
	if resolveErr != nil || !reportable {
		return "", false, resolveErr
	}
	streamEnd.NodeId = &nodeID
	if streamID := trigger.GetStreamId(); streamID != "" {
		streamEnd.StreamId = &streamID
	}

	// STREAM_END is only globally authoritative when the ending node is
	// the source owner (Periscope writes stream_state_current offline
	// unconditionally on receipt). A replica/relay node draining its
	// buffer fires the same trigger and means nothing stream-wide — for
	// it, only the node-local effects below may run.
	streamWide := p.offlineIsStreamWide(internalName, nodeID)

	// REAPER (event-time fenced): end this node's ingest session(s) for the stream whose buffer was
	// playable before the STREAM_END event, and claim their DVR stops. This is the backstop for a
	// LOST PUSH_INPUT_CLOSE. A reconnect admitted while Mist's previous lifetime was still winding
	// down, or after the event, is not yet playable at the event and stays open (see
	// EndIngestSessionsForStreamEnd). Node-scoped and idempotent, so it runs
	// regardless of streamWide; on a query failure it surfaces a retryable error (STREAM_END is
	// durable) via reapErr below. When Mist supplies no event time it is a no-op.
	var reaped int
	var reapErr error
	endMode := control.IngestPush
	if strings.HasPrefix(streamEnd.GetStreamName(), "pull+") {
		endMode = control.IngestPull
	}
	if _, bound := streamident.ParseRuntimeBinding(streamEnd.GetStreamName()); bound {
		reaped, reapErr = control.EndBoundPublisherRuntime(context.Background(), trigger.GetTenantId(), nodeID, streamEnd.GetStreamName(), offlineEventUnixMillis(trigger), p.logger)
		if reapErr != nil {
			return "", false, reapErr
		}
		allowed, err := runtimeTerminalObservationAllowed(context.Background(), nodeID, streamEnd.GetStreamName())
		if err != nil || !allowed {
			return "", false, err
		}
	} else {
		reaped, reapErr = control.EndIngestSessionsForStreamEnd(context.Background(), trigger.GetTenantId(), nodeID, internalName, streamEnd.GetTriggerUnixMillis(), p.logger, endMode)
	}
	if reapErr != nil {
		p.logger.WithError(reapErr).WithFields(logging.Fields{
			"internal_name": internalName,
			"source_node":   nodeID,
		}).Error("STREAM_END ingest-session reaper failed; returning a retryable error")
	} else if reaped > 0 {
		p.logger.WithFields(logging.Fields{
			"internal_name":  internalName,
			"source_node":    nodeID,
			"sessions_ended": reaped,
		}).Info("STREAM_END reaped ingest session(s) (event-time fenced)")
	}

	// STREAM_END has no publisher-generation identity, so the durable offline transition resolves
	// authority against the ingest-session table and records all stream-wide effects for ordered,
	// retryable application. A live reconnect supersedes the transition. Node-local state and DVR
	// recovery remain independent because a relay ending is not stream-wide.
	offlineQueued := false
	var fenceDBErr error
	if streamWide {
		if registry := control.StreamRegistryInstance; registry != nil {
			decklogPayload, marshalErr := proto.Marshal(trigger)
			if marshalErr != nil {
				fenceDBErr = marshalErr
			} else {
				ok, _, fenceErr := control.FenceOfflineBackstop(context.Background(), registry, trigger.GetTenantId(), nodeID, internalName, control.OfflineEffectIntent{
					SetNodeOffline: true, TeardownStream: true, BroadcastOffline: true, DecklogTrigger: decklogPayload,
				})
				if fenceErr != nil {
					// Fail closed AND surface: STREAM_END is a DURABLE trigger. Suppress the offline
					// effects under an unknown DB state, and return a retryable error below so Helmsman
					// re-sends from its WAL instead of ACKing (which would DROP the offline edge). All
					// effects here are idempotent on the retry.
					fenceDBErr = fenceErr
					p.logger.WithError(fenceErr).WithFields(logging.Fields{
						"internal_name": internalName,
						"source_node":   nodeID,
					}).Error("STREAM_END offline fence failed; suppressing effects and returning a retryable error")
				} else {
					offlineQueued = ok
				}
			}
			if !offlineQueued && fenceDBErr == nil {
				p.logger.WithFields(logging.Fields{
					"internal_name": internalName,
					"source_node":   nodeID,
				}).Info("STREAM_END superseded by a live reconnect (or already finalized); suppressing all stream-wide offline effects")
			}
		} else {
			fenceDBErr = errors.New("stream registry unavailable")
		}
	}

	if !streamWide {
		p.logger.WithFields(offlineSuppressionLogFields(internalName, nodeID)).Info("Node-local STREAM_END; suppressing stream-wide effects")
	}

	// Node-local per-node state. For a replica (non-owner) this is the only effect and always runs;
	// for the owner it is gated with the other offline effects so a live reconnect's input/viewer
	// state on THIS node is not zeroed. (FenceOfflineBackstop above already performed the registry
	// source flip when it returned proceed=true.)
	if !streamWide {
		state.DefaultManager().SetOfflineForRuntime(internalName, nodeID, streamEnd.GetStreamName())
	}

	// Backstop DVR stop, node-locally — runs REGARDLESS of the offline fence above (a stale
	// STREAM_END that a live reconnect suppresses for stream state must still be safe here). The
	// PRIMARY DVR finalizer is the publisher's PUSH_INPUT_CLOSE, which stops the recording keyed on
	// its exact ingest generation (handlePushInputClose). STREAM_END is aggregate stream inactivity
	// and cannot identify an ingest session, so it can only key on the ended source node — a coarser
	// claim used solely as recovery when the precise close was lost (Helmsman crash mid-trigger,
	// transport blip, parse error). It is safe even against a live reconnect because
	// StopDVRForEndedSource is GENERATION-FENCED in SQL: it claims only DVRs bound to an ENDED or
	// NULL ingest_generation, so a reconnect's active-generation recording is left running; if the
	// close already finalized the DVR the row is no longer active and this is a no-op.
	stopErr := control.StopDVRForEndedSource(internalName, trigger.GetTenantId(), nodeID, p.logger)
	if stopErr != nil {
		p.logger.WithError(stopErr).WithFields(logging.Fields{
			"internal_name": internalName,
			"source_node":   nodeID,
		}).Error("Failed to claim DVR stop obligation on STREAM_END backstop; returning a retryable error so Helmsman re-sends the durable trigger")
	}

	// Return a retryable error if the durable Decklog forward, the DVR stop obligation, OR the
	// offline fence's DB probe failed, so Helmsman does not truncate its WAL and re-sends STREAM_END
	// (all effects above are idempotent on the retry).
	if stopErr != nil {
		return "", false, stopErr
	}
	if reapErr != nil {
		return "", false, fmt.Errorf("STREAM_END ingest-session reaper failed (retryable): %w", reapErr)
	}
	if fenceDBErr != nil {
		return "", false, fmt.Errorf("STREAM_END offline fence DB probe failed (retryable): %w", fenceDBErr)
	}
	return "", false, nil
}

// finalizeStreamWideOffline runs the stream-wide effects of the stream
// itself ending. Shared by the owner's STREAM_END and the owner's vanish
// (a lifecycle offline standing in for a missed/delayed STREAM_END) —
// without it on the vanish path, exactly the case the vanish diff exists
// for would leave push targets, federation and DVR state
// stale. Every effect is idempotent, so a late real STREAM_END re-running
// them is a no-op.
func (p *Processor) finalizeStreamWideOffline(ctx context.Context, internalName, nodeID, tenantID string, sourceGeneration string, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Deactivate multistream push targets. Keep the identities current until
	// Helmsman's STOPPING/IDLE reports arrive; retiring before dispatch drops
	// the only truthful terminal status transition.
	pushStreamName := "live+" + internalName
	if sourceGeneration != "" {
		var err error
		pushStreamName, err = control.PublisherRuntimeForGeneration(ctx, tenantID, internalName, nodeID, sourceGeneration)
		if err != nil {
			return err
		}
	}
	return p.deactivatePushTargets(ctx, nodeID, pushStreamName, sourceGeneration)
}

func (p *Processor) broadcastStreamOffline(ctx context.Context, internalName, tenantID, sourceGeneration string, sourceRevision int64) error {
	// Tenant capacity is claim-owned and is released by the precise
	// PUSH_INPUT_CLOSE/session finalizer. STREAM_END carries no claim token, so
	// deleting by stream name here would let a delayed loser free a replacement
	// publisher's slot. A missed close converges through Helmsman's exact-generation
	// Mist inventory reconciliation; the cross-cell placement claim also expires.

	// Broadcast stream-offline to federated peers + clean up stream-scoped peers. Skip the tenant-attributed
	// broadcast when ownership is unresolved (empty tenant): peers filter federated lifecycle by tenant, so an
	// empty tenant would bypass those filters and leak the event cross-tenant. Retain stream tracking when an attributed broadcast
	// cannot enqueue to every required peer, so the durable retry cannot lose its required set.
	// Federation membership is only tracked for a tenant-owned publisher generation, so an offline
	// source without both (a pull buffer, or unresolved ownership) has no membership to untrack.
	if p.peerNotifier != nil {
		tracked := strings.TrimSpace(tenantID) != "" && strings.TrimSpace(sourceGeneration) != ""
		if strings.TrimSpace(tenantID) != "" {
			if err := p.peerNotifier.BroadcastStreamLifecycle(ctx, internalName, tenantID, sourceRevision, false); err != nil {
				return err
			}
		}
		if tracked {
			return p.peerNotifier.UntrackStream(ctx, internalName, tenantID, sourceGeneration, sourceRevision)
		}
	}
	// No DVR stop here: the precise per-generation finalizer is the publisher's
	// PUSH_INPUT_CLOSE (FinalizeIngestSessionClose); the STREAM_END / vanish
	// control.StopDVRForEndedSource path is a node-keyed backstop, not a stream-wide effect.
	return nil
}

// ApplyOfflineEffect dispatches idempotent work between the control layer's
// locked authority and settlement phases. Node acknowledgement settles stop legs.
func (p *Processor) ApplyOfflineEffect(ctx context.Context, effect control.OfflineEffect) (control.OfflineEffectLegResults, error) {
	var legs control.OfflineEffectLegResults
	var effectErr error
	if err := ctx.Err(); err != nil {
		return legs, err
	}
	if effect.DrainPublisher && !effect.DrainDone {
		if p.drainStream == nil {
			effectErr = errors.New("publisher drain dispatcher unavailable")
		} else if err := p.drainStream(ctx, effect.NodeID, effect.DrainRuntimeName, "placement_claim_lost", effect.SourceGeneration, effect.SourceGeneration, effect.TenantID); err != nil {
			effectErr = fmt.Errorf("drain retired publisher: %w", err)
		}
	}
	if effect.StateSuperseded {
		legs.StateSuperseded = true
		// A newer source superseded the state legs; the end of a session Foghorn ended itself
		// still names that session and is forwarded.
		if end := control.OwedPlatformEndedStreamEnd(effect); end != nil {
			if err := p.sendTriggerToDecklogContext(ctx, end); err != nil {
				effectErr = errors.Join(effectErr, fmt.Errorf("forward ended session's end to Decklog: %w", err))
			} else {
				legs.DecklogDone = true
			}
		}
		return legs, effectErr
	}
	registry := control.StreamRegistryInstance
	if registry == nil {
		return legs, errors.Join(effectErr, errors.New("stream registry unavailable"))
	}
	// The peer-facing parts (federation offline broadcast, stream-scoped peer untrack inside the
	// teardown) are LEADER-owned: only the PeerManager leader holds open peer channels, so a
	// non-leader would broadcast to zero peers while consuming the row. Defer the whole effect to
	// the leader when peer-facing work is owed — the remaining state mutations (registry publish,
	// SetOffline, capacity) are Redis-synced and equally correct on the leader.
	if p.peerNotifier != nil && effect.BroadcastOffline && !effect.BroadcastOfflineDone && !p.peerNotifier.IsLeader() {
		return legs, errors.Join(effectErr, control.ErrOfflineEffectDeferred)
	}
	applied, err := registry.PublishSourceInactiveContext(ctx, effect.InternalName, effect.NodeID, effect.SourceGeneration, effect.SourceRevision)
	if err != nil {
		return legs, errors.Join(effectErr, fmt.Errorf("publish inactive source revision: %w", err))
	}
	if !applied {
		supersededLegs, supersededErr := p.forwardSupersededStreamEnd(ctx, registry, effect)
		if effect.DrainPublisher && errors.Is(supersededErr, control.ErrOfflineEffectSuperseded) {
			supersededLegs.StateSuperseded = true
			return supersededLegs, effectErr
		}
		return supersededLegs, errors.Join(effectErr, supersededErr)
	}
	if !effect.DecklogDone && len(effect.DecklogTrigger) > 0 {
		var trigger ipcpb.MistTrigger
		if err := proto.Unmarshal(effect.DecklogTrigger, &trigger); err != nil {
			p.logger.WithError(err).WithField("internal_name", effect.InternalName).
				Error("Offline obligation: Decklog event undecodable; leg abandoned")
			legs.DecklogDone = true
		} else if err := p.forwardOfflineAnalytics(ctx, effect, &trigger); err != nil {
			effectErr = errors.Join(effectErr, err)
		} else {
			legs.DecklogDone = true
		}
	}
	if effect.SetNodeOffline && !effect.SetNodeOfflineDone {
		if err := state.DefaultManager().SetOfflineContext(ctx, effect.InternalName, effect.NodeID); err != nil {
			effectErr = errors.Join(effectErr, err)
		} else {
			legs.SetNodeOfflineDone = true
		}
	}
	if effect.TeardownStream && !effect.TeardownDone {
		effectErr = errors.Join(effectErr, p.finalizeStreamWideOffline(ctx, effect.InternalName, effect.NodeID, effect.TenantID, effect.SourceGeneration, effect.SourceRevision))
	}
	if effect.BroadcastOffline && !effect.BroadcastOfflineDone {
		if err := p.broadcastStreamOffline(ctx, effect.InternalName, effect.TenantID, effect.SourceGeneration, effect.SourceRevision); err != nil {
			effectErr = errors.Join(effectErr, err)
		} else {
			legs.BroadcastOfflineDone = true
		}
	}
	return legs, effectErr
}

// forwardSupersededStreamEnd runs the Decklog leg of an offline effect that lost the source revision
// CAS. None of its state legs may run, but the ended session's stream_end / stream_sessions_final
// fact still must: STREAM_END and the poller's vanish for the same ended source each enqueue an
// offline effect, and only the one holding the later revision applies. A superseded STREAM_END
// forwards itself and a superseded vanish forwards the end inferred from it; the vanish lifecycle
// update itself is not forwarded. The caller confirmed under the stream lock that no ingest session
// is active, and a live projection in the registry also skips the forward, except for the end of a
// session Foghorn ended itself (control.IsPlatformEndedStreamEnd), which names that session and
// is forwarded whatever source the stream has since. Periscope dedupes the
// fact by the session end id and versions stream_state_current by event time, so a retried or late
// forward cannot duplicate the session or regress newer state. A Decklog or session lookup failure
// is returned as a plain error so the durable row stays pending for retry.
func (p *Processor) forwardSupersededStreamEnd(ctx context.Context, registry *control.StreamRegistry, effect control.OfflineEffect) (control.OfflineEffectLegResults, error) {
	var legs control.OfflineEffectLegResults
	if effect.DecklogDone || len(effect.DecklogTrigger) == 0 {
		return legs, control.ErrOfflineEffectSuperseded
	}
	var trigger ipcpb.MistTrigger
	if err := proto.Unmarshal(effect.DecklogTrigger, &trigger); err != nil {
		return legs, control.ErrOfflineEffectSuperseded
	}
	// The end of a session Foghorn ended itself names that session, so a newer source of the
	// stream does not make it stale.
	if !control.IsPlatformEndedStreamEnd(&trigger) {
		if _, active, ok := registry.SourceGenerationSnapshot(effect.InternalName, ""); ok && active {
			return legs, control.ErrOfflineEffectSuperseded
		}
	}
	end, err := p.sessionEndFact(ctx, effect, &trigger)
	if err != nil {
		return legs, err
	}
	if end == nil {
		return legs, control.ErrOfflineEffectSuperseded
	}
	if err := p.sendTriggerToDecklogContext(ctx, end); err != nil {
		return legs, fmt.Errorf("forward superseded session end to Decklog: %w", err)
	}
	legs.DecklogDone = true
	return legs, control.ErrOfflineEffectSuperseded
}

// forwardOfflineAnalytics runs the Decklog leg of an applied offline effect: the ended session's
// stream_end fact first, then a vanish's own lifecycle update. The order keeps a retry after a
// partial failure from forwarding the lifecycle row twice; a repeated end is deduped by its id.
func (p *Processor) forwardOfflineAnalytics(ctx context.Context, effect control.OfflineEffect, trigger *ipcpb.MistTrigger) error {
	end, err := p.sessionEndFact(ctx, effect, trigger)
	if err != nil {
		return err
	}
	if end != nil {
		if err := p.sendTriggerToDecklogContext(ctx, end); err != nil {
			return fmt.Errorf("forward session end to Decklog: %w", err)
		}
	}
	if trigger.GetStreamEnd() != nil {
		return nil
	}
	if err := p.sendTriggerToDecklogContext(ctx, trigger); err != nil {
		return fmt.Errorf("forward offline trigger to Decklog: %w", err)
	}
	return nil
}

// sessionEndFact returns the trigger carrying the stream_end fact of the ingest session an offline
// effect's Decklog payload ends, or nil when the payload carries none. A STREAM_END is returned
// under the session end id (control.IngestSessionEndEventID) in both request_id and event_id. An
// owner vanish yields the STREAM_END Foghorn infers for that session under the same id, so the
// session still gets its end when Mist's STREAM_END never reached Helmsman; Periscope keeps Mist's
// STREAM_END over the inferred one whichever arrives first. A STREAM_END whose session does not
// resolve keeps its own request_id, and such a vanish yields nothing. The end of a session Foghorn
// ended itself already carries that session's end id and is returned unchanged.
func (p *Processor) sessionEndFact(ctx context.Context, effect control.OfflineEffect, trigger *ipcpb.MistTrigger) (*ipcpb.MistTrigger, error) {
	if control.IsPlatformEndedStreamEnd(trigger) {
		return trigger, nil
	}
	lifecycle := trigger.GetStreamLifecycleUpdate()
	if trigger.GetStreamEnd() == nil && (lifecycle == nil || lifecycle.GetStatus() != "offline") {
		return nil, nil
	}
	eventMillis := offlineEventUnixMillis(trigger)
	endID, resolved, err := control.IngestSessionEndEventID(ctx, effect.TenantID, effect.InternalName, effect.NodeID, eventMillis)
	if err != nil {
		return nil, err
	}
	if trigger.GetStreamEnd() != nil {
		end, ok := proto.Clone(trigger).(*ipcpb.MistTrigger)
		if !ok {
			return nil, errors.New("clone STREAM_END for Decklog")
		}
		if resolved {
			end.RequestId, end.EventId = endID, endID
		}
		return end, nil
	}
	if !resolved {
		return nil, nil
	}
	return inferredStreamEnd(effect, trigger, lifecycle, endID, eventMillis), nil
}

// lostEndListingWindow bounds how long before a node's current control connection its last listing
// of a stream may be for endStreamsLostAcrossReconnect to treat the stream as having ended in the
// gap between the connections. A node lists its streams every few seconds and a Helmsman restart
// reconnects within seconds, so a listing older than this belongs to a stream that ended while an
// earlier connection was up, whose end that connection carried.
const lostEndListingWindow = time.Minute

// lostEndRetryWindow is how long into a connection endStreamsLostAcrossReconnect keeps retrying the
// ends it found on the connection's first snapshots, and how long it remembers the ones it applied.
const lostEndRetryWindow = 5 * time.Minute

// endStreamsLostAcrossReconnect applies the owner vanish's offline path to a stream that ended while
// its node had no control connection to carry the news. Helmsman reports a vanished stream by
// diffing consecutive Mist polls, and a restarted Helmsman starts with no previous poll, so a stream
// that ended during the restart gets neither Mist's STREAM_END (Mist does not retry it) nor a vanish
// report. The node's snapshot is Mist's full stream list: a stream its earlier snapshots listed that
// no snapshot has listed since the current connection began ended in that gap. When its last ended
// session on the node has none active anywhere, endLostStream runs what that vanish would have run.
// Each session is ended once per replica; a failure is retried on the next snapshots of the
// connection's first lostEndRetryWindow.
func (p *Processor) endStreamsLostAcrossReconnect(nodeID, clusterID string, absent []state.AbsentNodeStream, now time.Time) {
	connectedSinceFn := p.nodeConnectedSince
	if connectedSinceFn == nil {
		connectedSinceFn = control.NodeConnectedSince
	}
	connectedSince, ok := connectedSinceFn(nodeID)
	if !ok || now.Sub(connectedSince) > lostEndRetryWindow {
		return
	}
	p.lostEndsApplied.Range(func(key, value any) bool {
		if at, isTime := value.(time.Time); isTime && now.Sub(at) > 2*lostEndRetryWindow {
			p.lostEndsApplied.Delete(key)
		}
		return true
	})
	for _, stream := range absent {
		listedAt := stream.SnapshotPresentAt
		if listedAt.IsZero() || !listedAt.Before(connectedSince) || connectedSince.Sub(listedAt) > lostEndListingWindow {
			continue
		}
		if err := p.endLostStream(nodeID, clusterID, stream.InternalName, listedAt, now); err != nil {
			p.logger.WithError(err).WithFields(logging.Fields{
				"node_id": nodeID, "internal_name": stream.InternalName,
			}).Warn("Failed to end a stream that ended between control connections; the next snapshot retries")
		}
	}
}

// endLostStream runs the owner vanish's offline effects for a stream that ended between the node's
// control connections: the node-keyed DVR stop backstop, and the durable offline transition whose
// Decklog leg carries the vanish, from which sessionEndFact infers the session's STREAM_END under
// the id a Mist STREAM_END would carry. The session was already ended by its close or by the
// re-registration reconciliation, which queued the source-inactive, push-target and federation
// legs; the transition reruns them idempotently. A close does not claim the recording's stop, and
// the restarted Helmsman recovers only recordings whose Mist push is still live, so without the
// backstop a recording whose push ended in the gap would stay active.
//
// clusterID is the node's cluster as its control connection stamped it on the snapshot, the one
// Mist's own STREAM_END would carry. This Foghorn's cluster does not identify the node: one Foghorn
// serves several clusters. The vanish keeps it in the durable transition, so the end carries it
// even when the node disconnects before the transition is delivered.
func (p *Processor) endLostStream(nodeID, clusterID, internalName string, listedAt, now time.Time) error {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return errors.New("node snapshot carries no cluster")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, found, err := control.LatestEndedNodeIngestSession(ctx, nodeID, internalName, listedAt.UnixMilli())
	if err != nil || !found {
		return err
	}
	if _, done := p.lostEndsApplied.Load(session.SessionID); done {
		return nil
	}
	registry := control.StreamRegistryInstance
	if registry == nil {
		return errors.New("stream registry unavailable")
	}
	tenantID, streamID := session.TenantID, session.StreamID
	lifecycle := &ipcpb.StreamLifecycleUpdate{TenantId: &tenantID, NodeId: nodeID, InternalName: internalName, Status: "offline"}
	vanish := &ipcpb.MistTrigger{
		TriggerType: "STREAM_LIFECYCLE_UPDATE", NodeId: nodeID, ClusterId: &clusterID,
		Timestamp: now.Unix(), TriggerUnixMillis: now.UnixMilli(),
		TriggerPayload: &ipcpb.MistTrigger_StreamLifecycleUpdate{StreamLifecycleUpdate: lifecycle},
	}
	if streamID != "" {
		vanish.StreamId, lifecycle.StreamId = &streamID, &streamID
	}
	p.applyResolvedStreamContext(vanish, internalName, streamContext{TenantID: tenantID, StreamID: streamID})
	decklogPayload, err := proto.Marshal(vanish)
	if err != nil {
		return fmt.Errorf("encode inferred vanish: %w", err)
	}
	if err = control.StopDVRForEndedSource(internalName, tenantID, nodeID, p.logger); err != nil {
		return err
	}
	_, revision, err := control.FenceOfflineBackstop(ctx, registry, tenantID, nodeID, internalName, control.OfflineEffectIntent{
		SetNodeOffline: true, TeardownStream: true, BroadcastOffline: true, DecklogTrigger: decklogPayload,
	})
	// A positive revision means the transition committed; the offline worker replays it even when
	// the immediate projection publish failed.
	if err != nil && revision <= 0 {
		return fmt.Errorf("queue offline effect: %w", err)
	}
	p.lostEndsApplied.Store(session.SessionID, now)
	p.logger.WithFields(logging.Fields{
		"node_id": nodeID, "internal_name": internalName, "ingest_generation": session.SessionID,
		"offline_queued": revision > 0,
	}).Info("Applied the offline path to a stream that ended between control connections")
	return nil
}

// offlineEventUnixMillis is the edge-clock time of an offline trigger: Mist's event time when the
// trigger carries it, otherwise the end of the second Helmsman stamped.
func offlineEventUnixMillis(trigger *ipcpb.MistTrigger) int64 {
	if millis := trigger.GetStreamEnd().GetTriggerUnixMillis(); millis > 0 {
		return millis
	}
	if millis := trigger.GetTriggerUnixMillis(); millis > 0 {
		return millis
	}
	ts := trigger.GetTimestamp()
	switch {
	case ts <= 0:
		return 0
	case ts < 1_000_000_000_000:
		return ts*1000 + 999
	default:
		return ts
	}
}

// inferredStreamEnd builds the STREAM_END for an ingest session whose end Foghorn learned only from
// the owner's vanish. It carries the vanish's envelope and observation time and no counters, which
// Mist reports only on its own STREAM_END.
func inferredStreamEnd(effect control.OfflineEffect, vanish *ipcpb.MistTrigger, lifecycle *ipcpb.StreamLifecycleUpdate, endID string, eventMillis int64) *ipcpb.MistTrigger {
	tenantID, nodeID := effect.TenantID, effect.NodeID
	streamID := vanish.GetStreamId()
	if streamID == "" {
		streamID = lifecycle.GetStreamId()
	}
	timestamp := vanish.GetTimestamp()
	if timestamp <= 0 {
		timestamp = eventMillis / 1000
	}
	end := &ipcpb.StreamEndTrigger{
		StreamName: "live+" + effect.InternalName, NodeId: &nodeID, TriggerUnixMillis: eventMillis, Inferred: true,
	}
	trigger := &ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: nodeID, Timestamp: timestamp, RequestId: endID, EventId: endID,
		TenantId: &tenantID, ClusterId: vanish.ClusterId, OriginClusterId: vanish.OriginClusterId,
		ControlCellId: vanish.ControlCellId, SourceRegion: vanish.GetSourceRegion(),
		StreamOriginRegion: vanish.GetStreamOriginRegion(), SchemaVersion: vanish.GetSchemaVersion(),
		TriggerUnixMillis: eventMillis,
		TriggerPayload:    &ipcpb.MistTrigger_StreamEnd{StreamEnd: end},
	}
	if streamID != "" {
		trigger.StreamId, end.StreamId = &streamID, &streamID
	}
	return trigger
}

// ApplyAdmissionEffect drives the owed legs of a confirmed generation's obligation one step, each
// leg guarded by its REAL authority domain:
//
//   - replica-independent legs (Decklog delivery, the drain DISPATCH — its acknowledgement lands at
//     the prior node's connection owner and completes via the shared DB) run on any claimant;
//   - the activation leg runs only on the replica owning the PUBLISHING node's control connection,
//     and dispatches LOCALLY (never via the HA relay): push-target tracking must live on the
//     replica that receives PUSH_OUT_START/PUSH_END, so tracking and dispatch stay on one replica —
//     if the connection moved after the ownership check, the local send fails and the retry lands
//     on the new owner, which re-tracks;
//   - the federation broadcast leg runs only on the PeerManager LEADER — only the leader holds open
//     peer channels, so a non-leader broadcast would reach zero peers while looking successful.
//
// A claimant that skipped an owed leg for lack of authority reports Deferred; the worker releases
// the lease without a failure penalty and the authoritative replica picks the obligation up on its
// own tick. Remote legs are only DISPATCHED here — completion arrives via Helmsman's
// generation-correlated acknowledgements. Local control-stream dispatch callers are bounded by
// sendOnConnBounded, while a stalled underlying gRPC write may outlive that caller and is made safe
// by the receiver's age/generation fences. Decklog is bounded by ctx; no lock is held here in any
// case (the worker's phase split). All legs are idempotent; errors release the lease for retry.
// retireBlockedPushTargets removes the targets whose host, or an address it
// resolves to, is on the platform blocklist from activation, releases their
// capacity and marks them failed.
// They are removed even when that bookkeeping fails, which is then returned
// so the leg retries it.
func (p *Processor) retireBlockedPushTargets(ctx context.Context, effect control.AdmissionEffect, activation *ipcpb.ActivatePushTargets) error {
	if p.blocklist == nil {
		return nil
	}
	var retireErr error
	targets := activation.GetTargets()
	entryIDs, blocked := make([]string, len(targets)), make([]bool, len(targets))
	var lookups sync.WaitGroup
	for i, target := range targets {
		lookups.Go(func() { entryIDs[i], blocked[i] = p.blocklist.BlockedTargetAddress(ctx, target.GetTargetUri()) })
	}
	lookups.Wait()
	allowed := make([]*ipcpb.PushTargetSpec, 0, len(targets))
	for i, target := range targets {
		if !blocked[i] {
			allowed = append(allowed, target)
			continue
		}
		p.logger.WithFields(logging.Fields{
			"tenant_id":          effect.TenantID,
			"push_target_id":     target.GetTargetId(),
			"blocklist_entry_id": entryIDs[i],
		}).Warn("Refused push to a blocked destination host")
		abuse.RecordBlocklistRefusal(effect.TenantID)
		message := "destination host is not allowed on this platform"
		targetErr := p.releaseRestreamCapacity(pushTargetInfo{
			TargetID: target.GetTargetId(), TenantID: effect.TenantID, NodeID: effect.NodeID,
			SourceGeneration: effect.SourceGeneration, TargetRevision: activation.GetTargetRevision(),
			MaxViewers: activation.GetMaxViewers(),
		})
		targetErr = errors.Join(targetErr, p.updatePushTargetStatusByID(
			target.GetTargetId(), effect.TenantID, activation.GetStreamName(), "failed",
			pushstatusoutbox.ReasonBlockedDestination, &message, time.Now().UnixMilli(),
		))
		if targetErr == nil {
			retirePushTargetID(activation.GetStreamName(), target.GetTargetId(), effect.SourceGeneration,
				activation.GetTargetRevision(), activation.GetActivationAttempt())
		}
		retireErr = errors.Join(retireErr, targetErr)
	}
	activation.Targets = allowed
	return retireErr
}

// retireExcessPushTargets keeps the first RestreamTargetsPerStream targets by
// ID and fails the others, whatever the tenant's viewer limit. Commodore bounds
// what a stream can store; this bounds the connections of a set stored without
// that bound. The order is by ID so a repeated activation keeps the same ones.
func (p *Processor) retireExcessPushTargets(effect control.AdmissionEffect, activation *ipcpb.ActivatePushTargets) error {
	const limit = resourcelimits.RestreamTargetsPerStream
	if len(activation.GetTargets()) <= limit {
		return nil
	}
	sort.Slice(activation.Targets, func(i, j int) bool {
		return activation.Targets[i].GetTargetId() < activation.Targets[j].GetTargetId()
	})
	excess := activation.Targets[limit:]
	activation.Targets = activation.Targets[:limit]
	p.logger.WithFields(logging.Fields{
		"tenant_id": effect.TenantID, "stream_name": activation.GetStreamName(), "refused": len(excess), "limit": limit,
	}).Warn("Refused restream targets above the per-stream limit")
	message := fmt.Sprintf("this stream already has %d active restream destinations", limit)
	var retireErr error
	for _, target := range excess {
		targetErr := errors.Join(p.releaseRestreamCapacity(pushTargetInfo{
			TargetID: target.GetTargetId(), TenantID: effect.TenantID, NodeID: effect.NodeID,
			SourceGeneration: effect.SourceGeneration, TargetRevision: activation.GetTargetRevision(),
			MaxViewers: activation.GetMaxViewers(),
		}), p.updatePushTargetStatusByID(
			target.GetTargetId(), effect.TenantID, activation.GetStreamName(), "failed",
			pushstatusoutbox.ReasonCapacityExhausted, &message, time.Now().UnixMilli(),
		))
		if targetErr == nil {
			retirePushTargetID(activation.GetStreamName(), target.GetTargetId(), effect.SourceGeneration,
				activation.GetTargetRevision(), activation.GetActivationAttempt())
		}
		retireErr = errors.Join(retireErr, targetErr)
	}
	return retireErr
}

func (p *Processor) ApplyAdmissionEffect(ctx context.Context, effect control.AdmissionEffect) (control.AdmissionEffectLegResults, error) {
	var legs control.AdmissionEffectLegResults
	var effectErr error

	// Replica-independent: prior-owner drain dispatch. Only owed while the admitting generation is
	// active (the worker moots it otherwise — a late drain could nuke a newer session's buffer).
	if !effect.DrainDone {
		if prior := strings.TrimSpace(effect.PriorOwnerNodeID); prior != "" && prior != effect.NodeID {
			state.DefaultManager().SetStreamInstanceInputs(effect.InternalName, prior, 0)
			runtimeName, runtimeErr := control.PublisherRuntimeForGeneration(ctx, effect.TenantID, effect.InternalName, prior, effect.PriorOwnerSourceGeneration)
			if runtimeErr != nil {
				return legs, fmt.Errorf("resolve prior publisher runtime: %w", runtimeErr)
			}
			if p.drainStream == nil {
				effectErr = errors.Join(effectErr, errors.New("drain dispatcher unavailable"))
			} else if err := p.drainStream(ctx, prior, runtimeName, fmt.Sprintf("publisher_replaced_by_node:%s", effect.NodeID), effect.SourceGeneration, effect.PriorOwnerSourceGeneration, effect.TenantID); err != nil {
				if p.metrics != nil && p.metrics.DrainDispatch != nil {
					p.metrics.DrainDispatch.WithLabelValues("failed").Inc()
				}
				effectErr = errors.Join(effectErr, fmt.Errorf("dispatch prior-owner drain: %w", err))
			} else if p.metrics != nil && p.metrics.DrainDispatch != nil {
				p.metrics.DrainDispatch.WithLabelValues("ok").Inc()
			}
		}
	}

	// Replica-independent: the admission's Decklog ingest event.
	if !effect.DecklogDone && len(effect.DecklogTrigger) > 0 {
		var trigger ipcpb.MistTrigger
		if err := proto.Unmarshal(effect.DecklogTrigger, &trigger); err != nil {
			// Per-leg poison: an undecodable payload cannot be delivered by any retry. Mark the leg
			// settled with loud diagnostics rather than quarantining unrelated valid legs.
			p.logger.WithError(err).WithField("internal_name", effect.InternalName).
				Error("Admission obligation: Decklog event undecodable; leg abandoned (poison)")
			legs.DecklogDone = true
			legs.PoisonNote = appendPoisonNote(legs.PoisonNote, "decklog payload undecodable: "+err.Error())
		} else if err := p.sendTriggerToDecklogContext(ctx, &trigger); err != nil {
			effectErr = errors.Join(effectErr, fmt.Errorf("deliver admission Decklog event: %w", err))
		} else {
			legs.DecklogDone = true
		}
	}

	// Node-affine: push-target activation. Local dispatch only — tracking and the RPC must stay on
	// the replica that will receive PUSH_OUT_START/PUSH_END.
	if !effect.ActivationDone && effect.ActivationPayloadInvalid {
		p.logger.WithField("internal_name", effect.InternalName).
			Error("Admission obligation: push-target ciphertext is undecryptable; leg abandoned (poison)")
		legs.ActivationPoisoned = true
		legs.PoisonNote = appendPoisonNote(legs.PoisonNote, "push-target ciphertext undecryptable")
	} else if !effect.ActivationDone && len(effect.PushTargets) > 0 {
		ownedLocally := control.NodeConnOwnedLocally
		if p.nodeOwnedLocally != nil {
			ownedLocally = p.nodeOwnedLocally
		}
		if !ownedLocally(effect.NodeID) {
			legs.Deferred = true
			if legs.AuthorityInstance == "" {
				legs.AuthorityInstance = control.NodeConnOwnerInstance(ctx, effect.NodeID)
			}
		} else {
			var activation ipcpb.ActivatePushTargets
			if err := proto.Unmarshal(effect.PushTargets, &activation); err != nil {
				p.logger.WithError(err).WithField("internal_name", effect.InternalName).
					Error("Admission obligation: push-target intent undecodable; leg abandoned (poison)")
				legs.ActivationPoisoned = true
				legs.PoisonNote = appendPoisonNote(legs.PoisonNote, "push-target payload undecodable: "+err.Error())
			} else {
				activation.SourceGeneration = effect.SourceGeneration
				// A target whose host was blocked after it was saved is failed
				// here instead of being pushed to.
				if blockedErr := p.retireBlockedPushTargets(ctx, effect, &activation); blockedErr != nil {
					effectErr = errors.Join(effectErr, blockedErr)
				}
				if excessErr := p.retireExcessPushTargets(effect, &activation); excessErr != nil {
					effectErr = errors.Join(effectErr, excessErr)
				}
				attemptSupport := control.CheckLocalRestreamAttemptSupport
				policySupport := control.CheckLocalRestreamTrackPolicySupport
				if p.restreamAttemptSupport != nil {
					attemptSupport = p.restreamAttemptSupport
				}
				if p.restreamTrackPolicySupport != nil {
					policySupport = p.restreamTrackPolicySupport
				}
				var policySubsetErr error
				if attemptSupport(effect.NodeID) == nil &&
					status.Code(policySupport(effect.NodeID, &activation)) == codes.FailedPrecondition {
					compatible := make([]*ipcpb.PushTargetSpec, 0, len(activation.GetTargets()))
					for _, target := range activation.GetTargets() {
						uri := strings.ToLower(strings.TrimSpace(target.GetTargetUri()))
						choice := strings.TrimSpace(target.GetVideoChoice())
						if (strings.HasPrefix(uri, "rtmp://") || strings.HasPrefix(uri, "rtmps://")) && choice != "" && choice != "AUTO" {
							message := "edge sidecar upgrade required for restream video selection"
							policySubsetErr = errors.Join(policySubsetErr, p.releaseRestreamCapacity(pushTargetInfo{
								TargetID: target.GetTargetId(), TenantID: effect.TenantID, NodeID: effect.NodeID,
								SourceGeneration: effect.SourceGeneration, TargetRevision: activation.GetTargetRevision(),
								MaxViewers: activation.GetMaxViewers(),
							}))
							policySubsetErr = errors.Join(policySubsetErr, p.updatePushTargetStatusByID(
								target.GetTargetId(), effect.TenantID, activation.GetStreamName(), "failed",
								pushstatusoutbox.ReasonEdgeUpgradeRequired, &message, time.Now().UnixMilli(),
							))
							if policySubsetErr == nil {
								retirePushTargetID(activation.GetStreamName(), target.GetTargetId(), effect.SourceGeneration,
									activation.GetTargetRevision(), activation.GetActivationAttempt())
							}
							continue
						}
						compatible = append(compatible, target)
					}
					activation.Targets = compatible
				}
				checkAttemptSupport := func(nodeID string) error {
					if err := attemptSupport(nodeID); err != nil {
						return err
					}
					return policySupport(nodeID, &activation)
				}
				supportErr := checkAttemptSupport(effect.NodeID)
				if policySubsetErr != nil {
					effectErr = errors.Join(effectErr, policySubsetErr)
				} else if status.Code(supportErr) == codes.FailedPrecondition {
					message := "edge sidecar upgrade required for restream activation"
					var releaseErr error
					for _, target := range activation.GetTargets() {
						releaseErr = errors.Join(releaseErr, p.releaseRestreamCapacity(pushTargetInfo{
							TargetID: target.GetTargetId(), TenantID: effect.TenantID, NodeID: effect.NodeID,
							SourceGeneration: effect.SourceGeneration, TargetRevision: activation.GetTargetRevision(),
							MaxViewers: activation.GetMaxViewers(),
						}))
					}
					if releaseErr != nil {
						effectErr = errors.Join(effectErr, fmt.Errorf("release unsupported-protocol restream capacity: %w", releaseErr))
					} else {
						var statusErr error
						for _, target := range activation.GetTargets() {
							statusErr = errors.Join(statusErr, p.updatePushTargetStatusByID(
								target.GetTargetId(), effect.TenantID, activation.GetStreamName(), "failed",
								pushstatusoutbox.ReasonEdgeUpgradeRequired, &message, time.Now().UnixMilli(),
							))
						}
						if statusErr != nil {
							effectErr = errors.Join(effectErr, fmt.Errorf("persist unsupported restream protocol status: %w", statusErr))
						} else {
							for _, target := range activation.GetTargets() {
								retirePushTargetID(
									activation.GetStreamName(), target.GetTargetId(), effect.SourceGeneration,
									activation.GetTargetRevision(), activation.GetActivationAttempt(),
								)
							}
							capacityPending := false
							legs.CapacityPending = &capacityPending
							legs.ActivationDone = true
						}
					}
				} else if supportErr != nil {
					effectErr = errors.Join(effectErr, supportErr)
				} else {
					capacityPending, err := p.reserveRestreamCapacity(ctx, effect, &activation, activation.GetMaxViewers())
					if err != nil {
						effectErr = errors.Join(effectErr, err)
					} else if err := control.RecordAdmissionPushTargetDispatch(ctx, effect.TenantID, effect.InternalName, effect.SourceGeneration, &activation); err != nil {
						effectErr = errors.Join(effectErr, err)
					} else {
						legs.CapacityPending = &capacityPending
						targets := make([]*commodorepb.PushTargetInternal, 0, len(activation.GetTargets()))
						for _, spec := range activation.GetTargets() {
							targets = append(targets, &commodorepb.PushTargetInternal{
								Id: spec.GetTargetId(), TargetUri: spec.GetTargetUri(), Name: spec.GetName(), Platform: spec.GetPlatform(),
								VideoChoice: spec.GetVideoChoice(),
							})
						}
						trackPushTargetsForGeneration(
							activation.GetStreamName(), effect.TenantID, activation.GetStreamId(),
							effect.SourceGeneration, activation.GetTargetRevision(), effect.NodeID, activation.GetMaxViewers(), targets,
							activation.GetActivationAttempt(),
						)
						if err := p.sendActivatePushTargetsLocal(ctx, effect.NodeID, &activation); err != nil {
							effectErr = errors.Join(effectErr, fmt.Errorf("dispatch push-target activation: %w", err))
						}
					}
				}
			}
		}
	}

	// Federation-leader: the live broadcast — only the leader has open peer channels.
	if !effect.BroadcastDone && effect.BroadcastLive {
		switch {
		case effect.PeerHintsInvalid:
			// Per-leg poison: the durable filter input is undecodable; broadcasting anyway would
			// fail open. Settle the leg with diagnostics.
			p.logger.WithField("internal_name", effect.InternalName).
				Error("Admission obligation: peer set invalid; broadcast leg abandoned (poison)")
			legs.BroadcastPoisoned = true
			legs.PoisonNote = appendPoisonNote(legs.PoisonNote, "peer_clusters invalid")
		case p.peerNotifier == nil:
			legs.BroadcastDone = true
		case !p.peerNotifier.IsLeader():
			legs.Deferred = true
			if legs.AuthorityInstance == "" {
				legs.AuthorityInstance = p.peerNotifier.LeaderInstanceID()
			}
		default:
			// (Re-)establish the leader's stream tracking from the complete DURABLE peer hints
			// before broadcasting. The obligation is sufficient even after cache expiry or leader
			// replacement, so completion never depends on process-local discovery state.
			current, err := p.peerNotifier.TrackStream(ctx, effect.InternalName, effect.TenantID,
				effect.SourceGeneration, effect.SourceRevision, effect.PeerHints)
			if err != nil {
				effectErr = errors.Join(effectErr, fmt.Errorf("persist federation stream tracking: %w", err))
				break
			}
			if !current {
				// Phase 3 rechecks the database generation under the stream lock. Do not broadcast
				// after Redis has already fenced this generation as ended or superseded.
				break
			}
			if err := p.peerNotifier.BroadcastStreamLifecycle(ctx, effect.InternalName, effect.TenantID, effect.SourceRevision, true); err != nil {
				effectErr = errors.Join(effectErr, fmt.Errorf("broadcast federation stream lifecycle: %w", err))
				break
			}
			legs.BroadcastDone = true
		}
	}
	return legs, effectErr
}

// FederationLeaderInstance identifies the current PeerManager leader ("" when unknown) — the
// authority for leader-affine offline effects (peer broadcasts/untracks).
func (p *Processor) FederationLeaderInstance() string {
	if p.peerNotifier == nil {
		return ""
	}
	return p.peerNotifier.LeaderInstanceID()
}

// appendPoisonNote accumulates per-leg poison diagnostics for the obligation's last_error. The
// "poison:" prefix marks the note permanent — FailAdmissionEffect appends transient failures after
// it instead of overwriting it.
func appendPoisonNote(existing, note string) string {
	if existing == "" {
		return "poison: " + note
	}
	return existing + "; " + note
}

// sendActivatePushTargetsLocal dispatches activation over THIS replica's control connection only
// (no HA relay); injectable for tests.
func (p *Processor) sendActivatePushTargetsLocal(ctx context.Context, nodeID string, req *ipcpb.ActivatePushTargets) error {
	if p.sendActivateLocal != nil {
		return p.sendActivateLocal(ctx, nodeID, req)
	}
	return control.SendLocalActivatePushTargets(ctx, nodeID, req)
}

// handleUserEnd processes USER_END trigger (non-blocking)
func (p *Processor) handleUserEnd(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_ViewerDisconnect)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for ViewerDisconnect: %T", trigger.GetTriggerPayload())
	}
	userEnd := payload.ViewerDisconnect
	internalStreamName := mist.ExtractInternalName(userEnd.GetStreamName())
	p.logger.WithFields(logging.Fields{
		"session_id":        userEnd.GetSessionId(),
		"internal_name":     userEnd.GetStreamName(),
		"connection_addr":   userEnd.GetHost(),
		"seconds_connected": userEnd.GetDuration(),
		"uploaded_bytes":    userEnd.GetUpBytes(),
		"downloaded_bytes":  userEnd.GetDownBytes(),
		"connector":         userEnd.GetConnector(),
		"node_id":           trigger.GetNodeId(),
	}).Debug("Processing USER_END trigger")

	// A processing read's USER_NEW was admitted as the platform's own read, not a viewer, so its
	// end is not a viewer session either.
	if mist.IsProcessingReadDisconnect(userEnd) {
		p.logger.WithFields(logging.Fields{
			"session_id":    userEnd.GetSessionId(),
			"internal_name": internalStreamName,
			"node_id":       trigger.GetNodeId(),
		}).Debug("Ignoring USER_END of a processing read")
		return "", false, nil
	}

	if !mist.IsPlaybackViewerRequest(userEnd.GetConnector(), "") &&
		!state.DefaultManager().HasActiveVirtualViewerSession(userEnd.GetSessionId(), trigger.GetNodeId(), internalStreamName) {
		p.logger.WithFields(logging.Fields{
			"session_id":    userEnd.GetSessionId(),
			"internal_name": internalStreamName,
			"connector":     userEnd.GetConnector(),
			"node_id":       trigger.GetNodeId(),
		}).Debug("Ignoring non-viewer USER_END connector")
		return "", false, nil
	}

	info, reportable, resolveErr := p.finalReportContext(trigger, userEnd.GetStreamName(), reportServe, userEnd.GetSessionId())
	if resolveErr != nil || !reportable {
		return "", false, resolveErr
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		userEnd.StreamId = &streamID
	}
	if artifactHash := trigger.GetArtifactHash(); artifactHash != "" {
		userEnd.ArtifactHash = &artifactHash
	}
	if info.OriginClusterID != "" {
		trigger.OriginClusterId = &info.OriginClusterID
		userEnd.OriginClusterId = &info.OriginClusterID
	}

	userEnd.NodeId = func() *string { s := trigger.GetNodeId(); return &s }()
	if p.metrics != nil && p.metrics.DoubtedViewerReports != nil {
		if doubt, doubted := state.DefaultManager().DoubtViewerUsage(trigger.GetNodeId(), internalStreamName, userEnd.GetSessionId(),
			time.Duration(userEnd.GetDuration())*time.Second, max(0, userEnd.GetUpBytes())+max(0, userEnd.GetDownBytes()), time.Now()); doubted {
			p.metrics.DoubtedViewerReports.WithLabelValues(string(doubt)).Inc()
		}
	}

	// Add viewer geographic data from GeoIP if available (bucketized)
	if p.geoipClient != nil && userEnd.GetHost() != "" {
		if geoData := geoip.LookupCached(context.Background(), p.geoipClient, p.geoipCache, userEnd.GetHost()); geoData != nil {
			userEnd.CountryCode = &geoData.CountryCode
			userEnd.City = &geoData.City
			if bucket, centLat, centLon, ok := geo.Bucket(geoData.Latitude, geoData.Longitude); ok {
				userEnd.Latitude = &centLat
				userEnd.Longitude = &centLon
				userEnd.ClientBucket = bucket
			}
			if nodeCfg := p.getNodeConfig(trigger.GetNodeId()); nodeCfg != nil {
				if bucket, _, _, ok := geo.Bucket(nodeCfg.Latitude, nodeCfg.Longitude); ok {
					userEnd.NodeBucket = bucket
				}
			}

			p.logger.WithFields(logging.Fields{
				"connection_ip": userEnd.GetHost(),
				"country_code":  geoData.CountryCode,
				"city":          geoData.City,
				"session_id":    userEnd.GetSessionId(),
			}).Debug("Enriched USER_END with connection geo data (bucketized)")
		}
	}

	var decklogErr error

	// Send enriched trigger to Decklog
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"session_id":    userEnd.GetSessionId(),
			"internal_name": userEnd.GetStreamName(),
			"trigger_type":  trigger.GetTriggerType(),
			"error":         err,
		}).Error("Failed to send user disconnect trigger to Decklog")
		decklogErr = err
	}

	clientIP := userEnd.GetHost()
	state.DefaultManager().DisconnectVirtualViewerBySessionID(userEnd.GetSessionId(), trigger.GetNodeId(), internalStreamName, clientIP)
	if _, _, _, capacityErr := state.DefaultTenantCapacity().ReleaseViewerSession(info.TenantID, trigger.GetNodeId(), userEnd.GetSessionId()); capacityErr != nil {
		p.logger.WithError(capacityErr).WithFields(logging.Fields{"tenant_id": info.TenantID, "session_id": userEnd.GetSessionId()}).Warn("Failed to release viewer capacity correlation")
	}

	if decklogErr != nil && shouldSurfaceDecklogError(trigger) {
		return "", false, decklogErr
	}
	return "", false, nil
}

// viewerCapacityID counts a viewer once per FrameWorks playback session, across the Mist sessions
// it spans; a session that started at the edge counts as its Mist session.
func viewerCapacityID(requestURL, sessionID string) string {
	if playbackSession := mist.ViewerSessionID(requestURL); playbackSession != "" {
		return playbackSession
	}
	return sessionID
}

// handleLiveTrackList processes LIVE_TRACK_LIST trigger (non-blocking)
func (p *Processor) handleLiveTrackList(trigger *ipcpb.MistTrigger) (string, bool, error) {
	// Extract LiveTrackList payload from protobuf
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_TrackList)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for TrackList: %T", trigger.GetTriggerPayload())
	}
	liveTrackList := payload.TrackList
	if allowed, err := runtimeObservationAllowed(context.Background(), trigger.GetNodeId(), liveTrackList.GetStreamName()); err != nil || !allowed {
		return "", false, err
	}
	// CRITICAL: Extract internal name to match state keys
	internalName := mist.ExtractInternalName(liveTrackList.GetStreamName())
	nodeID := trigger.GetNodeId()
	tracks := liveTrackList.GetTracks()

	p.logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"node_id":       nodeID,
	}).Debug("Processing LIVE_TRACK_LIST trigger")

	// Track list is now structured data
	p.logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"track_count":   len(tracks),
		"quality_tier":  liveTrackList.GetQualityTier(),
	}).Debug("Processing structured LIVE_TRACK_LIST")

	sessionCluster := trigger.GetClusterId()
	info := p.applyStreamContext(trigger, liveTrackList.GetStreamName())
	if p.observationRefused(context.Background(), trigger, sessionCluster, info.TenantID, liveTrackList.GetStreamName()) {
		return "", false, nil
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		liveTrackList.StreamId = &streamID
	}

	// A processing+ stream is an artifact's internal transcode input with no
	// content series of its own, and an unresolved stream names no content, so
	// Periscope has nothing to key either report by.
	if streamident.Parse(liveTrackList.GetStreamName()).Kind != streamident.KindArtifactProcessing && triggerNamesContent(trigger) {
		if err := p.sendTriggerToDecklog(trigger); err != nil {
			p.logger.WithFields(logging.Fields{
				"internal_name": internalName,
				"trigger_type":  trigger.GetTriggerType(),
				"error":         err,
			}).Error("Failed to send track list trigger to Decklog")
		}
	}

	state.DefaultManager().UpdateTrackList(internalName, nodeID, info.TenantID, "", tracks...)

	return "", false, nil
}

// handleRecordingEnd processes RECORDING_END trigger (non-blocking)
func (p *Processor) handleRecordingEnd(trigger *ipcpb.MistTrigger) (string, bool, error) {
	// Extract RecordingEnd payload from protobuf
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_RecordingComplete)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for RecordingComplete: %T", trigger.GetTriggerPayload())
	}
	recordingEnd := payload.RecordingComplete
	internalName := mist.ExtractInternalName(recordingEnd.GetStreamName())
	nodeID := trigger.GetNodeId()

	p.logger.WithFields(logging.Fields{
		"internal_name":     internalName,
		"file_path":         recordingEnd.GetFilePath(),
		"output_protocol":   recordingEnd.GetOutputProtocol(),
		"bytes_written":     recordingEnd.GetBytesWritten(),
		"seconds_writing":   recordingEnd.GetSecondsWriting(),
		"time_started":      recordingEnd.GetTimeStarted(),
		"time_ended":        recordingEnd.GetTimeEnded(),
		"media_duration_ms": recordingEnd.GetMediaDurationMs(),
		"node_id":           nodeID,
	}).Debug("Processing RECORDING_END trigger")

	// Control-plane recording lifecycle is derived from Decklog events.

	_, reportable, resolveErr := p.finalReportContext(trigger, recordingEnd.GetStreamName(), reportServe, "")
	if resolveErr != nil || !reportable {
		return "", false, resolveErr
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		recordingEnd.StreamId = &streamID
	}

	// Send enriched trigger to Decklog
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"trigger_type":  trigger.GetTriggerType(),
			"error":         err,
		}).Error("Failed to send recording trigger to Decklog")
		if shouldSurfaceDecklogError(trigger) {
			return "", false, err
		}
	}

	// NOTE: track capture does NOT happen here. A raw RECORDING_END can be stale, from a failed
	// or retired-generation push, and precedes Helmsman's processing-loop validation — so
	// persisting tracks from it could stamp the catalog with unvalidated or truncated data.
	// The authoritative A/V track set rides on ProcessingJobResult (completed path only) and is
	// persisted by the already-resolved artifact_hash in processProcessingJobResult /
	// handleChapterFinalizeResult, alongside size/duration/readiness.

	return "", false, nil
}

// handleRecordingSegment processes RECORDING_SEGMENT trigger (non-blocking)
func (p *Processor) handleRecordingSegment(trigger *ipcpb.MistTrigger) (string, bool, error) {
	// Extract RecordingSegment payload from protobuf
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_RecordingSegment)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for RecordingSegment: %T", trigger.GetTriggerPayload())
	}
	seg := payload.RecordingSegment
	internalName := mist.ExtractInternalName(seg.GetStreamName())

	// Enrich tenant context before forwarding
	info, reportable, resolveErr := p.finalReportContext(trigger, seg.GetStreamName(), reportServe, "")
	if resolveErr != nil || !reportable {
		return "", false, resolveErr
	}
	if streamID := trigger.GetStreamId(); streamID != "" {
		seg.StreamId = &streamID
	}

	p.logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"file_path":     seg.GetFilePath(),
		"duration_ms":   seg.GetDurationMs(),
		"node_id":       trigger.GetNodeId(),
		"tenant_id":     info.TenantID,
	}).Debug("Processing RECORDING_SEGMENT trigger")

	// Forward the enriched trigger to Decklog for analytics/billing
	if err := p.sendTriggerToDecklog(trigger); err != nil {
		p.logger.WithError(err).WithFields(logging.Fields{
			"internal_name": internalName,
			"node_id":       trigger.GetNodeId(),
		}).Error("Failed to send RECORDING_SEGMENT trigger to Decklog")
		if shouldSurfaceDecklogError(trigger) {
			return "", false, err
		}
	}

	return "", false, nil
}

// handleStreamLifecycleUpdate forwards StreamLifecycleUpdate to Decklog and updates state
func (p *Processor) handleStreamLifecycleUpdate(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_StreamLifecycleUpdate)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for StreamLifecycleUpdate: %T", trigger.GetTriggerPayload())
	}
	slu := payload.StreamLifecycleUpdate
	internal := mist.ExtractInternalName(slu.GetInternalName())
	nodeID := strings.TrimSpace(trigger.GetNodeId())
	payloadNodeID := strings.TrimSpace(slu.GetNodeId())
	if nodeID == "" {
		return "", false, fmt.Errorf("stream lifecycle update missing authenticated trigger node identity")
	}
	if payloadNodeID != "" && payloadNodeID != nodeID {
		return "", false, fmt.Errorf("stream lifecycle node identity mismatch: trigger=%q payload=%q", nodeID, payloadNodeID)
	}
	slu.NodeId = nodeID
	runtimeName := slu.GetProcessObservation().GetRuntimeName()
	if runtimeName == "" {
		runtimeName = slu.GetInternalName()
	}
	if slu.GetStatus() != "offline" {
		if allowed, err := runtimeObservationAllowed(context.Background(), nodeID, runtimeName); err != nil || !allowed {
			return "", false, err
		}
	}

	// Enrich tenant context before forwarding (same pattern as handleStreamEnd). The tenant is resource-bound:
	// seed the sidecar's asserted value for verification, resolve the authoritative owner, then drop
	// fail-closed on a conflict — a node must not relabel another tenant's stream lifecycle.
	assertedTenant := strings.TrimSpace(slu.GetTenantId())
	if assertedTenant != "" {
		trigger.TenantId = &assertedTenant
	}
	sessionCluster := trigger.GetClusterId()
	var info streamContext
	if slu.GetStatus() == "offline" {
		// Final reports retain accounting identity after admission is denied.
		var resolveErr error
		info, resolveErr = p.deliveredMediaContext(context.Background(), trigger, slu.GetInternalName())
		if resolveErr != nil {
			p.logger.WithError(resolveErr).WithField("internal_name", internal).Warn("Could not resolve offline lifecycle owner")
		}
	} else {
		info = p.applyStreamContext(trigger, slu.GetInternalName())
	}
	if assertedTenantConflicts(assertedTenant, trigger.GetTenantId()) {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"internal_name":   internal,
			"asserted_tenant": assertedTenant,
			"resolved_tenant": trigger.GetTenantId(),
			"node_id":         nodeID,
		}).Warn("Dropping stream lifecycle trigger: asserted tenant conflicts with resolved stream owner")
		return "", false, nil
	}
	// A node-asserted tenant we can't verify (stream owner unresolvable) must not ride into Decklog as
	// authoritative attribution — but unlike the pure-analytics families, this handler ALSO drives
	// node-authoritative operational state (offline finalization, source-inactive flip, load-balancer stats)
	// that must run regardless of tenant provenance and legitimately uses the tenant the stream was admitted
	// under. So suppress ONLY the analytics forward here; the operational path below still runs.
	suppressUnverifiedForward := assertedTenant != "" && strings.TrimSpace(info.TenantID) == ""
	// A node whose cluster may not serve the owner's media, and that holds no
	// ingest session of the stream, reports nothing about it under the owner. An
	// unverifiable entitlement leaves this periodic report as it was: only the
	// stream's source forwards, and the source holds an ingest session.
	if p.observationRefused(context.Background(), trigger, sessionCluster, info.TenantID, slu.GetInternalName()) {
		// Its offline report still clears what this node had observed before
		// its cluster lost access; any other report would add new state.
		if slu.GetStatus() != "offline" {
			return "", false, nil
		}
		suppressUnverifiedForward = true
	}
	if suppressUnverifiedForward {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"internal_name":   internal,
			"asserted_tenant": assertedTenant,
			"node_id":         nodeID,
		}).Warn("Suppressing stream lifecycle forward: stream owner unresolved; refusing to forward a node-asserted tenant unverified (operational state still applied)")
	}
	if info.TenantID != "" && slu.TenantId == nil {
		slu.TenantId = &info.TenantID
	}
	if streamID := trigger.GetStreamId(); streamID != "" && (info.StreamID != "" || slu.StreamId == nil || *slu.StreamId == "") {
		slu.StreamId = &streamID
	}
	// An uploaded VOD has no stream; the artifact resolved above names it, as on
	// its viewer and QoE events.
	if slu.GetStreamId() == "" && trigger.GetArtifactHash() == "" {
		p.logger.WithFields(logging.Fields{
			"internal_name": internal,
			"trigger_type":  trigger.GetTriggerType(),
		}).Warn("StreamLifecycleUpdate missing stream_id and artifact_hash")
		if trigger.GetBlocking() && slu.GetStatus() == "offline" {
			return "", false, fmt.Errorf("acknowledged offline lifecycle could not resolve stream identity for %q", internal)
		}
		return "", false, nil
	}

	if slu.GetStatus() == "offline" {
		if binding, bound := streamident.ParseRuntimeBinding(runtimeName); bound {
			if generation := slu.GetIngestGeneration(); generation != "" && generation != binding.ExecutionID {
				return "", false, errors.New("offline runtime generation differs")
			}
			// Only the acknowledged report proves absence: Helmsman sends it after the publisher
			// stayed missing for its whole dwell. An unacknowledged one says that a single stream
			// list lacked the runtime, which a controller that has just restarted can answer while
			// its publishers are connected.
			if trigger.GetBlocking() {
				ended, err := control.RetireAbsentPublisherRuntime(context.Background(), trigger.GetTenantId(), nodeID, runtimeName, offlineEventUnixMillis(trigger), p.logger)
				if err != nil {
					return "", false, err
				}
				if ended > 0 {
					p.logger.WithFields(logging.Fields{
						"internal_name":     internal,
						"source_node":       nodeID,
						"ingest_generation": binding.ExecutionID,
					}).Info("Ended ingest session: its node confirmed that the publisher is gone")
				}
			}
		}
		if allowed, err := runtimeTerminalObservationAllowed(context.Background(), nodeID, runtimeName); err != nil || !allowed {
			return "", false, err
		}
	}

	// Mist reports this NODE's viewer count; capture it before the Decklog
	// enrichment below swaps in the cross-node union; the per-node value is
	// what feeds the per-instance state write further down.
	nodeViewers := int(slu.GetTotalViewers())

	// Enrich with StartedAt from state manager (for duration calculation)
	// State manager tracks when stream first went live
	if streamState := state.DefaultManager().GetStreamState(internal); streamState != nil {
		if streamState.StartedAt != nil && slu.StartedAt == nil {
			startedAtUnix := streamState.StartedAt.Unix()
			slu.StartedAt = &startedAtUnix
		}
		if slu.GetStatus() != "offline" {
			viewers := uint32(streamState.Viewers)
			slu.TotalViewers = &viewers
		}
	}
	// A pushed stream's status and start follow its publisher's ingest
	// session, the same session whose end emits stream.idle. Mist keeps
	// counting the input and keeps serving the buffer after the publisher
	// left; reporting that as live would keep the stream live until Mist's
	// STREAM_END and restart its clock on the next report.
	var pushGeneration string
	if registry := control.StreamRegistryInstance; registry != nil {
		if source, ok := registry.PushSourceSession(internal); ok {
			if !source.Since.IsZero() {
				startedAt := source.Since.Unix()
				slu.StartedAt = &startedAt
			}
			if !source.Active && slu.GetStatus() == "live" {
				slu.Status = "waiting"
			}
			pushGeneration = strings.TrimSpace(source.Generation)
		}
	}

	if slu.GetStatus() == "offline" {
		// stream_state_current is keyed per stream, not per node. Only the recorded source owner's
		// vanish may reach Periscope; a replica, relay, or ownerless carrier losing the stream is a
		// node-local fact and forwarding it would flap the user-visible status.
		isStreamWide := p.offlineIsStreamWide(internal, nodeID)

		// The TENANT-scoped effects (capacity decrement, federation broadcast, and the fence's
		// active-session probe) must NOT run under an unverified node-asserted tenant: when the
		// owner is unresolvable we have no authoritative tenant, so use empty (UnregisterStream /
		// BroadcastStreamLifecycle short-circuit, and the fence fails closed → suppresses).
		finalizationTenant := slu.GetTenantId()
		if suppressUnverifiedForward {
			finalizationTenant = ""
		}
		eventMillis := trigger.GetTriggerUnixMillis()
		var reapErr error
		if trigger.GetBlocking() && finalizationTenant == "" {
			reapErr = fmt.Errorf("acknowledged offline lifecycle could not resolve tenant for %q", internal)
		} else if trigger.GetBlocking() && eventMillis <= 0 {
			reapErr = fmt.Errorf("acknowledged offline lifecycle missing event-time fence for %q", internal)
		} else if trigger.GetBlocking() {
			var reaped int
			if generation, connectorPID := strings.TrimSpace(slu.GetIngestGeneration()), slu.GetIngestConnectorPid(); generation != "" || connectorPID != 0 {
				if generation == "" || connectorPID <= 0 {
					reapErr = fmt.Errorf("acknowledged offline lifecycle has incomplete runtime identity for %q", internal)
				} else {
					var ended bool
					ended, reapErr = control.EndExactMissingIngestSession(
						context.Background(), finalizationTenant, nodeID, internal, generation, connectorPID, eventMillis, p.logger,
					)
					if ended {
						reaped = 1
					}
				}
			} else {
				reaped, reapErr = control.EndIngestSessionsForSourceAbsence(
					context.Background(), finalizationTenant, nodeID, internal, eventMillis, p.logger, func() control.IngestMode {
						if strings.HasPrefix(runtimeName, "pull+") {
							return control.IngestPull
						}
						return control.IngestPush
					}(),
				)
			}
			if reapErr != nil {
				p.logger.WithError(reapErr).WithFields(logging.Fields{
					"internal_name": internal,
					"source_node":   nodeID,
				}).Error("Vanish ingest-session reaper failed; returning error for acknowledged retry")
			} else if reaped > 0 {
				p.logger.WithFields(logging.Fields{
					"internal_name":  internal,
					"source_node":    nodeID,
					"sessions_ended": reaped,
				}).Info("Vanish reaped ingest session(s) (event-time fenced)")
			}
		}

		// ONE coherent, generation-fenced decision gates every stream-wide offline effect, exactly as on
		// the STREAM_END path: the owner's vanish stands in for a missed/delayed STREAM_END, but it
		// too carries no connector PID or generation, so FenceOfflineBackstop resolves ONCE whether
		// the source is genuinely gone or a live reconnect superseded it. When a reconnect is live,
		// NONE of the offline effects run — per-node state, Decklog, the registry flip, capacity,
		// push targets and federation all stay live.
		var proceed bool
		if isStreamWide && reapErr == nil {
			if registry := control.StreamRegistryInstance; registry != nil {
				decklogPayload, marshalErr := proto.Marshal(trigger)
				if marshalErr != nil {
					proceed = false
					p.logger.WithError(marshalErr).Warn("Vanish trigger could not be serialized for durable offline effects")
				} else {
					ok, _, fenceErr := control.FenceOfflineBackstop(context.Background(), registry, finalizationTenant, nodeID, internal, control.OfflineEffectIntent{
						SetNodeOffline: true, TeardownStream: true, BroadcastOffline: true, DecklogTrigger: decklogPayload,
					})
					if fenceErr != nil {
						proceed = false
						p.logger.WithError(fenceErr).WithFields(logging.Fields{
							"internal_name": internal,
							"source_node":   nodeID,
						}).Warn("Vanish offline fence failed; suppressing stream-wide offline effects")
					} else {
						proceed = ok
					}
				}
				if !proceed {
					p.logger.WithFields(logging.Fields{
						"internal_name": internal,
						"source_node":   nodeID,
					}).Info("Vanish superseded by a live reconnect (or already finalized); suppressing all stream-wide offline effects")
				}
			} else {
				proceed = false
			}
		}

		// Per-node state: for a replica (non-owner) always; for the owner only when the fence says
		// the source is genuinely gone (so a live reconnect's input/viewer state is not zeroed).
		if !isStreamWide {
			state.DefaultManager().SetOfflineForRuntime(internal, nodeID, runtimeName)
		}

		// Stop this node's DVR recordings node-locally (node-keyed, generation-fenced backstop),
		// for the same reason as the STREAM_END path — runs regardless of the offline fence since
		// it only claims DVRs bound to an ENDED/NULL generation. Only when the tenant is verified.
		// NOTE: STREAM_LIFECYCLE_UPDATE is NOT a durable trigger, so a returned error here is only
		// logged, not WAL-retried — the durable STREAM_END and the storage node's own DVRStopped
		// are the primary finalizers. The error is still returned for surfacing/metrics.
		var vanishStopErr error
		if t := slu.GetTenantId(); t != "" {
			vanishStopErr = control.StopDVRForEndedSource(internal, t, nodeID, p.logger)
			if vanishStopErr != nil {
				p.logger.WithError(vanishStopErr).WithFields(logging.Fields{
					"internal_name": internal,
					"source_node":   nodeID,
				}).Error("Failed to claim DVR stop obligation on vanish-offline (best-effort; not WAL-retried)")
			}
		}

		offlineErr := errors.Join(reapErr, vanishStopErr)
		if !isStreamWide {
			p.logger.WithFields(offlineSuppressionLogFields(internal, nodeID)).Info("Suppressing offline lifecycle forward; not a stream-wide ending")
			return "", false, offlineErr
		}
		if !proceed {
			return "", false, offlineErr
		}
		return "", false, offlineErr
	}

	// Forward the enriched StreamLifecycleUpdate to Decklog (unless the tenant is a node assertion we couldn't
	// verify — the load-balancer state update below still runs). stream_state_current holds one row per stream,
	// so only the source's report may reach it; a relay copy would overwrite the source's node and tracks.
	if !suppressUnverifiedForward && p.lifecycleIsStreamSource(internal, nodeID, slu.GetReplicated()) {
		// Periscope keys the session's live runtime by its ingest session,
		// the id its stream_start carries as event_id, so the report names it
		// even when it reaches Periscope before that stream_start.
		if pushGeneration != "" && slu.GetIngestGeneration() == "" {
			slu.IngestGeneration = &pushGeneration
		}
		if err := p.sendTriggerToDecklog(trigger); err != nil {
			p.logger.WithFields(logging.Fields{
				"internal_name": internal,
				"trigger_type":  trigger.GetTriggerType(),
				"error":         err,
			}).Error("Failed to send stream lifecycle update to Decklog")
		}
	}

	// Update stream stats in state manager for load balancing
	// This is critical: the balancer requires inputs > 0 to consider a node for playback
	total := nodeViewers
	inputs := int(slu.GetTotalInputs())
	up := int64(slu.GetUploadedBytes())
	down := int64(slu.GetDownloadedBytes())
	replicated := slu.GetReplicated()
	state.DefaultManager().UpdateRuntimeNodeStats(internal, nodeID, runtimeName, total, inputs, up, down, replicated)
	// A restarted Foghorn rebuilds this instance from reports that carry no verified
	// identity; the resolved stream context (registry/Commodore, not the node's
	// assertion) restores the owner tenant the publisher claim compares against.
	if resolvedTenant := strings.TrimSpace(info.TenantID); resolvedTenant != "" {
		state.DefaultManager().ApplyStreamInstanceIdentity(internal, nodeID, resolvedTenant)
	}
	state.DefaultManager().ObserveStreamProcesses(internal, nodeID, slu.GetProcessObservation())
	// The report's playability level heals a missed STREAM_BUFFER transition
	// without overwriting Mist's native buffer-state diagnostic.
	if slu.BufferPlayable != nil && slu.GetBufferSampledUnixMillis() > 0 {
		if state.DefaultManager().ObserveStreamPlayabilityLevel(internal, nodeID, slu.GetBufferPlayable(), slu.GetBufferSampledUnixMillis(), runtimeName) {
			p.logger.WithFields(logging.Fields{"internal_name": internal, "node_id": nodeID, "buffer_playable": slu.GetBufferPlayable()}).Debug("Applied buffer playability level from periodic report")
		}
		// Mist fires STREAM_BUFFER FULL once per buffer process, so a
		// publisher that reconnects into a buffer that is still FULL gets no
		// edge. A playable buffer fed by a connected input, sampled after the
		// session started, is the new session's first playable buffer.
		if slu.GetBufferPlayable() && slu.GetTotalInputs() > 0 && !slu.GetReplicated() && !suppressUnverifiedForward {
			if strings.HasPrefix(runtimeName, "pull+") {
				p.observePlayablePull(info, nodeID, internal, trigger.GetClusterId(), slu.GetProcessObservation().GetBufferPid(), "", slu.GetBufferSampledUnixMillis())
			} else if binding, bound := streamident.ParseRuntimeBinding(runtimeName); bound {
				if binding.Role == streamident.RuntimePublisher {
					p.markIngestSessionPlayable(info.TenantID, nodeID, internal, slu.GetBufferSampledUnixMillis(), binding.ExecutionID)
				}
			} else {
				p.markIngestSessionPlayable(info.TenantID, nodeID, internal, slu.GetBufferSampledUnixMillis())
			}
		}
	}
	return "", false, nil
}

func (p *Processor) observePlayablePull(info streamContext, node, internal, cluster string, pid int64, eventID string, eventMillis int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if cluster == "" {
		if observed := state.DefaultManager().GetNodeState(node); observed != nil {
			cluster = observed.ClusterID
		}
	}
	if _, err := control.ObservePlayablePullBuffer(ctx, control.PullIngestObservation{TenantID: info.TenantID, StreamID: info.StreamID, InternalName: internal, NodeID: node, ClusterID: cluster, BufferPID: pid, EventID: eventID, EventMillis: eventMillis}); err != nil {
		p.logger.WithError(err).WithFields(logging.Fields{"internal_name": internal, "node_id": node}).Warn("Failed to reconcile playable pull session")
	}
}

// markIngestSessionPlayable records the first playable buffer of the node's
// active ingest session; a failed write loses that session's stream.live
// rather than blocking the trigger.
func (p *Processor) markIngestSessionPlayable(tenantID, nodeID, internalName string, eventMillis int64, generation ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := control.MarkIngestSessionPlayable(ctx, tenantID, nodeID, internalName, eventMillis, generation...); err != nil {
		p.logger.WithError(err).WithFields(logging.Fields{
			"internal_name": internalName, "node_id": nodeID,
		}).Warn("Failed to record the ingest session's first playable buffer")
	}
}

// offlineIsStreamWide types an offline edge (STREAM_END or a vanish-diff
// lifecycle offline) by recorded source authority. Authority is stamped
// when the source STARTS — ProjectSource for push ingest, the /source
// pull stamp for upstream pulls — and only the recorded owner ending its
// stream is a stream-wide fact; replicas still draining inputs cannot
// veto it. No recorded owner means node-local, always: replicas never
// have one, in-cluster carriers aren't it, and unknown provenance
// (mist-native bare streams, registry loss) falls to Helmsman's acknowledged
// authoritative-Mist-inventory backstop. Absence of other carriers is deliberately NOT authority —
// every liveness signal that could stand in for ownership at end time
// (ReplicatingFrom, the Replicated flag, local presence) is cleared or
// decays mid-stream.
//
// This gates the STATUS plane (Decklog → Periscope, peer broadcast, DVR)
// only. Foghorn's in-memory union deliberately follows the ROUTING plane
// instead: after an owner ends, replicas still holding buffered media keep
// the union live so current viewers can drain, and it converges to offline
// when their instances end seconds later. Periscope saying "offline" while
// the union still routes is that intended split, not a missed write.
func (p *Processor) offlineIsStreamWide(internalName, nodeID string) bool {
	registry := control.StreamRegistryInstance
	if registry == nil {
		return false
	}
	owner, known := registry.SourceOwner(internalName)
	return known && owner == nodeID
}

// lifecycleIsStreamSource reports whether nodeID's live report describes the
// stream's source. The recorded owner decides when this cell has one. A node
// with an inbound pull is a relay destination: the pull is recorded before the
// node starts pulling, ahead of the replicated tag Mist sets once the pulled
// metadata arrives. With neither known, that tag separates a relay from an ingest.
func (p *Processor) lifecycleIsStreamSource(internalName, nodeID string, replicated bool) bool {
	registry := control.StreamRegistryInstance
	if registry == nil {
		return !replicated
	}
	if owner, known := registry.SourceOwner(internalName); known {
		return owner == nodeID
	}
	if _, relay := registry.InboundPullForNode(internalName, nodeID); relay {
		return false
	}
	return !replicated
}

// offlineSuppressionLogFields annotates a suppressed offline forward with
// the provenance that explains it — most usefully the origin cluster when
// this cluster is a carrier for a stream owned elsewhere.
func offlineSuppressionLogFields(internalName, nodeID string) logging.Fields {
	fields := logging.Fields{
		"internal_name": internalName,
		"node_id":       nodeID,
	}
	if registry := control.StreamRegistryInstance; registry != nil {
		if origin, known := registry.OriginCluster(internalName); known && origin != control.GetLocalClusterID() {
			fields["origin_cluster"] = origin
		}
	}
	return fields
}

// handleClientLifecycleUpdate enriches ClientLifecycleUpdate and queues it for
// batched forwarding to Decklog.
func (p *Processor) handleClientLifecycleUpdate(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_ClientLifecycleUpdate)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for ClientLifecycleUpdate: %T", trigger.GetTriggerPayload())
	}
	clu := payload.ClientLifecycleUpdate
	internal := clu.GetInternalName()

	// Enrich tenant context before forwarding (same pattern as handleUserNew/handleUserEnd). The tenant is
	// resource-bound: seed the sidecar's asserted value for verification, resolve the authoritative owner, then
	// drop fail-closed on a conflict — a mislabeled sample would pollute another tenant's QoE rollup.
	assertedTenant := strings.TrimSpace(clu.GetTenantId())
	if assertedTenant != "" {
		trigger.TenantId = &assertedTenant
	}
	sessionCluster := trigger.GetClusterId()
	var info streamContext
	if clu.GetAction() == "disconnect" {
		var resolveErr error
		info, resolveErr = p.deliveredMediaContext(context.Background(), trigger, internal)
		if resolveErr != nil {
			p.logger.WithError(resolveErr).WithField("internal_name", internal).Warn("Could not resolve disconnected client owner")
		}
	} else {
		info = p.applyStreamContext(trigger, internal)
	}
	if assertedTenantConflicts(assertedTenant, trigger.GetTenantId()) {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"internal_name":   internal,
			"asserted_tenant": assertedTenant,
			"resolved_tenant": trigger.GetTenantId(),
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping client lifecycle update: asserted tenant conflicts with resolved stream owner")
		return "", false, nil
	}
	// FAIL CLOSED on an unverifiable assertion (see handleStorageLifecycleData): a node-asserted tenant with an
	// unresolvable stream owner must not be forwarded, or a mislabeled sample would pollute another tenant's QoE
	// rollup.
	if assertedTenant != "" && strings.TrimSpace(info.TenantID) == "" {
		p.logger.WithFields(logging.Fields{
			"trigger_type":    trigger.GetTriggerType(),
			"internal_name":   internal,
			"asserted_tenant": assertedTenant,
			"node_id":         trigger.GetNodeId(),
		}).Warn("Dropping client lifecycle update: stream owner unresolved; refusing to forward a node-asserted tenant unverified")
		return "", false, nil
	}
	// Samples are periodic: one that cannot be attributed now is dropped and the
	// next sample of the session is judged afresh.
	if info.TenantID != "" {
		if err := attributeNodeReport(p, context.Background(), trigger, sessionCluster, info.TenantID, internal, reportServe, clu.GetSessionId()); err != nil {
			return "", false, nil //nolint:nilerr // a lossy periodic sample is dropped, not retried
		}
	}
	if info.TenantID != "" && clu.TenantId == nil {
		clu.TenantId = &info.TenantID
	}
	if streamID := trigger.GetStreamId(); streamID != "" && (info.StreamID != "" || clu.StreamId == nil || *clu.StreamId == "") {
		clu.StreamId = &streamID
	}
	clu.ArtifactHash = nil
	if artifactHash := trigger.GetArtifactHash(); artifactHash != "" {
		clu.ArtifactHash = &artifactHash
	}
	if clu.GetStreamId() == "" && clu.GetArtifactHash() == "" {
		p.logger.WithFields(logging.Fields{
			"internal_name": internal,
			"trigger_type":  trigger.GetTriggerType(),
		}).Debug("Dropping client lifecycle update without stream_id or artifact_hash")
		return "", false, nil
	}

	// Refuse to batch samples that failed tenant enrichment; tenant_id is the
	// authoritative scoping field and missing it would silently pollute another
	// tenant's QoE rollup. This preserves the prior single-event drop semantics.
	if clu.GetTenantId() == "" {
		p.logger.WithFields(logging.Fields{
			"internal_name": internal,
			"trigger_type":  trigger.GetTriggerType(),
		}).Warn("Dropping client lifecycle update without tenant_id")
		return "", false, nil
	}
	if sessionID := strings.TrimSpace(clu.GetSessionId()); sessionID != "" && clu.GetAction() != "disconnect" {
		state.DefaultManager().RenewVirtualViewerSession(trigger.GetNodeId(), sessionID)
		if err := state.DefaultTenantCapacity().RenewViewerSession(clu.GetTenantId(), trigger.GetNodeId(), sessionID, info.MaxViewers); err != nil {
			p.logger.WithError(err).WithFields(logging.Fields{"tenant_id": clu.GetTenantId(), "session_id": sessionID}).Warn("Failed to renew viewer capacity lease from Mist client inventory")
		}
	}

	// Buffer the enriched sample. The batcher flushes per (tenant, stream, artifact, node)
	// on size or age. Add() never blocks the processor; send failures are
	// dropped as lossy QoE telemetry rather than back-pressuring MistServer
	// triggers.
	p.getClientBatcher().Add(clu)
	return "", false, nil
}

// handleNodeLifecycleUpdate processes NODE_LIFECYCLE_UPDATE triggers using protobuf directly
func (p *Processor) handleNodeLifecycleUpdate(trigger *ipcpb.MistTrigger) (string, bool, error) {
	payload, ok := trigger.GetTriggerPayload().(*ipcpb.MistTrigger_NodeLifecycleUpdate)
	if !ok {
		return "", false, fmt.Errorf("unexpected payload type for NodeLifecycleUpdate: %T", trigger.GetTriggerPayload())
	}
	nu := payload.NodeLifecycleUpdate

	// Bind to the AUTHENTICATED connection: processMistTrigger stamped the envelope node_id from the
	// connection identity, so overwrite the nested self-asserted node_id with it. This update can then only
	// mutate the reporting node's OWN heartbeat/inventory/metrics/roles state — never another node's by naming
	// it in the payload. Self-advertised cap_storage/cap_processing/roles are SCHEDULER INPUT by design (a node
	// declares what it can do); they are NOT an authorization claim. Cross-tenant authorization is the authenticated
	// node->cluster binding plus Quartermaster cluster<->tenant entitlement, enforced where capability is CONSUMED
	// (placement/serve via ClusterAccessibleForTenant), not by bounding the report here.
	if authNode := strings.TrimSpace(trigger.GetNodeId()); authNode != "" {
		nu.NodeId = authNode
	}

	p.logger.WithFields(logging.Fields{
		"node_id":           nu.GetNodeId(),
		"is_healthy":        nu.GetIsHealthy(),
		"effective_healthy": state.NodeLifecycleHealthy(nu),
		"bw_limit":          nu.GetBwLimit(),
		"ram_max":           nu.GetRamMax(),
		"location":          nu.GetLocation(),
	}).Info("Received NodeLifecycleUpdate from Helmsman")

	// Announced restart: return before the snapshot writes below — the
	// announce carries an empty payload that would wipe BaseURL/metrics via
	// SetNodeInfo. The reconnect window itself is armed synchronously in the
	// control receive loop (control.armRestartWindow): this handler runs in
	// a goroutine that loses the race against disconnect cleanup when
	// helmsman exits right after announcing, and the generic trigger path
	// drops triggers from streams that are no longer current.
	if nu.GetEventType() == state.EventNodeRestarting {
		p.logger.WithField("node_id", nu.GetNodeId()).Info("Helmsman announced restart")
		return "", false, nil
	}

	refusedStreams := p.refusedSnapshotStreams(trigger, nu.GetStreams())
	nu.Artifacts = p.admissibleInventory(trigger, nu.GetArtifacts())
	audience := make(map[string]uint32, len(nu.GetStreams()))
	for name, stream := range nu.GetStreams() {
		if refusedStreams[name] {
			continue
		}
		if allowed, err := runtimeObservationAllowed(context.Background(), nu.GetNodeId(), name); err != nil || !allowed {
			continue
		}
		internal := mist.ExtractInternalName(name)
		count := stream.GetTotal()
		if stream.AudienceViewers != nil {
			count = uint64(stream.GetAudienceViewers())
		}
		if count > uint64(math.MaxUint32)-uint64(audience[internal]) {
			audience[internal] = math.MaxUint32
		} else {
			audience[internal] += uint32(count)
		}
	}
	reportErr := state.DefaultManager().ApplyNodeStreamReport(context.Background(), state.NodeStreamCountsSnapshot{
		NodeID: nu.GetNodeId(), Fence: nu.GetArtifactsConnectionFence(), Seq: nu.GetArtifactsReportSeq(), Streams: audience,
	}, func() {

		if err := state.DefaultManager().ApplyNodeLifecycle(context.Background(), nu); err != nil {
			p.logger.WithError(err).WithField("node_id", nu.GetNodeId()).Warn("Failed to persist node lifecycle snapshot")
		}
		control.ReconcileNodeCapacityReport(nu.GetNodeId(), nu.CapacityRevisionApplied, p.logger)

		// Log mismatch between Helmsman-reported mode and Foghorn-authoritative mode.
		// Foghorn owns operational mode; Helmsman's heartbeat is confirmation only.
		if reportedMode, ok := mapOperationalMode(nu.GetOperationalMode()); ok {
			authoritativeMode := state.DefaultManager().GetNodeOperationalMode(nu.GetNodeId())
			if authoritativeMode != reportedMode {
				p.logger.WithFields(logging.Fields{
					"node_id":            nu.GetNodeId(),
					"reported_mode":      reportedMode,
					"authoritative_mode": authoritativeMode,
					"trigger_id":         trigger.GetRequestId(),
				}).Warn("Helmsman reported mode differs from Foghorn authoritative mode (may need ConfigSeed push)")
			}
		}

		// Update storage paths if present
		if storage := nu.GetStorage(); storage != nil {
			state.DefaultManager().SetNodeStoragePaths(nu.GetNodeId(), storage.GetLocalPath(), storage.GetS3Bucket(), storage.GetS3Prefix())
		}

		// Update GPU info if present (TODO: Add GPU field to NodeLifecycleUpdate protobuf)
		// if gpu := nu.GetGpu(); gpu != nil {
		//     state.DefaultManager().SetNodeGPUInfo(nu.GetNodeId(), gpu.GetVendor(), int(gpu.GetCount()), int(gpu.GetMemoryMb()), gpu.GetComputeCapability())
		// }

		// Calculate total connections across all streams for virtual viewer reconciliation
		var totalConnections int
		for _, s := range nu.GetStreams() {
			totalConnections += int(s.GetTotal())
		}

		// Reconcile virtual viewers with real metrics from Helmsman: times out
		// stale PENDING viewers and updates bandwidth estimates
		state.DefaultManager().ReconcileVirtualViewers(nu.GetNodeId(), totalConnections, nu.GetUpSpeed()-min(nu.GetYieldingUpSpeed(), nu.GetUpSpeed()))

		// Update stream stats for each stream
		// CRITICAL: Extract internal name to match state keys (e.g., "live+demo_stream" -> "demo_stream")
		observedStreams := make(map[string]struct{}, len(nu.GetStreams()))
		for streamName, s := range nu.GetStreams() {
			if refusedStreams[streamName] {
				continue
			}
			internalName := mist.ExtractInternalName(streamName)
			if allowed, err := runtimeObservationAllowed(context.Background(), nu.GetNodeId(), streamName); err != nil || !allowed {
				continue
			}
			observedStreams[internalName] = struct{}{}
			replicated := s.GetReplicated()
			if !replicated && control.StreamRegistryInstance != nil {
				if _, ok := control.StreamRegistryInstance.LocalReplicationForNode(context.Background(), internalName, nu.GetNodeId()); ok {
					replicated = true
				}
			}
			state.DefaultManager().ObserveRuntimeNodeSnapshotStream(internalName, nu.GetNodeId(), streamName, int(s.GetTotal()), int(s.GetInputs()), int64(s.GetBytesUp()), int64(s.GetBytesDown()), replicated)
		}
		// Absence clears only a pull the node was seen carrying with no arrangement
		// or viewer hand-out since: the destination has not started such a pull
		// yet, and a snapshot sampled before Mist asked for its source cannot list it.
		if cleared := state.DefaultManager().ReconcileNodeStreamPresence(nu.GetNodeId(), observedStreams); len(cleared) > 0 {
			p.endStreamsLostAcrossReconnect(nu.GetNodeId(), trigger.GetClusterId(), cleared, time.Now())
			for _, absent := range cleared {
				if control.StreamRegistryInstance != nil && control.StreamRegistryInstance.ClearReplicatingForNode(absent.InternalName, nu.GetNodeId(), absent.SnapshotPresentAt) {
					p.logger.WithFields(logging.Fields{
						"node_id":       nu.GetNodeId(),
						"internal_name": absent.InternalName,
					}).Info("Node lifecycle cleared stale replicated stream")
				}
			}
		}
		// A pull the node still does not list once its start grace has passed was
		// never started; this snapshot was received after the grace, so it cannot
		// predate the destination's chance to start it.
		if control.StreamRegistryInstance != nil {
			for _, internalName := range control.StreamRegistryInstance.ClearUnstartedInboundPulls(context.Background(), nu.GetNodeId(), observedStreams, time.Now()) {
				p.logger.WithFields(logging.Fields{
					"node_id":       nu.GetNodeId(),
					"internal_name": internalName,
				}).Info("Node lifecycle cleared origin pull the destination never started")
			}
		}

		previousArtifacts := func() []*ipcpb.StoredArtifact {
			nodeState := state.DefaultManager().GetNodeState(nu.GetNodeId())
			if nodeState == nil {
				return nil
			}
			return nodeState.Artifacts
		}()

		// Update artifacts directly from protobuf - this is critical for VOD playback. Every connected sidecar is
		// inventory-authoritative (registration enforces MinControlProtocolVersion), so inventory authority is
		// session-owned, never selected by a payload field. Two apply modes remain:
		//   1. A snapshot the sidecar FLAGS as incomplete (no complete filesystem scan yet) is not applied and cordons
		//      the node — the sidecar's own "I could not scan" signal.
		//   2. A VERSIONED report (report_seq > 0) is applied as an AUTHORITATIVE whole-node inventory: an empty slice
		//      clears stale artifacts from a node that has lost all local files (prevents ghost routing).
		// A report with report_seq <= 0 from an authoritative session is a protocol violation (not a legacy downgrade —
		// there is no legacy path): it is dropped, never silently applied under weaker semantics.
		switch {
		case nu.GetArtifactsSnapshotIncomplete():
			// The sidecar could not complete its scan (cold start OR a lost mount / read error): its last
			// reported inventory may now be stale. Do NOT apply it (retain last-good), AND cordon the node
			// from artifact routing — merely skipping would leave ArtifactInventoryReady=true, keeping a
			// vanished disk's copies routable indefinitely. The cordon is ordered by (fence, seq) so a
			// superseded report can't cordon a node a newer complete report already made ready.
			if err := state.DefaultManager().CordonNodeArtifactsIncomplete(nu.GetNodeId(),
				state.ArtifactReportOrder{Fence: nu.GetArtifactsConnectionFence(), Seq: nu.GetArtifactsReportSeq()}); err != nil {
				p.logger.WithField("node_id", nu.GetNodeId()).WithError(err).
					Debug("Incomplete-scan cordon not applied (superseded by a newer fenced report)")
			} else {
				p.logger.WithField("node_id", nu.GetNodeId()).
					Warn("Cordoned node from artifact routing: sidecar reported an incomplete scan (last-good inventory retained, not orphaned)")
			}
		case nu.GetArtifactsReportSeq() <= 0:
			// Protocol violation: an authoritative session (the only kind that can connect) must send a versioned
			// report. Drop it rather than apply an unordered whole-node snapshot; the node stays on its last accepted
			// inventory until a valid versioned report arrives.
			p.logger.WithField("node_id", nu.GetNodeId()).
				Warn("Dropping unversioned artifact report from an authoritative session (report_seq<=0); expected a versioned report")
		default:
			// A superseded report (a newer connection fence already won the artifact inventory) leaves
			// this node cordoned; there is no accepted inventory change to propagate downstream, so only
			// notify on a successful apply.
			if err := state.DefaultManager().SetNodeArtifacts(nu.GetNodeId(), nu.GetArtifacts(),
				state.ArtifactReportOrder{
					Fence: nu.GetArtifactsConnectionFence(), Seq: nu.GetArtifactsReportSeq(),
					ReportedAtMs: nu.GetArtifactsReportedAtMs(),
				}); err != nil {
				p.logger.WithField("node_id", nu.GetNodeId()).WithError(err).
					Debug("Node artifact report not applied (superseded by a newer fence)")
			} else if !artifactMapsEqual(previousArtifacts, nu.GetArtifacts()) {
				control.NotifyArtifactMapUpdated(nu.GetNodeId())
			}
		}

		// Relay block caches are kept for replace targeting and asset inspect
		// only; they are not forwarded with the lifecycle event.
		if nu.GetRelayCachesReported() {
			nodeID, caches := nu.GetNodeId(), nu.GetRelayCaches()
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				control.RecordNodeRelayCaches(ctx, nodeID, caches)
			}()
			nu.RelayCaches = nil
		}

		// Enrich with database UUID for subscription lookups (frontend uses UUID, not logical name)
		if uuid := p.resolveNodeUUID(nu.GetNodeId()); uuid != "" {
			nu.NodeUuid = &uuid
		}

		// Resolve owner tenant dynamically from the node's cluster (Foghorn manages many clusters).
		ownerTID := ""
		if cID := p.resolveNodeClusterID(nu.GetNodeId()); cID != "" {
			ownerTID = p.resolveClusterOwnerTenantID(cID)
		}
		if ownerTID == "" {
			ownerTID = p.ownerTenantID
		}
		if (trigger.TenantId == nil || *trigger.TenantId == "") && ownerTID != "" {
			trigger.TenantId = &ownerTID
		}
		if (nu.TenantId == nil || *nu.TenantId == "") && ownerTID != "" {
			nu.TenantId = &ownerTID
		}

		// Forward complete node lifecycle event to Decklog using protobuf directly
		if node := state.DefaultManager().GetNodeState(nu.GetNodeId()); node != nil {
			budget := node.Capacity
			if budget == nil {
				budget = state.DefaultNodeCapacity()
			}
			nu.BwLimit = budget.GetEgressBudgetBytesPerSec()
			nu.EgressBudgetBytesPerSec = budget.GetEgressBudgetBytesPerSec()
			nu.BudgetSource = budget.GetEgressSource()
			nu.UpSpeed = node.ObservedUpSpeed()
			nu.YieldingUpSpeed = min(uint64(node.YieldingUpSpeed), nu.UpSpeed)
			nu.DownSpeed = node.IngressLink().Observed
			nu.IsHealthy = node.IsHealthy
		}
		// CRITICAL: Strip artifacts before sending to Decklog/Analytics to avoid excessive data
		nu.Artifacts = nil
		if err := p.sendTriggerToDecklog(trigger); err != nil {
			p.logger.WithFields(logging.Fields{
				"node_id":      nu.GetNodeId(),
				"trigger_type": trigger.GetTriggerType(),
				"error":        err,
			}).Error("Failed to send node lifecycle update to Decklog")
		}

	})
	if errors.Is(reportErr, state.ErrNodeStreamCountsSuperseded) {
		p.logger.WithField("node_id", nu.GetNodeId()).Debug("Dropped superseded node report")
	} else if reportErr != nil {
		p.logger.WithError(reportErr).WithField("node_id", nu.GetNodeId()).Warn("Node audience census was not durably published")
	}

	return "", false, nil
}

func mapOperationalMode(mode ipcpb.NodeOperationalMode) (state.NodeOperationalMode, bool) {
	switch mode {
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL:
		return state.NodeModeNormal, true
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING:
		return state.NodeModeDraining, true
	case ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_MAINTENANCE:
		return state.NodeModeMaintenance, true
	default:
		return "", false
	}
}

func artifactMapsEqual(current, incoming []*ipcpb.StoredArtifact) bool {
	if len(current) != len(incoming) {
		return false
	}
	if len(current) == 0 {
		return true
	}

	counts := make(map[string]int, len(current))
	for _, artifact := range current {
		counts[artifactMapKey(artifact)]++
	}

	for _, artifact := range incoming {
		key := artifactMapKey(artifact)
		if counts[key] == 0 {
			return false
		}
		counts[key]--
		if counts[key] == 0 {
			delete(counts, key)
		}
	}

	return len(counts) == 0
}

func artifactMapKey(artifact *ipcpb.StoredArtifact) string {
	if artifact == nil {
		return "<nil>"
	}

	return fmt.Sprintf("%s|%s|%s|%d|%d|%s|%t|%d",
		artifact.GetClipHash(),
		artifact.GetStreamName(),
		artifact.GetFilePath(),
		artifact.GetSizeBytes(),
		artifact.GetCreatedAt(),
		artifact.GetFormat(),
		artifact.GetHasDtsh(),
		artifact.GetArtifactType(),
	)
}

// resolveNodeUUID resolves a node's logical name (e.g., "edge-node-1") to its database UUID.
// Uses a local cache to avoid repeated Quartermaster lookups (node IDs rarely change).
// Returns empty string if lookup fails or Quartermaster is unavailable.
func (p *Processor) resolveNodeUUID(nodeID string) string {
	if nodeID == "" {
		return ""
	}

	if p.nodeUUIDCache == nil {
		return ""
	}

	// Lookup from Quartermaster if client available
	if p.quartermasterClient == nil {
		return ""
	}

	val, ok, _ := p.nodeUUIDCache.Get(context.Background(), nodeID, func(ctx context.Context, key string) (interface{}, bool, error) { //nolint:errcheck // the loader logs its own failure
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		node, err := p.quartermasterClient.GetNodeByLogicalName(ctx, key)
		if err != nil {
			p.logger.WithFields(logging.Fields{
				"node_id": key,
				"error":   err,
			}).Debug("Failed to resolve node UUID from Quartermaster")
			return nil, false, err
		}

		if node == nil || node.GetId() == "" {
			return nil, false, fmt.Errorf("node not found")
		}

		return node.GetId(), true, nil
	})
	if !ok {
		return ""
	}
	if uuid, ok := val.(string); ok {
		return uuid
	}
	return ""
}

// clusterAllowsPrivatePullSources applies the private-source rule to the
// cluster Quartermaster reports, for the tenant that owns the stream. Empty
// clusterID, missing Quartermaster client, or any lookup failure returns false
// (fail-closed) so a defensive STREAM_SOURCE check refuses rather than dialing
// a private upstream from a cluster whose policy we cannot confirm. It does not
// check the tenant's access; /source does that before it returns the upstream.
//
// streamName is logged on failure so an operator can correlate the deny.
func (p *Processor) clusterAllowsPrivatePullSources(ctx context.Context, streamName, tenantID, clusterID string) bool {
	if clusterID == "" || p.quartermasterClient == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := p.quartermasterClient.GetCluster(ctx, clusterID)
	if err != nil {
		p.logger.WithError(err).WithFields(logging.Fields{
			"stream_name": streamName,
			"cluster_id":  clusterID,
		}).Warn("clusterAllowsPrivatePullSources: GetCluster failed; failing closed")
		return false
	}
	cluster := resp.GetCluster()
	return pullsource.Cluster{
		ID: cluster.GetClusterId(), OwnerTenantID: cluster.GetOwnerTenantId(), Class: cluster.GetClusterClass(),
		PlatformOfficial: cluster.GetIsPlatformOfficial(), AllowPrivatePullSources: cluster.GetAllowPrivatePullSources(),
	}.AllowsPrivateSources(tenantID)
}

// resolveNodeClusterID resolves a node's logical name to its cluster_id.
// Uses a local cache to avoid repeated Quartermaster lookups.
func (p *Processor) resolveNodeClusterID(nodeID string) string {
	return p.resolveNodeClusterIDWithContext(context.Background(), nodeID)
}

func (p *Processor) resolveNodeClusterIDWithContext(ctx context.Context, nodeID string) string {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return ""
	}
	// The authenticated control registration already projects the node's virtual cluster into the
	// media-plane state. Prefer it so trigger routing neither waits for nor depends on Quartermaster
	// during a control-plane outage. Never substitute p.clusterID: one Foghorn can serve multiple
	// virtual clusters, so process placement is not node identity.
	if node := state.DefaultManager().GetNodeState(nodeID); node != nil {
		if clusterID := strings.TrimSpace(node.ClusterID); clusterID != "" {
			return clusterID
		}
	}
	if p.nodeClusterCache == nil || p.quartermasterClient == nil {
		return ""
	}

	// One bounded attempt behind the Quartermaster outage backoff: trigger
	// handlers call this inside their admission budget.
	val, ok, cacheErr := p.nodeClusterCache.Get(ctx, nodeID, func(ctx context.Context, key string) (interface{}, bool, error) {
		var node *quartermasterpb.InfrastructureNode
		err := p.QuartermasterOutageBackoff().Call(ctx, func(callCtx context.Context) error {
			var lookupErr error
			node, lookupErr = p.quartermasterClient.GetNodeByLogicalName(callCtx, key)
			return lookupErr
		})
		if err != nil {
			p.logger.WithFields(logging.Fields{
				"node_id": key,
				"error":   err,
			}).Debug("Failed to resolve node cluster from Quartermaster")
			return nil, false, err
		}

		if node == nil || node.GetClusterId() == "" {
			return nil, false, fmt.Errorf("node or cluster not found")
		}

		return node.GetClusterId(), true, nil
	})
	if cacheErr != nil || !ok {
		return ""
	}
	if clusterID, ok := val.(string); ok {
		return clusterID
	}
	return ""
}

// tryArrangeDVRCrossCluster arranges a cross-cluster DTSC pull for
// dvr+<token> when the source stream's federation cache says a peer
// cluster is recording it. Returns (peerDTSC, true) on success.
// Returns ("", false) when no federated recording is advertised or
// arrangement fails — caller then returns offline:not_recorded.
func (p *Processor) tryArrangeDVRCrossCluster(ctx context.Context, runtimeName string, dispatch *control.DVRArtifactDispatch, callerNodeID string) (string, bool) {
	if dispatch == nil || dispatch.StreamInternalName == "" {
		return "", false
	}
	if control.StreamRegistryInstance == nil {
		return "", false
	}
	entry, err := control.StreamRegistryInstance.ResolveSourceByInternalName(ctx, dispatch.StreamInternalName)
	if err != nil || entry.TenantID != dispatch.TenantID {
		return "", false
	}
	callerClusterID := p.resolveNodeClusterIDWithContext(ctx, callerNodeID)
	if callerClusterID == "" {
		return "", false
	}
	// The map key is the advertising control cell, which is the namespace peer
	// addressing needs. Entitlement is a different namespace: it is decided per
	// media cluster, so it is checked against the clusters the location's own
	// edges report, never against the key.
	var peerCell, recordingNode, recordingCluster string
	for cellID, loc := range entry.Locations {
		if loc.RecordingNodeID == "" || cellID == control.StreamRegistryInstance.LocalLocationKey() {
			continue
		}
		// Gate the recording peer against the tenant's fresh cluster-peer
		// envelope: registry state can outlive a peer revocation, so a stale
		// RecordingNodeID must not arrange a pull from a cluster the tenant is
		// no longer allowed to reach. A location advertising no cluster it is
		// entitled to serve is skipped rather than trusted.
		// A cell that names the recorder's cluster is checked on that one.
		cluster := loc.RecordingClusterID
		for _, edge := range loc.EdgeCandidates {
			if cluster == "" && edge.NodeID == loc.RecordingNodeID {
				cluster = edge.ClusterID
			}
		}
		entitled := cluster != "" && control.AuthoritativeClusterServableWithPolicy(cluster, dispatch.TenantID, dispatch.ClusterPeers, dispatch.AllowPlatformSharedPlayback)
		for _, edge := range loc.EdgeCandidates {
			if cluster == "" && edge.ClusterID != "" && control.AuthoritativeClusterServableWithPolicy(edge.ClusterID, dispatch.TenantID, dispatch.ClusterPeers, dispatch.AllowPlatformSharedPlayback) {
				entitled = true
				break
			}
		}
		if !entitled {
			continue
		}
		peerCell = cellID
		recordingNode, recordingCluster = loc.RecordingNodeID, cluster
		break
	}
	peerCluster := peerCell
	if peerCluster == "" || recordingNode == "" {
		return "", false
	}
	result, arrangeErr := federation.DefaultArrange(ctx, federation.ArrangeOriginPullRequest{
		InternalName:      runtimeName,
		RefreshAcceptance: true,
		Remote: &foghornfederationpb.EdgeCandidate{
			NodeId: recordingNode, ClusterId: recordingCluster,
		},
		RemoteCluster:   peerCluster,
		TenantID:        entry.TenantID,
		DestClusterID:   callerClusterID,
		DestNodeID:      callerNodeID,
		DestNodeBaseURL: "",
	})
	if arrangeErr != nil || result == nil {
		p.logger.WithError(arrangeErr).WithFields(logging.Fields{
			"stream_name":    runtimeName,
			"peer_cluster":   peerCluster,
			"recording_node": recordingNode,
		}).Warn("STREAM_SOURCE dvr+: cross-cluster ArrangeOriginPull failed")
		return "", false
	}
	fields := logging.Fields{
		"stream_name":    runtimeName,
		"peer_cluster":   peerCluster,
		"recording_node": recordingNode,
		"dtsc_url":       control.SourcePullBaseURL(result.PullDTSCURL),
	}
	sourceURL, err := control.InboundPullSourceURL(ctx, runtimeName, callerNodeID, result.InboundPull(entry.TenantID, callerClusterID))
	if err != nil {
		p.logger.WithError(err).WithFields(fields).Warn("STREAM_SOURCE dvr+: recording node address not usable")
		return "", false
	}
	p.logger.WithFields(fields).Info("STREAM_SOURCE dvr+: cross-cluster origin-pull arranged from recording node")
	return sourceURL, true
}

// resolveClusterOwnerTenantID resolves a cluster_id to its owner_tenant_id.
// Uses a local cache to avoid repeated Quartermaster lookups.
func (p *Processor) resolveClusterOwnerTenantID(clusterID string) string {
	if clusterID == "" || p.clusterOwnerCache == nil || p.quartermasterClient == nil {
		return ""
	}

	val, ok, lookupErr := p.clusterOwnerCache.Get(context.Background(), clusterID, func(ctx context.Context, key string) (interface{}, bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		resp, err := p.quartermasterClient.GetCluster(ctx, key)
		if err != nil {
			p.logger.WithFields(logging.Fields{
				"cluster_id": key,
				"error":      err,
			}).Debug("Failed to resolve cluster owner from Quartermaster")
			return nil, false, err
		}

		if resp == nil || resp.GetCluster() == nil || resp.GetCluster().GetOwnerTenantId() == "" {
			return nil, false, fmt.Errorf("cluster or owner not found")
		}

		return resp.GetCluster().GetOwnerTenantId(), true, nil
	})
	// The loader logs the Quartermaster failure; an unresolved owner is reported as none.
	if lookupErr != nil || !ok {
		return ""
	}
	if ownerID, ok := val.(string); ok {
		return ownerID
	}
	return ""
}

var resolveArtifactOwner = control.ResolveArtifactByHash

// GenerateAndSendStorageSnapshots generates hourly storage observations and
// durably enqueues them for delivery to Decklog.
func (p *Processor) GenerateAndSendStorageSnapshots() error {
	p.logger.Info("Starting GenerateAndSendStorageSnapshots")
	ctx := context.Background()
	snapshot := state.DefaultManager().GetBalancerSnapshotAtomic()
	if snapshot == nil {
		p.logger.Warn("Balancer snapshot is empty, skipping storage snapshot generation")
		return nil
	}

	var enqueueErr error
	for _, nodeSnap := range snapshot.Nodes {
		// Skip non-storage nodes or unhealthy nodes
		if !nodeSnap.CapStorage || !nodeSnap.IsActive {
			continue
		}

		// Get full node state to access artifacts
		nodeState := state.DefaultManager().GetNodeState(nodeSnap.NodeID)
		if nodeState == nil {
			continue
		}

		// Node's tenant_id and location from its own state
		nodeOwnerTenantID := ""
		if t := nodeState.TenantID; t != "" {
			nodeOwnerTenantID = t
		}
		nodeLocation := nodeState.Location
		nodeCapabilities := &ipcpb.NodeCapabilities{
			Ingest:     nodeState.CapIngest,
			Edge:       nodeState.CapEdge,
			Storage:    nodeState.CapStorage,
			Processing: nodeState.CapProcessing,
			Roles:      nodeState.Roles,
		}

		// Map to store aggregated usage per tenant for this node
		tenantUsageMap := make(map[string]*ipcpb.TenantStorageUsage)

		// Iterate through artifacts to sum up usage per tenant
		for _, artifact := range nodeState.Artifacts {
			var tenantID string
			var contentType string

			// Resolve tenant and content type from artifact hash using unified resolver
			if target, err := resolveArtifactOwner(ctx, artifact.GetClipHash()); err == nil {
				tenantID = target.TenantID
				contentType = target.ContentType
			} else {
				p.logger.WithError(err).WithField("clip_hash", artifact.GetClipHash()).Warn("Failed to resolve tenant for artifact, skipping")
				continue
			}

			if tenantID == "" {
				// Fallback: If artifact is on a dedicated node, use node's tenant ID
				if nodeOwnerTenantID != "" {
					tenantID = nodeOwnerTenantID
				} else {
					continue
				}
			}

			// A tenant is not charged for bytes a node claims to hold for it
			// in a cluster that may not serve it.
			if entitled, known := p.reportClusterEntitled(ctx, nodeState.ClusterID, tenantID, reportServe); known && !entitled {
				continue
			}

			usage := tenantUsageMap[tenantID]
			if usage == nil {
				usage = &ipcpb.TenantStorageUsage{TenantId: tenantID}
				tenantUsageMap[tenantID] = usage
			}

			addArtifactStorageUsage(usage, contentType, artifact.GetSizeBytes())
		}

		snapshotTenantID := nodeOwnerTenantID
		if snapshotTenantID == "" && p.ownerTenantID != "" {
			snapshotTenantID = p.ownerTenantID
		}

		// Construct the StorageSnapshot message
		var tenantUsages []*ipcpb.TenantStorageUsage
		for _, tu := range tenantUsageMap {
			tenantUsages = append(tenantUsages, tu)
		}

		// Provider attribution: hot edge cache lives on the node. The
		// node's owning tenant is the storage provider (cluster owner on
		// the marketplace, FrameWorks for platform clusters); the cluster
		// they advertise this node into is the provider cluster. Backend
		// is the on-disk edge cache. Settlement rating uses these to
		// route marketplace payouts. See docs/architecture/meter-contracts.md.
		hotProviderTenantID := p.ownerTenantID
		storageSnapshot := &ipcpb.StorageSnapshot{
			NodeId:                   nodeSnap.NodeID,
			Timestamp:                time.Now().Unix(),
			TenantId:                 func() *string { s := snapshotTenantID; return &s }(),
			Location:                 func() *string { s := nodeLocation; return &s }(),
			Capabilities:             nodeCapabilities,
			Usage:                    tenantUsages,
			StorageScope:             stringPtr("hot"),
			StorageProviderTenantId:  func() *string { s := hotProviderTenantID; return &s }(),
			StorageProviderClusterId: func() *string { s := p.clusterID; return &s }(),
			StorageBackend:           stringPtr("edge_disk"),
		}

		if err := artifactoutbox.EnqueueStorageSnapshot(storageSnapshot); err != nil {
			enqueueErr = errors.Join(enqueueErr, fmt.Errorf("enqueue hot storage snapshot for node %s: %w", nodeSnap.NodeID, err))
			p.logger.WithError(err).WithField("node_id", nodeSnap.NodeID).Error("Failed to enqueue StorageSnapshot")
		} else {
			p.logger.WithField("node_id", nodeSnap.NodeID).Info("Enqueued StorageSnapshot")
		}
	}

	// Emit a cold-storage snapshot (S3 authoritative) aggregated across artifacts table.
	coldUsageMap, err := control.GetColdStorageUsage(context.Background())
	if err != nil {
		p.logger.WithError(err).Warn("Failed to compute cold storage usage")
		return errors.Join(enqueueErr, fmt.Errorf("compute cold storage usage: %w", err))
	}
	if len(coldUsageMap) == 0 {
		return enqueueErr
	}

	var coldUsages []*ipcpb.TenantStorageUsage
	for _, usage := range coldUsageMap {
		totalBytes := usage.DvrBytes + usage.ClipBytes + usage.VodBytes
		coldUsages = append(coldUsages, &ipcpb.TenantStorageUsage{
			TenantId:        usage.TenantID,
			TotalBytes:      totalBytes,
			FileCount:       usage.FileCount,
			DvrBytes:        usage.DvrBytes,
			ClipBytes:       usage.ClipBytes,
			VodBytes:        usage.VodBytes,
			FrozenDvrBytes:  usage.DvrBytes,
			FrozenClipBytes: usage.ClipBytes,
			FrozenVodBytes:  usage.VodBytes,
		})
	}

	coldTenantID := p.ownerTenantID
	// Provider attribution = this emitting Foghorn's owner tenant + cluster. This is CORRECT BY CONSTRUCTION:
	// freeze authorization restricts durable writes to the tenant's platform-official backend that THIS cell
	// mints+verifies locally, and federated freeze is rejected — so every synced row's bytes live in a cluster this
	// Foghorn operates, making the emitter the authoritative provider. Customer billing rates the usage tenant;
	// settlement views route by these provider fields.
	coldSnapshot := &ipcpb.StorageSnapshot{
		NodeId:                   "s3",
		Timestamp:                time.Now().Unix(),
		TenantId:                 func() *string { s := coldTenantID; return &s }(),
		Usage:                    coldUsages,
		StorageScope:             stringPtr("cold"),
		StorageProviderTenantId:  func() *string { s := coldTenantID; return &s }(),
		StorageProviderClusterId: func() *string { s := p.clusterID; return &s }(),
		StorageBackend:           stringPtr("s3"),
	}

	if err := artifactoutbox.EnqueueStorageSnapshot(coldSnapshot); err != nil {
		enqueueErr = errors.Join(enqueueErr, fmt.Errorf("enqueue cold storage snapshot: %w", err))
		p.logger.WithError(err).Warn("Failed to enqueue cold storage snapshot")
	} else {
		p.logger.Info("Enqueued cold storage snapshot")
	}
	return enqueueErr
}

func addArtifactStorageUsage(usage *ipcpb.TenantStorageUsage, contentType string, sizeBytes uint64) {
	usage.TotalBytes += sizeBytes
	usage.FileCount++
	switch contentType {
	case "clip":
		usage.ClipBytes += sizeBytes
	case "dvr":
		usage.DvrBytes += sizeBytes
	case "vod", "chapter":
		usage.VodBytes += sizeBytes
	default:
		usage.ClipBytes += sizeBytes
	}
}

func stringPtr(s string) *string {
	return &s
}

func stringPtrIfNotEmpty(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func (p *Processor) resolveStreamContext(ctx context.Context, key string, allowCache bool) (streamContext, bool, error) {
	if local, found, err := p.resolveReadyLocalPlayback(ctx, key, false); found {
		if err != nil {
			if IsLocalAuthorityDenied(err) || IsLocalAuthorityExpired(err) {
				return streamContext{}, false, err
			}
			p.logger.WithError(err).WithField("internal_name", key).Warn("Local stream projection unavailable; using connected context")
		}
		if local.target != nil {
			return local.info, true, nil
		}
	}
	// An artifact this cell has a row for shares its parent stream's cached
	// context, without a Commodore call. The parent comes from that row: the
	// names in a node's inventory are the node's own claim, and following them
	// would let a node put another tenant's content under its tenant's owner
	// and viewer policy.
	if p.streamCache != nil {
		if desc := lookupArtifactDescriptor(ctx, key); desc.StreamInternal != "" {
			cacheKey := streamContextCacheKey("live+" + mist.ExtractInternalName(desc.StreamInternal))
			if v, ok := p.streamCache.Peek(cacheKey); ok {
				if parentInfo, ok := v.(streamContext); ok && parentInfo.TenantID != "" {
					info := streamContext{
						TenantID:          parentInfo.TenantID,
						UserID:            parentInfo.UserID,
						StreamID:          parentInfo.StreamID,
						ArtifactHash:      key,
						Source:            "artifact_parent_cache",
						UpdatedAt:         time.Now(),
						OfficialClusterID: parentInfo.OfficialClusterID,
						OriginClusterID:   parentInfo.OriginClusterID,
						RequiresAuth:      parentInfo.RequiresAuth,
						RequiresAuthKnown: parentInfo.RequiresAuthKnown,
					}
					p.streamCacheMetaMu.Lock()
					p.streamCacheLastAt = info.UpdatedAt
					p.streamCacheLastErr = ""
					p.streamCacheMetaMu.Unlock()
					return info, true, nil
				}
			}
		}
	}

	// Fallback: call Commodore's unified resolver (single call checks all registries)
	if p.commodoreClient == nil {
		err := fmt.Errorf("commodore client not configured")
		atomic.AddUint64(&p.streamCacheResErr, 1)
		p.streamCacheMetaMu.Lock()
		p.streamCacheLastAt = time.Now()
		p.streamCacheLastErr = err.Error()
		p.streamCacheMetaMu.Unlock()
		return streamContext{}, false, err
	}

	resp, err := p.commodoreClient.ResolveIdentifier(ctx, key)
	if status.Code(err) == codes.NotFound {
		return streamContext{}, false, errStreamIdentifierNotFound
	}
	if err != nil {
		atomic.AddUint64(&p.streamCacheResErr, 1)
		p.streamCacheMetaMu.Lock()
		p.streamCacheLastAt = time.Now()
		p.streamCacheLastErr = err.Error()
		p.streamCacheMetaMu.Unlock()
		p.logger.WithFields(logging.Fields{
			"identifier": key,
			"error":      err,
		}).Warn("Failed to resolve identifier from Commodore")
		return streamContext{}, false, err
	}

	if !resp.GetFound() {
		atomic.AddUint64(&p.streamCacheResErr, 1)
		p.streamCacheMetaMu.Lock()
		p.streamCacheLastAt = time.Now()
		p.streamCacheLastErr = "not found"
		p.streamCacheMetaMu.Unlock()
		p.logger.WithFields(logging.Fields{
			"identifier": key,
		}).Warn("Identifier not found in any Commodore registry")
		return streamContext{}, false, errStreamIdentifierNotFound
	}

	// Cache the result
	now := time.Now()
	info := streamContext{
		TenantID:          resp.GetTenantId(),
		UserID:            resp.GetUserId(),
		StreamID:          resp.GetStreamId(),
		ArtifactHash:      resp.GetArtifactHash(),
		Source:            "resolve_" + resp.GetIdentifierType(),
		UpdatedAt:         now,
		OriginClusterID:   resp.GetOriginClusterId(),
		ClusterPeers:      resp.GetClusterPeers(),
		RequiresAuth:      resp.GetRequiresAuth(),
		RequiresAuthKnown: true,
	}

	// Mirror identity into the unified stream registry so other Foghorn
	// subsystems (routing, federation, diagnostics) see the same data
	// without a second Commodore round-trip. ResolveIdentifierResponse
	// carries no ingest_mode or playback_id; those fill in on the next
	// resolver hit (ResolveStreamContext) that does carry them.
	if control.StreamRegistryInstance != nil && resp.GetInternalName() != "" {
		control.StreamRegistryInstance.UpsertLocalSource(control.StreamEntry{
			StreamID:        resp.GetStreamId(),
			TenantID:        resp.GetTenantId(),
			InternalName:    resp.GetInternalName(),
			OriginClusterID: resp.GetOriginClusterId(),
		})
	}

	if resp.GetIdentifierType() == "playback_id" {
		atomic.AddUint64(&p.streamCacheResPb, 1)
	} else {
		atomic.AddUint64(&p.streamCacheResInt, 1)
	}

	p.streamCacheMetaMu.Lock()
	p.streamCacheLastAt = now
	p.streamCacheLastErr = ""
	p.streamCacheMetaMu.Unlock()

	// If this was a playback_id, also cache by the canonical internal_name
	if allowCache && resp.GetIdentifierType() == "playback_id" && resp.GetInternalName() != "" && p.streamCache != nil && resp.GetTenantId() != "" {
		cacheKey := streamContextCacheKey("live+" + resp.GetInternalName())
		if resp.GetArtifactHash() != "" {
			cacheKey = streamContextCacheKey("vod+" + resp.GetInternalName())
		}
		p.streamCache.Set(cacheKey, info, 10*time.Minute)
	}

	p.logger.WithFields(logging.Fields{
		"identifier":      key,
		"identifier_type": resp.GetIdentifierType(),
		"tenant_id":       info.TenantID,
	}).Debug("Resolved identifier from Commodore")

	return info, true, nil
}

// getStreamContext gets tenant and user IDs from cache, with fallback to Commodore
var errStreamIdentifierNotFound = errors.New("stream identifier not found")

func streamContextCacheKey(name string) string {
	parsed := streamident.Parse(name)
	if parsed.IsArtifact() {
		return parsed.Kind.String() + ":" + parsed.Concrete
	}
	return "source:" + parsed.Concrete
}

func (p *Processor) streamCacheOwnerHeld(key string, value interface{}) bool {
	if p.streamCacheHeld(key) {
		return true
	}
	info, ok := value.(streamContext)
	if !ok || info.TenantID == "" {
		return false
	}
	if p.streamCacheHeld(info.TenantID + "\x1f" + key) {
		return true
	}
	p.streamCacheHoldsMu.Lock()
	defer p.streamCacheHoldsMu.Unlock()
	until := p.streamCacheTenantHolds[info.TenantID]
	if time.Now().Before(until) {
		return true
	}
	delete(p.streamCacheTenantHolds, info.TenantID)
	return false
}

func (p *Processor) getStreamContext(ctx context.Context, streamName string) (streamContext, error) {
	if streamName == "" {
		return streamContext{}, errStreamIdentifierNotFound
	}
	internalName := mist.ExtractInternalName(streamName)
	if p.streamCache == nil {
		info, _, err := p.resolveStreamContext(ctx, internalName, false)
		return info, err
	}
	cacheKey := streamContextCacheKey(streamName)
	val, ok, err := p.streamCache.Get(ctx, cacheKey, func(ctx context.Context, _ string) (interface{}, bool, error) {
		return p.resolveStreamContext(ctx, internalName, true)
	})
	if !ok {
		return streamContext{}, err
	}
	if info, ok := val.(streamContext); ok {
		return info, nil
	}
	return streamContext{}, errors.New("invalid stream context cache value")
}

// applyStreamContext enriches trigger with tenant/user/stream IDs if available.
//
// Dispatch is typed via streamident.Parse so artifact callbacks
// (vod+/dvr+/processing+) and source callbacks (live+/pull+/bare) take
// different lookup paths even when they happen to share an enrichment
// cache. Source lookups consult the unified registry first for a warm-
// cache fast path. Ready signed authority supplies the full context before any
// connected lookup; otherwise both kinds fall through to getStreamContext,
// which seeds both streamCache and the registry from Commodore.
func (p *Processor) applyStreamContext(trigger *ipcpb.MistTrigger, streamName string) streamContext {
	return p.applyStreamContextWithContext(context.Background(), trigger, streamName)
}

// applyArtifactHashContext enriches a node report that names an artifact only by its hash. The identity facade
// reads the cell's foghorn.artifacts row before Commodore; a delete tombstones that row with its tenant, so
// reports a node sends while removing copies of a deleted artifact still resolve the owner Commodore has
// already forgotten. kindHint pins the facade's Commodore probe. Without a wired facade the Commodore
// resolver is the only source.
func (p *Processor) applyArtifactHashContext(trigger *ipcpb.MistTrigger, artifactHash, kindHint string) streamContext {
	resolver := identity.Default()
	if resolver == nil {
		return p.applyStreamContext(trigger, artifactHash)
	}
	id, err := resolver.ResolveArtifact(context.Background(), artifactHash, kindHint)
	if err != nil {
		p.logger.WithFields(logging.Fields{
			"artifact_hash": artifactHash,
			"trigger_type":  trigger.GetTriggerType(),
			"node_id":       trigger.GetNodeId(),
			"error":         err,
		}).Warn("Artifact owner unresolved for node report")
		return streamContext{}
	}
	info := streamContext{
		TenantID:        id.TenantID,
		StreamID:        id.StreamID,
		ArtifactHash:    artifactHash,
		OriginClusterID: id.OriginClusterID,
		Source:          "identity_" + id.Source,
		UpdatedAt:       time.Now(),
	}
	// A foghorn.artifacts row without an origin cluster was created by this cell.
	if info.OriginClusterID == "" && id.Source == "registry" {
		info.OriginClusterID = p.clusterID
	}
	return p.applyResolvedStreamContext(trigger, artifactHash, info)
}

func (p *Processor) applyStreamContextWithContext(ctx context.Context, trigger *ipcpb.MistTrigger, streamName string) streamContext {
	info, err := p.applyStreamContextWithContextError(ctx, trigger, streamName)
	if err != nil {
		p.logger.WithError(err).WithField("stream_name", streamName).Debug("Stream context unavailable")
	}
	return info
}

func (p *Processor) applyStreamContextWithContextError(ctx context.Context, trigger *ipcpb.MistTrigger, streamName string) (streamContext, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	internalName := mist.ExtractInternalName(streamName)
	local, _, localErr := p.resolveReadyLocalPlayback(ctx, internalName, false)
	if localErr == nil && local.target != nil {
		return p.applyResolvedStreamContext(trigger, streamName, local.info), nil
	}

	var info streamContext
	parsed := streamident.Parse(streamName)
	if parsed.IsSource() || parsed.Kind == streamident.KindBare {
		if resolver := identity.Default(); resolver != nil && parsed.Concrete != "" {
			if id, err := resolver.ResolveStream(ctx, parsed.Concrete); err == nil {
				info.TenantID = id.TenantID
				info.StreamID = id.StreamID
				info.OriginClusterID = id.OriginClusterID
				info.Source = "identity_" + id.Source
			}
		}
	}
	// Fall through to streamCache for billing/policy/quota fields the
	// registry doesn't carry, and for artifact-kind lookups Commodore
	// resolves via ResolveIdentifier. If the registry already populated
	// the identity fields above, getStreamContext refreshes the rest of
	// the streamContext on cache miss; on cache hit the cached entry
	// supersedes the partial info above.
	full, lookupErr := p.getStreamContext(ctx, streamName)
	if full.TenantID != "" || full.StreamID != "" {
		info = full
	}

	info = p.applyResolvedStreamContext(trigger, streamName, info)
	if IsLocalAuthorityDenied(localErr) {
		stampDeniedContentIdentity(trigger, streamName, local.object.Authority)
	}
	if info.TenantID == "" {
		return info, lookupErr
	}
	return info, nil
}

func (p *Processor) applyResolvedStreamContext(trigger *ipcpb.MistTrigger, streamName string, info streamContext) streamContext {
	if trigger == nil {
		return info
	}
	// Server-resolved resource ownership is authoritative. When the resource resolves to a tenant, that tenant
	// is stamped onto the trigger: an empty envelope is filled, and a non-empty envelope/payload assertion that
	// DISAGREES with the resolved owner is overwritten (server wins) and logged — a node must not be able to
	// attribute a resource's events to a tenant that does not own it. Callers on the payload-trust families
	// additionally treat such a conflict as a fail-closed drop (see assertedTenantConflicts).
	if info.TenantID != "" {
		if trigger.TenantId == nil || *trigger.TenantId == "" {
			trigger.TenantId = &info.TenantID
		} else if *trigger.TenantId != info.TenantID {
			p.logger.WithFields(logging.Fields{
				"trigger_type":    trigger.GetTriggerType(),
				"asserted_tenant": *trigger.TenantId,
				"resolved_tenant": info.TenantID,
				"stream_name":     streamName,
				"node_id":         trigger.GetNodeId(),
			}).Warn("Trigger tenant assertion conflicts with server-resolved resource owner; using resolved owner")
			resolved := info.TenantID
			trigger.TenantId = &resolved
		}
	}
	// The resolved owner's user and stream win over anything the node put on the
	// envelope, so a node cannot relabel which stream a tenant's usage belongs to.
	if info.UserID != "" {
		resolved := info.UserID
		trigger.UserId = &resolved
	}
	if info.StreamID != "" {
		resolved := info.StreamID
		trigger.StreamId = &resolved
	}
	// Non-live content is identified by its artifact, as resolved here; a node
	// cannot assert one. processing+ reads are internal transcode inputs, not
	// playback of the artifact.
	if info.TenantID != "" {
		trigger.ArtifactHash = nil
		if info.ArtifactHash != "" && streamident.Parse(streamName).Kind != streamident.KindArtifactProcessing {
			artifactHash := info.ArtifactHash
			trigger.ArtifactHash = &artifactHash
		}
	}
	if info.OriginClusterID != "" {
		resolved := info.OriginClusterID
		trigger.OriginClusterId = &resolved
	}
	if (trigger.ClusterId == nil || *trigger.ClusterId == "") && p.clusterID != "" {
		clusterID := p.clusterID
		trigger.ClusterId = &clusterID
	}
	return info
}

// stampDeniedContentIdentity names the content of a report Mist sends while it
// winds down a stream or artifact whose local authority is now denied (deleted,
// or its tenant suspended): viewers closing, buffers draining. The denied
// authority still identifies that content and its owner, overriding the node's
// tenant assertion. Only the trigger is stamped, so the returned context,
// which admission reads, stays unresolved.
func stampDeniedContentIdentity(trigger *ipcpb.MistTrigger, streamName string, authority *mediaauthoritypb.MediaObjectAuthority) {
	if trigger == nil || authority == nil || trigger.GetStreamId() != "" || trigger.GetArtifactHash() != "" {
		return
	}
	tenantID := authority.GetTenantId()
	if tenantID == "" {
		return
	}
	streamID, artifactHash := authority.GetLiveStream().GetStreamId(), ""
	if artifact := authority.GetArtifact(); artifact != nil {
		streamID = artifact.GetParentStreamId()
		if streamident.Parse(streamName).Kind != streamident.KindArtifactProcessing {
			artifactHash = artifact.GetArtifactHash()
		}
	}
	if streamID == "" && artifactHash == "" {
		return
	}
	trigger.TenantId = &tenantID
	if streamID != "" {
		trigger.StreamId = &streamID
	}
	if artifactHash != "" {
		trigger.ArtifactHash = &artifactHash
	}
}

// redactStreamKeyInURL replaces the publishing credential inside an ingest URL
// with its log tag, keeping the rest of the URL — scheme, host, port, path
// shape — intact so analytics can still see how and where a publisher
// connected. Returns the URL unchanged when the key does not appear in it.
// Mist lowercases the stream name it reports while the URL keeps the key as
// the publisher sent it, so the key is matched without regard to case.
func redactStreamKeyInURL(pushURL, streamKey string) string {
	streamKey = strings.TrimSpace(streamKey)
	if streamKey == "" {
		return pushURL
	}
	key := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(streamKey))
	return key.ReplaceAllLiteralString(pushURL, logging.RedactSecret(streamKey))
}

// ingestEventProtocol preserves unmapped connector names for analytics without
// inventing a supported public ingest protocol for them.
func ingestEventProtocol(connector string) string {
	protocol, err := mist.IngestProtocol(connector)
	if err == nil {
		return protocol
	}
	return strings.ToLower(strings.TrimSpace(connector))
}

// NodeConfig represents node configuration including geographic data
type NodeConfig struct {
	Latitude  float64
	Longitude float64
	Location  string
}

// getNodeConfig returns node configuration including geographic data
func (p *Processor) getNodeConfig(nodeID string) *NodeConfig {
	// Get node state directly from unified state manager
	nodeState := state.DefaultManager().GetNodeState(nodeID)
	if nodeState == nil {
		return nil
	}

	config := &NodeConfig{
		Location: nodeState.Location,
	}

	// Handle pointer types for latitude/longitude
	if nodeState.Latitude != nil {
		config.Latitude = *nodeState.Latitude
	}
	if nodeState.Longitude != nil {
		config.Longitude = *nodeState.Longitude
	}

	return config
}

// pushTargetInfo stores metadata for a tracked multistream push target.
type pushTargetInfo struct {
	TargetID          string
	TargetURI         string
	TenantID          string
	StreamID          string
	SourceGeneration  string
	TargetRevision    int64
	ActivationAttempt string
	Platform          string
	NodeID            string
	MaxViewers        int32
	MistPushID        int64
	Current           bool
	RetiredAt         time.Time
}

// activePushTargetsMu protects activePushTargetMap.
var (
	activePushTargetsMu  sync.Mutex
	activePushTargetMap  = map[string]map[string]pushTargetInfo{} // streamName -> targetID -> info
	retiredPushTargetMap = map[string]pushTargetInfo{}            // fenced identity -> info
)

const pushTargetIdentityTTL = 15 * time.Minute

func pushTargetIdentityKey(streamName string, info pushTargetInfo) string {
	return strings.Join([]string{streamName, info.SourceGeneration, strconv.FormatInt(info.TargetRevision, 10), info.TargetID, info.ActivationAttempt}, "\x00")
}

func retainRetiredPushTarget(streamName string, info pushTargetInfo, now time.Time) {
	info.Current = false
	if info.RetiredAt.IsZero() {
		info.RetiredAt = now
	}
	retiredPushTargetMap[pushTargetIdentityKey(streamName, info)] = info
}

func pruneRetiredPushTargets(now time.Time) {
	for key, info := range retiredPushTargetMap {
		if !info.RetiredAt.IsZero() && now.Sub(info.RetiredAt) >= pushTargetIdentityTTL {
			delete(retiredPushTargetMap, key)
		}
	}
}

// trackPushTargets stores push target metadata so PUSH_OUT_START/PUSH_END
// can map target URIs back to push target IDs for status updates.
func trackPushTargets(streamName, tenantID string, targets []*commodorepb.PushTargetInternal) {
	trackPushTargetsForGeneration(streamName, tenantID, "", "", 0, "", 0, targets)
}

func trackPushTargetsForGeneration(streamName, tenantID, streamID, sourceGeneration string, targetRevision int64, nodeID string, maxViewers int32, targets []*commodorepb.PushTargetInternal, attempt ...string) {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	activationAttempt := ""
	if len(attempt) > 0 {
		activationAttempt = strings.TrimSpace(attempt[0])
	}
	m := activePushTargetMap[streamName]
	now := time.Now()
	pruneRetiredPushTargets(now)
	replaceSet := false
	for _, info := range m {
		if info.SourceGeneration != sourceGeneration || info.TargetRevision != targetRevision || info.ActivationAttempt != activationAttempt {
			replaceSet = true
			break
		}
	}
	if replaceSet {
		for _, info := range m {
			retainRetiredPushTarget(streamName, info, now)
		}
		m = nil
	}
	if m == nil {
		m = make(map[string]pushTargetInfo, len(targets))
	}
	desiredIDs := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		desiredIDs[target.GetId()] = struct{}{}
	}
	for targetID, info := range m {
		if _, stillDesired := desiredIDs[targetID]; stillDesired {
			continue
		}
		retainRetiredPushTarget(streamName, info, now)
		delete(m, targetID)
	}
	for _, t := range targets {
		m[t.GetId()] = pushTargetInfo{
			TargetID: t.GetId(), TargetURI: t.GetTargetUri(), TenantID: tenantID, StreamID: streamID,
			SourceGeneration: sourceGeneration, TargetRevision: targetRevision, ActivationAttempt: activationAttempt, Platform: t.GetPlatform(),
			NodeID: nodeID, MaxViewers: maxViewers, Current: true,
		}
	}
	activePushTargetMap[streamName] = m
}

// untrackPushTargets removes push target tracking for a stream.
func untrackPushTargets(streamName string) {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	now := time.Now()
	for _, info := range activePushTargetMap[streamName] {
		retainRetiredPushTarget(streamName, info, now)
	}
	delete(activePushTargetMap, streamName)
}

func retirePushTargetID(streamName, targetID, sourceGeneration string, targetRevision int64, attempt ...string) {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	now := time.Now()
	for trackedTargetID, info := range activePushTargetMap[streamName] {
		if info.TargetID != targetID || info.SourceGeneration != sourceGeneration || info.TargetRevision != targetRevision {
			continue
		}
		if len(attempt) > 0 && strings.TrimSpace(attempt[0]) != "" && info.ActivationAttempt != strings.TrimSpace(attempt[0]) {
			continue
		}
		retainRetiredPushTarget(streamName, info, now)
		delete(activePushTargetMap[streamName], trackedTargetID)
	}
	if len(activePushTargetMap[streamName]) == 0 {
		delete(activePushTargetMap, streamName)
	}
}

// lookupPushTarget finds the push target info for a stream+URI pair.
func lookupPushTarget(streamName, targetURI string) (pushTargetInfo, bool) {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	if m, ok := activePushTargetMap[streamName]; ok {
		for _, info := range m {
			if info.TargetURI == targetURI {
				return info, true
			}
		}
	}
	return pushTargetInfo{}, false
}

func lookupPushTargetID(streamName, targetID, sourceGeneration string, targetRevision int64, attempt ...string) (pushTargetInfo, bool) {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	pruneRetiredPushTargets(time.Now())
	activationAttempt := ""
	if len(attempt) > 0 {
		activationAttempt = strings.TrimSpace(attempt[0])
	}
	for _, info := range activePushTargetMap[streamName] {
		if info.TargetID == targetID &&
			(sourceGeneration == "" || info.SourceGeneration == sourceGeneration) &&
			(targetRevision == 0 || info.TargetRevision == targetRevision) &&
			(activationAttempt == "" || info.ActivationAttempt == activationAttempt) {
			return info, true
		}
	}
	if sourceGeneration != "" && targetRevision != 0 {
		key := pushTargetIdentityKey(streamName, pushTargetInfo{
			TargetID: targetID, SourceGeneration: sourceGeneration, TargetRevision: targetRevision, ActivationAttempt: activationAttempt,
		})
		info, found := retiredPushTargetMap[key]
		if found || activationAttempt != "" {
			return info, found
		}
	}
	streamPrefix := streamName + "\x00"
	for key, info := range retiredPushTargetMap {
		if !strings.HasPrefix(key, streamPrefix) {
			continue
		}
		if info.TargetID == targetID &&
			(sourceGeneration == "" || info.SourceGeneration == sourceGeneration) &&
			(targetRevision == 0 || info.TargetRevision == targetRevision) &&
			(activationAttempt == "" || info.ActivationAttempt == activationAttempt) {
			return info, true
		}
	}
	return pushTargetInfo{}, false
}

func hasNewerCurrentPushTargetRevision(streamName, targetID, sourceGeneration string, targetRevision int64, attempt ...string) bool {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	activationAttempt := ""
	if len(attempt) > 0 {
		activationAttempt = strings.TrimSpace(attempt[0])
	}
	for _, info := range activePushTargetMap[streamName] {
		if info.Current && info.TargetID == targetID &&
			(info.SourceGeneration != sourceGeneration || info.TargetRevision > targetRevision ||
				(activationAttempt != "" && info.ActivationAttempt != activationAttempt)) {
			return true
		}
	}
	return false
}

func bindCurrentPushTargetMistID(streamName string, expected pushTargetInfo, mistPushID int64) bool {
	if mistPushID <= 0 {
		return false
	}
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	for targetID, info := range activePushTargetMap[streamName] {
		if info.TargetID != expected.TargetID || info.SourceGeneration != expected.SourceGeneration || info.TargetRevision != expected.TargetRevision ||
			info.ActivationAttempt != expected.ActivationAttempt || !info.Current {
			continue
		}
		if info.MistPushID > 0 && info.MistPushID != mistPushID {
			return false
		}
		info.MistPushID = mistPushID
		activePushTargetMap[streamName][targetID] = info
		return true
	}
	return false
}

func restreamCapacityID(sourceGeneration string, _ int64, targetID string) string {
	// One target consumes one viewer-like slot for the life of an ingest
	// generation. Revisions replace desired configuration in place; the
	// explicit revision fences on terminal handlers prevent an old result from
	// releasing the successor while avoiding a transient double reservation.
	return "restream:" + strings.TrimSpace(sourceGeneration) + ":" + strings.TrimSpace(targetID)
}

func (p *Processor) reserveRestreamCapacity(ctx context.Context, effect control.AdmissionEffect, activation *ipcpb.ActivatePushTargets, maxViewers int32) (bool, error) {
	if maxViewers <= 0 || activation == nil {
		return false, nil
	}
	targets := append([]*ipcpb.PushTargetSpec(nil), activation.GetTargets()...)
	sort.Slice(targets, func(i, j int) bool { return targets[i].GetTargetId() < targets[j].GetTargetId() })
	newReservations := make([]string, 0, len(targets))
	admitted := make([]*ipcpb.PushTargetSpec, 0, len(targets))
	for _, target := range targets {
		capacityID := restreamCapacityID(effect.SourceGeneration, activation.GetTargetRevision(), target.GetTargetId())
		allowed, added, current, err := state.DefaultTenantCapacity().TryRegisterViewer(
			effect.TenantID, effect.NodeID, capacityID, capacityID, maxViewers,
		)
		if err != nil {
			for _, reservationID := range newReservations {
				if _, _, _, releaseErr := state.DefaultTenantCapacity().ReleaseViewerSession(effect.TenantID, effect.NodeID, reservationID); releaseErr != nil {
					p.logger.WithError(releaseErr).Warn("Failed to release restream capacity after reservation error")
				}
			}
			return false, fmt.Errorf("reserve restream delivery capacity: %w", err)
		}
		if !allowed {
			message := "delivery capacity exhausted"
			if statusErr := p.updatePushTargetStatusByID(target.GetTargetId(), effect.TenantID, activation.GetStreamName(), "failed", pushstatusoutbox.ReasonCapacityExhausted, &message, time.Now().UnixMilli()); statusErr != nil {
				p.logger.WithError(statusErr).Warn("Failed to persist restream capacity denial")
			}
			p.logger.WithFields(logging.Fields{
				"tenant_id": effect.TenantID, "stream_name": activation.GetStreamName(),
				"current": current, "max_viewers": maxViewers,
			}).Warn("Skipping restream target: tenant delivery capacity exhausted")
			continue
		}
		admitted = append(admitted, target)
		if added {
			newReservations = append(newReservations, capacityID)
		}
	}
	activation.Targets = admitted
	return len(admitted) != len(targets), nil
}

func (p *Processor) releaseRestreamCapacity(info pushTargetInfo) error {
	if info.MaxViewers <= 0 || info.TenantID == "" || info.TargetID == "" || info.SourceGeneration == "" {
		return nil
	}
	capacityID := restreamCapacityID(info.SourceGeneration, info.TargetRevision, info.TargetID)
	_, _, _, err := state.DefaultTenantCapacity().ReleaseViewerSession(info.TenantID, info.NodeID, capacityID)
	return err
}

// HandlePushTargetActivationResult binds the node-local Mist process identity
// to Foghorn's current desired-set fence. A later replay of an older final for
// the same generation/revision/target can then be rejected after a runtime
// restart has created a replacement process.
func (p *Processor) HandlePushTargetActivationResult(nodeID string, result *ipcpb.ActivatePushTargetsResult) error {
	if result == nil {
		return errors.New("activation result is nil")
	}
	for _, outcome := range result.GetTargets() {
		tracked, found := lookupPushTargetID(
			result.GetStreamName(), outcome.GetTargetId(), result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt(),
		)
		if !found || !tracked.Current {
			return fmt.Errorf("active restream target %q is outside the current activation attempt", outcome.GetTargetId())
		}
		if tracked.NodeID != "" && tracked.NodeID != nodeID {
			return fmt.Errorf("active restream target %q belongs to node %q", outcome.GetTargetId(), tracked.NodeID)
		}
		// Validate every outcome, including inactive terminal failures. Otherwise a
		// delayed failure from an older attempt could settle the replacement's
		// same-generation/revision obligation and release its shared capacity slot.
		if !outcome.GetActive() || outcome.GetMistPushId() <= 0 {
			continue
		}
		bindCtx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
		err := control.BindAdmissionPushTargetMistID(
			bindCtx, nodeID, result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt(), outcome.GetTargetId(), outcome.GetMistPushId(),
		)
		cancel()
		if err != nil {
			return err
		}
	}
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	for _, outcome := range result.GetTargets() {
		if !outcome.GetActive() || outcome.GetMistPushId() <= 0 {
			continue
		}
		info, ok := activePushTargetMap[result.GetStreamName()][outcome.GetTargetId()]
		if !ok || info.SourceGeneration != result.GetSourceGeneration() || info.TargetRevision != result.GetTargetRevision() ||
			(result.GetActivationAttempt() != "" && info.ActivationAttempt != "" && info.ActivationAttempt != result.GetActivationAttempt()) {
			return fmt.Errorf("active restream target %q is outside the current desired-set fence", outcome.GetTargetId())
		}
		if info.NodeID != "" && info.NodeID != nodeID {
			return fmt.Errorf("active restream target %q belongs to node %q", outcome.GetTargetId(), info.NodeID)
		}
		info.MistPushID = outcome.GetMistPushId()
		activePushTargetMap[result.GetStreamName()][outcome.GetTargetId()] = info
	}
	return nil
}

// HandleTerminalPushTargetActivation persists the failed runtime state and
// releases viewer-like capacity before Foghorn settles a revision that cannot
// succeed without a configuration change.
func (p *Processor) HandleTerminalPushTargetActivation(nodeID string, result *ipcpb.ActivatePushTargetsResult) error {
	if result == nil {
		return errors.New("terminal activation result is nil")
	}
	durableByTarget := make(map[string]control.AdmissionPushTargetIdentity)
	durableLoaded := false
	loadDurable := func() error {
		if durableLoaded {
			return nil
		}
		durableLoaded = true
		lookupCtx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
		defer cancel()
		durable, durableErr := control.ResolveAdmissionPushTargetsForTeardown(
			lookupCtx, nodeID, result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt(),
		)
		if durableErr != nil && !errors.Is(durableErr, sql.ErrNoRows) {
			return fmt.Errorf("restore terminal push-target identities: %w", durableErr)
		}
		for _, identity := range durable {
			durableByTarget[identity.TargetID] = identity
		}
		return nil
	}
	type terminalTarget struct {
		outcome *ipcpb.PushTargetConvergence
		tracked pushTargetInfo
		message string
		reason  string
	}
	// Terminal settlement is revision-wide. A short sidecar result must never
	// retire only the reported subset and mark the entire durable obligation
	// complete; require exactly one outcome for every dispatched target.
	covered := make(map[string]struct{}, len(result.GetTargets()))
	for _, outcome := range result.GetTargets() {
		id := strings.TrimSpace(outcome.GetTargetId())
		if id == "" {
			return errors.New("terminal activation result contains an empty target identity")
		}
		if _, duplicate := covered[id]; duplicate {
			return fmt.Errorf("terminal activation result repeats target %q", id)
		}
		covered[id] = struct{}{}
	}
	expected := make(map[string]struct{})
	for _, info := range trackedPushTargetsForDeactivation(result.GetStreamName(), result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt()) {
		expected[info.TargetID] = struct{}{}
	}
	if len(expected) == 0 {
		if err := loadDurable(); err != nil {
			return err
		}
		for targetID := range durableByTarget {
			expected[targetID] = struct{}{}
		}
	}
	for targetID := range expected {
		if _, ok := covered[targetID]; !ok {
			return fmt.Errorf("terminal activation result omits dispatched target %q", targetID)
		}
	}
	if len(covered) != len(expected) {
		return errors.New("terminal activation result contains an unknown target")
	}
	targets := make([]terminalTarget, 0, len(result.GetTargets()))
	for _, outcome := range result.GetTargets() {
		var message string
		switch outcome.GetReason() {
		case ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED:
			message = restream.ErrPushTargetDestination.Error()
		case ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR:
			message = "restream target configuration is invalid"
		default:
			continue
		}
		tracked, found := lookupPushTargetID(result.GetStreamName(), outcome.GetTargetId(), result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt())
		if !found {
			if err := loadDurable(); err != nil {
				return err
			}
			if identity, durableFound := durableByTarget[outcome.GetTargetId()]; durableFound {
				if result.GetActivationAttempt() != "" && identity.ActivationAttempt != "" && identity.ActivationAttempt != result.GetActivationAttempt() {
					return fmt.Errorf("terminal restream target %q is outside the current activation attempt", outcome.GetTargetId())
				}
				tracked = pushTargetInfo{
					TargetID: identity.TargetID, TenantID: identity.TenantID, StreamID: identity.StreamID,
					SourceGeneration: identity.SourceGeneration, TargetRevision: identity.TargetRevision,
					ActivationAttempt: identity.ActivationAttempt,
					Platform:          identity.Platform, NodeID: identity.NodeID, MaxViewers: identity.MaxViewers,
					Current: true,
				}
				found = true
			}
		}
		if !found || (tracked.NodeID != "" && tracked.NodeID != nodeID) {
			return fmt.Errorf("terminal restream target %q is not tracked on node %q", outcome.GetTargetId(), nodeID)
		}
		if !tracked.Current && hasNewerCurrentPushTargetRevision(result.GetStreamName(), outcome.GetTargetId(), result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt()) {
			continue
		}
		targets = append(targets, terminalTarget{outcome: outcome, tracked: tracked, message: message, reason: restreamReasonCode(outcome.GetReason())})
	}
	if len(targets) == 0 {
		return nil
	}
	for _, target := range targets {
		if err := p.updatePushTargetStatusByID(target.outcome.GetTargetId(), target.tracked.TenantID, result.GetStreamName(), "failed", target.reason, &target.message, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	for _, target := range targets {
		if err := p.releaseRestreamCapacity(target.tracked); err != nil {
			return fmt.Errorf("release terminal restream capacity: %w", err)
		}
	}
	for _, target := range targets {
		retirePushTargetID(result.GetStreamName(), target.outcome.GetTargetId(), result.GetSourceGeneration(), result.GetTargetRevision(), result.GetActivationAttempt())
	}
	return nil
}

func trackedPushTargetsForDeactivation(streamName, sourceGeneration string, targetRevision int64, attempt ...string) []pushTargetInfo {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	pruneRetiredPushTargets(time.Now())
	byIdentity := make(map[string]pushTargetInfo)
	activationAttempt := ""
	if len(attempt) > 0 {
		activationAttempt = strings.TrimSpace(attempt[0])
	}
	add := func(info pushTargetInfo) {
		if info.SourceGeneration != sourceGeneration || (targetRevision != 0 && info.TargetRevision != targetRevision) {
			return
		}
		if activationAttempt != "" && info.ActivationAttempt != activationAttempt {
			return
		}
		byIdentity[pushTargetIdentityKey(streamName, info)] = info
	}
	for _, info := range activePushTargetMap[streamName] {
		add(info)
	}
	streamPrefix := streamName + "\x00"
	for key, info := range retiredPushTargetMap {
		if !strings.HasPrefix(key, streamPrefix) {
			continue
		}
		add(info)
	}
	out := make([]pushTargetInfo, 0, len(byIdentity))
	for _, info := range byIdentity {
		out = append(out, info)
	}
	return out
}

// HandlePushTargetDeactivation turns Helmsman's durable exact-generation
// inventory acknowledgement into the terminal status/tracking/capacity
// transition. RESTREAM_STATUS is useful for live UI feedback but is not needed
// for correctness and may be lost during a sidecar restart.
func (p *Processor) HandlePushTargetDeactivation(nodeID string, result *ipcpb.DeactivatePushTargetsResult) error {
	if result == nil || strings.TrimSpace(result.GetStreamName()) == "" || strings.TrimSpace(result.GetSourceGeneration()) == "" {
		return errors.New("push-target deactivation result is missing identity")
	}
	infos := trackedPushTargetsForDeactivation(result.GetStreamName(), result.GetSourceGeneration(), result.GetTargetRevision())
	lookupCtx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
	durable, durableErr := control.ResolveAdmissionPushTargetsForTeardown(
		lookupCtx, nodeID, result.GetSourceGeneration(), result.GetTargetRevision(),
	)
	cancel()
	if durableErr != nil && !errors.Is(durableErr, sql.ErrNoRows) && len(infos) == 0 {
		return fmt.Errorf("restore deactivated push-target identities: %w", durableErr)
	}
	seen := make(map[string]struct{}, len(infos)+len(durable))
	for _, info := range infos {
		seen[pushTargetIdentityKey(result.GetStreamName(), info)] = struct{}{}
	}
	for _, identity := range durable {
		info := pushTargetInfo{
			TargetID: identity.TargetID, TenantID: identity.TenantID, StreamID: identity.StreamID,
			SourceGeneration: identity.SourceGeneration, TargetRevision: identity.TargetRevision,
			Platform: identity.Platform, NodeID: identity.NodeID, MaxViewers: identity.MaxViewers,
		}
		key := pushTargetIdentityKey(result.GetStreamName(), info)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		infos = append(infos, info)
	}
	nowMS := time.Now().UnixMilli()
	for _, info := range infos {
		if info.NodeID != "" && info.NodeID != nodeID {
			return fmt.Errorf("deactivated restream target %q belongs to node %q, not %q", info.TargetID, info.NodeID, nodeID)
		}
		superseded := hasNewerCurrentPushTargetRevision(result.GetStreamName(), info.TargetID, info.SourceGeneration, info.TargetRevision)
		if !superseded {
			if err := p.releaseRestreamCapacity(info); err != nil {
				return fmt.Errorf("release deactivated restream capacity: %w", err)
			}
		}
		retirePushTargetID(result.GetStreamName(), info.TargetID, info.SourceGeneration, info.TargetRevision)
		if superseded {
			continue
		}
		if err := p.updatePushTargetStatusByID(info.TargetID, info.TenantID, result.GetStreamName(), "idle", pushstatusoutbox.ReasonStopped, nil, nowMS); err != nil {
			return err
		}
	}
	return nil
}

// RunRestreamCapacityRenewal keeps viewer-like delivery reservations alive
// while their desired targets remain current. Reconnect-driven admission
// replay rebuilds this inventory after a process restart.
func (p *Processor) RunRestreamCapacityRenewal(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.renewRestreamCapacityOnce(ctx)
		}
	}
}

type restreamCapacityRenewal struct {
	streamName string
	info       pushTargetInfo
}

func (p *Processor) renewRestreamCapacityOnce(ctx context.Context) {
	if rearmed, err := control.RearmCapacityPendingPushTargetEffects(ctx); err != nil {
		p.logger.WithError(err).Warn("Failed to re-arm capacity-pending restream targets")
	} else if rearmed > 0 {
		p.logger.WithField("target_sets", rearmed).Info("Re-armed restream targets after delivery capacity became retryable")
	}
	if rearmed, err := control.RearmCooledDownRuntimePushTargetEffects(ctx); err != nil {
		p.logger.WithError(err).Warn("Failed to re-arm cooled-down restream targets")
	} else if rearmed > 0 {
		p.logger.WithField("target_sets", rearmed).Info("Re-armed restream targets after retry-budget cooldown")
	}
	activePushTargetsMu.Lock()
	pruneRetiredPushTargets(time.Now())
	renewals := make([]restreamCapacityRenewal, 0)
	for streamName, targets := range activePushTargetMap {
		for _, info := range targets {
			if info.Current {
				renewals = append(renewals, restreamCapacityRenewal{streamName: streamName, info: info})
			}
		}
	}
	activePushTargetsMu.Unlock()
	type generationLiveness struct {
		live bool
		err  error
	}
	liveness := make(map[string]generationLiveness)
	for _, renewal := range renewals {
		info := renewal.info
		generationKey := strings.Join([]string{info.TenantID, renewal.streamName, info.SourceGeneration}, "\x00")
		probe, found := liveness[generationKey]
		if !found {
			live, err := control.IsAdmissionGenerationLive(ctx, info.TenantID, mist.ExtractInternalName(renewal.streamName), info.SourceGeneration)
			probe = generationLiveness{live: live, err: err}
			liveness[generationKey] = probe
		}
		if probe.err != nil {
			// Preserve the slot on an ambiguous control-plane outage. The next
			// minute retries; only an authoritative ended row can evict a live
			// delivery.
			p.logger.WithError(probe.err).WithField("source_generation", info.SourceGeneration).Warn("Failed to verify restream capacity liveness")
		} else if !probe.live {
			if err := p.releaseRestreamCapacity(info); err != nil {
				p.logger.WithError(err).WithField("target_id", info.TargetID).Warn("Failed to release ended restream delivery capacity")
				continue
			}
			retirePushTargetID(renewal.streamName, info.TargetID, info.SourceGeneration, info.TargetRevision)
			if err := p.updatePushTargetStatusByID(info.TargetID, info.TenantID, renewal.streamName, "idle", pushstatusoutbox.ReasonStopped, nil, time.Now().UnixMilli()); err != nil {
				p.logger.WithError(err).WithField("target_id", info.TargetID).Warn("Failed to persist ended restream delivery status")
			}
			continue
		}
		if info.MaxViewers <= 0 {
			continue
		}
		capacityID := restreamCapacityID(info.SourceGeneration, info.TargetRevision, info.TargetID)
		if err := state.DefaultTenantCapacity().RenewViewerSession(info.TenantID, info.NodeID, capacityID, info.MaxViewers); err != nil {
			p.logger.WithError(err).WithField("tenant_id", info.TenantID).Warn("Failed to renew restream delivery capacity")
		}
	}
}

// deactivatePushTargets tells Helmsman to stop all pushes for a stream.
// Untracking is the caller's job (handleStreamEnd does it synchronously in
// its stream-wide branch) — this function only performs the node RPC.
func (p *Processor) deactivatePushTargets(ctx context.Context, nodeID, streamName, sourceGeneration string) error {
	if p.sendDeactivatePushTargets == nil {
		return errors.New("deactivate push-target dispatcher unavailable")
	}
	if err := p.sendDeactivatePushTargets(ctx, nodeID, &ipcpb.DeactivatePushTargets{
		StreamName:       streamName,
		SourceGeneration: sourceGeneration,
		TargetRevision:   currentPushTargetRevision(streamName, sourceGeneration),
	}); err != nil {
		p.logger.WithFields(logging.Fields{
			"node_id":     nodeID,
			"stream_name": streamName,
			"error":       err,
		}).Warn("Failed to send DeactivatePushTargets to Helmsman")
		return err
	}
	return nil
}

func currentPushTargetRevision(streamName, sourceGeneration string) int64 {
	activePushTargetsMu.Lock()
	defer activePushTargetsMu.Unlock()
	var revision int64
	for _, info := range activePushTargetMap[streamName] {
		if info.SourceGeneration == sourceGeneration && info.TargetRevision > revision {
			revision = info.TargetRevision
		}
	}
	return revision
}

// updatePushTargetStatus durably records the latest status. The local outbox
// worker delivers it when Commodore is available; media handling never waits
// on that control-plane RPC.
func (p *Processor) updatePushTargetStatus(streamName, targetURI, status string, lastError *string, eventUnixMillis int64) {
	info, found := lookupPushTarget(streamName, targetURI)
	if !found {
		return
	}
	if err := p.updatePushTargetStatusByID(info.TargetID, info.TenantID, streamName, status, pushstatusoutbox.ReasonUnspecified, lastError, eventUnixMillis); err != nil {
		p.logger.WithError(err).Warn("Failed to persist push-target status")
	}
}

func (p *Processor) updatePushTargetStatusByID(targetID, tenantID, streamName, status, reasonCode string, lastError *string, eventUnixMillis int64) error {
	db := control.GetDB()
	if db == nil {
		p.logger.WithField("target_id", targetID).Error("Cannot persist push-target status obligation: database unavailable")
		return errors.New("cannot persist push-target status obligation: database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), MediaAdmissionTimeout)
	defer cancel()
	if eventUnixMillis < 0 {
		eventUnixMillis = 0
	}
	if err := pushstatusoutbox.Enqueue(ctx, db, targetID, tenantID, status, reasonCode, lastError, eventUnixMillis); err != nil {
		p.logger.WithFields(logging.Fields{
			"target_id":   targetID,
			"stream_name": streamName,
			"status":      status,
			"error":       err,
		}).Error("Failed to persist push-target status obligation")
		return fmt.Errorf("persist push-target status obligation: %w", err)
	}
	return nil
}

func restreamReasonCode(reason ipcpb.RestreamReason) string {
	switch reason {
	case ipcpb.RestreamReason_RESTREAM_REASON_CONNECTED:
		return pushstatusoutbox.ReasonConnected
	case ipcpb.RestreamReason_RESTREAM_REASON_COMPLETED:
		return pushstatusoutbox.ReasonCompleted
	case ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED:
		return pushstatusoutbox.ReasonDestinationRejected
	case ipcpb.RestreamReason_RESTREAM_REASON_NETWORK_ERROR:
		return pushstatusoutbox.ReasonNetworkError
	case ipcpb.RestreamReason_RESTREAM_REASON_PROCESS_ERROR:
		return pushstatusoutbox.ReasonProcessError
	case ipcpb.RestreamReason_RESTREAM_REASON_CAPACITY_EXHAUSTED:
		return pushstatusoutbox.ReasonCapacityExhausted
	case ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR:
		return pushstatusoutbox.ReasonConfigurationError
	case ipcpb.RestreamReason_RESTREAM_REASON_MEDIA_SELECTION_FAILED:
		return pushstatusoutbox.ReasonMediaSelectionFailed
	case ipcpb.RestreamReason_RESTREAM_REASON_EDGE_UPGRADE_REQUIRED:
		return pushstatusoutbox.ReasonEdgeUpgradeRequired
	case ipcpb.RestreamReason_RESTREAM_REASON_STOPPED:
		return pushstatusoutbox.ReasonStopped
	default:
		return pushstatusoutbox.ReasonUnspecified
	}
}

func restreamReasonIsTerminal(reason ipcpb.RestreamReason) bool {
	switch reason {
	case ipcpb.RestreamReason_RESTREAM_REASON_DESTINATION_REJECTED,
		ipcpb.RestreamReason_RESTREAM_REASON_CAPACITY_EXHAUSTED,
		ipcpb.RestreamReason_RESTREAM_REASON_CONFIGURATION_ERROR,
		ipcpb.RestreamReason_RESTREAM_REASON_EDGE_UPGRADE_REQUIRED,
		ipcpb.RestreamReason_RESTREAM_REASON_STOPPED:
		return true
	default:
		return false
	}
}

// admissionDecision is the load-aware outcome for free-tier traffic.
type admissionDecision int

const (
	admissionAdmit admissionDecision = iota
	admissionRejectOverAllowance
	admissionRejectRedline
)

// loadThresholds parameterizes the three-tier free-tier admission policy.
//   - rejectOverAllowance: load fraction at which free tenants over their
//     allowance are denied new traffic. Lower = sooner to reject.
//   - rejectAnyFree: load fraction at which any free traffic is denied (even
//     within allowance). The redline above which paying tenants take priority.
type loadThresholds struct {
	rejectOverAllowance float64
	rejectAnyFree       float64
}

// freeTierAllowanceState reduces the per-meter allowance list to two flags
// used by the load gate: is the tenant on the free tier, and have they
// exhausted any free-tier allowance. IsFreeTier comes from tier-identity in
// Purser (tier_name == 'free'); a paid tenant with a zero-priced meter is
// not "free" for admission purposes.
func freeTierAllowanceState(allowances []*meteringpb.MeterAllowance) (isFreeTier, exhausted bool) {
	for _, a := range allowances {
		if a == nil {
			continue
		}
		if a.GetIsFreeTier() {
			isFreeTier = true
			if a.GetExhausted() {
				exhausted = true
				return
			}
		}
	}
	return
}

// floatInRange parses raw as a number strictly between min and max, returning
// fallback for an empty, unparseable, or out-of-range value.
func floatInRange(raw string, fallback, min, max float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || parsed <= min || parsed >= max {
		return fallback
	}
	return parsed
}

// ingestLoadThresholds returns the broadcaster-admission policy. Defaults:
//   - over-allowance free is rejected at 50% cluster load
//   - any free (incl. within-allowance) is rejected at 85% (redline)
//
// Configurable via FOGHORN_INGEST_REJECT_OVER_ALLOWANCE_LOAD and
// FOGHORN_INGEST_REJECT_FREE_LOAD.
func ingestLoadThresholds() loadThresholds {
	settings := appconfig.Current()
	return loadThresholds{
		rejectOverAllowance: floatInRange(settings.IngestRejectOverAllowanceLoad, 0.5, 0, 1),
		rejectAnyFree:       min(capacity.MaxUtilization, floatInRange(settings.IngestRejectFreeLoad, capacity.MaxUtilization, 0, 1)),
	}
}

// viewerLoadThresholds returns the viewer-admission policy. Defaults:
//   - over-allowance broadcaster's viewers rejected at 80%
//   - any viewer of a free broadcaster rejected at 85% (redline)
//
// Viewers are cheaper individually but multiply faster than ingest, so the
// over-allowance reject point is higher than ingest's 50%.
func viewerLoadThresholds() loadThresholds {
	settings := appconfig.Current()
	return loadThresholds{
		rejectOverAllowance: floatInRange(settings.ViewerRejectOverAllowanceLoad, 0.8, 0, 1),
		rejectAnyFree:       min(capacity.MaxUtilization, floatInRange(settings.ViewerRejectFreeLoad, capacity.MaxUtilization, 0, 1)),
	}
}

// applyLoadGate evaluates the three-tier policy. Paying tenants are always
// admitted. Free tenants over their allowance are rejected once load crosses
// rejectOverAllowance. At the redline (rejectAnyFree), all free traffic is
// rejected regardless of allowance state.
func applyLoadGate(loadFrac float64, isFreeTier, exhausted bool, thresh loadThresholds) admissionDecision {
	if !isFreeTier {
		return admissionAdmit
	}
	if loadFrac >= thresh.rejectAnyFree {
		return admissionRejectRedline
	}
	if exhausted && loadFrac >= thresh.rejectOverAllowance {
		return admissionRejectOverAllowance
	}
	return admissionAdmit
}

// clusterLoadFraction returns the cluster's load (0.0–1.0) and whether a
// signal is present. Wraps ClusterLoad so callers don't have to convert the
// percent and check the sample count themselves.
func clusterLoadFraction(clusterID string) (frac float64, ok bool) {
	if strings.TrimSpace(clusterID) == "" {
		return 0, false
	}
	pct, samples := state.DefaultManager().ClusterLoad(clusterID)
	if samples == 0 {
		return 0, false
	}
	return pct / 100.0, true
}

// evaluateFreeTierAdmission applies the three-tier ingest gate. Free tenants
// past their allowance are rejected at 50% cluster load; all free tenants are
// rejected at the 85% redline. Existing live streams are never killed —
// rejection applies only to new PUSH_REWRITE admissions.
func (p *Processor) evaluateFreeTierAdmission(streamValidation *commodorepb.ValidateStreamKeyResponse, clusterID string) (string, bool) {
	if streamValidation == nil {
		return "", false
	}
	isFree, exhausted := freeTierAllowanceState(streamValidation.GetAllowances())
	if !isFree {
		return "", false
	}

	loadFrac, ok := clusterLoadFraction(clusterID)
	if !ok {
		// No cluster context or no load signal — admit and log. Caller can
		// distinguish in audit but the policy treats both the same: fail-open.
		p.logger.WithFields(logging.Fields{
			"tenant_id":  streamValidation.GetTenantId(),
			"cluster_id": clusterID,
			"exhausted":  exhausted,
		}).Info("Admitted free-tier ingest: no cluster load signal")
		return "", false
	}

	thresh := ingestLoadThresholds()
	switch applyLoadGate(loadFrac, isFree, exhausted, thresh) {
	case admissionAdmit:
		p.logger.WithFields(logging.Fields{
			"tenant_id":  streamValidation.GetTenantId(),
			"cluster_id": clusterID,
			"load_frac":  loadFrac,
			"exhausted":  exhausted,
			"thresholds": fmt.Sprintf("over=%.2f redline=%.2f", thresh.rejectOverAllowance, thresh.rejectAnyFree),
		}).Info("Admitted free-tier ingest: cluster has spare capacity")
		return "", false
	case admissionRejectOverAllowance:
		return fmt.Sprintf(
			"free-tier allowance exhausted and cluster is at load (%.0f%%, threshold %.0f%%) — upgrade or retry off-peak",
			loadFrac*100,
			thresh.rejectOverAllowance*100,
		), true
	case admissionRejectRedline:
		return fmt.Sprintf(
			"cluster at redline (%.0f%%, threshold %.0f%%); free-tier ingest denied to preserve capacity for paying tenants — upgrade or retry off-peak",
			loadFrac*100,
			thresh.rejectAnyFree*100,
		), true
	}
	return "", false
}

// evaluateViewerAdmission applies the viewer-side three-tier gate. The
// broadcaster's tenant identity governs the decision (a viewer connecting to
// a free-tier stream is what consumes free-tier delivered minutes).
// Broadcaster state lives in the stream context cache populated at
// PUSH_REWRITE; clusterID is the cluster serving this viewer.
func (p *Processor) evaluateViewerAdmission(ctx streamContext, clusterID string) (string, bool) {
	if !ctx.IsFreeTier {
		return "", false
	}
	loadFrac, ok := clusterLoadFraction(clusterID)
	if !ok {
		return "", false
	}
	thresh := viewerLoadThresholds()
	switch applyLoadGate(loadFrac, ctx.IsFreeTier, ctx.AllowanceExhausted, thresh) {
	case admissionAdmit:
		return "", false
	case admissionRejectOverAllowance:
		return fmt.Sprintf(
			"viewer denied: stream's free-tier allowance is exhausted and cluster is at load (%.0f%%, threshold %.0f%%)",
			loadFrac*100,
			thresh.rejectOverAllowance*100,
		), true
	case admissionRejectRedline:
		return fmt.Sprintf(
			"viewer denied: cluster at redline (%.0f%%, threshold %.0f%%); free-tier viewers denied to preserve capacity for paying tenants",
			loadFrac*100,
			thresh.rejectAnyFree*100,
		), true
	}
	return "", false
}

// IngestClusterIDForNode resolves the virtual media cluster a node publishes
// into, or "" when it cannot be attributed.
//
// This is the derivation for ingest placement — PUSH_REWRITE claims under it,
// the renewal job re-asserts under it, and PUSH_INPUT_CLOSE releases under it.
//
// Node state is consulted first, and is the same source endpoint selection
// reads: the cluster written there is the Quartermaster-resolved binding
// persisted at registration under the node's canonical, authenticated id, so
// it is authoritative and refreshes when the node reconnects. The Quartermaster
// lookup behind it is cached for an hour, so preferring it would let a
// reassignment go unnoticed — and would let selection advertise one cluster
// while placement claimed another.
//
// The two can still disagree across a reassignment that lands between a claim
// and its release. Binding the cluster to the accepted reservation, so all
// three phases replay one immutable value, is the durable fix and is tracked
// separately.
//
// There is deliberately no fall back to this Foghorn's own CLUSTER_ID. One
// process serves many virtual media clusters, so its identity is not a
// media-cluster answer: substituting it would claim placement in a cluster the
// publisher is not on, and could deny a valid publisher whose tenant has no
// grant to the process cluster. An unattributable node is refused instead,
// which is what the endpoint selector already does.
func (p *Processor) IngestClusterIDForNode(nodeID string) string {
	return p.ingestClusterIDForNode(context.Background(), nodeID)
}

func (p *Processor) ingestClusterIDForNode(ctx context.Context, nodeID string) string {
	if ns := state.DefaultManager().GetNodeState(nodeID); ns != nil {
		if clusterID := strings.TrimSpace(ns.ClusterID); clusterID != "" {
			return clusterID
		}
	}
	return strings.TrimSpace(p.resolveNodeClusterIDWithContext(ctx, nodeID))
}

// admissionPeerWarnInterval bounds how often admission reports one media peer
// cluster that has no Foghorn address; the condition is per cluster, not per
// stream.
const admissionPeerWarnInterval = 10 * time.Minute

// admissionPeerHints is the durable peer set an admission broadcasts its live
// state to: every peer cluster with a Foghorn, except this one and the clusters
// it serves. Quartermaster names a peer's Foghorn only while one is running and
// healthy for that cluster; a peer without it cannot take the broadcast, and
// recording it would poison the leg for every other peer. A control-plane
// cluster (non-edge cluster_type) without a Foghorn is not a media cell and is
// skipped silently; a central cluster can still run the Foghorn of a cell, so
// the type alone does not exclude a peer that has one. A media cluster without
// a Foghorn is a misconfiguration and is reported.
func (p *Processor) admissionPeerHints(internalName string, peers []*clusterpeerpb.TenantClusterPeer) []control.AdmissionPeerHint {
	var hints []control.AdmissionPeerHint
	for _, peer := range peers {
		if peer == nil {
			continue
		}
		clusterID := strings.TrimSpace(peer.GetClusterId())
		addr := strings.TrimSpace(peer.GetFoghornGrpcAddr())
		if clusterID == p.clusterID || control.IsServedCluster(clusterID) {
			continue
		}
		if clusterID == "" || addr == "" {
			if clusterType := strings.TrimSpace(peer.GetClusterType()); clusterType == "" || models.ClusterTypeCanOwnLiveIngest(clusterType) {
				p.warnAdmissionPeerWithoutFoghorn(internalName, clusterID)
			}
			continue
		}
		role := strings.TrimSpace(peer.GetRole())
		hints = append(hints, control.AdmissionPeerHint{
			ClusterID:     clusterID,
			Addr:          addr,
			AlwaysOn:      role == "official" || role == "preferred",
			ControlCellID: strings.TrimSpace(peer.GetControlCellId()),
		})
	}
	return hints
}

// warnAdmissionPeerWithoutFoghorn reports a media peer cluster Quartermaster
// names no Foghorn for at most once per admissionPeerWarnInterval.
func (p *Processor) warnAdmissionPeerWithoutFoghorn(internalName, clusterID string) {
	now := time.Now()
	p.admissionPeerWarnMu.Lock()
	if last, ok := p.admissionPeerWarnedAt[clusterID]; ok && now.Sub(last) < admissionPeerWarnInterval {
		p.admissionPeerWarnMu.Unlock()
		return
	}
	if p.admissionPeerWarnedAt == nil {
		p.admissionPeerWarnedAt = make(map[string]time.Time)
	}
	p.admissionPeerWarnedAt[clusterID] = now
	p.admissionPeerWarnMu.Unlock()
	p.logger.WithFields(logging.Fields{
		"internal_name": internalName,
		"peer_cluster":  clusterID,
	}).Warn("Admission skips a media peer cluster with no Foghorn address")
}
