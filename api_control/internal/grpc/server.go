package grpc

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"frameworks/api_control/internal/clusterurls"
	"frameworks/api_control/internal/database/commodoredb"
	"frameworks/api_control/internal/placementpolicy"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/artifactid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	commodoreclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/listmonk"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/config"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/customeraddress"
	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	meteringpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/metering_contract"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/turnstile"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/vodupload"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// botProtectionRequest interface for requests with bot protection fields
type botProtectionRequest interface {
	GetPhoneNumber() string
	GetHumanCheck() string
	GetBehavior() *commodorepb.BehaviorData
}

// validateBehavior checks behavioral signals (fallback when Turnstile not configured)
func validateBehavior(req botProtectionRequest) bool {
	// Honeypot: phone_number should be empty
	if req.GetPhoneNumber() != "" {
		return false
	}
	// Human checkbox
	if req.GetHumanCheck() != "human" {
		return false
	}
	// Timing and interaction
	b := req.GetBehavior()
	if b == nil {
		return false
	}
	timeSpent := b.GetSubmittedAt() - b.GetFormShownAt()
	if timeSpent < 3000 || timeSpent > 30*60*1000 {
		return false
	}
	if !b.GetMouse() && !b.GetTyped() {
		return false
	}
	return true
}

// ServerMetrics holds Prometheus metrics for the gRPC server. Per-method
// request count + duration are captured by GRPCMetricsInterceptor and
// emitted on the GRPCRequests / GRPCDuration vectors below.
type ServerMetrics struct {
	GRPCRequests                       *prometheus.CounterVec
	GRPCDuration                       *prometheus.HistogramVec
	MediaAuthorityDeliveryAttempts     *prometheus.CounterVec
	MediaAuthorityPending              *prometheus.GaugeVec
	MediaAuthorityMaxVersionLag        *prometheus.GaugeVec
	MediaAuthorityOldestPendingSeconds *prometheus.GaugeVec
	MediaAuthorityRejectedDeliveries   *prometheus.GaugeVec
	// Refresh-obligation queue: due work and its age per lane, parked targets,
	// how each claimed obligation settled, and why versions were published.
	MediaAuthorityRefreshPending              *prometheus.GaugeVec
	MediaAuthorityRefreshOldestPendingSeconds *prometheus.GaugeVec
	MediaAuthorityRefreshParked               *prometheus.GaugeVec
	MediaAuthorityRevocationCheckFailures     *prometheus.CounterVec
	MediaAuthorityExpiredWarm                 *prometheus.GaugeVec
	MediaAuthorityObservationTimestamp        *prometheus.GaugeVec
	MediaAuthorityRefreshSettlements          *prometheus.CounterVec
	MediaAuthorityVersionsPublished           *prometheus.CounterVec
	// MediaAuthorityEarlyRenewals counts renewals published while the version
	// they replace had used less than a quarter of its validity. Renewal is due
	// at a third, so a healthy compiler never counts one, whatever the catalog
	// size or validity class.
	MediaAuthorityEarlyRenewals *prometheus.CounterVec
	// AccountIngestStopOldestPendingSeconds is the oldest pending session stop
	// per cell its last attempt failed on, so one cell can be silenced alone.
	AccountIngestStopOldestPendingSeconds *prometheus.GaugeVec
	FieldDecryptFailures                  *prometheus.CounterVec
	TenantAccountClosureReadFailures      *prometheus.CounterVec
	TenantAccountClosureFailures          *prometheus.GaugeVec
	TenantAccountClosureRepeatedFailures  *prometheus.GaugeVec
	TenantErasureReadFailures             *prometheus.CounterVec
	TenantErasuresOpen                    *prometheus.GaugeVec
	TenantErasuresStalled                 *prometheus.GaugeVec
	TenantSuspensionSyncReadFailures      *prometheus.CounterVec
	TenantSuspensionSyncFailures          *prometheus.GaugeVec
	TenantSuspensionSyncRepeatedFailures  *prometheus.GaugeVec
	// BlocklistRefusals counts requests refused by a platform blocklist
	// entry, by entry type and enforcement point.
	BlocklistRefusals *prometheus.CounterVec
	// WalletSignInRefusals counts refused wallet sign-ins by reason. The
	// answer to the caller does not carry the reason.
	WalletSignInRefusals *prometheus.CounterVec
	// ForeignTenantCompatReads counts reduced answers about another tenant that
	// a user token of the previous gateway release still gets, by method.
	ForeignTenantCompatReads *prometheus.CounterVec
}

type streamAdmissionBilling interface {
	GetTenantBillingStatus(ctx context.Context, tenantID string) (*purserpb.GetTenantBillingStatusResponse, error)
}

// CommodoreServer implements the Commodore gRPC services
type CommodoreServer struct {
	commodorepb.UnimplementedInternalServiceServer
	commodorepb.UnimplementedUserServiceServer
	commodorepb.UnimplementedStreamServiceServer
	commodorepb.UnimplementedStreamKeyServiceServer
	commodorepb.UnimplementedDeveloperServiceServer
	commodorepb.UnimplementedClipServiceServer
	commodorepb.UnimplementedDVRServiceServer
	commodorepb.UnimplementedViewerServiceServer
	commodorepb.UnimplementedVodServiceServer
	commodorepb.UnimplementedNodeManagementServiceServer
	commodorepb.UnimplementedPushTargetServiceServer
	commodorepb.UnimplementedPlaybackAccessControlServiceServer
	db *sql.DB
	// backgroundDB serves the workers' queries, so work that holds every one of
	// its connections cannot make a request wait. Nil uses db for both.
	backgroundDB        *sql.DB
	logger              logging.Logger
	foghornPool         *foghornclient.FoghornPool
	quartermasterClient *qmclient.GRPCClient
	suspensionReceiver  tenantSuspensionReceiver // nil selects quartermasterClient
	cardFingerprints    cardFingerprintSource
	erasers             map[string]TenantEraser // By step name; Commodore erases its own rows itself.
	outsideErasers      map[string]TenantOutsideEraser
	addressSources      map[string]TenantAddressSource
	// closeAtQuartermaster replaces finishTenantAccountClosure in tests.
	closeAtQuartermaster      func(ctx context.Context, tenantID string) error
	freeTierResources         tenantFreeResourceSource
	mediaEraser               TenantMediaEraser // Defaults to the server itself.
	controlRecipientLookup    func(context.Context, *quartermasterpb.GetTenantControlRecipientsRequest) (*quartermasterpb.GetTenantControlRecipientsResponse, error)
	navigatorClient           *navigator.Client
	purserClient              *purserclient.GRPCClient
	streamAdmissionBilling    streamAdmissionBilling
	authorityTenantSource     mediaAuthorityTenantSource
	authorityBillingSource    mediaAuthorityBillingSource
	authorityCommercialSource mediaAuthorityCommercialSource
	placementCapacitySource   mediaPlacementCapacityRead
	placementPushSource       mediaPlacementPushSourceRead
	placementInventorySource  mediaPlacementInventorySource
	mediaAuthorityKeyID       string
	mediaAuthorityPrivateKey  ed25519.PrivateKey
	// mediaAuthorityLegacyAdopter is touched only by its own worker goroutine.
	mediaAuthorityLegacyAdopter mediaAuthorityLegacyAdopter
	mediaAuthoritySchedule      mediaAuthoritySchedule
	// placementSweepCursor pages the activation backlog so a permanently
	// blocked prefix cannot hide the scopes behind it. Guarded because the
	// worker that advances it is not the only possible reader.
	placementSweepMu     sync.Mutex
	placementSweepCursor placementSweepCursor
	// mediaAuthoritySweeps elects the one replica that runs the whole-catalog
	// sweeps; see mediaAuthoritySweepLeadership.
	mediaAuthoritySweeps mediaAuthoritySweepLeadership
	// electedJobs records the sweep election and finished sweeps in the
	// elected-job store. Nil records nothing.
	electedJobs *electedjob.Reporter
	// mediaAuthorityCompileInputs holds what a tenant's compiles share across
	// claims; see mediaAuthorityCompileMemo.
	mediaAuthorityCompileInputs     *mediaAuthorityCompileMemo
	mediaAuthorityCompileInputsOnce sync.Once
	mediaAuthorityRecipients        sharedauthority.SealRecipientSet
	listmonkClient                  *listmonk.Client
	decklogClient                   *decklogclient.BatchedClient
	// tokenHasher attributes domain events to the calling API token with the
	// hash Bridge's usage batches record.
	tokenHasher           *events.TokenHasher
	domainEventsCommitted func()
	defaultMailingListID  int
	metrics               *ServerMetrics
	// blocklistHits counts the blocklist refusals not stored yet.
	blocklistHits blocklist.HitCounter
	// signupRefusals counts the refused sign-ups not sent yet.
	signupRefusals     signupRefusals
	turnstileValidator turnstileVerifier
	turnstileFailOpen  bool
	disposableDomains  emailpkg.DisposableDomains
	// lookupMX finds the mail servers of a new account's email domain; nil,
	// as in tests, skips that check.
	lookupMX emailpkg.MXLookup
	// checkPassword compares a login password with a stored hash; nil uses
	// auth.CheckPassword. Tests replace it to observe every comparison Login makes.
	checkPassword       func(password, hash string) bool
	passwordResetSecret []byte
	systemTenantID      uuid.UUID
	fieldEncryptor      fieldcrypt.FieldCipher
	// Separate FieldEncryptor for playback webhook secrets so HKDF purpose
	// isolation prevents cross-feature key reuse.
	playbackWebhookEncryptor fieldcrypt.FieldCipher
	// Separate FieldEncryptor for pull-input source URIs (purpose
	// "pull-source-uri"). Used by ResolvePullSourceByInternalName and the
	// commodore bootstrap reconciler when persisting stream_pull_sources.
	pullSourceEncryptor fieldcrypt.FieldCipher
	// destinationPolicy is parsed once during process startup. Tenant requests
	// never re-read operator configuration or receive its parsing details.
	destinationPolicy restream.DestinationPolicy
	// webhookDestinationPolicy checks playback-auth webhook URLs. Operator
	// restream exceptions never apply to it; an isolated cluster may admit
	// private receivers with PLAYBACK_WEBHOOK_ALLOW_PRIVATE_DESTINATIONS.
	webhookDestinationPolicy restream.DestinationPolicy
	// importDestinationPolicy checks URL-import sources: public destinations
	// only, independent of the playback webhook setting.
	importDestinationPolicy restream.DestinationPolicy
	runtimeSettings         func() RuntimeSettings
	routeCache              map[string]*clusterRoute
	routeCacheMu            sync.RWMutex
	routeCacheTTL           time.Duration
	// tenantSuspensions answers refuseSuspendedDelegation for delegated calls.
	tenantSuspensions tenantSuspensionCache
	// admissionRefresh collapses concurrent admission-state refreshes for the
	// same tenant into one Quartermaster/Purser round trip.
	admissionRefresh singleflight.Group
	// mediaAuthorityFetch shares one compile between cells asking for the same
	// authority at once.
	mediaAuthorityFetch singleflight.Group
	// mediaAuthorityDeliveryCells holds the cells a delivery drainer is running
	// for, so each cell has exactly one.
	mediaAuthorityDeliveryCells    sync.Map
	mediaAuthorityQueuesObservedAt atomic.Int64
	// ingestStopObservedCells holds the cells the last session-stop observation
	// published; only the queue observation worker touches it.
	ingestStopObservedCells map[string]struct{}
	// foghornDiscovery remembers a cell's Foghorn addresses briefly. Deliveries
	// to one cell arrive in bursts, and asking Quartermaster for each of them is
	// the same answer many times over.
	foghornDiscovery       sync.Map
	foghornDiscoveryFlight singleflight.Group
	// placementProbeFailures holds each cell's last failed placement capability
	// probe, by cell ID.
	placementProbeFailures sync.Map
	// routeBuild collapses concurrent full route constructions for the same
	// tenant; each one fans out to Quartermaster, Purser, and Foghorn discovery.
	routeBuild           singleflight.Group
	foghornCandidateMu   sync.Mutex
	foghornCandidateNext map[string]int
	// clusterURLs resolves cluster_id → Chandler base URL from an in-process
	// snapshot refreshed off Quartermaster. Used by list/get handlers to
	// project thumbnailAssets onto Stream/Clip/DVR/VOD rows without per-row
	// network calls.
	clusterURLs *clusterurls.Resolver
	// assetViewToken keys the operator view grant on Chandler links, which
	// Chandler verifies with the same shared service token.
	assetViewToken string
	// childArtifactDeleteFn is a test seam for the cascade delete of a single stream-owned child artifact
	// (clip/dvr). Production leaves it nil and deleteStreamChildMedia routes through the origin-cluster Foghorn;
	// wired tests inject a deterministic fake to exercise the fail→retry→ack coordination without a live Foghorn.
	childArtifactDeleteFn func(ctx context.Context, kind, hash, cluster, tenantID string) error
	// streamThumbnailDeleteFn is a test seam for the parent stream's Foghorn thumbnail-cleanup RPC, invoked ONCE PER
	// recorded owning cell (clusterID is the target cell). Production leaves it nil and deleteStreamThumbnails resolves
	// each cell via Quartermaster service discovery (resolveFoghornForClusterDirect); wired tests inject a deterministic
	// fake so the full claim→dispatch→retry→finalize loop can run over real Postgres without a live Foghorn.
	streamThumbnailDeleteFn func(ctx context.Context, streamID, tenantID, clusterID string) error
	// streamCleanupKickFn replaces the immediate stream-cleanup worker batch in handler tests that run on a scripted
	// sqlmock, where a background claim would race the script. Production leaves it nil.
	streamCleanupKickFn func()
	// verificationEmailSendFn is a test seam for SMTP delivery of a verification link. Production leaves it nil
	// and the account email outbox sends through sendVerificationEmail.
	verificationEmailSendFn func(email, token string) error
	securityEmailSendFn     func(context.Context, emailpkg.Message) error
	sessionGeoIP            *geoip.Reader
	// registerAnswerTime is the shortest time between the account lookup of a
	// registration and its answer.
	registerAnswerTime time.Duration
	// accountEmailKickFn replaces the immediate post-commit outbox drain in handler tests that run on a scripted
	// sqlmock, where a background claim would race the script. Production leaves it nil.
	accountEmailKickFn func()
}

type turnstileVerifier interface {
	Verify(ctx context.Context, token, remoteIP string) (*turnstile.VerifyResponse, error)
}

// newTurnstileVerifier returns a nil interface, not a typed nil pointer, when no
// secret is configured: callers test the interface against nil to fall back to
// the behavioral bot check.
func newTurnstileVerifier(secretKey string) turnstileVerifier {
	if secretKey == "" {
		return nil
	}
	return turnstile.NewValidator(secretKey)
}

func (s *CommodoreServer) observeFieldDecryptFailure(purpose, stored string) {
	if s == nil || s.metrics == nil || s.metrics.FieldDecryptFailures == nil {
		return
	}
	s.metrics.FieldDecryptFailures.WithLabelValues(purpose, string(fieldcrypt.CiphertextFormat(stored))).Inc()
}

// retryPostgres replays fn on the same pool. A YSQL backend that hit a schema or
// catalog version mismatch refreshes its own catalog cache before its next
// statement, so the replay needs no fresh connection, and a fresh one would pay
// a cold catalog load on every relation it touches.
func (s *CommodoreServer) retryPostgres(ctx context.Context, fn func() error) error {
	return fwdb.RetryPostgres(ctx, fwdb.DefaultRetryAttempts, 25*time.Millisecond, fn)
}

// clusterRoute caches the tenant -> cluster -> foghorn mapping.
type clusterRoute struct {
	clusterID   string
	foghornAddr string
	clusterSlug string
	baseURL     string
	clusterName string
	// Official cluster (from billing tier) — provides geographic coverage
	officialClusterID       string
	officialClusterSlug     string
	officialBaseURL         string
	officialClusterName     string
	officialFoghornGrpcAddr string
	foghornAddrsByCluster   map[string][]string
	clusterPeers            []*clusterpeerpb.TenantClusterPeer   // healthy peers eligible for routing
	admissionPeers          []*clusterpeerpb.TenantClusterPeer   // plan-entitled peers, including unhealthy peers needed for structured admission denials
	tenantResourceLimits    *tenantlimitspb.TenantResourceLimits // access-specific cap override; nil = use Purser tier entitlement
	allowPlatformShared     bool
	servePolicyResolved     bool
	resolvedAt              time.Time
	// admissionResolvedAt ages the peer sets separately from the rest of the
	// route. Addresses and slugs change rarely; peer health and plan
	// entitlement decide whether a publish is admitted, and must not be served
	// from a route-length cache.
	admissionResolvedAt time.Time
}

type clusterFanoutTarget struct {
	clusterID string
	addr      string
}

// activeIngestLease is how long a cluster's claim on a stream's ingest holds.
//
// One constant governs every side: the SQL claim, after which another cluster
// may take the placement; the freshness window discovery uses to decide whether
// a recorded placement still means anything; and Foghorn's renewal cadence,
// which must re-assert inside it. They must be the same value, or a cluster can
// hold the lease while publishers are routed elsewhere — so it is shared rather
// than restated here.
const activeIngestLease = streamident.ActiveIngestLease

// activeIngestClusterFreshnessWindow is the discovery-side view of the lease.
const activeIngestClusterFreshnessWindow = activeIngestLease

func dedupeAddrs(addrs ...string) []string {
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

func serviceInstanceAddr(inst *quartermasterpb.ServiceInstance) string {
	if inst == nil || inst.GetHost() == "" || inst.GetPort() <= 0 {
		return ""
	}
	return net.JoinHostPort(inst.GetHost(), strconv.Itoa(int(inst.GetPort())))
}

func (s *CommodoreServer) discoverFoghornAddrs(ctx context.Context, clusterID string) []string {
	if s.quartermasterClient == nil || clusterID == "" {
		return nil
	}
	resp, err := s.quartermasterClient.DiscoverServices(ctx, "foghorn", clusterID, &commonpb.CursorPaginationRequest{First: 20})
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Debug("Foghorn candidate discovery failed")
		return nil
	}
	addrs := make([]string, 0, len(resp.GetInstances()))
	for _, inst := range resp.GetInstances() {
		if inst.GetStatus() != "running" && inst.GetStatus() != "active" {
			continue
		}
		if health := inst.GetHealthStatus(); health != "" && health != "healthy" {
			continue
		}
		if addr := serviceInstanceAddr(inst); addr != "" {
			addrs = append(addrs, addr)
		}
	}
	return dedupeAddrs(addrs...)
}

const (
	foghornDiscoveryTTL = 30 * time.Second
	// foghornDiscoveryMinAge is how long an answer is kept even when deliveries
	// to its cell fail. Up to eight delivery workers reach one cell together;
	// when the cell is down they all fail at once, and dropping the answer on
	// each failure sent every retry back to Quartermaster for the same
	// addresses.
	foghornDiscoveryMinAge = 5 * time.Second
	// foghornDiscoveryTimeout bounds the one Quartermaster call that the
	// concurrent misses for a cell share.
	foghornDiscoveryTimeout = 10 * time.Second
)

type foghornDiscoveryEntry struct {
	addrs []string
	at    time.Time
}

// discoverFoghornAddrsBriefly is discoverFoghornAddrs for the asynchronous
// delivery paths, which reach one cell many times in a burst. An answer is kept
// for foghornDiscoveryTTL; an empty one is not kept. Concurrent misses for one
// cell share a single Quartermaster call.
func (s *CommodoreServer) discoverFoghornAddrsBriefly(ctx context.Context, clusterID string) []string {
	if cached, ok := s.foghornDiscovery.Load(clusterID); ok {
		if entry, typed := cached.(*foghornDiscoveryEntry); typed && time.Since(entry.at) < foghornDiscoveryTTL {
			return entry.addrs
		}
	}
	resultCh := s.foghornDiscoveryFlight.DoChan(clusterID, func() (any, error) {
		// The others share this call, so it does not end with the caller that
		// started it.
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), foghornDiscoveryTimeout)
		defer cancel()
		addrs := s.discoverFoghornAddrs(callCtx, clusterID)
		if len(addrs) > 0 {
			s.foghornDiscovery.Store(clusterID, &foghornDiscoveryEntry{addrs: addrs, at: time.Now()})
		}
		return addrs, nil
	})
	select {
	case <-ctx.Done():
		return nil
	case result := <-resultCh:
		if ctx.Err() != nil {
			return nil
		}
		addrs, ok := result.Val.([]string)
		if result.Err != nil || !ok {
			return nil
		}
		return addrs
	}
}

// forgetFoghornDiscovery drops a cell's answer after a failed delivery so the
// retry discovers afresh, unless the answer is younger than
// foghornDiscoveryMinAge: a failure that soon is one of a burst against the
// same addresses, and the burst is not evidence they changed.
func (s *CommodoreServer) forgetFoghornDiscovery(clusterID string) {
	cached, ok := s.foghornDiscovery.Load(clusterID)
	if !ok {
		return
	}
	if entry, typed := cached.(*foghornDiscoveryEntry); typed && time.Since(entry.at) < foghornDiscoveryMinAge {
		return
	}
	s.foghornDiscovery.CompareAndDelete(clusterID, cached)
}

// resolveFoghornForClusterDirect resolves a cluster's Foghorn via Quartermaster SERVICE DISCOVERY, independent of any
// tenant plan/entitlement. Stream-cleanup delivery must reach a DURABLY-RECORDED owning cell even after tenant routing
// changed (a tenant de-entitled from a cluster it once ingested on would drop out of resolveFoghornForCluster's
// tenant route, stranding that cell's tombstone). This is an async control path — never the request/serving path.
func (s *CommodoreServer) resolveFoghornForClusterDirect(ctx context.Context, clusterID string) (*foghornclient.GRPCClient, error) {
	if strings.TrimSpace(clusterID) == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	addr := s.nextFoghornAddr(clusterID, s.discoverFoghornAddrsBriefly(ctx, clusterID))
	if addr == "" {
		return nil, status.Errorf(codes.NotFound, "no foghorn instance discovered for cluster %s", clusterID)
	}
	client, err := s.foghornPool.GetOrCreate(foghornPoolKey(clusterID, addr), addr)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "foghorn connection failed for cluster %s: %v", clusterID, err)
	}
	return client, nil
}

func (s *CommodoreServer) nextFoghornAddr(clusterID string, candidates []string) string {
	candidates = dedupeAddrs(candidates...)
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) == 1 || clusterID == "" {
		return candidates[0]
	}
	s.foghornCandidateMu.Lock()
	idx := s.foghornCandidateNext[clusterID] % len(candidates)
	s.foghornCandidateNext[clusterID] = idx + 1
	s.foghornCandidateMu.Unlock()
	return candidates[idx]
}

func buildClusterFanoutTargets(route *clusterRoute) []clusterFanoutTarget {
	if route == nil {
		return nil
	}

	seen := make(map[string]struct{})
	targets := make([]clusterFanoutTarget, 0, len(route.clusterPeers)+2)
	addTarget := func(clusterID, addr string) {
		if addr == "" {
			return
		}
		key := clusterID
		if key == "" {
			key = addr
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		targets = append(targets, clusterFanoutTarget{clusterID: clusterID, addr: addr})
	}

	addTarget(route.clusterID, route.foghornAddr)
	for _, addr := range route.foghornAddrsByCluster[route.clusterID] {
		addTarget(route.clusterID, addr)
	}
	if route.officialClusterID != route.clusterID {
		addTarget(route.officialClusterID, route.officialFoghornGrpcAddr)
		for _, addr := range route.foghornAddrsByCluster[route.officialClusterID] {
			addTarget(route.officialClusterID, addr)
		}
	}
	for _, peers := range [][]*clusterpeerpb.TenantClusterPeer{route.clusterPeers, route.admissionPeers} {
		for _, peer := range peers {
			addTarget(peer.ClusterId, peer.FoghornGrpcAddr)
			for _, addr := range route.foghornAddrsByCluster[peer.ClusterId] {
				addTarget(peer.ClusterId, addr)
			}
		}
	}

	return targets
}

// missingTenantFanoutCells retains entitlement cells even when health filtering
// or service discovery omitted their addresses. Only an empty entitlement set
// proves that there is nothing to deliver.
func missingTenantFanoutCells(route *clusterRoute, targets []clusterFanoutTarget) map[string]bool {
	expected := map[string]bool{}
	add := func(id string) {
		if id != "" {
			expected[id] = true
		}
	}
	if route != nil {
		add(route.clusterID)
		add(route.officialClusterID)
		for _, peers := range [][]*clusterpeerpb.TenantClusterPeer{route.clusterPeers, route.admissionPeers} {
			for _, peer := range peers {
				add(peer.GetClusterId())
			}
		}
		for id := range route.foghornAddrsByCluster {
			add(id)
		}
	}
	for _, target := range targets {
		delete(expected, target.clusterID)
	}
	return expected
}

func foghornPoolKey(clusterID, addr string) string {
	if clusterID != "" {
		return clusterID
	}
	return addr
}

func normalizeClusterRoute(route *clusterRoute) {
	if route == nil {
		return
	}

	if route.clusterID == "" {
		switch {
		case route.officialClusterID != "":
			route.clusterID = route.officialClusterID
		default:
			for _, peer := range route.clusterPeers {
				if peer.GetClusterId() != "" {
					route.clusterID = peer.GetClusterId()
					break
				}
			}
		}
	}

	if route.foghornAddr == "" {
		if route.clusterID != "" {
			route.foghornAddr = resolveAddrFromRoute(route, route.clusterID)
		}
		if route.foghornAddr == "" {
			for _, peer := range route.clusterPeers {
				if peer.GetFoghornGrpcAddr() != "" && (route.clusterID == "" || peer.GetClusterId() == "" || peer.GetClusterId() == route.clusterID) {
					route.foghornAddr = peer.GetFoghornGrpcAddr()
					if route.clusterID == "" {
						route.clusterID = peer.GetClusterId()
					}
					break
				}
			}
		}
	}
}

func foghornCandidatesFromRoute(route *clusterRoute, clusterID string) []string {
	if route == nil || clusterID == "" {
		return nil
	}
	candidates := make([]string, 0, 4)
	if route.clusterID == clusterID {
		candidates = append(candidates, route.foghornAddr)
	}
	if route.officialClusterID == clusterID {
		candidates = append(candidates, route.officialFoghornGrpcAddr)
	}
	for _, peer := range route.clusterPeers {
		if peer.GetClusterId() == clusterID {
			candidates = append(candidates, peer.GetFoghornGrpcAddr())
		}
	}
	candidates = append(candidates, route.foghornAddrsByCluster[clusterID]...)
	return dedupeAddrs(candidates...)
}

func routeClusterIDs(route *clusterRoute) []string {
	if route == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var ids []string
	add := func(id string) {
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	add(route.clusterID)
	add(route.officialClusterID)
	for _, peer := range route.clusterPeers {
		add(peer.GetClusterId())
	}
	return ids
}

func selectActiveIngestCluster(clusterID sql.NullString, updatedAt sql.NullTime, now time.Time) (string, bool) {
	if !clusterID.Valid || clusterID.String == "" {
		return "", false
	}
	if !updatedAt.Valid {
		return "", false
	}
	if now.Sub(updatedAt.Time) > activeIngestClusterFreshnessWindow {
		return "", false
	}
	return clusterID.String, true
}

type commodoreUserRecord struct {
	ID               string
	TenantID         string
	Email            string
	PasswordHash     string
	FirstName        sql.NullString
	LastName         sql.NullString
	Role             string
	Permissions      []string
	IsActive         bool
	IsVerified       bool
	PlatformOperator bool
	LastLoginAt      sql.NullTime
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// platformRoles maps a user's grants to the RFC 9068 roles slice carried in
// the session token; the platform_operator grant is the only role today.
func platformRoles(platformOperator bool) []string {
	if platformOperator {
		return []string{auth.RolePlatformOperator}
	}
	return nil
}

func scanCommodoreUserForLogin(row *sql.Row, user *commodoreUserRecord) error {
	return row.Scan(
		&user.ID,
		&user.TenantID,
		&user.Email,
		&user.PasswordHash,
		&user.FirstName,
		&user.LastName,
		&user.Role,
		fwdb.ArrayScan(&user.Permissions),
		&user.IsActive,
		&user.IsVerified,
		&user.CreatedAt,
		&user.UpdatedAt,
		&user.PlatformOperator,
	)
}

func scanCommodoreUserForGetMe(row *sql.Row, user *commodoreUserRecord) error {
	return row.Scan(
		&user.ID,
		&user.TenantID,
		&user.Email,
		&user.FirstName,
		&user.LastName,
		&user.Role,
		fwdb.ArrayScan(&user.Permissions),
		&user.IsActive,
		&user.IsVerified,
		&user.LastLoginAt,
		&user.CreatedAt,
		&user.UpdatedAt,
		&user.PlatformOperator,
	)
}

func scanCommodoreUserForRefresh(row *sql.Row, user *commodoreUserRecord) error {
	return row.Scan(
		&user.Email,
		&user.Role,
		fwdb.ArrayScan(&user.Permissions),
		&user.FirstName,
		&user.LastName,
		&user.IsActive,
		&user.IsVerified,
		&user.CreatedAt,
		&user.UpdatedAt,
		&user.PlatformOperator,
	)
}

func commodoreUserFromLoginRow(row commodoredb.GetLoginUserByEmailRow) (commodoreUserRecord, error) {
	if !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return commodoreUserRecord{}, errors.New("user is missing required timestamps")
	}
	return commodoreUserRecord{
		ID:               row.ID,
		TenantID:         row.TenantID,
		Email:            row.Email,
		PasswordHash:     row.PasswordHash,
		FirstName:        row.FirstName,
		LastName:         row.LastName,
		Role:             row.Role,
		Permissions:      row.Permissions,
		IsActive:         row.IsActive,
		IsVerified:       row.Verified,
		CreatedAt:        row.CreatedAt.Time,
		UpdatedAt:        row.UpdatedAt.Time,
		PlatformOperator: row.PlatformOperator,
	}, nil
}

func commodoreUserFromProfileRow(row commodoredb.GetUserProfileRow) (commodoreUserRecord, error) {
	if !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return commodoreUserRecord{}, errors.New("user is missing required timestamps")
	}
	return commodoreUserRecord{
		ID:               row.ID,
		TenantID:         row.TenantID,
		Email:            row.Email,
		FirstName:        row.FirstName,
		LastName:         row.LastName,
		Role:             row.Role,
		Permissions:      row.Permissions,
		IsActive:         row.IsActive,
		IsVerified:       row.Verified,
		LastLoginAt:      row.LastLoginAt,
		CreatedAt:        row.CreatedAt.Time,
		UpdatedAt:        row.UpdatedAt.Time,
		PlatformOperator: row.PlatformOperator,
	}, nil
}

func commodoreUserFromRefreshRow(row commodoredb.GetRefreshUserRow) (commodoreUserRecord, error) {
	if !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return commodoreUserRecord{}, errors.New("user is missing required timestamps")
	}
	return commodoreUserRecord{
		Email:            row.Email,
		Role:             row.Role,
		Permissions:      row.Permissions,
		FirstName:        row.FirstName,
		LastName:         row.LastName,
		IsActive:         row.IsActive,
		IsVerified:       row.Verified,
		CreatedAt:        row.CreatedAt.Time,
		UpdatedAt:        row.UpdatedAt.Time,
		PlatformOperator: row.PlatformOperator,
	}, nil
}

func (u commodoreUserRecord) toProtoUser(userID, tenantID string) *commodorepb.User {
	id := u.ID
	if userID != "" {
		id = userID
	}
	tenant := u.TenantID
	if tenantID != "" {
		tenant = tenantID
	}
	email := u.Email

	result := &commodorepb.User{
		Id:               id,
		TenantId:         tenant,
		Email:            &email,
		FirstName:        u.FirstName.String,
		LastName:         u.LastName.String,
		Role:             u.Role,
		Permissions:      u.Permissions,
		IsActive:         u.IsActive,
		IsVerified:       u.IsVerified,
		PlatformOperator: u.PlatformOperator,
		CreatedAt:        timestamppb.New(u.CreatedAt),
		UpdatedAt:        timestamppb.New(u.UpdatedAt),
	}
	if u.LastLoginAt.Valid {
		result.LastLoginAt = timestamppb.New(u.LastLoginAt.Time)
	}
	return result
}

// CommodoreServerConfig contains all dependencies for CommodoreServer
type CommodoreServerConfig struct {
	SessionGeoIP *geoip.Reader
	DB           *sql.DB
	// BackgroundDB is the pool of the workers; nil uses DB.
	BackgroundDB        *sql.DB
	Logger              logging.Logger
	FoghornPool         *foghornclient.FoghornPool
	QuartermasterClient *qmclient.GRPCClient
	NavigatorClient     *navigator.Client
	PurserClient        *purserclient.GRPCClient
	// TenantErasers erase a closed account in the other services, by service
	// name. A service without one keeps erasure requests open.
	TenantErasers map[string]TenantEraser
	// TenantOutsideErasers erase a closed account in the outside systems, by the
	// name in the erasure registry.
	TenantOutsideErasers map[string]TenantOutsideEraser
	// TenantBillingAddresses is Purser, which knows where billing mail went.
	TenantAddressSources map[string]TenantAddressSource
	ListmonkClient       *listmonk.Client
	DecklogClient        *decklogclient.BatchedClient
	TokenHasher          *events.TokenHasher
	// ElectedJobs records the media authority sweep election and finished
	// sweeps in the elected-job store. Nil records nothing.
	ElectedJobs *electedjob.Reporter
	// DomainEventsCommitted wakes the domain event relay after a transaction
	// that may have enqueued domain events commits; nil leaves delivery to
	// the relay's poll.
	DomainEventsCommitted func()
	ClusterURLs           *clusterurls.Resolver
	DefaultMailingListID  int
	Metrics               *ServerMetrics
	// Auth config for gRPC interceptor
	ServiceToken         string
	ServiceTokenAccepted string
	JWTSecret            []byte
	MetadataPolicy       middleware.ServiceTokenMetadataPolicy
	// FieldEncryptionKey is independent from JWT signing and is the only key
	// used for new encrypted application fields. Previous keys and JWTSecret are
	// read-only migration inputs.
	FieldEncryptionKeyID    string
	FieldEncryptionKey      []byte
	FieldEncryptionPrevious map[string][]byte
	FieldEncryptionLegacy   [][]byte
	DestinationPolicy       restream.DestinationPolicy
	// PlaybackWebhookAllowPrivate admits private playback-auth webhook
	// receivers; Foghorn must be configured the same way.
	PlaybackWebhookAllowPrivate bool
	// Bot protection
	TurnstileSecretKey string
	TurnstileFailOpen  bool
	// Password reset token signing
	PasswordResetSecret []byte
	// SystemTenantID is the deployment's Quartermaster-owned system tenant.
	// The zero value means the reserved tenants.SystemTenantID.
	SystemTenantID                  uuid.UUID
	MediaAuthoritySigningKeyID      string
	MediaAuthoritySigningPrivateKey ed25519.PrivateKey
	MediaAuthoritySealRecipients    sharedauthority.SealRecipientSet
	CertFile                        string
	KeyFile                         string
	AllowInsecure                   bool
	// Settings returns the current request-time settings. Handlers call it
	// per request, so values follow an env-file reload.
	Settings func() RuntimeSettings
	// Workers runs the server's background workers; the process stops them before it closes DB. Nil gives the
	// server a set of its own that nothing stops.
	Workers *fwserver.Workers
}

// RuntimeSettings are the operator settings handlers read while serving a
// request rather than once at startup.
type RuntimeSettings struct {
	// JWTSecret signs session and Mist admin session tokens.
	JWTSecret []byte
	// Branding is the account email presentation. Its WebAppURL is also the
	// base of account email links, the device approval page, and the wallet
	// sign-in challenge URI.
	Branding              config.EmailBranding
	DeviceVerificationURL string
	PlatformRootDomain    string
	BrandDomain           string
	// Development permits an HTTP loopback wallet sign-in origin.
	Development  bool
	SMTPHost     string
	SMTPPort     string
	SMTPUser     string
	SMTPPassword string
	FromEmail    string
	FromName     string
	// SMTPAllowInsecure permits an SMTP server without STARTTLS.
	SMTPAllowInsecure bool
}

// rootDomain returns PLATFORM_ROOT_DOMAIN, falling back to BRAND_DOMAIN.
func (r RuntimeSettings) rootDomain() string {
	if domain := strings.TrimSpace(r.PlatformRootDomain); domain != "" {
		return domain
	}
	return strings.TrimSpace(r.BrandDomain)
}

// settings returns the current request-time settings, or the zero value for a
// server built without a settings source.
func (s *CommodoreServer) settings() RuntimeSettings {
	if s.runtimeSettings == nil {
		return RuntimeSettings{}
	}
	return s.runtimeSettings()
}

// NewCommodoreServer creates a new Commodore gRPC server
func NewCommodoreServer(cfg CommodoreServerConfig) *CommodoreServer {
	tv := newTurnstileVerifier(cfg.TurnstileSecretKey)

	legacyFieldKeys := legacyFieldEncryptionSecrets(cfg.JWTSecret, cfg.FieldEncryptionPrevious, cfg.FieldEncryptionLegacy)
	fe, err := fieldcrypt.NewFieldKeyring(cfg.FieldEncryptionKeyID, cfg.FieldEncryptionKey, cfg.FieldEncryptionPrevious, legacyFieldKeys, "push-target-uri")
	if err != nil {
		cfg.Logger.WithError(err).Fatal("Failed to configure push-target field encryption keyring")
	}
	// Separate purpose for playback webhook secrets so HKDF key isolation
	// prevents cross-feature key reuse if one purpose is ever compromised.
	pwe, err := fieldcrypt.NewFieldKeyring(cfg.FieldEncryptionKeyID, cfg.FieldEncryptionKey, cfg.FieldEncryptionPrevious, legacyFieldKeys, "playback-webhook-secret")
	if err != nil {
		cfg.Logger.WithError(err).Fatal("Failed to derive playback webhook field encryption key")
	}
	// Separate purpose for pull-input source URIs (HKDF isolation as above).
	// Bootstrap reconciler must derive with the SAME purpose string.
	pse, err := fieldcrypt.NewFieldKeyring(cfg.FieldEncryptionKeyID, cfg.FieldEncryptionKey, cfg.FieldEncryptionPrevious, legacyFieldKeys, "pull-source-uri")
	if err != nil {
		cfg.Logger.WithError(err).Fatal("Failed to derive pull source URI field encryption key")
	}

	srv := &CommodoreServer{
		db:                       cfg.DB,
		backgroundDB:             cfg.BackgroundDB,
		sessionGeoIP:             cfg.SessionGeoIP,
		logger:                   cfg.Logger,
		foghornPool:              cfg.FoghornPool,
		quartermasterClient:      cfg.QuartermasterClient,
		navigatorClient:          cfg.NavigatorClient,
		purserClient:             cfg.PurserClient,
		mediaAuthorityKeyID:      strings.TrimSpace(cfg.MediaAuthoritySigningKeyID),
		mediaAuthorityPrivateKey: append(ed25519.PrivateKey(nil), cfg.MediaAuthoritySigningPrivateKey...),
		mediaAuthorityRecipients: cfg.MediaAuthoritySealRecipients,
		listmonkClient:           cfg.ListmonkClient,
		decklogClient:            cfg.DecklogClient,
		electedJobs:              cfg.ElectedJobs,
		erasers:                  cfg.TenantErasers,
		outsideErasers:           cfg.TenantOutsideErasers,
		addressSources:           cfg.TenantAddressSources,
		tokenHasher:              cfg.TokenHasher,
		domainEventsCommitted:    cfg.DomainEventsCommitted,
		clusterURLs:              cfg.ClusterURLs,
		assetViewToken:           cfg.ServiceToken,
		defaultMailingListID:     cfg.DefaultMailingListID,
		metrics:                  cfg.Metrics,
		turnstileValidator:       tv,
		lookupMX:                 net.DefaultResolver.LookupMX,
		turnstileFailOpen:        cfg.TurnstileFailOpen,
		passwordResetSecret:      cfg.PasswordResetSecret,
		systemTenantID:           cfg.SystemTenantID,
		fieldEncryptor:           fe,
		playbackWebhookEncryptor: pwe,
		pullSourceEncryptor:      pse,
		destinationPolicy:        cfg.DestinationPolicy,
		webhookDestinationPolicy: restream.WebhookDestinationPolicy(cfg.PlaybackWebhookAllowPrivate),
		importDestinationPolicy:  restream.PublicDestinationPolicy(),
		runtimeSettings:          cfg.Settings,
		routeCache:               make(map[string]*clusterRoute),
		routeCacheTTL:            5 * time.Minute,
		registerAnswerTime:       time.Second,
		foghornCandidateNext:     make(map[string]int),
	}
	// Keep these interface fields genuinely nil when an optional dependency
	// client could not be constructed. A typed nil stored in an interface would
	// make mediaAuthorityEnabled report true and panic in the reconciler.
	if cfg.QuartermasterClient != nil {
		srv.authorityTenantSource = cfg.QuartermasterClient
		srv.placementInventorySource = cfg.QuartermasterClient
	}
	if cfg.PurserClient != nil {
		srv.streamAdmissionBilling = cfg.PurserClient
		srv.authorityBillingSource = cfg.PurserClient
		srv.authorityCommercialSource = cfg.PurserClient
		srv.cardFingerprints = cfg.PurserClient
	}
	return srv
}

func legacyFieldEncryptionSecrets(jwtSecret []byte, previous map[string][]byte, explicit [][]byte) [][]byte {
	legacy := make([][]byte, 0, len(previous)+len(explicit)+1)
	legacy = append(legacy, jwtSecret)
	legacy = append(legacy, explicit...)
	keyIDs := make([]string, 0, len(previous))
	for keyID := range previous {
		keyIDs = append(keyIDs, keyID)
	}
	sort.Strings(keyIDs)
	for _, keyID := range keyIDs {
		legacy = append(legacy, previous[keyID])
	}
	return legacy
}

// resolveClusterRouteForTenant returns the tenant's cached route, building it
// when absent or expired.
//
// The build is collapsed per tenant for the same reason the admission refresh
// is, and more so: it fans out to Quartermaster, Purser, and one Foghorn
// discovery per cluster in the route. At expiry every concurrent request for
// that tenant would otherwise repeat all of it.
func (s *CommodoreServer) resolveClusterRouteForTenant(ctx context.Context, tenantID string) (*clusterRoute, error) {
	if route, ok := s.freshCachedClusterRoute(tenantID); ok {
		return route, nil
	}

	if s.quartermasterClient == nil {
		return nil, status.Error(codes.Unavailable, "quartermaster not available for cluster routing")
	}

	// DoChan, not Do: the shared build must not die with whichever caller
	// happened to lead it. See resolveAdmissionRouteForTenant.
	shared := s.routeBuild.DoChan(tenantID, func() (any, error) {
		// A follower that joined just as the leader finished would otherwise
		// trigger a second identical build.
		if route, ok := s.freshCachedClusterRoute(tenantID); ok {
			return route, nil
		}
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), routeBuildTimeout)
		defer cancel()
		return s.buildClusterRoute(buildCtx, tenantID)
	})

	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case result := <-shared:
		if result.Err != nil {
			return nil, result.Err
		}
		route, ok := result.Val.(*clusterRoute)
		if !ok {
			return nil, status.Error(codes.Internal, "cluster route build returned an unexpected type")
		}
		return route, nil
	}
}

// routeBuildTimeout bounds the shared route build, which is detached from any
// one caller's deadline. It is longer than the admission refresh's because the
// build additionally runs Foghorn discovery per cluster.
const routeBuildTimeout = 15 * time.Second

func (s *CommodoreServer) freshCachedClusterRoute(tenantID string) (*clusterRoute, bool) {
	s.routeCacheMu.RLock()
	defer s.routeCacheMu.RUnlock()
	route, ok := s.routeCache[tenantID]
	if !ok || time.Since(route.resolvedAt) >= s.routeCacheTTL {
		return nil, false
	}
	return route, true
}

func (s *CommodoreServer) buildClusterRoute(ctx context.Context, tenantID string) (*clusterRoute, error) {
	resp, allowedClasses, err := s.loadAdmissionRouteInputs(ctx, tenantID, "cluster routing")
	if err != nil {
		return nil, err
	}
	admissionPeers := filterPeersByPolicy(resp.GetClusterPeers(), allowedClasses)
	routingPeers := filterHealthyPeers(admissionPeers)

	route := &clusterRoute{
		clusterID:               resp.GetClusterId(),
		foghornAddr:             resp.GetFoghornGrpcAddr(),
		clusterSlug:             resp.GetClusterSlug(),
		baseURL:                 resp.GetBaseUrl(),
		clusterName:             resp.GetClusterName(),
		officialClusterID:       resp.GetOfficialClusterId(),
		officialClusterSlug:     resp.GetOfficialClusterSlug(),
		officialBaseURL:         resp.GetOfficialBaseUrl(),
		officialClusterName:     resp.GetOfficialClusterName(),
		officialFoghornGrpcAddr: resp.GetOfficialFoghornGrpcAddr(),
		foghornAddrsByCluster:   make(map[string][]string),
		clusterPeers:            routingPeers,
		admissionPeers:          admissionPeers,
		tenantResourceLimits:    resp.GetTenantResourceLimits(),
		resolvedAt:              time.Now(),
		admissionResolvedAt:     time.Now(),
	}
	if officialClusterID, allowPlatformShared, _, ok := s.currentTenantServePolicy(ctx, tenantID); ok {
		route.officialClusterID = officialClusterID
		route.allowPlatformShared = allowPlatformShared
		route.servePolicyResolved = true
	}
	filterOfficialClusterByAdmission(route)
	for _, cid := range routeClusterIDs(route) {
		discovered := s.discoverFoghornAddrs(ctx, cid)
		route.foghornAddrsByCluster[cid] = dedupeAddrs(append(foghornCandidatesFromRoute(route, cid), discovered...)...)
	}
	normalizeClusterRoute(route)

	// Unconditional, unlike an admission refresh: this resolved every field
	// rather than patching two of them, and singleflight means no second build
	// for this tenant ran alongside it.
	s.routeCacheMu.Lock()
	s.routeCache[tenantID] = route
	s.routeCacheMu.Unlock()

	return route, nil
}

// admissionRouteFreshness bounds how stale peer health and plan entitlement may
// be when they gate a publish.
//
// The route cache exists for addresses and slugs, which change rarely; a
// cluster's health and a tenant's plan do not. Served at route-cache age, a
// cluster that has degraded stays admissible and one that has recovered stays
// rejected for minutes, and a plan change lands just as late. Admission
// re-resolves those two facts on its own, much shorter, clock.
const admissionRouteFreshness = 15 * time.Second

// resolveAdmissionRouteForTenant returns a route whose peer sets are fresh
// enough to decide admission. The static parts stay cached.
//
// Refreshes are collapsed per tenant: when an entry ages out, every concurrent
// admission would otherwise issue its own Quartermaster and Purser lookups for
// the same answer.
func (s *CommodoreServer) resolveAdmissionRouteForTenant(ctx context.Context, tenantID string) (*clusterRoute, error) {
	route, err := s.resolveClusterRouteForTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if time.Since(route.admissionResolvedAt) <= admissionRouteFreshness {
		return route, nil
	}

	// The shared lookup runs on a bounded context of its own, not on whichever
	// caller happened to arrive first: with Do the leader's context is the one
	// captured, so its cancellation would abort the lookup every follower is
	// waiting on. DoChan lets each caller stop waiting when its own context
	// ends, while the shared work continues for the others.
	shared := s.admissionRefresh.DoChan(tenantID, func() (any, error) {
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), admissionRefreshTimeout)
		defer cancel()
		return s.refreshAdmissionRoute(refreshCtx, tenantID, route)
	})

	select {
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	case result := <-shared:
		if result.Err != nil {
			return nil, result.Err
		}
		refreshed, ok := result.Val.(*clusterRoute)
		if !ok {
			return nil, status.Error(codes.Internal, "admission route refresh returned an unexpected type")
		}
		return refreshed, nil
	}
}

// admissionRefreshTimeout bounds the shared admission lookup. It is detached
// from any one caller's deadline, so it needs its own.
const admissionRefreshTimeout = 500 * time.Millisecond

func (s *CommodoreServer) refreshAdmissionRoute(ctx context.Context, tenantID string, route *clusterRoute) (*clusterRoute, error) {
	if s.quartermasterClient == nil {
		return nil, status.Error(codes.Unavailable, "quartermaster not available for cluster routing")
	}

	resp, allowedClasses, err := s.loadAdmissionRouteInputs(ctx, tenantID, "cluster routing refresh")
	if err != nil {
		return nil, err
	}

	// Copy rather than mutate: the cached route is shared with in-flight
	// readers, and a torn peer slice would be worse than a stale one.
	refreshed := *route
	refreshed.admissionPeers = filterPeersByPolicy(resp.GetClusterPeers(), allowedClasses)
	refreshed.clusterPeers = filterHealthyPeers(refreshed.admissionPeers)
	refreshed.officialClusterID = resp.GetOfficialClusterId()
	refreshed.officialClusterSlug = resp.GetOfficialClusterSlug()
	refreshed.officialBaseURL = resp.GetOfficialBaseUrl()
	refreshed.officialClusterName = resp.GetOfficialClusterName()
	refreshed.officialFoghornGrpcAddr = resp.GetOfficialFoghornGrpcAddr()
	filterOfficialClusterByAdmission(&refreshed)
	refreshed.tenantResourceLimits = resp.GetTenantResourceLimits()
	if officialClusterID, allowPlatformShared, _, ok := s.currentTenantServePolicy(ctx, tenantID); ok {
		refreshed.officialClusterID = officialClusterID
		refreshed.allowPlatformShared = allowPlatformShared
		refreshed.servePolicyResolved = true
	} else {
		refreshed.allowPlatformShared = false
		refreshed.servePolicyResolved = false
	}
	refreshed.admissionResolvedAt = time.Now()

	return s.installRefreshedAdmissionRoute(tenantID, route, &refreshed), nil
}

// filterOfficialClusterByAdmission prevents Quartermaster's convenience
// fields from bypassing the same entitlement filter applied to cluster peers.
// The official identity is admission authority, not an independent fallback.
func filterOfficialClusterByAdmission(route *clusterRoute) {
	if route == nil || route.officialClusterID == "" || findPeerByClusterID(route.admissionPeers, route.officialClusterID) != nil {
		return
	}
	route.officialClusterID = ""
	route.officialClusterSlug = ""
	route.officialBaseURL = ""
	route.officialClusterName = ""
	route.officialFoghornGrpcAddr = ""
}

// loadAdmissionRouteInputs resolves independent routing and billing-tier facts
// concurrently under the caller's single operation budget. Neither authority
// is a fallback for the other: admission needs both, and any failure denies the
// refresh without caching a partial decision.
func (s *CommodoreServer) loadAdmissionRouteInputs(ctx context.Context, tenantID, routingStage string) (*quartermasterpb.ClusterRoutingResponse, map[string]struct{}, error) {
	var (
		routing        *quartermasterpb.ClusterRoutingResponse
		allowedClasses map[string]struct{}
	)
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		resp, err := s.quartermasterClient.GetClusterRouting(groupCtx, &quartermasterpb.GetClusterRoutingRequest{TenantId: tenantID})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return err
			}
			return status.Errorf(codes.Unavailable, "%s failed: %v", routingStage, err)
		}
		routing = resp
		return nil
	})
	group.Go(func() error {
		classes, err := s.allowedClusterClassesForTenant(groupCtx, tenantID)
		if err != nil {
			return err
		}
		allowedClasses = classes
		return nil
	})
	if err := group.Wait(); err != nil {
		return nil, nil, err
	}
	return routing, allowedClasses, nil
}

// installRefreshedAdmissionRoute publishes a refreshed route only over the
// exact entry the refresh started from, and returns the route the caller should
// use.
//
// Two things can have happened while the lookups ran. Another refresh may have
// finished first, in which case overwriting would replace current health with
// older state and stamp it fresh for another window. Or a failed dial may have
// deliberately evicted the entry — reinserting the route it just invalidated
// would undo that. In both cases the cache is left alone and the caller simply
// uses this result.
func (s *CommodoreServer) installRefreshedAdmissionRoute(tenantID string, from, refreshed *clusterRoute) *clusterRoute {
	s.routeCacheMu.Lock()
	defer s.routeCacheMu.Unlock()

	current, ok := s.routeCache[tenantID]
	if !ok {
		// Deliberately evicted while this refresh ran; do not reinsert.
		return refreshed
	}
	if current != from {
		// Something replaced the entry: a newer full-route build, or another
		// refresh. It wins outright rather than on timestamp — these stamp
		// completion, not when Quartermaster and Purser produced the snapshot,
		// so a slow reader of old state can finish last and look newer.
		return current
	}
	s.routeCache[tenantID] = refreshed
	return refreshed
}

// allowedClusterClassesForTenant resolves which cluster classes a tenant's
// plan permits.
//
// A Purser *failure* is not a free tier. Returning the free set on a transport
// error would silently demote a paying tenant, and because the caller caches
// the resulting route, that demotion would stick for the cache TTL and surface
// as CLUSTER_NOT_ENTITLED — a permanent-looking denial produced by a transient
// blip. Errors propagate instead, so the caller can fail closed as transient.
//
// A tenant with no subscription is a real answer, not a failure: Purser's
// bounded admission response returns tier level zero for that case.
func (s *CommodoreServer) allowedClusterClassesForTenant(ctx context.Context, tenantID string) (map[string]struct{}, error) {
	free := map[string]struct{}{"platform_official": {}}
	// Purser not wired up at all is a deployment shape (dev stacks), not a
	// failed lookup.
	if s.purserClient == nil {
		return free, nil
	}
	admission, err := s.purserClient.GetTenantAdmissionStatus(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "tenant admission lookup failed: %v", err)
	}
	if admission == nil {
		return free, nil
	}
	out := map[string]struct{}{"platform_official": {}}
	switch level := admission.GetTierLevel(); {
	case level >= 4:
		out["third_party_marketplace"] = struct{}{}
		out["tenant_private"] = struct{}{}
	case level >= 2:
		out["third_party_marketplace"] = struct{}{}
	}
	return out, nil
}

func findPeerByClusterID(peers []*clusterpeerpb.TenantClusterPeer, clusterID string) *clusterpeerpb.TenantClusterPeer {
	for _, p := range peers {
		if p != nil && p.GetClusterId() == clusterID {
			return p
		}
	}
	return nil
}

func streamOriginRegionForRoute(route *clusterRoute, activeClusterID string) string {
	if route == nil {
		return ""
	}
	clusterID := strings.TrimSpace(activeClusterID)
	if clusterID == "" {
		clusterID = route.clusterID
	}
	if clusterID == "" {
		return ""
	}
	if peer := findPeerByClusterID(route.clusterPeers, clusterID); peer != nil {
		return peer.GetRegionId()
	}
	return ""
}

func filterPeersByPolicy(peers []*clusterpeerpb.TenantClusterPeer, allowedClasses map[string]struct{}) []*clusterpeerpb.TenantClusterPeer {
	if len(peers) == 0 {
		return peers
	}
	out := make([]*clusterpeerpb.TenantClusterPeer, 0, len(peers))
	for _, peer := range peers {
		if peer == nil || !peer.GetAccessActive() || peer.GetSubscriptionStatus() != "active" {
			continue
		}
		if expiry := peer.GetAccessExpiresAt(); expiry != nil && !expiry.AsTime().After(time.Now()) {
			continue
		}
		class := strings.ToLower(strings.TrimSpace(peer.GetClusterClass()))
		switch peer.GetAccessSource() {
		case clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OWNER,
			clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OPERATOR_OVERRIDE:
		case clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PRIVATE_INVITE:
			// Invites are valid provenance only for private capacity. This is a
			// consumer-side backstop against legacy or forged rows attempting to
			// relabel marketplace access and skip its billing-tier policy.
			if class != "tenant_private" {
				continue
			}
		case clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PLATFORM_TIER,
			clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION:
			if _, ok := allowedClasses[class]; !ok {
				continue
			}
		default:
			continue
		}
		out = append(out, peer)
	}
	return out
}

func filterHealthyPeers(peers []*clusterpeerpb.TenantClusterPeer) []*clusterpeerpb.TenantClusterPeer {
	if len(peers) == 0 {
		return peers
	}
	out := make([]*clusterpeerpb.TenantClusterPeer, 0, len(peers))
	for _, peer := range peers {
		if peer != nil && peerIsHealthy(peer) {
			out = append(out, peer)
		}
	}
	return out
}

func peerIsHealthy(peer *clusterpeerpb.TenantClusterPeer) bool {
	return peer != nil && strings.EqualFold(strings.TrimSpace(peer.GetHealthStatus()), "healthy")
}

func clusterAdmissionPeer(route *clusterRoute, clusterID string) (*clusterpeerpb.TenantClusterPeer, commodorepb.StreamKeyRejectionReason) {
	if route == nil {
		return nil, commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED
	}
	peer := findPeerByClusterID(route.admissionPeers, clusterID)
	if peer == nil {
		return nil, commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED
	}
	if !canOwnLiveIngest(peer.GetClusterType()) {
		return peer, commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH
	}
	if !peerIsHealthy(peer) {
		return peer, commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY
	}
	return peer, commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_UNSPECIFIED
}

const (
	processLifecycleLive        = "live"
	processLifecycleDVR         = "dvr"
	processLifecycleClip        = "clip"
	processLifecycleDVRFinalize = "dvr_finalize"
	processLifecycleVOD         = "vod"
)

func normalizeProcessLifecycle(lifecycle string) string {
	switch strings.TrimSpace(strings.ToLower(lifecycle)) {
	case processLifecycleLive:
		return processLifecycleLive
	case processLifecycleDVR:
		return processLifecycleDVR
	case processLifecycleClip:
		return processLifecycleClip
	case processLifecycleDVRFinalize:
		return processLifecycleDVRFinalize
	case processLifecycleVOD:
		return processLifecycleVOD
	default:
		return processLifecycleLive
	}
}

func validProcessLifecycle(lifecycle string) bool {
	switch strings.TrimSpace(strings.ToLower(lifecycle)) {
	case processLifecycleLive, processLifecycleDVR, processLifecycleClip, processLifecycleDVRFinalize, processLifecycleVOD:
		return true
	default:
		return false
	}
}

func processConfigColumn(lifecycle string) string {
	switch normalizeProcessLifecycle(lifecycle) {
	case processLifecycleDVR:
		return "processes_dvr"
	case processLifecycleClip:
		return "processes_clip"
	case processLifecycleDVRFinalize:
		return "processes_dvr_finalize"
	case processLifecycleVOD:
		return "processes_vod"
	default:
		return "processes_live"
	}
}

func tierProcessesForLifecycle(tier *purserpb.BillingTier, lifecycle string) string {
	switch normalizeProcessLifecycle(lifecycle) {
	case processLifecycleDVR:
		return tier.GetProcessesDvr()
	case processLifecycleClip:
		return tier.GetProcessesClip()
	case processLifecycleDVRFinalize:
		return tier.GetProcessesDvrFinalize()
	case processLifecycleVOD:
		return tier.GetProcessesVod()
	default:
		return tier.GetProcessesLive()
	}
}

// resolveProcessesJSON returns the MistServer process config JSON for a
// lifecycle. Resolution order: per-stream override → tenant override (if tier
// allows) → tier default. streamID may be empty for tenant-scoped lookups.
func (s *CommodoreServer) resolveProcessesJSON(ctx context.Context, tenantID, streamID, clusterID, lifecycle string) string {
	processesJSON, err := s.resolveProcessesJSONStrict(ctx, tenantID, streamID, clusterID, lifecycle)
	if err != nil {
		logRequestFailure(ctx, s.logger.WithFields(map[string]any{
			"tenant_id": tenantID, "stream_id": streamID, "lifecycle": lifecycle,
		}), err, logging.WarnLevel, "Using available processing policy after lookup failure")
		if processesJSON != "" {
			return processesJSON
		}
		return "[]"
	}
	return processesJSON
}

// resolveProcessesJSONStrict reports a Purser failure instead of degrading to
// an empty process list. A connected response can degrade for one request; a
// signed authority cannot, because the empty list would be what every cell
// holds until the stream is next published.
func (s *CommodoreServer) resolveProcessesJSONStrict(ctx context.Context, tenantID, streamID, clusterID, lifecycle string) (string, error) {
	return s.resolveProcessesJSONWithLadder(ctx, tenantID, streamID, clusterID, lifecycle, "")
}

func (s *CommodoreServer) resolveProcessesJSONWithLadder(ctx context.Context, tenantID, streamID, clusterID, lifecycle, assetLadder string) (resolved string, resolveErr error) {
	if s.purserClient == nil {
		return "[]", nil
	}
	lifecycle = normalizeProcessLifecycle(lifecycle)

	// Get tenant's subscription → tier. Every stream of a tenant asks the same two
	// questions, twice each (live and DVR), so authority compiles claimed together
	// share the answers.
	subResp, err := memoizedCompileInput(ctx, "subscription\x00"+tenantID, func() (*purserpb.GetSubscriptionResponse, error) {
		return s.purserClient.GetSubscription(ctx, tenantID)
	})
	if err != nil {
		logRequestFailure(ctx, s.logger.WithField("tenant_id", tenantID), err, logging.WarnLevel, "Failed to get subscription for process config")
		return "", fmt.Errorf("load subscription for process config: %w", err)
	}
	sub := subResp.GetSubscription()
	if sub == nil {
		return "[]", nil
	}

	tier, err := memoizedCompileInput(ctx, "billing_tier\x00"+sub.GetTierId(), func() (*purserpb.BillingTier, error) {
		return s.purserClient.GetBillingTier(ctx, sub.GetTierId())
	})
	if err != nil {
		logRequestFailure(ctx, s.logger.WithField("tier_id", sub.GetTierId()), err, logging.WarnLevel, "Failed to get billing tier for process config")
		return "", fmt.Errorf("load billing tier for process config: %w", err)
	}

	processesJSON := tierProcessesForLifecycle(tier, lifecycle)
	tierDerived := true

	// Per-stream override always wins: operator-supplied bootstrap policy
	// (stream_processing_config) must not be silently dropped by a tier
	// flag, otherwise an operator-owned mist_native stream's thumbnails-only
	// policy can be ignored when the system tenant tier isn't marked
	// customizable. Tenant-wide override (tenant_processing_config) stays
	// gated on tier.processing_customizable so paid-tier features cannot be
	// opted into by tenants on a locked tier.
	// Overrides are validated at the read boundary too, not only on write: a
	// stale/manually-edited/migrated row could hold a config that bypasses
	// encodeProcessPolicy (e.g. a Livepeer process with no usable
	// target_profiles). An invalid override is skipped so the next source (tenant
	// override, then the catalog tier default) applies, rather than serving a bad
	// config straight to MistServer.
	validOverride := func(override string) bool {
		if override == "" {
			return false
		}
		if err := mist.ValidateProcessConfigShape(override); err != nil {
			s.logger.WithError(err).Warn("Ignoring invalid persisted process override; falling back to next source")
			return false
		}
		return true
	}
	var overrideLookupErr error
	defer func() {
		resolveErr = errors.Join(resolveErr, overrideLookupErr)
		// A tenant-wide fallback cannot confirm a stream-specific live video choice.
		if overrideLookupErr != nil && lifecycle == "live" && streamID == "" {
			resolved = mist.StripLiveVideoRenditions(resolved)
		}
	}()
	if streamID != "" {
		override, err := s.getStreamProcessingOverride(ctx, tenantID, streamID, lifecycle)
		overrideLookupErr = errors.Join(overrideLookupErr, err)
		if validOverride(override) {
			processesJSON = override
			tierDerived = false
		} else if tier.GetFeatures().GetProcessingCustomizable() {
			tenantOverride, err := s.getTenantProcessingOverride(ctx, tenantID, lifecycle)
			overrideLookupErr = errors.Join(overrideLookupErr, err)
			if validOverride(tenantOverride) {
				processesJSON = tenantOverride
				tierDerived = false
			}
		}
	} else if tier.GetFeatures().GetProcessingCustomizable() {
		override, err := s.getTenantProcessingOverride(ctx, tenantID, lifecycle)
		overrideLookupErr = errors.Join(overrideLookupErr, err)
		if validOverride(override) {
			processesJSON = override
			tierDerived = false
		}
	}

	if processesJSON == "" || processesJSON == "[]" {
		return "[]", nil
	}

	// Connected callers retain the entitled base policy on transient choice failures.
	// Signed authority compilation still rejects the accompanying error.
	fallback := mist.ApplyAudioChannelPolicy(mist.NormalizeProcessConfigSelectors(processesJSON))
	if lifecycle == "live" {
		fallback = mist.LiveThumbsInconsequential(mist.BoundLiveProcessRestarts(fallback))
	}
	var streamChoice string
	liveVideoABR := "INHERIT"
	if streamID != "" && (lifecycle == "live" || (tierDerived && mist.HasTranscodeProcesses(processesJSON))) {
		choices, err := commodoredb.New(s.db).GetStreamProcessingChoices(ctx, commodoredb.GetStreamProcessingChoicesParams{ID: streamID, TenantID: tenantID})
		if err != nil {
			if lifecycle == "live" {
				fallback = mist.StripLiveVideoRenditions(fallback)
			}
			return fallback, fmt.Errorf("load stream processing choices: %w", err)
		}
		streamChoice, liveVideoABR = choices.TranscodeLadder, choices.LiveVideoAbr
		if lifecycle == "live" && liveVideoABR == "OFF" {
			return mist.StripLiveVideoRenditions(fallback), nil
		}
	}
	if tierDerived && mist.HasTranscodeProcesses(processesJSON) && len(tier.GetTranscodeLadders()) > 0 {
		choice := streamChoice
		if assetLadder != "" {
			choice = assetLadder
		}
		var tenantLadder string
		if _, allowed := allowedTranscodeLadder(tier, choice); !allowed {
			var err error
			tenantLadder, err = s.tenantTranscodeLadder(ctx, tenantID)
			if err != nil {
				return fallback, err
			}
		}
		ladder, err := s.resolveTranscodeLadder(tier, tenantID, streamID, choice, tenantLadder)
		if err != nil {
			return fallback, err
		}
		processesJSON, err = applyTranscodeLadder(processesJSON, ladder)
		if err != nil {
			return fallback, err
		}
	}
	if lifecycle == "live" && liveVideoABR == "OFF" {
		processesJSON = mist.StripLiveVideoRenditions(processesJSON)
	}

	// Livepeer entries carry no hardcoded_broadcasters — Foghorn fills the
	// broadcaster list from its cluster's Livepeer gateway instances at
	// cache/dispatch time.
	normalized := mist.ApplyAudioChannelPolicy(mist.NormalizeProcessConfigSelectors(processesJSON))
	if lifecycle == "live" {
		normalized = mist.LiveThumbsInconsequential(mist.BoundLiveProcessRestarts(normalized))
	}
	return normalized, nil
}

// getStreamProcessingOverride checks commodore.stream_processing_config for a
// per-stream override. Returns "" when no row exists or the column is NULL.
func (s *CommodoreServer) getStreamProcessingOverride(ctx context.Context, tenantID, streamID, lifecycle string) (string, error) {
	row, err := commodoredb.New(s.db).GetStreamProcessingOverrides(ctx, commodoredb.GetStreamProcessingOverridesParams{StreamID: streamID, TenantID: tenantID})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).WithFields(logging.Fields{"tenant_id": tenantID, "stream_id": streamID, "lifecycle": lifecycle}).Warn("Stream processing override lookup failed; using fallback")
			return "", err
		}
		return "", nil
	}
	return processingOverrideForLifecycle(
		lifecycle, row.ProcessesLive, row.ProcessesDvr, row.ProcessesClip,
		row.ProcessesDvrFinalize, row.ProcessesVod,
	), nil
}

// getTenantProcessingOverride checks commodore.tenant_processing_config for a tenant override.
func (s *CommodoreServer) getTenantProcessingOverride(ctx context.Context, tenantID, lifecycle string) (string, error) {
	row, err := commodoredb.New(s.db).GetTenantProcessingOverrides(ctx, tenantID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).WithFields(logging.Fields{"tenant_id": tenantID, "lifecycle": lifecycle}).Warn("Tenant processing override lookup failed; using fallback")
			return "", err
		}
		return "", nil
	}
	return processingOverrideForLifecycle(
		lifecycle, row.ProcessesLive, row.ProcessesDvr, row.ProcessesClip,
		row.ProcessesDvrFinalize, row.ProcessesVod,
	), nil
}

func processingOverrideForLifecycle(lifecycle string, live, dvr, clip, dvrFinalize, vod string) string {
	var override string
	switch normalizeProcessLifecycle(lifecycle) {
	case processLifecycleDVR:
		override = dvr
	case processLifecycleClip:
		override = clip
	case processLifecycleDVRFinalize:
		override = dvrFinalize
	case processLifecycleVOD:
		override = vod
	default:
		override = live
	}
	if strings.TrimSpace(override) == "null" {
		return ""
	}
	return override
}

// resolveFoghornForTenant returns a Foghorn gRPC client for the tenant's cluster.
// Delegates to resolveClusterRouteForTenant for routing, then dials via pool.
// On any failure, evicts the cached route and retries once with a fresh lookup.
func (s *CommodoreServer) resolveFoghornForTenant(ctx context.Context, tenantID string) (*foghornclient.GRPCClient, *clusterRoute, error) {
	resolveAndDial := func() (*foghornclient.GRPCClient, *clusterRoute, error) {
		route, err := s.resolveClusterRouteForTenant(ctx, tenantID)
		if err != nil {
			return nil, nil, err
		}

		candidates := foghornCandidatesFromRoute(route, route.clusterID)
		addr := s.nextFoghornAddr(route.clusterID, candidates)
		if addr == "" {
			return nil, route, status.Errorf(codes.Unavailable, "no foghorn registered for cluster %s", route.clusterID)
		}

		client, err := s.foghornPool.GetOrCreate(foghornPoolKey(route.clusterID, addr), addr)
		if err != nil {
			return nil, route, status.Errorf(codes.Unavailable, "foghorn connection failed for cluster %s: %v", route.clusterID, err)
		}
		return client, route, nil
	}

	client, route, err := resolveAndDial()
	if err == nil {
		return client, route, nil
	}
	if len(tenantID) == 0 {
		return nil, nil, err
	}

	s.routeCacheMu.Lock()
	delete(s.routeCache, tenantID)
	s.routeCacheMu.Unlock()

	client, route, retryErr := resolveAndDial()
	if retryErr == nil {
		return client, route, nil
	}
	return nil, nil, retryErr
}

// resolveFoghornForCluster returns a Foghorn gRPC client for a specific cluster,
// looking up the address from the tenant's cached routing data.
// Used for artifact operations where origin_cluster_id may differ from primary.
func (s *CommodoreServer) resolveFoghornForCluster(ctx context.Context, clusterID, tenantID string) (*foghornclient.GRPCClient, error) {
	route, err := s.resolveClusterRouteForTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	candidates := foghornCandidatesFromRoute(route, clusterID)
	addr := s.nextFoghornAddr(clusterID, candidates)
	if addr == "" {
		// Evict cache and retry once — Foghorn may have been assigned since last fill
		s.routeCacheMu.Lock()
		delete(s.routeCache, tenantID)
		s.routeCacheMu.Unlock()

		route, err = s.resolveClusterRouteForTenant(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		candidates = foghornCandidatesFromRoute(route, clusterID)
		addr = s.nextFoghornAddr(clusterID, candidates)
	}

	if addr == "" {
		return nil, status.Errorf(codes.NotFound,
			"no foghorn address for cluster %s (tenant %s has access to %d clusters)",
			clusterID, tenantID, len(route.clusterPeers))
	}

	client, err := s.foghornPool.GetOrCreate(foghornPoolKey(clusterID, addr), addr)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "foghorn connection failed for cluster %s: %v", clusterID, err)
	}
	return client, nil
}

// resolveAddrFromRoute looks up a Foghorn address for clusterID within cached route data.
func resolveAddrFromRoute(route *clusterRoute, clusterID string) string {
	if route.clusterID == clusterID && route.foghornAddr != "" {
		return route.foghornAddr
	}
	if route.officialClusterID == clusterID && route.officialFoghornGrpcAddr != "" {
		return route.officialFoghornGrpcAddr
	}
	for _, peer := range route.clusterPeers {
		if peer.ClusterId == clusterID && peer.FoghornGrpcAddr != "" {
			return peer.FoghornGrpcAddr
		}
	}
	return ""
}

// resolveFoghornForContent resolves a Foghorn client using the content_id (playback_id
// or internal_name). Used by public endpoints where no tenant context is available.
// Looks up the stream to find its active_ingest_cluster_id for a direct pool hit,
// falling back to tenant-based routing with the stream's tenant_id.
// Returns codes.NotFound (non-CB-tripping) when the content doesn't exist.
func (s *CommodoreServer) resolveFoghornForContent(ctx context.Context, contentID string) (*foghornclient.GRPCClient, *clusterRoute, error) {
	if contentID == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "content_id required")
	}
	if s.db == nil {
		return nil, nil, status.Error(codes.Unavailable, "content routing authority is unavailable")
	}

	queries := commodoredb.New(s.db)
	// deleted_at IS NULL: a soft-deleted (two-phase deletion-pending) stream must not resolve for serving.
	streamRoute, err := queries.GetStreamRouteByPlaybackID(ctx, contentID)
	tenantID := sql.NullString{String: streamRoute.TenantID, Valid: streamRoute.TenantID != ""}
	activeClusterID := streamRoute.ActiveIngestClusterID

	if errors.Is(err, sql.ErrNoRows) {
		// Try internal_name lookup (content_id may be "live+<name>")
		name := strings.TrimPrefix(contentID, "live+")
		internalRoute, internalErr := queries.GetStreamRouteByInternalName(ctx, name)
		err = internalErr
		tenantID = sql.NullString{String: internalRoute.TenantID, Valid: internalRoute.TenantID != ""}
		activeClusterID = internalRoute.ActiveIngestClusterID
	}

	if errors.Is(err, sql.ErrNoRows) {
		var found bool
		found, tenantID, activeClusterID, err = s.resolveArtifactRouteForContent(ctx, contentID)
		if !found && err == nil {
			err = sql.ErrNoRows
		}
	}

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, status.Errorf(codes.NotFound, "content %q not found", contentID)
	}
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "database error resolving content: %v", err)
	}

	// Direct pool hit via active_ingest_cluster_id (set by ValidateStreamKey at ingest time)
	if activeClusterID.Valid && activeClusterID.String != "" {
		if client, ok := s.foghornPool.Get(foghornPoolKey(activeClusterID.String, "")); ok {
			return client, &clusterRoute{clusterID: activeClusterID.String}, nil
		}
		if tenantID.Valid && tenantID.String != "" {
			if client, clusterErr := s.resolveFoghornForCluster(ctx, activeClusterID.String, tenantID.String); clusterErr == nil {
				return client, &clusterRoute{clusterID: activeClusterID.String}, nil
			}
		}
	}

	// Fall back to tenant-based routing (populates pool for next time)
	if !tenantID.Valid || tenantID.String == "" {
		return nil, nil, status.Error(codes.NotFound, "content has no tenant association")
	}
	client, route, err := s.resolveFoghornForTenant(ctx, tenantID.String)
	if err != nil {
		return nil, nil, err
	}
	return client, route, nil
}

// resolveFoghornForStreamKey resolves a Foghorn client from the ingest stream
// key: it honours an active ingest lease, and otherwise falls back to the
// placement of the tenant that owns the key — not the caller's.
func (s *CommodoreServer) resolveFoghornForStreamKey(ctx context.Context, streamKey string) (*foghornclient.GRPCClient, *clusterRoute, error) {
	if streamKey == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "stream_key required")
	}

	// Freshness is computed by the database, in the same clock domain that
	// writes and expires the claim.
	streamRoute, err := commodoredb.New(s.db).GetStreamRouteByKey(ctx, commodoredb.GetStreamRouteByKeyParams{
		StreamKey: streamKey, Column2: int64(activeIngestLease.Seconds()),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, status.Error(codes.NotFound, "stream key not found")
	}
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "database error resolving stream key: %v", err)
	}

	// The placement field is a lease, not a permanent route. Once it expires,
	// resolve through the tenant route rather than pinning endpoint discovery to
	// a cluster that no longer ingests the stream.
	//
	// While it holds, though, it is authoritative: that cluster owns ingest and
	// any other cluster would reject the publish as a duplicate. So a failure to
	// reach it is transient, not a reason to hand back a different cluster's
	// endpoint that we already know the publisher cannot use.
	tenantID := streamRoute.TenantID
	activeClusterID := streamRoute.ActiveIngestClusterID
	if activeClusterID.Valid && activeClusterID.String != "" && streamRoute.LeaseFresh {
		leasedClusterID := activeClusterID.String
		if client, ok := s.foghornPool.Get(foghornPoolKey(leasedClusterID, "")); ok {
			return client, &clusterRoute{clusterID: leasedClusterID}, nil
		}
		if tenantID == "" {
			return nil, nil, status.Errorf(codes.Unavailable,
				"stream holds an active ingest lease on cluster %s but its tenant is unknown", leasedClusterID)
		}
		client, clusterErr := s.resolveFoghornForCluster(ctx, leasedClusterID, tenantID)
		if clusterErr != nil {
			return nil, nil, status.Errorf(codes.Unavailable,
				"ingest is leased to cluster %s, which could not be resolved: %v", leasedClusterID, clusterErr)
		}
		return client, &clusterRoute{clusterID: leasedClusterID}, nil
	}

	// Fall back to tenant-based routing (populates pool for next time)
	if tenantID == "" {
		return nil, nil, status.Error(codes.NotFound, "stream key has no tenant association")
	}
	client, route, err := s.resolveFoghornForTenant(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	return client, route, nil
}

func (s *CommodoreServer) resolveArtifactRouteForContent(ctx context.Context, contentID string) (bool, sql.NullString, sql.NullString, error) {
	row, err := commodoredb.New(s.db).GetArtifactRouteByContent(ctx, contentID)
	tenantID := sql.NullString{String: row.TenantID, Valid: row.TenantID != ""}
	clusterID := sql.NullString{String: row.ClusterID, Valid: row.ClusterID != ""}
	if errors.Is(err, sql.ErrNoRows) {
		return false, tenantID, clusterID, nil
	}
	if err != nil {
		return false, tenantID, clusterID, status.Errorf(codes.Internal, "database error resolving artifact content: %v", err)
	}
	return true, tenantID, clusterID, nil
}

func clusterInPeers(peers []*clusterpeerpb.TenantClusterPeer, clusterID string) bool {
	for _, p := range peers {
		if p.ClusterId == clusterID {
			return true
		}
	}
	return false
}

func canOwnLiveIngest(clusterType string) bool {
	return models.ClusterTypeCanOwnLiveIngest(strings.ToLower(strings.TrimSpace(clusterType)))
}

func firstLiveIngestPeer(peers []*clusterpeerpb.TenantClusterPeer) *clusterpeerpb.TenantClusterPeer {
	for _, peer := range peers {
		if peer != nil && canOwnLiveIngest(peer.GetClusterType()) {
			return peer
		}
	}
	return nil
}

// liveIngestClusterID answers which media cluster a publish for this stream
// belongs to.
//
// A caller that named a cluster is speaking for the cluster it runs, and that
// answer stands (subject to entitlement) — a Foghorn handling the stream knows
// where it landed better than any recorded column. Only when nothing was named
// does the recorded ingest lease decide, and only while it is fresh: the
// publisher is mid-session on that cluster, so routing a reconnect to the
// tenant's default instead would hand them an endpoint PUSH_REWRITE refuses as
// a duplicate. With no lease and no declaration, the cluster the stream last
// ingested on decides while the route still offers it for live ingest: that is
// the origin and outage owner the stream's signed authority carries
// (liveStreamAuthorityOrigin). Otherwise the tenant's route decides.
func liveIngestClusterID(route *clusterRoute, requestedClusterID string, leasedClusterID sql.NullString, leaseFresh sql.NullBool, lastIngestClusterID string) string {
	if requestedClusterID == "" && leaseFresh.Valid && leaseFresh.Bool && leasedClusterID.Valid {
		if leased := strings.TrimSpace(leasedClusterID.String); leased != "" {
			return leased
		}
	}
	if last := strings.TrimSpace(lastIngestClusterID); requestedClusterID == "" && last != "" {
		if sticky := resolveLiveIngestClusterID(route, last); sticky != "" {
			return sticky
		}
	}
	return resolveLiveIngestClusterID(route, requestedClusterID)
}

func resolveLiveIngestClusterID(route *clusterRoute, requestedClusterID string) string {
	if route == nil {
		return requestedClusterID
	}

	if requestedClusterID != "" {
		if peer := findPeerByClusterID(route.clusterPeers, requestedClusterID); peer != nil && canOwnLiveIngest(peer.GetClusterType()) {
			return requestedClusterID
		}
		return ""
	}
	for _, candidate := range []string{route.clusterID, route.officialClusterID} {
		if peer := findPeerByClusterID(route.clusterPeers, candidate); peer != nil && canOwnLiveIngest(peer.GetClusterType()) {
			return candidate
		}
	}
	if peer := firstLiveIngestPeer(route.clusterPeers); peer != nil {
		return peer.GetClusterId()
	}
	return ""
}

func hasTenantResourceLimits(limits *tenantlimitspb.TenantResourceLimits) bool {
	return limits != nil && (limits.GetMaxStreams() > 0 || limits.GetMaxViewers() > 0)
}

func mergeTenantResourceLimits(base, override *tenantlimitspb.TenantResourceLimits) *tenantlimitspb.TenantResourceLimits {
	if !hasTenantResourceLimits(base) {
		if hasTenantResourceLimits(override) {
			return override
		}
		return nil
	}
	merged := &tenantlimitspb.TenantResourceLimits{
		MaxStreams: base.GetMaxStreams(),
		MaxViewers: base.GetMaxViewers(),
	}
	if override.GetMaxStreams() > 0 {
		merged.MaxStreams = override.GetMaxStreams()
	}
	if override.GetMaxViewers() > 0 {
		merged.MaxViewers = override.GetMaxViewers()
	}
	return merged
}

func mergeTenantResourceLimitsForCluster(base *tenantlimitspb.TenantResourceLimits, route *clusterRoute, clusterID string) *tenantlimitspb.TenantResourceLimits {
	if route == nil {
		return mergeTenantResourceLimits(base, nil)
	}
	override := route.tenantResourceLimits
	if peer := findPeerByClusterID(route.admissionPeers, strings.TrimSpace(clusterID)); peer != nil && hasTenantResourceLimits(peer.GetResourceLimits()) {
		override = peer.GetResourceLimits()
	}
	return mergeTenantResourceLimits(base, override)
}

// resolveFoghornForArtifact returns a Foghorn client routed to the artifact's
// origin cluster, or the tenant's primary cluster when the origin is unknown.
func (s *CommodoreServer) resolveFoghornForArtifact(ctx context.Context, tenantID, originClusterID string) (*foghornclient.GRPCClient, error) {
	if originClusterID == "" {
		client, _, err := s.resolveFoghornForTenant(ctx, tenantID)
		return client, err
	}
	return s.resolveFoghornForCluster(ctx, originClusterID, tenantID)
}

// ============================================================================
// INTERNAL SERVICE (Foghorn, Decklog → Commodore)
// ============================================================================

func requireServiceAuthentication(ctx context.Context, method string) error {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return status.Errorf(codes.PermissionDenied, "%s requires service authentication", method)
	}
	return nil
}

// ValidateStreamKey validates a stream key for RTMP ingest (called by Foghorn on PUSH_REWRITE)
func (s *CommodoreServer) ValidateStreamKey(ctx context.Context, req *commodorepb.ValidateStreamKeyRequest) (*commodorepb.ValidateStreamKeyResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		// Rolling-upgrade compatibility for an older Gateway that predates
		// CheckStreamKey. Preserve the old method name, but route interactive
		// callers through the tenant-hiding implementation instead of granting
		// the service-only cross-tenant lookup.
		return s.CheckStreamKey(ctx, req)
	}
	return s.validateStreamKey(ctx, req)
}

// CheckStreamKey is the JWT-safe validation surface. Clearing placement fields
// guarantees the shared implementation takes its identity-only early return.
func (s *CommodoreServer) CheckStreamKey(ctx context.Context, req *commodorepb.ValidateStreamKeyRequest) (*commodorepb.ValidateStreamKeyResponse, error) {
	tenantID := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
	if tenantID == "" {
		return nil, status.Error(codes.PermissionDenied, "CheckStreamKey requires tenant authentication")
	}
	// Resolve tenant ownership before returning any validity-specific reason.
	// API-token requests reach Commodore under the gateway's service credential,
	// but retain their trusted x-tenant-id metadata; auth type therefore cannot
	// be used as a bypass for this user-facing oracle.
	admission, lookupErr := commodoredb.New(s.db).GetStreamAdmissionByKey(ctx, req.GetStreamKey())
	if errors.Is(lookupErr, sql.ErrNoRows) || (lookupErr == nil && strings.TrimSpace(admission.TenantID) != tenantID) {
		return &commodorepb.ValidateStreamKeyResponse{
			Valid: false, Error: "invalid stream key",
			RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY,
		}, nil
	}
	if lookupErr != nil {
		return nil, status.Error(codes.Internal, "stream key validation unavailable")
	}
	safe := proto.CloneOf(req)
	safe.ClusterId = ""
	safe.ClaimToken = ""
	safe.NodeId, safe.ControlCellId = "", ""
	result, err := s.validateStreamKey(ctx, safe)
	if err != nil || result == nil {
		return result, err
	}
	if !result.GetValid() && result.GetRejectionReason() == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY {
		result.Error = "invalid stream key"
	}
	return result, nil
}

func (s *CommodoreServer) validateStreamKey(ctx context.Context, req *commodorepb.ValidateStreamKeyRequest) (*commodorepb.ValidateStreamKeyResponse, error) {
	streamKey := req.GetStreamKey()
	if streamKey == "" {
		return &commodorepb.ValidateStreamKeyResponse{
			Valid: false,
			Error: "stream_key required",
		}, nil
	}
	// A claim must have an owner. Declaring a cluster is what takes the
	// placement claim, so a caller that names one without naming the publisher
	// connection would take a claim nobody can give back: release is
	// owner-fenced, so an unowned claim can only expire, holding the stream's
	// placement for the rest of the lease window. Refused before any write.
	// Callers that name no cluster (the GraphQL/MCP key check) take no claim and
	// need no token.
	if strings.TrimSpace(req.GetClusterId()) != "" && strings.TrimSpace(req.GetClaimToken()) == "" {
		return nil, status.Error(codes.InvalidArgument, "claim_token is required when cluster_id is set")
	}

	if req.GetNodeId() != "" || req.GetControlCellId() != "" {
		if err := validatePublisherExecutionIdentity(req.GetNodeId(), req.GetControlCellId()); err != nil {
			return nil, err
		}
		if len(req.GetClaimToken()) > 64 || strings.TrimSpace(req.GetClaimToken()) != req.GetClaimToken() || strings.TrimSpace(req.GetClusterId()) == "" {
			return nil, status.Error(codes.InvalidArgument, "publisher execution requires a bounded claim and cluster")
		}
	}
	queries := commodoredb.New(s.db)
	admission, err := queries.GetStreamAdmissionByKey(ctx, streamKey)

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ValidateStreamKeyResponse{
			Valid:           false,
			Error:           "Invalid stream key",
			RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY,
		}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"stream_key": logging.RedactSecret(streamKey),
			"error":      err,
		}).Error("Database error validating stream key")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	if !admission.IsActive {
		if !s.onlyUserDeactivated(ctx, admission.TenantID) {
			return &commodorepb.ValidateStreamKeyResponse{
				Valid:           false,
				Error:           refusal.Suspended().Message,
				RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED,
			}, nil
		}
		return &commodorepb.ValidateStreamKeyResponse{
			Valid:           false,
			Error:           "User account is inactive",
			RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_USER_INACTIVE,
		}, nil
	}
	if admission.OperatorBlocked {
		return &commodorepb.ValidateStreamKeyResponse{
			Valid:           false,
			Error:           "This stream is blocked by the platform operator",
			RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED,
		}, nil
	}
	if normalizeIngestMode(admission.IngestMode) != "push" {
		return &commodorepb.ValidateStreamKeyResponse{
			Valid:           false,
			Error:           "This source mode does not accept push ingest",
			RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_NON_PUSH_MODE,
		}, nil
	}

	resp := &commodorepb.ValidateStreamKeyResponse{
		Valid:              true,
		UserId:             admission.UserID,
		TenantId:           admission.TenantID,
		InternalName:       admission.InternalName,
		IsRecordingEnabled: admission.IsRecordingEnabled.Bool,
		StreamId:           admission.ID,
		PlaybackId:         admission.PlaybackID,
	}

	// A request without a cluster is an identity-only key check. It is used to
	// scope Foghorn's open-session lookup and by the public validation tools;
	// neither caller needs tenant routing, billing/config snapshots, decrypted
	// push targets, process JSON, or a placement write.
	requestedClusterID := strings.TrimSpace(req.GetClusterId())
	if requestedClusterID == "" {
		return resp, nil
	}

	// Plan-aware cluster admission. The admission envelope is filtered by
	// allowedClusterClassesForTenant against the peer's cluster_class metadata,
	// but retains health state so an entitled unhealthy cluster can be
	// distinguished from an unentitled cluster.
	//
	// A route that will not resolve is a transient failure, not an admission:
	// falling through would let a direct RTMP/SRT/WHIP push bypass the
	// entitlement gate the resolver applies — and then claim the placement
	// lease on an unverified cluster — for as long as the control plane is
	// down. Unavailable instead, before any placement write.
	route, routeErr := s.resolveAdmissionRouteForTenant(ctx, admission.TenantID)
	if routeErr != nil {
		s.logger.WithError(routeErr).WithFields(logging.Fields{
			"tenant_id":  admission.TenantID,
			"cluster_id": requestedClusterID,
		}).Warn("ValidateStreamKey: cluster route lookup failed; failing closed as transient")
		return nil, status.Errorf(codes.Unavailable, "cluster route lookup failed: %v", routeErr)
	}
	{
		peer, rejectionReason := clusterAdmissionPeer(route, requestedClusterID)
		if rejectionReason == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED {
			s.logger.WithFields(logging.Fields{
				"tenant_id":  admission.TenantID,
				"cluster_id": requestedClusterID,
			}).Warn("ValidateStreamKey rejected: cluster not entitled or filtered by plan policy")
			return &commodorepb.ValidateStreamKeyResponse{
				Valid:           false,
				Error:           "Tenant not entitled to ingest cluster " + requestedClusterID,
				RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED,
			}, nil
		}
		if rejectionReason == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY {
			peerStatus := strings.TrimSpace(peer.GetHealthStatus())
			if peerStatus == "" {
				peerStatus = "unknown"
			}
			return &commodorepb.ValidateStreamKeyResponse{
				Valid:           false,
				Error:           "Ingest cluster " + requestedClusterID + " is " + peerStatus,
				RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY,
			}, nil
		}
		if rejectionReason == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH {
			return &commodorepb.ValidateStreamKeyResponse{
				Valid:           false,
				Error:           "Cluster " + requestedClusterID + " cannot own live ingest",
				RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH,
			}, nil
		}
	}

	// Get billing status via Purser gRPC (not direct DB access)
	// Rated ingest fails closed when billing authority is unavailable. This
	// still allows the Gateway's explicit onboarding/configuration operations,
	// but it never turns a provisioning gap or Purser outage into postpaid use.
	billingModel := "prepaid"
	var isSuspended bool
	isBalanceNegative := true
	var dvrPolicy *sharedpb.DVRPolicy
	var allowances []*meteringpb.MeterAllowance
	var tenantResourceLimits *tenantlimitspb.TenantResourceLimits
	var accountUnverified bool

	if s.streamAdmissionBilling != nil {
		billingStatus, err := s.streamAdmissionBilling.GetTenantBillingStatus(ctx, admission.TenantID)
		if err != nil {
			s.logger.WithFields(logging.Fields{
				"tenant_id": admission.TenantID,
				"error":     err,
			}).Warn("Failed to get billing status from Purser; rated ingest remains blocked")
		} else {
			billingModel = billingStatus.BillingModel
			isSuspended = billingStatus.IsSuspended
			if billingStatus.GetGrantExpired() {
				return &commodorepb.ValidateStreamKeyResponse{Valid: false, Error: "Operator grant has expired", RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_GRANT_EXPIRED}, nil
			}
			isBalanceNegative = billingStatus.IsBalanceNegative
			dvrPolicy = billingStatus.DvrPolicy
			allowances = billingStatus.Allowances
			tenantResourceLimits = billingStatus.GetTenantResourceLimits()
			accountUnverified = billingStatus.GetAccountUnverified()
		}
	}

	resp.BillingModel = billingModel
	resp.AccountUnverified = accountUnverified
	resp.IsSuspended = isSuspended
	resp.IsBalanceNegative = isBalanceNegative
	resp.DvrPolicy = dvrPolicy
	resp.Allowances = allowances
	resp.TenantResourceLimits = tenantResourceLimits

	if route, err := s.resolveClusterRouteForTenant(ctx, admission.TenantID); err == nil {
		resolvedOriginClusterID := liveIngestClusterID(route, req.GetClusterId(), sql.NullString{}, sql.NullBool{}, admission.LastIngestClusterID)
		resp.OriginClusterId = &resolvedOriginClusterID
		if route.officialClusterID != "" {
			resp.OfficialClusterId = &route.officialClusterID
		}
		resp.ClusterPeers = route.clusterPeers
		resp.AuthorityClusterPeers = route.admissionPeers
		resp.TenantResourceLimits = mergeTenantResourceLimitsForCluster(resp.TenantResourceLimits, route, requestedClusterID)
	}

	// Load enabled push targets for multistreaming. An unverified account
	// restreams nothing: its complete target set is empty until it verifies.
	pushTargetsComplete := true
	var pushRows []commodoredb.ListEnabledPushTargetsRow
	var pushErr error
	if !accountUnverified {
		pushRows, pushErr = queries.ListEnabledPushTargets(ctx, commodoredb.ListEnabledPushTargetsParams{
			StreamID: admission.ID, TenantID: admission.TenantID,
		})
	}
	if pushErr != nil {
		s.logger.WithError(pushErr).WithField("stream_id", admission.ID).Warn("Failed to load push targets")
		return nil, status.Error(codes.Unavailable, "push-target configuration unavailable")
	} else {
		for _, row := range pushRows {
			t := commodorepb.PushTargetInternal{
				Id: row.ID, Platform: row.Platform.String, Name: row.Name, TargetUri: row.TargetUri, VideoChoice: row.VideoChoice,
			}
			decrypted, decErr := s.fieldEncryptor.Decrypt(t.TargetUri)
			if decErr != nil {
				pushTargetsComplete = false
				s.observeFieldDecryptFailure("push_target_uri", t.TargetUri)
				s.logger.WithError(decErr).WithField("push_target_id", t.Id).Warn("Failed to decrypt target_uri")
				t.TargetUri = ""
				resp.PushTargets = append(resp.PushTargets, &t)
				continue
			}
			var dialable bool
			if t.TargetUri, dialable = s.dialableURI("push_target", t.Id, decrypted); dialable {
				resp.PushTargets = append(resp.PushTargets, &t)
			}
		}
	}
	resp.PushTargetsComplete = proto.Bool(pushTargetsComplete)

	// Resolve MistServer process config from tenant's billing tier
	processClusterID := ""
	if resp.OriginClusterId != nil {
		processClusterID = *resp.OriginClusterId
	}
	resp.ProcessesJson = s.resolveProcessesJSON(ctx, admission.TenantID, admission.ID, processClusterID, "live")
	resp.DvrProcessesJson = s.resolveProcessesJSON(ctx, admission.TenantID, admission.ID, processClusterID, "dvr")
	resp.DvrChapterMode, resp.DvrChapterIntervalSeconds = streamDVRChapterPolicy(admission.DvrChapterMode, admission.DvrChapterIntervalSeconds)

	// Track the media cluster this stream ingests on.
	//
	// Only a caller that names its ingest cluster claims placement. This RPC is
	// also used for plain key validation — the GraphQL and MCP validate tools,
	// and x402 resource resolution — which pass no cluster; deriving one from
	// the tenant's route would let a validation or payment lookup take the
	// 30-second lease and make the real ingest fail with DUPLICATE_INGEST on
	// another cluster. PUSH_REWRITE is the only push-ingest caller that names
	// its cluster and therefore claims through this RPC.
	// The value written is still the resolved origin (a Foghorn on a central
	// cluster records the media cluster ingest actually lands on); only the
	// decision to write at all is gated on the caller declaring one.
	activeIngestClusterID := ""
	if strings.TrimSpace(req.GetClusterId()) != "" {
		activeIngestClusterID = req.GetClusterId()
		if originClusterID := resp.GetOriginClusterId(); originClusterID != "" {
			activeIngestClusterID = originClusterID
		}
	}
	if activeIngestClusterID != "" {
		// The claim is stamped with its owner — the publisher connection that
		// took it — so a later release can prove the claim is its own.
		//
		// Same cluster is NOT the same owner. A second connection reaching this
		// cluster must not overwrite the live owner's token: it would then be
		// told it holds the claim, and its own rejection would hand back
		// placement belonging to the publisher that is actually streaming. So a
		// claim that is currently held may only be refreshed BY ITS OWNER;
		// anyone else has to wait for it to lapse, exactly as they would in
		// another cluster. A live claim naming no owner is not adoptable either
		// — every writer names one, so an unowned live claim is an anomaly, and
		// adopting it is how a rejected adopter would gain licence to release
		// somebody else's placement.
		//
		// The pre-state is captured in the same statement, under the row lock,
		// so claim_acquired can distinguish RESERVING a free claim from
		// REFRESHING one already held. Only a reservation may be released on
		// rejection: giving back a refresh would unpin the live session that
		// re-fired PUSH_REWRITE.
		claimToken := strings.TrimSpace(req.GetClaimToken())
		boundExecution := req.GetNodeId() != ""
		claim, claimErr := s.acquireCompatiblePublisherClaim(ctx, req, activeIngestClusterID, resp)
		if dvrpolicy.IsRecordingPolicyPending(claimErr) {
			return nil, claimErr
		}
		if errors.Is(claimErr, errPublisherExecutionAbandoned) {
			return &commodorepb.ValidateStreamKeyResponse{Valid: false, Error: "publisher execution abandoned"}, nil
		}
		if boundExecution && claimErr != nil && !errors.Is(claimErr, sql.ErrNoRows) {
			return nil, status.Errorf(codes.Unavailable, "publisher claim unavailable: %v", claimErr)
		}
		switch {
		case claimErr != nil && !errors.Is(claimErr, sql.ErrNoRows):
			s.logger.WithError(claimErr).WithField("stream_key", logging.RedactSecret(streamKey)).Warn("Failed to record ingest cluster")
		case claimErr == nil:
			resp.PublisherExecutionFenced = boundExecution
			if boundExecution {
				resp.PublisherLeaseEpoch = claim.PublisherLeaseEpoch
			}
			// Reserved rather than refreshed when nothing live held it, or when
			// the live claim was in another cluster's name or ownerless.
			reserved := !claim.PrevFresh ||
				claim.PrevCluster.String != activeIngestClusterID ||
				claim.PrevToken.String != claimToken
			resp.ClaimAcquired = reserved
		default:
			// Concurrent-claim guard: a live claim exists and it is not this
			// connection's. Single-active-ingest per stream is a hard
			// invariant, and the owner is what decides that — a second
			// publisher landing in the SAME cluster is just as much a
			// duplicate as one in a peer, and must be told so rather than
			// handed valid=true with no claim. Belt-and-suspenders to the
			// PeerChannel StreamAdvertisement broadcast (which surfaces the
			// same fact at federation cadence ~10s; this gate fires
			// synchronously at admission time).
			held, scanErr := queries.GetActiveIngestClaim(ctx, streamKey)
			if scanErr != nil {
				s.logger.WithError(scanErr).WithField("stream_key", logging.RedactSecret(streamKey)).Warn("ValidateStreamKey: active-ingest lookup failed; denying ambiguous claim")
				return &commodorepb.ValidateStreamKeyResponse{
					Valid:           false,
					Error:           "Stream placement is currently unavailable",
					RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_DUPLICATE_INGEST,
				}, nil
			}
			if held.ActiveIngestClusterID.Valid && held.ActiveIngestClusterID.String != "" && (boundExecution || held.ActiveIngestClaimID.String != claimToken) {
				where := "cluster " + held.ActiveIngestClusterID.String
				// The owner's token goes back only to its own cluster, the one
				// whose records can prove that owner's session has ended.
				heldToken := ""
				if held.ActiveIngestClusterID.String == activeIngestClusterID {
					where = "this cluster by another publisher"
					heldToken = held.ActiveIngestClaimID.String
				}
				s.logger.WithFields(logging.Fields{
					"stream_key":            logging.RedactSecret(streamKey),
					"requesting_cluster_id": activeIngestClusterID,
					"active_ingest_cluster": held.ActiveIngestClusterID.String,
				}).Warn("ValidateStreamKey rejected: duplicate ingest claim against a live claim held by another publisher")
				return &commodorepb.ValidateStreamKeyResponse{
					Valid:           false,
					Error:           "Stream is already ingesting on " + where,
					RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_DUPLICATE_INGEST,
					HeldClaimToken:  heldToken,
				}, nil
			}
			s.logger.WithFields(logging.Fields{
				"stream_key":        logging.RedactSecret(streamKey),
				"ingest_cluster_id": activeIngestClusterID,
			}).Debug("Skipped ingest cluster update: this connection already holds the claim")
		}
	}

	return resp, nil
}

// ResolveStreamContext returns the same materialization fact set as
// ValidateStreamKey, keyed by any of stream_id / playback_id / internal_name /
// stream_key. Unlike ValidateStreamKey it claims no ingest placement, which is
// what makes it usable for resolution rather than admission.
//
// Callers: Foghorn's managed-stream reconciler for ingest modes that bypass
// PUSH_REWRITE (notably mist_native); Foghorn's stream-registry hydrate on the
// live PLAY_REWRITE playback-resolve path, where it also supplies requires_auth
// and cluster_peers; and ingest-endpoint resolution (HTTP front door and gRPC),
// which uses the stream_key identifier.
//
// Admission semantics: closed and suspended tenants cannot resolve media; stream-key resolves
// also require an active user. Tenant-owned media resolves use cluster
// entitlement, suspension and balance. Foghorn enforces free-tier load and
// per-tenant caps in PUSH_REWRITE using the facts returned in the response. Those admission gates
// are INGEST-time admission concerns and
// do not apply to playback resolution, so the playback caller is unaffected;
// the playback-relevant gates (suspension, negative-balance) are already inside
// `admitted`. Widening *managed-stream* ownership to tenants still requires
// implementing those ingest gates (see cli/pkg/bootstrap/render.go:
// mistNativeStreamToRendered, which rejects non-system tenants) before relaxing
// the render-layer constraint.
func (s *CommodoreServer) ResolveStreamContext(ctx context.Context, req *commodorepb.ResolveStreamContextRequest) (*commodorepb.ResolveStreamContextResponse, error) {
	var (
		arg   string
		field string
		// A stream key is a publishing credential, not an identifier: it must
		// never reach a log line.
		identifierIsSecret bool
		// Only a publisher holds the stream key, so a resolve by key is asking
		// where to publish rather than reporting where a stream already landed.
		identifierIsPublishIntent bool
	)
	switch id := req.GetIdentifier().(type) {
	case *commodorepb.ResolveStreamContextRequest_StreamId:
		field, arg = "stream_id", id.StreamId
	case *commodorepb.ResolveStreamContextRequest_PlaybackId:
		field, arg = "playback_id", id.PlaybackId
	case *commodorepb.ResolveStreamContextRequest_InternalName:
		field, arg = "internal_name", id.InternalName
	case *commodorepb.ResolveStreamContextRequest_StreamKey:
		// Soft-deleted streams are excluded here: a stream key is held by the
		// publisher and outlives deletion in encoder configs, so a deleted
		// stream must stop accepting it. Matches ValidateStreamKey's lookup.
		field, arg = "stream_key", id.StreamKey
		identifierIsSecret = true
		identifierIsPublishIntent = true
	default:
		return nil, status.Error(codes.InvalidArgument, "identifier required (stream_id | playback_id | internal_name | stream_key)")
	}
	if arg == "" {
		return nil, status.Errorf(codes.InvalidArgument, "%s must be non-empty", field)
	}

	resolved, err := commodoredb.New(s.db).ResolveStreamContextByIdentifier(ctx, commodoredb.ResolveStreamContextByIdentifierParams{
		LeaseSeconds: int64(activeIngestLease.Seconds()), IdentifierKind: field, IdentifierValue: arg,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveStreamContextResponse{
			Admitted:        false,
			AdmissionReason: "stream not found",
			RejectionReason: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_INVALID_KEY,
		}, nil
	}
	if err != nil {
		loggedIdentifier := arg
		if identifierIsSecret {
			loggedIdentifier = "<redacted>"
		}
		s.logger.WithFields(logging.Fields{
			"identifier_field": field,
			"identifier_value": loggedIdentifier,
			"error":            err,
		}).Error("Database error resolving stream context")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	resp := &commodorepb.ResolveStreamContextResponse{
		StreamId:           resolved.ID,
		PlaybackId:         resolved.PlaybackID,
		InternalName:       resolved.InternalName,
		IngestMode:         resolved.IngestMode,
		TenantId:           resolved.TenantID,
		UserId:             resolved.UserID,
		IsRecordingEnabled: resolved.IsRecordingEnabled.Bool,
		RequiresAuth:       resolved.RequiresAuth,
	}

	// The identity stays in the response, so a session ending during the
	// suspension is still attributed to its tenant.
	if resolved.TenantSuspended {
		resp.Admitted = false
		resp.AdmissionReason = refusal.Suspended().Message
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED
		return resp, nil
	}
	if resolved.OperatorBlocked {
		resp.Admitted = false
		resp.AdmissionReason = "This stream is blocked by the platform operator"
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED
		return resp, nil
	}
	if identifierIsPublishIntent && !resolved.IsActive.Bool {
		resp.Admitted = false
		resp.AdmissionReason = "User account is inactive"
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_USER_INACTIVE
		return resp, nil
	}
	if identifierIsPublishIntent && normalizeIngestMode(resolved.IngestMode) != "push" {
		resp.Admitted = false
		resp.AdmissionReason = "This source mode does not accept push ingest"
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_NON_PUSH_MODE
		return resp, nil
	}

	// Cluster admission. Two caller shapes reach here.
	//
	// A caller that names a cluster is asserting where this stream is landing —
	// every Foghorn trigger, reconciler, and registry path, each speaking for
	// the cluster it runs. That named cluster is gated.
	//
	// A publish-intent resolve names nothing, because it cannot: it holds a
	// stream key and is asking where to publish. It is gated on the envelope
	// instead of on one cluster. Picking a cluster here and gating that would
	// reject a publisher whose default cluster is degraded while another
	// authorized cluster is healthy — the caller ranks across the whole
	// envelope, so admission has to ask the same question the caller will.
	// A publisher that already holds the stream is the exception: their
	// reconnect can only go back to the claiming cluster, so that one is gated.
	//
	// mist_native streams without allowed_cluster_ids name nothing and are not
	// publish-intent; they skip the gate and rely on placement scoping.
	//
	// Fail-closed-as-transient: whenever there is anything to gate, the route
	// MUST resolve so entitlement and health can be checked. A Quartermaster
	// blip returns codes.Unavailable, which callers treat as transient —
	// preserve existing applied state, do not newly Apply onto an unverified
	// cluster.
	requestedClusterID := strings.TrimSpace(req.GetClusterId())
	admissionClusterID := requestedClusterID
	var admissionRoute *clusterRoute
	if admissionClusterID != "" || identifierIsPublishIntent {
		route, routeErr := s.resolveAdmissionRouteForTenant(ctx, resolved.TenantID)
		if routeErr != nil {
			s.logger.WithError(routeErr).WithFields(logging.Fields{
				"tenant_id":  resolved.TenantID,
				"cluster_id": requestedClusterID,
			}).Warn("ResolveStreamContext: cluster route lookup failed; failing closed as transient")
			return nil, status.Errorf(codes.Unavailable, "cluster route lookup failed: %v", routeErr)
		}
		admissionRoute = route
		if admissionClusterID == "" && resolved.LeaseFresh && resolved.ActiveIngestClusterID.Valid {
			admissionClusterID = strings.TrimSpace(resolved.ActiveIngestClusterID.String)
		}

		if admissionClusterID != "" {
			peer, rejectionReason := clusterAdmissionPeer(route, admissionClusterID)
			if rejectionReason == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED {
				resp.Admitted = false
				resp.AdmissionReason = "Tenant not entitled to cluster " + admissionClusterID
				resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED
				return resp, nil
			}
			if rejectionReason == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY {
				peerStatus := strings.TrimSpace(peer.GetHealthStatus())
				if peerStatus == "" {
					peerStatus = "unknown"
				}
				resp.Admitted = false
				resp.AdmissionReason = "Cluster " + admissionClusterID + " is " + peerStatus
				resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY
				return resp, nil
			}
			if rejectionReason == commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH {
				resp.Admitted = false
				resp.AdmissionReason = "Cluster " + admissionClusterID + " cannot own live ingest"
				resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH
				return resp, nil
			}
		} else if len(route.admissionPeers) == 0 {
			// No cluster the tenant's plan permits at all.
			resp.Admitted = false
			resp.AdmissionReason = "Tenant is not entitled to any ingest cluster"
			resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_NOT_ENTITLED
			return resp, nil
		} else if firstLiveIngestPeer(route.admissionPeers) == nil {
			resp.Admitted = false
			resp.AdmissionReason = "Tenant has no entitled media cluster capable of live ingest"
			resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_CLASS_MISMATCH
			return resp, nil
		} else if firstLiveIngestPeer(route.clusterPeers) == nil {
			// Entitled, but nothing healthy to publish into. Reported as its
			// own reason: a degraded fleet is not a plan problem.
			resp.Admitted = false
			resp.AdmissionReason = "No healthy ingest cluster available for tenant"
			resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_CLUSTER_UNHEALTHY
			return resp, nil
		}
	}

	// Billing status: same Purser call ValidateStreamKey makes, but
	// fail-closed-as-transient instead of defaulting to postpaid/active.
	// ValidateStreamKey can tolerate Purser absence/blips because
	// PUSH_REWRITE admits on every encoder reconnect and re-evaluates; the
	// managed-stream reconciler runs every 30s on always-on streams and
	// must NOT keep a suspended/negative-balance tenant's stream alive
	// just because Purser was momentarily unreachable or wasn't wired up.
	// codes.Unavailable here maps to materializeTransient at the caller,
	// preserving any previously-applied state without committing fresh
	// state on unverified billing.
	if s.purserClient == nil {
		s.logger.WithField("tenant_id", resolved.TenantID).
			Warn("ResolveStreamContext: purser client not configured; failing closed as transient")
		return nil, status.Error(codes.Unavailable, "billing status: purser client not configured")
	}
	billingStatus, err := s.purserClient.GetTenantBillingStatus(ctx, resolved.TenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": resolved.TenantID,
			"error":     err,
		}).Warn("ResolveStreamContext: billing status lookup failed; failing closed as transient")
		return nil, status.Errorf(codes.Unavailable, "billing status lookup failed: %v", err)
	}
	resp.BillingModel = billingStatus.BillingModel
	resp.IsSuspended = billingStatus.IsSuspended
	resp.IsBalanceNegative = billingStatus.IsBalanceNegative
	resp.DvrPolicy = billingStatus.DvrPolicy
	resp.Allowances = billingStatus.Allowances
	resp.TenantResourceLimits = billingStatus.GetTenantResourceLimits()
	resp.AccountUnverified = billingStatus.GetAccountUnverified()

	// A live claim pins placement; see the field's contract. Populated
	// regardless of identifier, since every caller routes on the same fact.
	if resolved.LeaseFresh && resolved.ActiveIngestClusterID.Valid {
		if leased := strings.TrimSpace(resolved.ActiveIngestClusterID.String); leased != "" {
			resp.ActiveIngestClusterId = &leased
		}
	}

	// Routing fields (origin/official cluster, peers, resource-limit merge) —
	// same shape ValidateStreamKey returns.
	//
	// The admission route is reused when one was resolved. Looking it up again
	// would let the response route on a different envelope than the one that
	// passed the gate: an eviction between the two (a failed Foghorn dial does
	// that) makes the second lookup fail, and the response would otherwise be
	// admitted carrying no routing at all.
	route := admissionRoute
	if route == nil {
		if cached, err := s.resolveClusterRouteForTenant(ctx, resolved.TenantID); err == nil {
			route = cached
		}
	}
	if route != nil {
		resolvedOriginClusterID := liveIngestClusterID(
			route, requestedClusterID, resolved.ActiveIngestClusterID,
			sql.NullBool{Bool: resolved.LeaseFresh, Valid: true}, resolved.LastIngestClusterID,
		)
		resp.OriginClusterId = &resolvedOriginClusterID
		if route.officialClusterID != "" {
			resp.OfficialClusterId = &route.officialClusterID
		}
		resp.ClusterPeers = route.clusterPeers
		resp.AuthorityClusterPeers = route.admissionPeers
		limitClusterID := requestedClusterID
		if limitClusterID == "" {
			limitClusterID = resolvedOriginClusterID
		}
		resp.TenantResourceLimits = mergeTenantResourceLimitsForCluster(resp.TenantResourceLimits, route, limitClusterID)
	}

	// A publish-intent resolve that reached here without routing has nothing to
	// hand a publisher: the cluster that passed the gate could not be named.
	// Fail closed as transient rather than admit an unroutable publish.
	if identifierIsPublishIntent && strings.TrimSpace(resp.GetOriginClusterId()) == "" {
		return nil, status.Error(codes.Unavailable, "cluster routing unavailable for publish")
	}

	// Processes JSON via the same tier/override resolution path ValidateStreamKey
	// uses. Stream type is "live" for mist_native (it serves a live manifest).
	processClusterID := ""
	if resp.OriginClusterId != nil {
		processClusterID = *resp.OriginClusterId
	}
	resp.ProcessesJson = s.resolveProcessesJSON(ctx, resolved.TenantID, resolved.ID, processClusterID, "live")
	resp.DvrProcessesJson = s.resolveProcessesJSON(ctx, resolved.TenantID, resolved.ID, processClusterID, "dvr")
	resp.DvrChapterMode, resp.DvrChapterIntervalSeconds = streamDVRChapterPolicy(resolved.DvrChapterMode, resolved.DvrChapterIntervalSeconds)

	// Final admission decision: facts above were collected; now collapse the
	// billing gates that PUSH_REWRITE applies (lines 1092-1110 in
	// triggers/processor.go) into the admitted boolean. Free-tier-load and
	// per-tenant-cap remain caller-side because they require Foghorn's local
	// capacity state.
	switch {
	case billingStatus.GetGrantExpired():
		resp.Admitted = false
		resp.AdmissionReason = "Operator grant has expired"
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_GRANT_EXPIRED
	case resp.IsSuspended:
		resp.Admitted = false
		resp.AdmissionReason = "Tenant is suspended"
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED
	case resp.IsBalanceNegative:
		resp.Admitted = false
		resp.AdmissionReason = "This account has no prepaid credit left; add credit to go live"
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_BALANCE_NEGATIVE
	case resp.AccountUnverified && normalizeIngestMode(resolved.IngestMode) == "pull":
		// A pull source fetches media the platform then serves publicly; an
		// unverified account ingests by push only.
		resp.Admitted = false
		resp.AdmissionReason = grpcutil.AccountVerificationMessage(grpcutil.VerifiedPullSource)
		resp.RejectionReason = commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_ACCOUNT_UNVERIFIED
	default:
		resp.Admitted = true
	}

	return resp, nil
}

// ListManagedStreams returns every mist_native always_on stream whose single
// allowed source cluster includes the requested cluster_id. Foghorn's managed-
// stream reconciler calls this each tick to build desired state; per-stream
// admission/cache writes then go through ResolveStreamContext. Stable ordering
// by stream_id keeps reconciler diffs deterministic across calls.
func (s *CommodoreServer) ListManagedStreams(ctx context.Context, req *commodorepb.ListManagedStreamsRequest) (*commodorepb.ListManagedStreamsResponse, error) {
	clusterID := strings.TrimSpace(req.GetClusterId())
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	rows, err := commodoredb.New(s.db).ListManagedStreams(ctx, clusterID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"cluster_id": clusterID,
			"error":      err,
		}).Error("Database error listing managed streams")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	resp := &commodorepb.ListManagedStreamsResponse{}
	for _, dbRow := range rows {
		row := &commodorepb.ManagedStreamRow{
			StreamId: dbRow.StreamID, PlaybackId: dbRow.PlaybackID,
			InternalName: dbRow.InternalName, TenantId: dbRow.TenantID,
			IngestMode: dbRow.IngestMode, SourceSpec: dbRow.SourceSpec,
			SourceKind: dbRow.SourceKind, AlwaysOn: dbRow.AlwaysOn,
			PlacementCount: dbRow.PlacementCount, AllowedClusterIds: dbRow.AllowedClusterIds,
		}
		if row.PlacementCount <= 0 {
			row.PlacementCount = 1
		}
		resp.Streams = append(resp.Streams, row)
	}
	return resp, nil
}

// ListStreamMonitoring returns a tenant's streams with their per-stream
// Skipper monitoring toggle. Service-to-service (Skipper). Skipper keys its
// monitored set and scoped Periscope reads on stream_id (the public UUID =
// commodore.streams.id); internal_name is returned only for logging. The
// nullable column maps: NULL maps to INHERIT, TRUE maps to ON, FALSE to OFF.
func (s *CommodoreServer) ListStreamMonitoring(ctx context.Context, req *commodorepb.ListStreamMonitoringRequest) (*commodorepb.ListStreamMonitoringResponse, error) {
	if err := requireServiceAuthentication(ctx, "ListStreamMonitoring"); err != nil {
		return nil, err
	}
	tenantID := strings.TrimSpace(req.GetTenantId())
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	rows, err := commodoredb.New(s.db).ListStreamMonitoring(ctx, tenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Database error listing stream monitoring")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	resp := &commodorepb.ListStreamMonitoringResponse{}
	for _, dbRow := range rows {
		row := &commodorepb.StreamMonitoringRow{
			StreamId: dbRow.StreamID, InternalName: dbRow.InternalName,
			MonitoringToggle: monitoringToggleFromNullBool(dbRow.MonitoringEnabled),
		}
		resp.Streams = append(resp.Streams, row)
	}
	return resp, nil
}

// managedClaimToken is the owner a managed stream's placement claim is stamped
// with. Push ingest is owned by the publisher connection that took the claim;
// a managed stream has no connection, and its reconciler is the stream's single
// managed writer, so the stream itself is the owner. Namespaced so it can never
// collide with a Mist trigger UUID.
func managedClaimToken(streamID string) string { return "managed:" + streamID }

// pullClaimToken is the same idea for a pull stream, whose placement is written
// by its source resolver rather than by a publisher connection.
func pullClaimToken(streamID string) string { return "pull:" + streamID }

// RecordStreamActiveCluster updates commodore.streams.active_ingest_cluster_id
// for a managed stream. Mirrors the contended-update guard from
// ValidateStreamKey's push-ingest path so a stale claim cannot overwrite a
// fresh lease held by a different cluster.
func (s *CommodoreServer) RecordStreamActiveCluster(ctx context.Context, req *commodorepb.RecordStreamActiveClusterRequest) (*commodorepb.RecordStreamActiveClusterResponse, error) {
	// SERVICE-TOKEN ONLY: this mutates cluster placement from a caller-supplied stream_id + cluster_id. Only Foghorn
	// (service auth) records active ingest; a JWT caller must not steer placement.
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "RecordStreamActiveCluster requires service token auth")
	}
	streamID := strings.TrimSpace(req.GetStreamId())
	clusterID := strings.TrimSpace(req.GetClusterId())
	tenantID := strings.TrimSpace(req.GetTenantId())
	if streamID == "" || clusterID == "" || tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id, cluster_id and tenant_id required")
	}
	if !globalid.IsUUID(streamID) {
		return &commodorepb.RecordStreamActiveClusterResponse{}, nil
	}
	// Records ONLY active ingest placement — NOT thumbnail_serving_cluster_ids, whose sole writer is the service-fenced
	// RegisterStreamThumbnailServingCell (register-before-mint). Tenant-scoped per the repo tenant-filter rule.
	//
	// Ownership is the same invariant push ingest holds: a claim that is live may be refreshed only by the owner that
	// took it, so a managed reconciler cannot take over a push publisher's placement (nor another managed writer's) by
	// virtue of naming the same cluster. A managed placement is owned by its stream — the reconciler is that stream's
	// single managed writer — so the token is derived from the stream id rather than a connection.
	rows, err := commodoredb.New(s.db).RecordManagedStreamActiveCluster(ctx, commodoredb.RecordManagedStreamActiveClusterParams{
		ClusterID:    sql.NullString{String: clusterID, Valid: true},
		ClaimToken:   sql.NullString{String: managedClaimToken(streamID), Valid: true},
		StreamID:     streamID,
		TenantID:     tenantID,
		LeaseSeconds: int64(activeIngestLease.Seconds()),
	})
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"stream_id":  streamID,
			"cluster_id": clusterID,
		}).Error("RecordStreamActiveCluster: update failed")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &commodorepb.RecordStreamActiveClusterResponse{Updated: rows > 0}, nil
}

// RegisterStreamThumbnailServingCell durably records a media cluster as a thumbnail-serving cell for a LIVE stream,
// the fence Foghorn takes BEFORE minting a live-thumbnail upload URL. The update unions the cell into
// thumbnail_serving_cluster_ids and is fenced by `deleted_at IS NULL`, so it serializes with DeleteStream's soft-delete
// on the same row: a registration that commits first is included in the deletion's cleanup fan-out; if deletion wins,
// this matches zero rows and returns registered=false, and Foghorn refuses to mint (no orphan bytes). Idempotent — a
// re-register of an already-recorded cell on a live stream still matches the row (registered=true). Tenant-scoped.
func (s *CommodoreServer) RegisterStreamThumbnailServingCell(ctx context.Context, req *commodorepb.RegisterStreamThumbnailServingCellRequest) (*commodorepb.RegisterStreamThumbnailServingCellResponse, error) {
	// SERVICE-TOKEN ONLY: this mutates durable cleanup authority from a request-supplied tenant_id + cluster_id. The
	// shared gRPC server also accepts JWTs, so without this a JWT caller could poison a stream's ownership with a bogus
	// cluster and block deletion convergence. Only Foghorn (service auth) registers a serving cell.
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "RegisterStreamThumbnailServingCell requires service token auth")
	}
	streamID := strings.TrimSpace(req.GetStreamId())
	tenantID := strings.TrimSpace(req.GetTenantId())
	clusterID := strings.TrimSpace(req.GetClusterId())
	if streamID == "" || tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id, tenant_id and cluster_id required")
	}
	if !globalid.IsUUID(streamID) {
		return &commodorepb.RegisterStreamThumbnailServingCellResponse{}, nil
	}
	// Single UPDATE + RowsAffected so registration LINEARIZES with DeleteStream: a concurrent soft-delete either commits
	// first (this UPDATE's re-check sees deleted_at set → 0 rows → registered=false) or after (this appends the cell →
	// registered=true and the cell is in the deletion's cleanup fan-out). A split UPDATE-then-SELECT would race (the
	// UPDATE's EvalPlanQual re-check and the SELECT's statement snapshot can disagree under a concurrent delete). The
	// per-mint write frequency is bounded by Foghorn's registration cache, so re-writing updated_at on an
	// already-recorded cell is negligible. Tenant-scoped.
	rows, err := commodoredb.New(s.db).RegisterStreamThumbnailServingCell(ctx, commodoredb.RegisterStreamThumbnailServingCellParams{
		ClusterID: clusterID,
		StreamID:  streamID,
		TenantID:  tenantID,
	})
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"stream_id":  streamID,
			"cluster_id": clusterID,
		}).Error("RegisterStreamThumbnailServingCell: update failed")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &commodorepb.RegisterStreamThumbnailServingCellResponse{Registered: rows > 0}, nil
}

// ClearStreamActiveCluster clears commodore.streams.active_ingest_cluster_id
// for a managed stream once Foghorn has confirmed via heartbeat snapshot
// that Mist no longer has the config. expected_cluster_id guards against
// clobbering a fresher claim from a peer cluster — the column only
// transitions to NULL when the recorded value matches the caller.
func (s *CommodoreServer) ClearStreamActiveCluster(ctx context.Context, req *commodorepb.ClearStreamActiveClusterRequest) (*commodorepb.ClearStreamActiveClusterResponse, error) {
	// SERVICE-TOKEN ONLY: same reasoning as RecordStreamActiveCluster, whose
	// guard this mirrors. Clearing placement from caller-supplied identifiers
	// is a placement mutation, not a user operation.
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ClearStreamActiveCluster requires service token auth")
	}
	streamID := strings.TrimSpace(req.GetStreamId())
	expected := strings.TrimSpace(req.GetExpectedClusterId())
	tenantID := strings.TrimSpace(req.GetTenantId())
	if streamID == "" || expected == "" || tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id, expected_cluster_id and tenant_id required")
	}
	if !globalid.IsUUID(streamID) {
		return &commodorepb.ClearStreamActiveClusterResponse{}, nil
	}
	// Tenant-scoped per the repo tenant-filter rule, like the Record path, and
	// owner-fenced like every other release: a retract may only clear the
	// placement its own reconciler recorded. Without that, a delayed retract
	// arriving after a push publisher took the same cluster would clear that
	// publisher's claim.
	rows, err := commodoredb.New(s.db).ClearManagedStreamActiveCluster(ctx, commodoredb.ClearManagedStreamActiveClusterParams{
		StreamID:          streamID,
		TenantID:          tenantID,
		ExpectedClusterID: sql.NullString{String: expected, Valid: true},
		ClaimToken:        sql.NullString{String: managedClaimToken(streamID), Valid: true},
	})
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"stream_id":  streamID,
			"cluster_id": expected,
		}).Error("ClearStreamActiveCluster: update failed")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &commodorepb.ClearStreamActiveClusterResponse{Cleared: rows > 0}, nil
}

// maxActiveIngestPlacementSync bounds one sync's payload. A cluster with more
// live pushes than this syncs across several calls rather than issuing one
// unbounded UPDATE.
const maxActiveIngestPlacementSync = 500

// SyncActiveIngestPlacement re-asserts active_ingest_cluster_id for ordinary
// push ingest from the publisher liveness Foghorn holds, the way the
// managed-stream reconciler does for mist_native. Callers sync on a cadence
// inside the claim's lease window.
//
// renew applies the same contention rule PUSH_REWRITE applies: it refreshes a
// claim this cluster holds, and takes one only where the row holds none or
// holds one that has already lapsed. A fresh claim held by another cluster is
// never disturbed, so this cannot move a live publisher's placement; it can
// establish placement for one that has none.
//
// release is stricter: it clears only a claim this cluster still holds, so a
// close arriving after the publisher moved to a peer cannot unpin them.
func (s *CommodoreServer) SyncActiveIngestPlacement(ctx context.Context, req *commodorepb.SyncActiveIngestPlacementRequest) (*commodorepb.SyncActiveIngestPlacementResponse, error) {
	// SERVICE-TOKEN ONLY, as with every other placement mutation: the cluster,
	// tenant, and stream all come from the caller. The shared interceptor also
	// accepts JWTs, so without this a logged-in user could renew or release
	// any stream's ingest placement.
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "SyncActiveIngestPlacement requires service token auth")
	}
	clusterID := strings.TrimSpace(req.GetClusterId())
	if len(req.GetRenew())+len(req.GetRelease()) > maxActiveIngestPlacementSync {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d streams per sync", maxActiveIngestPlacementSync)
	}

	// Renewal is owner-fenced exactly like the direct claim: naming a cluster
	// is not proof of owning what is in it. A live claim may only be refreshed
	// by its owner; anything else must wait for it to lapse. Only an absent or
	// expired claim is acquirable, and then the renewing owner is stamped on it.
	//
	// The cluster comes from each entry, so one call can carry every cluster a
	// Foghorn serves — a call per cluster cannot re-assert a large fleet inside
	// one lease window.
	renewed, renewRefused, err := s.applyActiveIngestPlacement(ctx, clusterID, req.GetRenew(), true)
	if err != nil {
		return nil, err
	}

	// Release matches the OWNER as well as the cluster. Without that, an
	// attempt that never took the claim — a different node in this cluster, or
	// a Foghorn admitting from its validation cache while Commodore was down —
	// would clear a live publisher's placement.
	released, releaseRefused, err := s.applyActiveIngestPlacement(ctx, clusterID, req.GetRelease(), false)
	if err != nil {
		return nil, err
	}

	return &commodorepb.SyncActiveIngestPlacementResponse{
		Renewed:                int32(renewed),
		Released:               int32(released),
		RenewRefused:           renewRefused,
		ReleaseRefused:         releaseRefused,
		ExecutionFencesApplied: true,
	}, nil
}

// applyActiveIngestPlacement runs one placement statement over a batch. Every
// column is unnested as a tuple rather than passed as independent ANY() lists:
// with separate lists any tenant in the batch would match any internal name in
// it, and any entry would match any cluster.
//
// defaultClusterID fills in for entries that name no cluster, so a caller that
// only ever speaks for one still works unchanged.
func (s *CommodoreServer) applyActiveIngestPlacement(ctx context.Context, defaultClusterID string, streams []*commodorepb.ActiveIngestStream, renew bool) (int64, []*commodorepb.ActiveIngestStream, error) {
	tenantIDs := make([]string, 0, len(streams))
	internalNames := make([]string, 0, len(streams))
	claimTokens := make([]string, 0, len(streams))
	clusterIDs := make([]string, 0, len(streams))
	strictOwners := make([]bool, 0, len(streams))
	leaseEpochs := make([]int64, 0, len(streams))
	nodeIDs, cellIDs := make([]string, 0, len(streams)), make([]string, 0, len(streams))
	var executionKeys []string
	for _, stream := range streams {
		tenantID := strings.TrimSpace(stream.GetTenantId())
		internalName := strings.TrimSpace(stream.GetInternalName())
		claimToken := strings.TrimSpace(stream.GetClaimToken())
		clusterID := strings.TrimSpace(stream.GetClusterId())
		if clusterID == "" {
			clusterID = defaultClusterID
		}
		if tenantID == "" || internalName == "" {
			return 0, nil, status.Error(codes.InvalidArgument, "each stream requires tenant_id and internal_name")
		}
		if !globalid.IsUUID(tenantID) {
			return 0, nil, status.Error(codes.InvalidArgument, "each stream's tenant_id must be a UUID")
		}
		// Both halves are owner-fenced, and an empty token matches no owner, so
		// a tokenless entry could only ever be a caller trying to act on a claim
		// it cannot name. Refused rather than silently matching nothing.
		if claimToken == "" {
			return 0, nil, status.Error(codes.InvalidArgument, "each stream requires claim_token")
		}
		if clusterID == "" {
			return 0, nil, status.Error(codes.InvalidArgument, "each stream requires cluster_id (or a request-level default)")
		}
		if stream.GetPublisherLeaseEpoch() < 0 || (stream.GetPublisherLeaseEpoch() > 0 && (stream.GetNodeId() == "" || stream.GetControlCellId() == "")) {
			return 0, nil, status.Error(codes.InvalidArgument, "publisher lease epoch requires exact execution identity")
		}
		if stream.GetNodeId() != "" || stream.GetControlCellId() != "" {
			if err := validatePublisherExecutionIdentity(stream.GetNodeId(), stream.GetControlCellId()); err != nil {
				return 0, nil, err
			}
			if len(claimToken) > 64 {
				return 0, nil, status.Error(codes.InvalidArgument, "publisher execution token too long")
			}
			executionKeys = append(executionKeys, publisherLeaseExecutionKey(stream.GetControlCellId(), stream.GetNodeId(), claimToken))
		}
		nodeIDs = append(nodeIDs, stream.GetNodeId())
		cellIDs = append(cellIDs, stream.GetControlCellId())
		tenantIDs = append(tenantIDs, tenantID)
		internalNames = append(internalNames, internalName)
		claimTokens = append(claimTokens, claimToken)
		clusterIDs = append(clusterIDs, clusterID)
		strictOwners = append(strictOwners, stream.GetRequireExistingOwner())
		leaseEpochs = append(leaseEpochs, stream.GetPublisherLeaseEpoch())
	}
	if len(tenantIDs) == 0 {
		return 0, nil, nil
	}

	var (
		rows    int64
		refused []*commodorepb.ActiveIngestStream
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "begin placement sync: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "commit placement sync: %v", err) },
		func(tx *sql.Tx) error {
			var (
				refusedRows []commodoredb.ActiveIngestPlacementRefusal
				err         error
			)
			if len(executionKeys) > 0 {
				if lockErr := commodoredb.New(tx).LockPublisherLeaseExecutions(ctx, executionKeys); lockErr != nil {
					return lockErr
				}
			}
			rows, refusedRows, err = commodoredb.New(tx).ApplyActiveIngestPlacementBatch(ctx, commodoredb.ActiveIngestPlacementBatchParams{
				TenantIDs:     tenantIDs,
				InternalNames: internalNames,
				ClaimTokens:   claimTokens,
				ClusterIDs:    clusterIDs,
				StrictOwners:  strictOwners,
				LeaseEpochs:   leaseEpochs,
				NodeIDs:       nodeIDs, ControlCellIDs: cellIDs,
				LeaseSeconds: int64(activeIngestLease.Seconds()),
				Renew:        renew,
			})
			if err != nil {
				s.logger.WithError(err).WithFields(logging.Fields{
					"default_cluster_id": defaultClusterID,
					"streams":            len(tenantIDs),
				}).Error("SyncActiveIngestPlacement: update failed")
				return txStatus(status.Errorf(codes.Internal, "database error: %v", err), err)
			}
			refused = make([]*commodorepb.ActiveIngestStream, 0, len(refusedRows))
			for _, row := range refusedRows {
				refused = append(refused, &commodorepb.ActiveIngestStream{
					TenantId:     row.TenantID,
					InternalName: row.InternalName,
					ClaimToken:   row.ClaimToken,
					ClusterId:    row.ClusterID,
				})
			}
			return nil
		})
	if txErr != nil {
		return 0, nil, txErr
	}
	return rows, refused, nil
}

// ResolvePlaybackID resolves a playback ID to internal name for MistServer PLAY_REWRITE trigger
func (s *CommodoreServer) ResolvePlaybackID(ctx context.Context, req *commodorepb.ResolvePlaybackIDRequest) (*commodorepb.ResolvePlaybackIDResponse, error) {
	playbackID := req.GetPlaybackId()
	if playbackID == "" {
		return nil, status.Error(codes.InvalidArgument, "playback_id required")
	}

	// playback_id is globally UNIQUE (commodore.sql), so no tenant_id filter needed
	var stream commodoredb.ResolveStreamByPlaybackIDRow
	err := s.retryPostgres(ctx, func() error {
		var queryErr error
		stream, queryErr = commodoredb.New(s.db).ResolveStreamByPlaybackID(ctx, playbackID)
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "Stream not found")
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"playback_id": playbackID,
			"error":       err,
		}).Error("Database error resolving playback ID")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	resp := &commodorepb.ResolvePlaybackIDResponse{
		InternalName: stream.InternalName,
		TenantId:     stream.TenantID,
		PlaybackId:   playbackID,
		StreamId:     stream.ID,
		RequiresAuth: stream.RequiresAuth,
		IngestMode:   stream.IngestMode,
	}

	if route, err := s.resolveClusterRouteForTenant(ctx, stream.TenantID); err == nil {
		resp.OriginClusterId = &route.clusterID
		if route.officialClusterID != "" {
			resp.OfficialClusterId = &route.officialClusterID
		}
		resp.ClusterPeers = route.clusterPeers
		resp.AuthorityClusterPeers = route.admissionPeers
	}
	// Managed (mist_native) streams may be placed in a cluster other than the
	// tenant's default route; active_ingest_cluster_id is the verified-applied
	// source cluster recorded by Foghorn. When set, it overrides the tenant
	// default as origin so PLAY_REWRITE / federation / artifact attribution
	// follow the active source. Peers and official cluster stay tenant-routed.
	if stream.ActiveIngestClusterID.Valid && stream.ActiveIngestClusterID.String != "" {
		active := stream.ActiveIngestClusterID.String
		resp.OriginClusterId = &active
	}

	return resp, nil
}

// ResolveInternalName resolves an internal_name to tenant context for event enrichment
func (s *CommodoreServer) ResolveInternalName(ctx context.Context, req *commodorepb.ResolveInternalNameRequest) (*commodorepb.ResolveInternalNameResponse, error) {
	internalName := req.GetInternalName()
	if internalName == "" {
		return nil, status.Error(codes.InvalidArgument, "internal_name required")
	}

	// internal_name is globally UNIQUE (commodore.sql), so no tenant_id filter needed
	stream, err := commodoredb.New(s.db).ResolveStreamByInternalName(ctx, internalName)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "Stream not found")
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"error":         err,
		}).Error("Database error resolving internal name")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	resp := &commodorepb.ResolveInternalNameResponse{
		InternalName:        internalName,
		TenantId:            stream.TenantID,
		UserId:              stream.UserID,
		IsRecordingEnabled:  stream.IsRecordingEnabled.Bool,
		StreamId:            stream.ID,
		RequiresAuth:        stream.RequiresAuth,
		ServePolicyResolved: proto.Bool(false),
	}
	if route, err := s.resolveClusterRouteForTenant(ctx, stream.TenantID); err == nil {
		resp.ClusterPeers = route.clusterPeers
		resp.OriginClusterId = route.clusterID
	}
	// Source authorization must use the current signed policy rather than the
	// route-cache snapshot. A valid inactive/suspended authority resolves to an
	// explicit deny (resolved=true with no eligible clusters); missing, corrupt,
	// or expired authority remains unresolved and fails closed at Foghorn.
	if officialClusterID, allowPlatformShared, authorityPeers, ok := s.currentTenantServePolicy(ctx, stream.TenantID); ok {
		resp.ClusterPeers = authorityPeers
		resp.OfficialClusterId = officialClusterID
		resp.AllowPlatformSharedPlayback = allowPlatformShared
		resp.ServePolicyResolved = proto.Bool(true)
	}
	// Managed (mist_native) streams may be placed in a cluster other than the
	// tenant's default route; active_ingest_cluster_id is the verified-applied
	// source cluster recorded by Foghorn. When set, it is the authoritative
	// origin — federation/thumbnail/storage attribution must follow the
	// active source, not the tenant default. Peers stay tenant-routed.
	if stream.ActiveIngestClusterID.Valid && stream.ActiveIngestClusterID.String != "" {
		resp.OriginClusterId = stream.ActiveIngestClusterID.String
	}
	return resp, nil
}

// ResolvePullSourceByInternalName returns the configured upstream pull URI for a
// pull-mode stream, decrypted. Foghorn calls this from STREAM_SOURCE handling
// and /source origin selection for pull+<internal_name> streams.
func (s *CommodoreServer) ResolvePullSourceByInternalName(ctx context.Context, req *commodorepb.ResolvePullSourceByInternalNameRequest) (*commodorepb.ResolvePullSourceByInternalNameResponse, error) {
	if err := requireServiceAuthentication(ctx, "ResolvePullSourceByInternalName"); err != nil {
		return nil, err
	}
	internalName := req.GetInternalName()
	if internalName == "" {
		return nil, status.Error(codes.InvalidArgument, "internal_name required")
	}

	var source commodoredb.ResolvePullSourceByInternalNameRow
	err := s.retryPostgres(ctx, func() error {
		var queryErr error
		source, queryErr = commodoredb.New(s.db).ResolvePullSourceByInternalName(ctx, internalName)
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolvePullSourceByInternalNameResponse{Found: false}, nil
	}
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"error":         err,
		}).Error("Database error resolving pull source")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	if source.IngestMode != "pull" {
		// Stream exists but isn't a pull stream — refuse to leak any URI.
		return &commodorepb.ResolvePullSourceByInternalNameResponse{Found: false}, nil
	}
	if source.TenantSuspended || s.tenantAccountUnverified(ctx, source.TenantID) {
		// Disabled without its URI: the caller has nothing it could still dial.
		// An unverified account's pull source waits for verification.
		return &commodorepb.ResolvePullSourceByInternalNameResponse{
			Found: true, TenantId: source.TenantID, StreamId: source.ID,
		}, nil
	}

	sourceURI, err := s.pullSourceEncryptor.Decrypt(source.SourceUriEnc)
	if err != nil {
		s.observeFieldDecryptFailure("pull_source_uri", source.SourceUriEnc)
		s.logger.WithError(err).WithField("internal_name", internalName).Warn("Failed to decrypt pull source_uri")
		return nil, status.Error(codes.Internal, "failed to decrypt pull source")
	}
	sourceURI, dialable := s.dialableURI("pull_source", source.ID, sourceURI)

	return &commodorepb.ResolvePullSourceByInternalNameResponse{
		Found:             true,
		SourceUri:         sourceURI,
		Enabled:           source.Enabled && dialable,
		TenantId:          source.TenantID,
		StreamId:          source.ID,
		AllowedClusterIds: source.AllowedClusterIds,
	}, nil
}

func normalizeIngestMode(mode string) string {
	return strings.ToLower(strings.TrimSpace(mode))
}

func buildPullSourceView(rawURI string, enabled bool, class pullsource.Class, allowedClusterIDs []string) *commodorepb.PullSourceView {
	if rawURI == "" {
		return nil
	}
	return &commodorepb.PullSourceView{
		SourceUriRedacted: pullsource.Redact(rawURI),
		Enabled:           enabled,
		Class:             class.String(),
		AllowedClusterIds: allowedClusterIDs,
	}
}

func pullSourceEnabled(input *commodorepb.PullSourceInput) bool {
	if input == nil || input.Enabled == nil {
		return true
	}
	return input.GetEnabled()
}

// listPullSourceClusterCapabilities returns the edge clusters the tenant has
// current access to, and whether it may use private sources on each.
func (s *CommodoreServer) listPullSourceClusterCapabilities(ctx context.Context, tenantID string) ([]pullsource.ClusterCapability, error) {
	resp, err := s.quartermasterClient.GetTenantEntitlement(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot validate pull source eligibility: %v", err)
	}
	out := make([]pullsource.ClusterCapability, 0, len(resp.GetEffectiveAccess()))
	for _, cluster := range resp.GetEffectiveAccess() {
		clusterID := strings.TrimSpace(cluster.GetClusterId())
		if clusterID == "" || !models.ClusterTypeCanBePreferred(cluster.GetClusterType()) {
			continue
		}
		out = append(out, pullsource.ClusterCapability{
			ID: clusterID,
			AllowPrivatePullSources: pullsource.PrivateSourceAllowed(tenantID, cluster.GetOwnerTenantId(),
				cluster.GetClusterClass(), cluster.GetAllowPrivatePullSources()),
		})
	}
	return out, nil
}

// loadPullSourceState returns the decrypted URI, enabled flag, and
// allowed_cluster_ids for an existing pull stream owned by (userID, tenantID).
// UpdateStream needs all three so it can apply per-field preserve semantics
// (a request can touch any subset without wiping the others).
func (s *CommodoreServer) loadPullSourceState(ctx context.Context, streamID, userID, tenantID string) (string, bool, []string, error) {
	state, err := commodoredb.New(s.db).GetOwnedPullSourceState(ctx, commodoredb.GetOwnedPullSourceStateParams{
		ID:       streamID,
		UserID:   userID,
		TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil, status.Error(codes.NotFound, "pull source not found")
	}
	if err != nil {
		return "", false, nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	plain, err := s.pullSourceEncryptor.Decrypt(state.SourceUriEnc)
	if err != nil {
		s.observeFieldDecryptFailure("pull_source_uri", state.SourceUriEnc)
		return "", false, nil, status.Errorf(codes.Internal, "failed to decrypt pull source: %v", err)
	}
	return plain, state.Enabled, state.AllowedClusterIds, nil
}

// normalizeAllowedClusterIDs mirrors the bootstrap reconciler helper. Kept
// local to the gRPC package so CreateStream / UpdateStream call sites use the
// same canonical form (sorted, deduped, trimmed).
// normalizeAllowedClusterIDs deduplicates a pull source's cluster pin. An absent
// or empty pin is an empty list, never nil: "no pin" is a stored value on a
// NOT NULL column, and a nil parameter would be written as SQL NULL rather than
// falling back to the column default.
func normalizeAllowedClusterIDs(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ValidateAPIToken validates a developer API token (called by Gateway middleware)
func (s *CommodoreServer) ValidateAPIToken(ctx context.Context, req *commodorepb.ValidateAPITokenRequest) (*commodorepb.ValidateAPITokenResponse, error) {
	token := req.GetToken()
	if token == "" {
		return &commodorepb.ValidateAPITokenResponse{Valid: false}, nil
	}

	queries := commodoredb.New(s.db)
	// The read also answers the tenant's suspension, which primes the cache the
	// delegated calls that follow this validation consult.
	generation := s.tenantSuspensions.currentGeneration()
	row, err := queries.ValidateAPITokenContext(ctx, hashToken(token))
	if errors.Is(err, sql.ErrNoRows) {
		// No active, unexpired token, or its owner is gone from its tenant.
		return &commodorepb.ValidateAPITokenResponse{Valid: false}, nil
	}
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "validate_api_token"), err,
			"Database error validating API token", status.Error(codes.Internal, "database error"))
	}
	s.tenantSuspensions.store(row.TenantID, row.TenantSuspended, generation)

	if row.TouchDue {
		if updateErr := queries.TouchAPITokenLastUsed(ctx, commodoredb.TouchAPITokenLastUsedParams{
			TokenID: row.ID, TenantID: row.TenantID,
		}); updateErr != nil {
			s.logger.WithError(updateErr).Debug("Failed to update API token last_used_at")
		}
	}
	if !row.UserActive || row.TenantSuspended || row.WalletBlocked {
		return &commodorepb.ValidateAPITokenResponse{
			Valid: false, AccountDeactivated: true,
			UserDeactivated: !row.UserActive && !row.TenantSuspended && !row.WalletBlocked,
		}, nil
	}

	return &commodorepb.ValidateAPITokenResponse{
		Valid:            true,
		UserId:           row.UserID,
		TenantId:         row.TenantID,
		Email:            row.Email,
		Role:             row.Role,
		Permissions:      row.Permissions,
		TokenId:          row.ID,
		PlatformOperator: row.PlatformOperator,
	}, nil
}

// ValidateSession reports whether an interactive session access token may
// still hold realtime connections: it must verify, its user must be active
// in its tenant, and the user's sessions must not have been revoked in or
// after the second the token was issued (JWT iat has whole-second precision,
// so a token issued in the revocation's second counts as revoked).
func (s *CommodoreServer) ValidateSession(ctx context.Context, req *commodorepb.ValidateSessionRequest) (*commodorepb.ValidateSessionResponse, error) {
	claims, err := auth.ValidateRevocableSessionJWT(req.GetToken(), s.settings().JWTSecret, nil)
	if errors.Is(err, auth.ErrDelegatedJWT) {
		claims, err = auth.ValidateWalletBearerJWT(req.GetToken(), s.settings().JWTSecret)
	}
	if err != nil {
		//nolint:nilerr // a token that does not verify is an invalid session, not a failed check
		return &commodorepb.ValidateSessionResponse{Valid: false}, nil
	}
	if claims.UserID == "" || claims.TenantID == "" {
		return &commodorepb.ValidateSessionResponse{Valid: false}, nil
	}
	state, err := commodoredb.New(s.db).GetUserSessionState(ctx, commodoredb.GetUserSessionStateParams{
		ID: claims.UserID, TenantID: claims.TenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ValidateSessionResponse{Valid: false}, nil
	}
	if err != nil {
		s.logger.WithError(err).WithField("user_id", claims.UserID).Error("Database error validating session")
		return nil, status.Error(codes.Internal, "database error")
	}
	if !state.IsActive {
		return &commodorepb.ValidateSessionResponse{
			Valid: false, AccountDeactivated: true, UserDeactivated: s.onlyUserDeactivated(ctx, claims.TenantID),
		}, nil
	}
	if state.SessionsRevokedAt.Valid {
		if claims.IssuedAt == nil || claims.IssuedAt.Unix() <= state.SessionsRevokedAt.Time.Unix() {
			return &commodorepb.ValidateSessionResponse{Valid: false}, nil
		}
	}
	if claims.AuthType == "wallet" {
		linked, err := commodoredb.New(s.db).HasUserWallet(ctx, commodoredb.HasUserWalletParams{
			TenantID: claims.TenantID, UserID: claims.UserID, WalletAddress: claims.WalletAddress,
		})
		if err != nil {
			return nil, status.Error(codes.Internal, "wallet state unavailable")
		}
		return &commodorepb.ValidateSessionResponse{Valid: linked, SessionStateChecked: true}, nil
	}
	if claims.SessionID != "" {
		if _, err := uuid.Parse(claims.SessionID); err != nil {
			//nolint:nilerr // A malformed session ID is an invalid credential, not a failed state check.
			return &commodorepb.ValidateSessionResponse{Valid: false}, nil
		}
		session, err := commodoredb.New(s.db).GetAuthSession(ctx, commodoredb.GetAuthSessionParams{
			TenantID: claims.TenantID, UserID: claims.UserID, ID: claims.SessionID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return &commodorepb.ValidateSessionResponse{Valid: false}, nil
		}
		if err != nil {
			return nil, status.Error(codes.Internal, "session state unavailable")
		}
		now := time.Now()
		if session.RevokedAt.Valid || !session.IdleExpiresAt.After(now) || !session.AbsoluteExpiresAt.After(now) {
			return &commodorepb.ValidateSessionResponse{Valid: false}, nil
		}
	}
	return &commodorepb.ValidateSessionResponse{Valid: true, SessionStateChecked: true}, nil
}

func (s *CommodoreServer) checkSession(ctx context.Context, token string) error {
	response, err := s.ValidateSession(ctx, &commodorepb.ValidateSessionRequest{Token: token})
	if err != nil {
		return status.Error(codes.Unavailable, "session state unavailable")
	}
	if !response.GetValid() {
		return status.Error(codes.Unauthenticated, "session signed out")
	}
	return nil
}

// maxSessionRevocationLookback bounds ListRecentSessionRevocations: a
// revocation older than a session token's lifetime (plus clock leeway)
// concerns no token that still verifies.
const maxSessionRevocationLookback = auth.SessionTokenTTL + time.Minute

// ListRecentSessionRevocations returns, across tenants, every user whose
// sessions were revoked after req.since, which is clamped to the last
// maxSessionRevocationLookback.
func (s *CommodoreServer) ListRecentSessionRevocations(ctx context.Context, req *commodorepb.ListRecentSessionRevocationsRequest) (*commodorepb.ListRecentSessionRevocationsResponse, error) {
	since := time.Now().Add(-maxSessionRevocationLookback)
	if ts := req.GetSince(); ts.IsValid() && ts.AsTime().After(since) {
		since = ts.AsTime()
	}
	rows, err := commodoredb.New(s.db).ListSessionRevocationsSince(ctx, sql.NullTime{Time: since, Valid: true})
	if err != nil {
		s.logger.WithError(err).Error("Database error listing session revocations")
		return nil, status.Error(codes.Internal, "database error")
	}
	resp := &commodorepb.ListRecentSessionRevocationsResponse{Revocations: make([]*commodorepb.SessionRevocation, 0, len(rows))}
	for _, row := range rows {
		if !row.SessionsRevokedAt.Valid {
			continue
		}
		resp.Revocations = append(resp.Revocations, &commodorepb.SessionRevocation{
			TenantId: row.TenantID, UserId: row.ID, RevokedAt: timestamppb.New(row.SessionsRevokedAt.Time),
			AccountDeactivated: !row.IsActive,
		})
	}
	if !req.GetIncludeAuthSessions() {
		return resp, nil
	}
	sessions, err := commodoredb.New(s.db).ListAuthSessionRevocationsSince(ctx, sql.NullTime{Time: since, Valid: true})
	if err != nil {
		return nil, status.Error(codes.Internal, "session revocations unavailable")
	}
	for _, session := range sessions {
		if !session.RevokedAt.Valid {
			continue
		}
		resp.Revocations = append(resp.Revocations, &commodorepb.SessionRevocation{
			TenantId: session.TenantID, UserId: session.UserID, SessionId: session.ID,
			RevokedAt: timestamppb.New(session.RevokedAt.Time),
		})
	}
	resp.AuthSessionsIncluded = true
	return resp, nil
}

// StartDVR initiates DVR recording for a stream (Gateway → Commodore → Foghorn).
func (s *CommodoreServer) StartDVR(ctx context.Context, req *sharedpb.StartDVRRequest) (*sharedpb.StartDVRResponse, error) {
	// Get user and tenant context from gateway metadata.
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// One Purser RPC for both suspension AND retention. Avoids a per-DVR-start
	// GetSubscription + GetBillingTier roundtrip since GetTenantBillingStatus
	// returns recording_retention_days alongside is_suspended.
	if s.purserClient == nil {
		return nil, status.Error(codes.Unavailable, "recording billing policy unavailable")
	}
	// Required reads on an interactive start must report an unreachable owner,
	// rather than wait for its connection to recover inside the browser request.
	policyCtx := clients.WithSingleAttempt(ctx)
	billingStatus, billingErr := s.purserClient.GetTenantBillingStatus(policyCtx, tenantID)
	if billingErr != nil {
		s.logger.WithError(billingErr).WithField("tenant_id", tenantID).Warn("DVR start could not resolve billing policy")
		return nil, status.Error(codes.Unavailable, "recording billing policy unavailable")
	}
	if billingStatus == nil {
		return nil, status.Error(codes.Unavailable, "recording billing policy unavailable")
	}
	if billingStatus.IsSuspended {
		return nil, billingSuspensionError(billingStatus.GetGrantExpired(), "start recordings")
	}
	// Recording is rated work. UpdateStream(record=true) is a control mutation
	// the gateway allows without funds and reaches this method, so the same
	// unfunded gates that refuse a new publisher refuse a new recording here.
	if billingStatus.GetGrantExpired() {
		return nil, status.Error(codes.FailedPrecondition, "billing arrangement has expired - choose a plan to start recordings")
	}
	if billingStatus.GetIsBalanceNegative() {
		return nil, status.Error(codes.FailedPrecondition, "payment required - please top up your balance to start recordings")
	}
	policy := billingStatus.GetDvrPolicy()
	if policy == nil || policy.GetDefaultWindowSeconds() <= 0 || policy.GetMaxWindowSeconds() <= 0 ||
		policy.GetDefaultSegmentDurationSeconds() <= 0 || policy.GetMaxEntries() <= 0 {
		return nil, status.Error(codes.Unavailable, "recording window policy unavailable")
	}

	internalName := req.GetInternalName()
	streamID := req.GetStreamId()
	if internalName == "" {
		if streamID == "" {
			return nil, status.Error(codes.InvalidArgument, "stream_id is required")
		}
		// Resolve internal_name from stream_id (public -> internal). A soft-deleted (deletion-pending) stream is not
		// actionable — StartDVR must not record against a stream the deletion saga is tearing down.
		var rowErr error
		internalName, rowErr = commodoredb.New(s.db).GetLiveStreamInternalName(ctx, commodoredb.GetLiveStreamInternalNameParams{
			ID: streamID, TenantID: tenantID,
		})
		if rowErr != nil {
			if errors.Is(rowErr, sql.ErrNoRows) {
				return nil, status.Error(codes.NotFound, "stream not found")
			}
			return nil, status.Errorf(codes.Internal, "database error: %v", rowErr)
		}
	}

	// Verify stream exists in this tenant (tenant isolation) and resolve stream_id if needed.
	if streamID == "" {
		var rowErr error
		streamID, rowErr = commodoredb.New(s.db).GetLiveStreamIDByInternalName(ctx, commodoredb.GetLiveStreamIDByInternalNameParams{
			InternalName: internalName, TenantID: tenantID,
		})
		if rowErr != nil {
			if errors.Is(rowErr, sql.ErrNoRows) {
				return nil, status.Error(codes.NotFound, "stream not found")
			}
			return nil, status.Errorf(codes.Internal, "database error: %v", rowErr)
		}
	}

	// Retention is post-end semantics: the artifact's retention_until is
	// computed at FinalizeDVR-time as ended_at + dvr_retention_days*24h
	// (using the persisted snapshot from session start so the policy that
	// was in force at start time is what applies, even if the tenant's
	// plan has since changed). For 24/7 streams that may run for months,
	// computing expires_at at start time would mark active recordings as
	// expired while the stream is still live; we leave it nil here and
	// Foghorn back-fills commodore.dvr_recordings.retention_until after
	// FinalizeDVR.

	foghornClient, processClusterID, err := s.resolveDVRStartOwner(policyCtx, tenantID, streamID)
	if err != nil {
		return nil, err
	}
	dvrProcesses, processErr := s.resolveProcessesJSONStrict(policyCtx, tenantID, streamID, processClusterID, "dvr")
	if processErr != nil {
		s.logger.WithError(processErr).WithField("stream_id", streamID).Warn("DVR start could not resolve processing policy")
		return nil, status.Error(codes.Unavailable, "recording processing policy unavailable")
	}
	foghornReq := &sharedpb.StartDVRRequest{
		TenantId: tenantID, InternalName: internalName, UserId: &userID,
		ProcessesJson: dvrProcesses, DvrPolicy: proto.CloneOf(policy),
	}
	if streamID != "" {
		foghornReq.StreamId = &streamID
	}
	// Retention and window limits use the same successful billing read. A
	// second lookup must not replace a known bound with a failure fallback.
	dvrDays, dvrErr := s.resolveInitialRetentionWithBound(ctx, commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR, tenantID, streamID, billingStatus.GetRecordingRetentionDays())
	if dvrErr != nil {
		s.logger.WithError(dvrErr).WithField("stream_id", streamID).Warn("DVR start could not resolve retention policy")
		return nil, status.Error(codes.Unavailable, "recording retention policy unavailable")
	}
	foghornReq.DvrPolicy.RecordingRetentionDays = proto.Int32(dvrDays)

	// Forward caller-supplied window so dvrpolicy.Resolve can clamp it
	// against tier and cluster live-window bounds inside Foghorn.
	if w := req.GetDvrWindowSeconds(); w > 0 {
		foghornReq.DvrWindowSeconds = &w
	}

	chapterConfig, scanErr := commodoredb.New(s.db).GetStreamDVRChapterConfig(ctx, commodoredb.GetStreamDVRChapterConfigParams{
		StreamID: streamID, TenantID: tenantID,
	})
	if errors.Is(scanErr, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if scanErr != nil {
		s.logger.WithError(scanErr).WithField("stream_id", streamID).Warn("DVR start could not read chapter policy")
		return nil, status.Error(codes.Unavailable, "recording chapter policy unavailable")
	}
	mode, interval := streamDVRChapterPolicy(chapterConfig.DvrChapterMode, chapterConfig.DvrChapterIntervalSeconds)
	switch mode {
	case dvrChapterModeFixedInterval:
		if !dvrpolicy.ValidChapterInterval(interval) {
			return nil, status.Error(codes.Unavailable, "recording chapter policy unavailable")
		}
	case dvrChapterModeWindowSized, dvrChapterModeNone:
	default:
		return nil, status.Error(codes.Unavailable, "recording chapter policy unavailable")
	}
	foghornReq.DvrChapterMode = &mode
	if interval > 0 {
		foghornReq.DvrChapterIntervalSeconds = &interval
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"internal_name": internalName,
		"user_id":       userID,
	}).Info("Starting DVR recording via Foghorn")

	resp, trailers, err := foghornClient.StartDVR(ctx, foghornReq)
	if err != nil {
		// Ambiguous/failed start: the RegisterDVR-minted creation intent stays
		// pending. The sweep resolves it from Foghorn's command ledger — committed if
		// the DVR artifact was persisted, otherwise the catalog-only row is removed
		// and the intent aborted.
		logFoghornCallFailure(s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"internal_name": internalName,
		}), err, "Failed to start DVR via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	// A successful response means Foghorn durably inserted its DVR artifact, so
	// the creation intent has reached its live-catalog outcome (the business row
	// already exists). Terminalize it inline so the common path never waits on the
	// sweep.
	if resp.GetDvrHash() != "" {
		if cErr := s.commitCreationIntent(ctx,
			creationIntentRow{tenantID: tenantID, kind: creationIntentKindDVR, artifactHash: resp.GetDvrHash()},
			"", nil); cErr != nil && !errors.Is(cErr, errIntentCASMiss) {
			s.logger.WithError(cErr).WithField("dvr_hash", resp.GetDvrHash()).Warn("Failed to mark DVR creation intent committed")
		}
	}
	return resp, nil
}

// ============================================================================
// CLIP/DVR REGISTRY (Foghorn → Commodore)
// Business registry for clips and DVR recordings.
// See: docs/architecture/clips-dvr.md
// ============================================================================

// RegisterDVR creates a new DVR recording in the business registry
// Called by Foghorn during the StartDVR flow
func (s *CommodoreServer) RegisterDVR(ctx context.Context, req *commodorepb.RegisterDVRRequest) (*commodorepb.RegisterDVRResponse, error) {
	if err := requireServiceAuthentication(ctx, "RegisterDVR"); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	userID := req.GetUserId()
	internalName := req.GetStreamInternalName()

	if tenantID == "" || userID == "" || internalName == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id, user_id, and stream_internal_name are required")
	}

	// Generate DVR hash
	dvrHash, err := artifactid.New()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate DVR hash: %v", err)
	}
	dvrID := uuid.New().String()
	artifactInternalName, playbackID, err := s.generateUniqueArtifactIdentifiers(ctx)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"internal_name": internalName,
			"error":         err,
		}).Error("Failed to generate artifact identifiers for DVR")
		return nil, status.Errorf(codes.Internal, "failed to generate DVR identifiers: %v", err)
	}

	// Look up stream_id from internal_name
	streamID, err := commodoredb.New(s.db).GetStreamIDForDVRRegistration(ctx, commodoredb.GetStreamIDForDVRRegistrationParams{
		InternalName: internalName, TenantID: tenantID,
	})
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"internal_name": internalName,
			"error":         err,
		}).Error("Failed to find stream for DVR")
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "stream not found for internal_name: %s", internalName)
		}
		return nil, status.Errorf(codes.Internal, "database error looking up stream: %v", err)
	}

	retentionDays := s.retentionAtCreation(ctx, commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_DVR, tenantID, streamID)

	// Insert into business registry. DVR callers normally leave
	// retention_until NULL at start; Foghorn back-fills it at FinalizeDVR
	// after the stream session ends.
	var retentionUntilArg sql.NullTime
	if req.GetRetentionUntil() != nil {
		retentionUntilArg = sql.NullTime{Time: req.GetRetentionUntil().AsTime(), Valid: true}
	}
	storageClusterID := sql.NullString{String: req.GetStorageClusterId(), Valid: req.GetStorageClusterId() != ""}
	// Register the business row and its durable creation intent ATOMICALLY. Foghorn
	// inserts its own artifact row AFTER this call returns, so the intent is what
	// lets the convergence sweep resolve a DVR whose media-plane start then fails:
	// no Foghorn artifact ever appears → the sweep removes this catalog-only row, a
	// clean absence, instead of the old "retention_until=now" that left a dangling,
	// artifact-less DVR. request_id ties the intent to this registration.
	intentRequestID := uuid.New().String()
	var expiresAt *int64
	if req.GetRetentionUntil() != nil {
		ts := req.GetRetentionUntil().AsTime().Unix()
		expiresAt = &ts
	}
	dvrErr := fwdb.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		// FENCE the parent against a concurrent deletion IN this tx — a DVR must not register behind a stream that
		// is being torn down.
		if fErr := fenceParentStreamLive(ctx, tx, tenantID, streamID); fErr != nil {
			return fErr
		}
		if execErr := commodoredb.New(tx).InsertDVRRegistration(ctx, commodoredb.InsertDVRRegistrationParams{
			ID:                 dvrID,
			TenantID:           tenantID,
			UserID:             userID,
			StreamID:           streamID,
			DvrHash:            dvrHash,
			InternalName:       artifactInternalName,
			PlaybackID:         playbackID,
			StreamInternalName: internalName,
			OriginClusterID:    sql.NullString{String: req.GetOriginClusterId(), Valid: req.GetOriginClusterId() != ""},
			StorageClusterID:   storageClusterID,
			RetentionUntil:     retentionUntilArg,

			RetentionChoiceDays: nullableDays(retentionDays), RetentionUnresolved: retentionDays == nil,
		}); execErr != nil {
			return execErr
		}
		// Use the PERSISTED request_id (a fresh dvr_hash makes this the freshly minted
		// one, but the caller must never key Foghorn on a value the intent did not store).
		persisted, upErr := upsertCreationIntent(ctx, tx, tenantID, creationIntentKindDVR, dvrHash, intentRequestID, req.GetOriginClusterId(), nil)
		if upErr != nil {
			return upErr
		}
		intentRequestID = persisted
		return s.enqueueEventTx(ctx, tx, s.buildArtifactEvent(eventArtifactRegistered, tenantID, userID,
			ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR, dvrHash, streamID, "registered", expiresAt), nil)
	})
	if dvrErr != nil {
		if errors.Is(dvrErr, errParentStreamDeleted) {
			return nil, status.Error(codes.FailedPrecondition, "stream is being deleted")
		}
		s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"internal_name": internalName,
			"error":         dvrErr,
		}).Error("Failed to register DVR in business registry")
		return nil, status.Errorf(codes.Internal, "failed to register DVR: %v", dvrErr)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"dvr_hash":      dvrHash,
		"dvr_id":        dvrID,
		"internal_name": internalName,
	}).Info("Registered DVR in business registry")

	return &commodorepb.RegisterDVRResponse{
		DvrHash:      dvrHash,
		DvrId:        dvrID,
		PlaybackId:   playbackID,
		InternalName: artifactInternalName,
		StreamId:     streamID,
		RequestId:    intentRequestID,

		RecordingRetentionDays: retentionDays,
	}, nil
}

// UpdateDVRRetention back-fills commodore.dvr_recordings.retention_until from
// Foghorn at finalize time. Foghorn computes the value from the persisted
// dvr_retention_days snapshot (ended_at + days*24h), so the business
// registry's expires_at reflects post-end retention rather than a synthetic
// start-time projection. Active recordings carry NULL until they finalize.
func (s *CommodoreServer) UpdateDVRRetention(ctx context.Context, req *commodorepb.UpdateDVRRetentionRequest) (*commodorepb.UpdateDVRRetentionResponse, error) {
	if err := requireServiceAuthentication(ctx, "UpdateDVRRetention"); err != nil {
		return nil, err
	}
	dvrHash := req.GetDvrHash()
	if dvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_hash is required")
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	var retentionArg sql.NullTime
	if req.GetRetentionUntil() != nil {
		retentionArg = sql.NullTime{Time: req.GetRetentionUntil().AsTime(), Valid: true}
	}
	affected, err := commodoredb.New(s.db).UpdateDVRRetention(ctx, commodoredb.UpdateDVRRetentionParams{
		RetentionUntil: retentionArg, DvrHash: dvrHash, TenantID: tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "update retention failed: %v", err)
	}
	return &commodorepb.UpdateDVRRetentionResponse{Updated: affected > 0}, nil
}

// ResolveClipHash resolves a clip hash to tenant context. A customer finds only its own.
// Of another tenant's it gets foreignArtifactPlayback.
// Used for analytics enrichment and playback authorization
func (s *CommodoreServer) ResolveClipHash(ctx context.Context, req *commodorepb.ResolveClipHashRequest) (*commodorepb.ResolveClipHashResponse, error) {
	clipHash := req.GetClipHash()
	if clipHash == "" {
		return nil, status.Error(codes.InvalidArgument, "clip_hash is required")
	}

	tenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	clip, err := commodoredb.New(s.db).ResolveClipByHash(ctx, commodoredb.ResolveClipByHashParams{
		ClipHash: clipHash, EnforceTenant: enforceTenant, CallerTenantID: tenantID,
	})

	if errors.Is(err, sql.ErrNoRows) && enforceTenant {
		owner, playbackID, foreignErr := s.foreignArtifactPlayback(ctx, "ResolveClipHash", func() (string, string, error) {
			row, queryErr := commodoredb.New(s.db).ResolveClipByHash(ctx, commodoredb.ResolveClipByHashParams{ClipHash: clipHash})
			return row.TenantID, row.PlaybackID, queryErr
		})
		if foreignErr != nil {
			return nil, foreignErr
		}
		return &commodorepb.ResolveClipHashResponse{Found: owner != "", TenantId: owner, PlaybackId: playbackID}, nil
	}

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveClipHashResponse{
			Found: false,
		}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"clip_hash": clipHash,
			"error":     err,
		}).Error("Database error resolving clip hash")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.ResolveClipHashResponse{
		Found:              true,
		TenantId:           clip.TenantID,
		UserId:             clip.UserID,
		StreamId:           clip.StreamID,
		StreamInternalName: clip.StreamInternalName.String,
		Title:              clip.Title.String,
		Description:        clip.Description.String,
		StartTime:          clip.StartTime,
		Duration:           clip.Duration,
		ClipMode:           clip.ClipMode.String,
		PlaybackId:         clip.PlaybackID,
		InternalName:       clip.InternalName,
		OriginClusterId:    clip.OriginClusterID.String,
	}, nil
}

// ResolveDVRHash resolves a DVR hash to tenant context. A customer finds only its own.
// Of another tenant's it gets foreignArtifactPlayback.
// Used for analytics enrichment and playback authorization
func (s *CommodoreServer) ResolveDVRHash(ctx context.Context, req *commodorepb.ResolveDVRHashRequest) (*commodorepb.ResolveDVRHashResponse, error) {
	dvrHash := req.GetDvrHash()
	if dvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_hash is required")
	}

	tenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	var dvr commodoredb.ResolveDVRByHashRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		dvr, queryErr = commodoredb.New(s.db).ResolveDVRByHash(ctx, commodoredb.ResolveDVRByHashParams{
			DvrHash: dvrHash, EnforceTenant: enforceTenant, CallerTenantID: tenantID,
		})
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) && enforceTenant {
		owner, playbackID, foreignErr := s.foreignArtifactPlayback(ctx, "ResolveDVRHash", func() (string, string, error) {
			row, queryErr := commodoredb.New(s.db).ResolveDVRByHash(ctx, commodoredb.ResolveDVRByHashParams{DvrHash: dvrHash})
			return row.TenantID, row.PlaybackID, queryErr
		})
		if foreignErr != nil {
			return nil, foreignErr
		}
		return &commodorepb.ResolveDVRHashResponse{Found: owner != "", TenantId: owner, PlaybackId: playbackID}, nil
	}

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveDVRHashResponse{
			Found: false,
		}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"dvr_hash": dvrHash,
			"error":    err,
		}).Error("Database error resolving DVR hash")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.ResolveDVRHashResponse{
		Found:              true,
		TenantId:           dvr.TenantID,
		UserId:             dvr.UserID,
		StreamId:           dvr.StreamID.String,
		StreamInternalName: dvr.StreamInternalName,
		PlaybackId:         dvr.PlaybackID,
		InternalName:       dvr.InternalName,
		OriginClusterId:    dvr.OriginClusterID.String,
	}, nil
}

// ResolveVodHash resolves a VOD hash to tenant context. A customer finds only its own.
// Of another tenant's it gets foreignArtifactPlayback.
// Used for analytics enrichment, playback authorization, and lifecycle operations
func (s *CommodoreServer) ResolveVodHash(ctx context.Context, req *commodorepb.ResolveVodHashRequest) (*commodorepb.ResolveVodHashResponse, error) {
	vodHash := req.GetVodHash()
	if vodHash == "" {
		return nil, status.Error(codes.InvalidArgument, "vod_hash is required")
	}

	tenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	var vod commodoredb.ResolveVODByHashRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		vod, queryErr = commodoredb.New(s.db).ResolveVODByHash(ctx, commodoredb.ResolveVODByHashParams{
			VodHash: vodHash, EnforceTenant: enforceTenant, CallerTenantID: tenantID,
		})
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) && enforceTenant {
		owner, playbackID, foreignErr := s.foreignArtifactPlayback(ctx, "ResolveVodHash", func() (string, string, error) {
			row, queryErr := commodoredb.New(s.db).ResolveVODByHash(ctx, commodoredb.ResolveVODByHashParams{VodHash: vodHash})
			return row.TenantID, row.PlaybackID, queryErr
		})
		if foreignErr != nil {
			return nil, foreignErr
		}
		return &commodorepb.ResolveVodHashResponse{Found: owner != "", TenantId: owner, PlaybackId: playbackID}, nil
	}

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveVodHashResponse{
			Found: false,
		}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"vod_hash": vodHash,
			"error":    err,
		}).Error("Database error resolving VOD hash")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	resp := &commodorepb.ResolveVodHashResponse{
		Found:                    true,
		TenantId:                 vod.TenantID,
		UserId:                   vod.UserID,
		Filename:                 vod.Filename,
		Title:                    vod.Title.String,
		Description:              vod.Description.String,
		PlaybackId:               vod.PlaybackID,
		InternalName:             vod.InternalName,
		OriginClusterId:          vod.OriginClusterID.String,
		ContentType:              vod.ContentType,
		ParentStreamInternalName: vod.ParentStreamInternalName,
	}
	// Carry the tenant's cluster peers so a cross-cluster relay resolve can
	// enforce the federation allowlist on the origin (and any storage redirect).
	s.populateArtifactClusterContext(ctx, vod.TenantID, &resp.ClusterPeers)
	return resp, nil
}

// ResolveVodID resolves a VOD relay ID (commodore.vod_assets.id) to vod_hash + tenant context.
// A customer finds only its own.
func (s *CommodoreServer) ResolveVodID(ctx context.Context, req *commodorepb.ResolveVodIDRequest) (*commodorepb.ResolveVodIDResponse, error) {
	vodID := req.GetVodId()
	if vodID == "" {
		return nil, status.Error(codes.InvalidArgument, "vod_id is required")
	}

	tenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	if !globalid.IsUUID(vodID) {
		return &commodorepb.ResolveVodIDResponse{Found: false}, nil
	}
	var vod commodoredb.ResolveVODByIDRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		vod, queryErr = commodoredb.New(s.db).ResolveVODByID(ctx, commodoredb.ResolveVODByIDParams{
			ID: vodID, EnforceTenant: enforceTenant, CallerTenantID: tenantID,
		})
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveVodIDResponse{
			Found: false,
		}, nil
	}
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"vod_id": vodID,
			"error":  err,
		}).Error("Database error resolving VOD id")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.ResolveVodIDResponse{
		Found:        true,
		TenantId:     vod.TenantID,
		UserId:       vod.UserID,
		VodHash:      vod.VodHash,
		PlaybackId:   vod.PlaybackID,
		InternalName: vod.InternalName,
	}, nil
}

// MintChapterPlaybackID mints (or returns the existing) playback_id for a
// hidden chapter artifact. Called by Foghorn at chapter finalization
// dispatch. Idempotent on chapter_id — repeat calls return the same
// playback_id even across finalization retries; artifact_hash is upserted
// because retries may reuse the same hash via the deterministic
// chapterPlaybackArtifactHash() derivation, but tenants change rarely.
func (s *CommodoreServer) MintChapterPlaybackID(ctx context.Context, req *commodorepb.MintChapterPlaybackIDRequest) (*commodorepb.MintChapterPlaybackIDResponse, error) {
	if err := requireServiceAuthentication(ctx, "MintChapterPlaybackID"); err != nil {
		return nil, err
	}
	chapterID := req.GetChapterId()
	tenantID := req.GetTenantId()
	artifactHash := req.GetArtifactHash()
	userID := req.GetUserId()
	dvrHash := req.GetDvrHash()
	if chapterID == "" || tenantID == "" || artifactHash == "" || userID == "" || dvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "chapter_id, tenant_id, artifact_hash, user_id, and dvr_hash are required")
	}

	// Mint a fresh playback_id for the INSERT path. ON CONFLICT returns
	// the existing row's playback_id; the freshly-generated value is
	// discarded.
	playbackID, err := generateArtifactPlaybackID()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate playback ID: %v", err)
	}

	filename := req.GetFilename()
	if filename == "" {
		filename = "dvr-chapter-" + chapterID + ".mkv"
	}
	title := req.GetTitle()
	if title == "" {
		title = "DVR chapter"
	}
	description := req.GetDescription()
	contentType := "video/x-matroska"

	// The marker check and both upserts run in ONE transaction under a per-artifact advisory lock that
	// the catalog delete projection also takes, so a concurrent delete cannot interleave between the
	// check and the writes — closing the absent-row TOCTOU that a FOR UPDATE on the maybe-absent business
	// row could not (an absent row locks nothing). A present tombstone marker means the chapter's
	// vod_hash was deleted (chapters are content-addressed — a retry reuses the same vod_hash), so refuse
	// with FailedPrecondition and write nothing rather than resurrect a deleted asset. No marker → proceed.
	var stored string
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "mint chapter begin: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "mint chapter commit: %v", err) },
		func(tx *sql.Tx) error {
			chapterQueries := commodoredb.New(tx)
			if lErr := chapterQueries.LockArtifactCatalogKey(ctx, tenantID+":vod:"+artifactHash); lErr != nil {
				return txStatus(status.Errorf(codes.Internal, "mint chapter lock: %v", lErr), lErr)
			}
			_, tErr := chapterQueries.GetVODTombstoneForUpdate(ctx, commodoredb.GetVODTombstoneForUpdateParams{
				TenantID: tenantID, ArtifactHash: artifactHash,
			})
			switch {
			case tErr == nil:
				return status.Error(codes.FailedPrecondition, "chapter artifact was deleted; not resurrecting catalog row")
			case errors.Is(tErr, sql.ErrNoRows):
				// No tombstone marker → the chapter is live or fresh; proceed to register it.
			default:
				return txStatus(status.Errorf(codes.Internal, "chapter tombstone check failed: %v", tErr), tErr)
			}

			var err error
			stored, err = chapterQueries.UpsertChapterPlaybackID(ctx, commodoredb.UpsertChapterPlaybackIDParams{
				ChapterID: chapterID, TenantID: tenantID, PlaybackID: playbackID,
				ArtifactHash: artifactHash, DvrHash: req.GetDvrHash(),
			})
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return status.Error(codes.FailedPrecondition, "chapter identity belongs to a different tenant")
				}
				s.logger.WithFields(logging.Fields{
					"chapter_id":    chapterID,
					"tenant_id":     tenantID,
					"artifact_hash": artifactHash,
					"error":         err,
				}).Error("Failed to mint chapter playback id")
				return txStatus(status.Errorf(codes.Internal, "mint chapter playback id: %v", err), err)
			}

			if err = lockChapterParents(ctx, tx, tenantID, dvrHash); err != nil {
				return txStatus(status.Errorf(codes.Internal, "lock chapter parents: %v", err), err)
			}
			affected, err := chapterQueries.UpsertChapterVODAsset(ctx, commodoredb.UpsertChapterVODAssetParams{
				ID:               uuid.New().String(),
				TenantID:         tenantID,
				DvrHash:          dvrHash,
				VodHash:          artifactHash,
				InternalName:     artifactHash,
				PlaybackID:       stored,
				Title:            sql.NullString{String: title, Valid: true},
				Description:      description,
				Filename:         filename,
				ContentType:      sql.NullString{String: contentType, Valid: true},
				OriginClusterID:  req.GetOriginClusterId(),
				StorageClusterID: req.GetStorageClusterId(),
				OriginID:         sql.NullString{String: chapterID, Valid: true},
			})
			if err != nil {
				s.logger.WithFields(logging.Fields{
					"chapter_id":    chapterID,
					"tenant_id":     tenantID,
					"artifact_hash": artifactHash,
					"error":         err,
				}).Error("Failed to register chapter VOD asset")
				return txStatus(status.Errorf(codes.Internal, "register chapter VOD asset: %v", err), err)
			}
			if affected != 1 {
				return status.Error(codes.FailedPrecondition, "parent DVR is unavailable; chapter policy cannot be snapshotted")
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	return &commodorepb.MintChapterPlaybackIDResponse{PlaybackId: stored}, nil
}

// GetTenantProcessesJSON exposes Commodore's resolved MistServer process config
// for a given tenant/stream/lifecycle. Foghorn-internal pipelines store and
// apply the returned snapshot without deriving local lifecycle subsets.
func (s *CommodoreServer) GetTenantProcessesJSON(ctx context.Context, req *commodorepb.GetTenantProcessesJSONRequest) (*commodorepb.GetTenantProcessesJSONResponse, error) {
	if err := requireServiceAuthentication(ctx, "GetTenantProcessesJSON"); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	lifecycle := req.GetLifecycle()
	if lifecycle == "" {
		lifecycle = req.GetStreamType()
	}
	if tenantID == "" || lifecycle == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and lifecycle are required")
	}
	if !validProcessLifecycle(lifecycle) {
		return nil, status.Error(codes.InvalidArgument, `lifecycle must be "live", "dvr", "clip", "dvr_finalize", or "vod"`)
	}
	lifecycle = normalizeProcessLifecycle(lifecycle)
	processesJSON := s.resolveProcessesJSON(ctx, tenantID, req.GetStreamId(), req.GetClusterId(), lifecycle)
	return &commodorepb.GetTenantProcessesJSONResponse{ProcessesJson: processesJSON}, nil
}

// ResolveChapterPlaybackID maps a public chapter playback_id back to its
// internal (chapter_id, tenant_id, artifact_hash). Foghorn's playback
// resolver calls this to bridge the public ID into the artifact-hash
// path that handles policy walk + artifact serving.
func (s *CommodoreServer) ResolveChapterPlaybackID(ctx context.Context, req *commodorepb.ResolveChapterPlaybackIDRequest) (*commodorepb.ResolveChapterPlaybackIDResponse, error) {
	playbackID := req.GetPlaybackId()
	if playbackID == "" {
		return nil, status.Error(codes.InvalidArgument, "playback_id is required")
	}

	var chapter commodoredb.ResolveChapterByPlaybackIDRow
	// Join the parent VOD row and require it live: a chapter of a tombstoned asset must not resolve
	// (its mapping is removed on deletion, but the join closes the window before that lands).
	err := s.retryPostgres(ctx, func() error {
		var queryErr error
		chapter, queryErr = commodoredb.New(s.db).ResolveChapterByPlaybackID(ctx, playbackID)
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveChapterPlaybackIDResponse{Found: false}, nil
	}
	if err != nil {
		s.logger.WithError(err).WithField("playback_id", playbackID).Error("Failed to resolve chapter playback id")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &commodorepb.ResolveChapterPlaybackIDResponse{
		Found:        true,
		ChapterId:    chapter.ChapterID,
		TenantId:     chapter.TenantID,
		ArtifactHash: chapter.ArtifactHash,
	}, nil
}

// ResolveArtifactPlaybackID resolves an artifact playback ID to artifact identity
func (s *CommodoreServer) ResolveArtifactPlaybackID(ctx context.Context, req *commodorepb.ResolveArtifactPlaybackIDRequest) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
	playbackID := req.GetPlaybackId()
	if playbackID == "" {
		return nil, status.Error(codes.InvalidArgument, "playback_id is required")
	}

	// 1. Clips
	var clip commodoredb.ResolveClipByPlaybackIDRow
	err := s.retryPostgres(ctx, func() error {
		var queryErr error
		clip, queryErr = commodoredb.New(s.db).ResolveClipByPlaybackID(ctx, playbackID)
		return queryErr
	})
	if err == nil {
		resp := &commodorepb.ResolveArtifactPlaybackIDResponse{
			Found:                    true,
			ArtifactHash:             clip.ClipHash,
			InternalName:             clip.InternalName,
			TenantId:                 clip.TenantID,
			UserId:                   clip.UserID,
			StreamId:                 clip.StreamID,
			ContentType:              "clip",
			OriginClusterId:          clip.OriginClusterID.String,
			RequiresAuth:             clip.RequiresAuth,
			ParentStreamInternalName: clip.ParentStreamInternalName,
		}
		s.populateArtifactClusterContext(ctx, clip.TenantID, &resp.ClusterPeers)
		s.populateArtifactAuthorityClusterContext(ctx, clip.TenantID, &resp.AuthorityClusterPeers)
		return resp, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"playback_id": playbackID,
			"error":       err,
		}).Error("Database error resolving clip playback_id")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// 2. DVR. Playback policy is snapshotted onto the recording so later
	// parent-stream changes cannot silently rewrite artifact policy.
	var dvr commodoredb.ResolveDVRByPlaybackIDRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		dvr, queryErr = commodoredb.New(s.db).ResolveDVRByPlaybackID(ctx, playbackID)
		return queryErr
	})
	if err == nil {
		resp := &commodorepb.ResolveArtifactPlaybackIDResponse{
			Found:                    true,
			ArtifactHash:             dvr.DvrHash,
			InternalName:             dvr.InternalName,
			TenantId:                 dvr.TenantID,
			UserId:                   dvr.UserID,
			StreamId:                 dvr.StreamID,
			ContentType:              "dvr",
			OriginClusterId:          dvr.OriginClusterID.String,
			RequiresAuth:             dvr.RequiresAuth,
			ParentStreamInternalName: dvr.ParentStreamInternalName,
		}
		s.populateArtifactClusterContext(ctx, dvr.TenantID, &resp.ClusterPeers)
		s.populateArtifactAuthorityClusterContext(ctx, dvr.TenantID, &resp.AuthorityClusterPeers)
		return resp, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"playback_id": playbackID,
			"error":       err,
		}).Error("Database error resolving DVR playback_id")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// 3. VOD
	var vod commodoredb.ResolveVODByPlaybackIDRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		vod, queryErr = commodoredb.New(s.db).ResolveVODByPlaybackID(ctx, playbackID)
		return queryErr
	})
	if err == nil {
		resp := &commodorepb.ResolveArtifactPlaybackIDResponse{
			Found:                    true,
			ArtifactHash:             vod.VodHash,
			InternalName:             vod.InternalName,
			TenantId:                 vod.TenantID,
			UserId:                   vod.UserID,
			StreamId:                 vod.StreamID,
			ContentType:              vod.ContentType,
			OriginClusterId:          vod.OriginClusterID.String,
			RequiresAuth:             vod.RequiresAuth,
			ParentStreamInternalName: vod.ParentStreamInternalName,
		}
		s.populateArtifactClusterContext(ctx, vod.TenantID, &resp.ClusterPeers)
		s.populateArtifactAuthorityClusterContext(ctx, vod.TenantID, &resp.AuthorityClusterPeers)
		return resp, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"playback_id": playbackID,
			"error":       err,
		}).Error("Database error resolving VOD playback_id")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: false}, nil
}

// populateArtifactClusterContext leaves the peer list empty when the route
// cannot be built; Foghorn then refuses every cross-cell origin, so the
// failure is logged here where its cause is known.
func (s *CommodoreServer) populateArtifactClusterContext(ctx context.Context, tenantID string, peers *[]*clusterpeerpb.TenantClusterPeer) {
	if tenantID == "" || peers == nil {
		return
	}
	route, err := s.resolveClusterRouteForTenant(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Artifact resolve returned without cluster peers: tenant route unavailable")
		return
	}
	*peers = route.clusterPeers
}

func (s *CommodoreServer) populateArtifactAuthorityClusterContext(ctx context.Context, tenantID string, peers *[]*clusterpeerpb.TenantClusterPeer) {
	if tenantID == "" || peers == nil {
		return
	}
	route, err := s.resolveClusterRouteForTenant(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Artifact resolve returned without authority cluster peers: tenant route unavailable")
		return
	}
	*peers = route.admissionPeers
}

// ResolveArtifactInternalName resolves an artifact internal routing name to artifact identity.
// Internal names never leave the platform, so no customer credential may look one up.
func (s *CommodoreServer) ResolveArtifactInternalName(ctx context.Context, req *commodorepb.ResolveArtifactInternalNameRequest) (*commodorepb.ResolveArtifactInternalNameResponse, error) {
	if !middleware.IsServiceCall(ctx) && !middleware.IsOperatorSession(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service or platform operator authentication required")
	}
	internalName := req.GetInternalName()
	if internalName == "" {
		return nil, status.Error(codes.InvalidArgument, "internal_name is required")
	}

	// 1. Clips
	var clip commodoredb.ResolveClipByInternalNameRow
	err := s.retryPostgres(ctx, func() error {
		var queryErr error
		clip, queryErr = commodoredb.New(s.db).ResolveClipByInternalName(ctx, internalName)
		return queryErr
	})
	if err == nil {
		resp := &commodorepb.ResolveArtifactInternalNameResponse{
			Found:                    true,
			ArtifactHash:             clip.ClipHash,
			InternalName:             clip.InternalName,
			TenantId:                 clip.TenantID,
			UserId:                   clip.UserID,
			StreamId:                 clip.StreamID,
			ContentType:              "clip",
			OriginClusterId:          clip.OriginClusterID.String,
			RequiresAuth:             clip.RequiresAuth,
			ParentStreamInternalName: clip.ParentStreamInternalName,
		}
		s.populateArtifactClusterContext(ctx, clip.TenantID, &resp.ClusterPeers)
		s.populateArtifactAuthorityClusterContext(ctx, clip.TenantID, &resp.AuthorityClusterPeers)
		return resp, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"error":         err,
		}).Error("Database error resolving clip internal_name")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// 2. DVR
	var dvr commodoredb.ResolveDVRByInternalNameRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		dvr, queryErr = commodoredb.New(s.db).ResolveDVRByInternalName(ctx, internalName)
		return queryErr
	})
	if err == nil {
		resp := &commodorepb.ResolveArtifactInternalNameResponse{
			Found:                    true,
			ArtifactHash:             dvr.DvrHash,
			InternalName:             dvr.InternalName,
			TenantId:                 dvr.TenantID,
			UserId:                   dvr.UserID,
			StreamId:                 dvr.StreamID,
			ContentType:              "dvr",
			OriginClusterId:          dvr.OriginClusterID.String,
			RequiresAuth:             dvr.RequiresAuth,
			ParentStreamInternalName: dvr.ParentStreamInternalName,
		}
		s.populateArtifactClusterContext(ctx, dvr.TenantID, &resp.ClusterPeers)
		s.populateArtifactAuthorityClusterContext(ctx, dvr.TenantID, &resp.AuthorityClusterPeers)
		return resp, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"error":         err,
		}).Error("Database error resolving DVR internal_name")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// 3. VOD
	var vod commodoredb.ResolveVODByInternalNameRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		vod, queryErr = commodoredb.New(s.db).ResolveVODByInternalName(ctx, internalName)
		return queryErr
	})
	if err == nil {
		resp := &commodorepb.ResolveArtifactInternalNameResponse{
			Found:                    true,
			ArtifactHash:             vod.VodHash,
			InternalName:             vod.InternalName,
			TenantId:                 vod.TenantID,
			UserId:                   vod.UserID,
			StreamId:                 vod.StreamID,
			ContentType:              vod.ContentType,
			OriginClusterId:          vod.OriginClusterID.String,
			RequiresAuth:             vod.RequiresAuth,
			ParentStreamInternalName: vod.ParentStreamInternalName,
		}
		s.populateArtifactClusterContext(ctx, vod.TenantID, &resp.ClusterPeers)
		s.populateArtifactAuthorityClusterContext(ctx, vod.TenantID, &resp.AuthorityClusterPeers)
		return resp, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"internal_name": internalName,
			"error":         err,
		}).Error("Database error resolving VOD internal_name")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.ResolveArtifactInternalNameResponse{Found: false}, nil
}

// ResolveIdentifier provides unified resolution across all Commodore registries.
// A customer finds only its own streams and assets.
// Enriches found responses with cluster context from Quartermaster.
func (s *CommodoreServer) ResolveIdentifier(ctx context.Context, req *commodorepb.ResolveIdentifierRequest) (*commodorepb.ResolveIdentifierResponse, error) {
	resp, err := s.resolveIdentifierLookup(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Found && resp.TenantId != "" {
		if route, routeErr := s.resolveClusterRouteForTenant(ctx, resp.TenantId); routeErr == nil {
			resp.ClusterPeers = route.clusterPeers
			resp.OriginClusterId = route.clusterID
		}
	}
	return resp, nil
}

// resolveIdentifierLookup checks all Commodore registries for the identifier.
// Lookup order: streams (stream_id, internal_name, playback_id), clips, DVR, VOD
func (s *CommodoreServer) resolveIdentifierLookup(ctx context.Context, req *commodorepb.ResolveIdentifierRequest) (*commodorepb.ResolveIdentifierResponse, error) {
	identifier := req.GetIdentifier()
	if identifier == "" {
		return nil, status.Error(codes.InvalidArgument, "identifier is required")
	}

	tenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	var resolved commodoredb.ResolveIdentifierCatalogRow
	err = s.retryPostgres(ctx, func() error {
		var queryErr error
		resolved, queryErr = commodoredb.New(s.db).ResolveIdentifierCatalog(ctx, commodoredb.ResolveIdentifierCatalogParams{
			IncludeIds:     globalid.IsUUID(identifier),
			Identifier:     identifier,
			EnforceTenant:  enforceTenant,
			CallerTenantID: tenantID,
		})
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResolveIdentifierResponse{Found: false}, nil
	}
	if err != nil {
		s.logger.WithError(err).Error("Database error resolving identifier catalog")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &commodorepb.ResolveIdentifierResponse{
		Found:              true,
		TenantId:           resolved.TenantID,
		UserId:             resolved.UserID,
		InternalName:       resolved.InternalName,
		IdentifierType:     resolved.IdentifierType,
		IsRecordingEnabled: resolved.IsRecordingEnabled,
		StreamId:           resolved.StreamID,
		RequiresAuth:       resolved.RequiresAuth,
		ArtifactHash:       resolved.ArtifactHash,
	}, nil
}

// ============================================================================
// WALLET IDENTITY
// ============================================================================

// errWalletIdentityConflict rolls back a wallet signup whose identity insert lost
// the unique race to another replica, so the winner is read outside the aborted tx.
var errWalletIdentityConflict = errors.New("wallet identity created concurrently")

// GetOrCreateWalletUser looks up or creates a tenant/user for a verified wallet address.
// This is called after a wallet-auth challenge signature has been verified.
// If the wallet is not known, creates a new tenant (prepaid) + user (email=NULL) + wallet_identity.
// A suspended tenant keeps its wallets, so its wallet is refused instead of
// creating another tenant.
func (s *CommodoreServer) GetOrCreateWalletUser(ctx context.Context, req *commodorepb.GetOrCreateWalletUserRequest) (*commodorepb.GetOrCreateWalletUserResponse, error) {
	response, err := s.getOrCreateWalletUser(ctx, req)
	if err != nil || response.GetIsNew() {
		return response, err
	}
	suspended, err := commodoredb.New(s.db).IsTenantSuspended(ctx, response.GetTenantId())
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", response.GetTenantId()).Error("Failed to read tenant suspension for a wallet")
		return nil, status.Error(codes.Internal, "failed to read tenant state")
	}
	if suspended {
		return nil, grpcutil.AccountSuspendedSignInError()
	}
	return response, nil
}

// getOrCreateWalletUser resolves the wallet's account without deciding its
// access. Sign-in reads the user's state itself and audits the refusal.
func (s *CommodoreServer) getOrCreateWalletUser(ctx context.Context, req *commodorepb.GetOrCreateWalletUserRequest) (*commodorepb.GetOrCreateWalletUserResponse, error) {
	chainType := req.GetChainType()
	walletAddress := req.GetWalletAddress()

	// Validate chain type
	if !auth.IsValidChainType(chainType) {
		return nil, status.Errorf(codes.InvalidArgument, "unsupported chain type: %s", chainType)
	}

	// Normalize wallet address
	normalizedAddress, err := auth.NormalizeAddress(auth.ChainType(chainType), walletAddress)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid wallet address: %v", err)
	}
	// A blocked wallet neither signs in to its account nor creates one.
	if blockedErr := s.refuseBlockedWallet(ctx, normalizedAddress); blockedErr != nil {
		return nil, blockedErr
	}
	queries := commodoredb.New(s.db)

	// Try to find existing wallet identity (query only commodore.* tables)
	var tenantID, userID string
	walletIdentity, err := queries.GetWalletIdentityByAddress(ctx, commodoredb.GetWalletIdentityByAddressParams{
		ChainType:     chainType,
		WalletAddress: normalizedAddress,
	})

	if err == nil {
		tenantID = walletIdentity.TenantID
		userID = walletIdentity.UserID
		// Existing wallet found - update last_auth_at
		if touchErr := queries.TouchWalletIdentityAuth(ctx, commodoredb.TouchWalletIdentityAuthParams{
			ChainType:     chainType,
			WalletAddress: normalizedAddress,
		}); touchErr != nil {
			s.logger.WithError(touchErr).Debug("Failed to update wallet last_auth_at")
		}

		// Get billing info via Purser gRPC (not DB JOIN)
		billingModel := "prepaid"
		if s.purserClient != nil {
			billingStatus, billingErr := s.purserClient.GetTenantAdmissionStatus(ctx, tenantID)
			if billingErr != nil {
				s.logger.WithFields(logging.Fields{
					"tenant_id": tenantID,
					"error":     billingErr,
				}).Warn("Failed to get billing status from Purser, using default")
			} else {
				billingModel = billingStatus.BillingModel
			}
		}

		s.logger.WithFields(logging.Fields{
			"chain_type":     chainType,
			"wallet_address": normalizedAddress,
			"tenant_id":      tenantID,
			"user_id":        userID,
		}).Info("Wallet identity found")

		return &commodorepb.GetOrCreateWalletUserResponse{
			TenantId:      tenantID,
			UserId:        userID,
			IsNew:         false,
			BillingModel:  billingModel,
			WalletAddress: normalizedAddress,
		}, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithError(err).Error("Failed to lookup wallet identity")
		return nil, status.Error(codes.Internal, "failed to lookup wallet identity")
	}

	// Wallet not found - create new tenant, user, and wallet identity
	if blockedErr := s.refuseNewAccount(ctx, signupMethodWallet, requestClientIP(ctx)); blockedErr != nil {
		return nil, blockedErr
	}
	network := walletSignupNetwork(requestClientIP(ctx))
	if limitErr := s.takeWalletSignup(ctx, network); limitErr != nil {
		if status.Code(limitErr) != codes.Unavailable {
			s.countSignupRefusal(ctx, signupMethodWallet, signupRefusedLimited)
		}
		return nil, limitErr
	}
	accountCreated := false
	defer func() {
		if !accountCreated {
			s.returnWalletSignup(ctx, network)
		}
	}()

	// 1. Create tenant via Quartermaster gRPC (not direct DB INSERT)
	if s.quartermasterClient == nil {
		return nil, status.Error(codes.Internal, "quartermaster client not available")
	}
	tenantName := "Wallet: " + normalizedAddress[:10] + "..."
	provisioningKey := "wallet:" + chainType + ":" + normalizedAddress
	tenantResp, err := s.quartermasterClient.CreateTenant(ctx, &quartermasterpb.CreateTenantRequest{
		Name:            tenantName,
		Attribution:     req.GetAttribution(),
		ProvisioningKey: &provisioningKey,
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to create tenant via Quartermaster")
		return nil, status.Error(codes.Internal, "failed to create tenant")
	}
	tenantID = tenantResp.Tenant.Id

	// 2. Initialize prepaid account via Purser gRPC (not direct DB INSERT)
	if s.purserClient == nil {
		return nil, status.Error(codes.Internal, "purser client not available")
	}
	_, err = s.purserClient.InitializePrepaidAccount(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).Error("Failed to initialize prepaid account via Purser")
		return nil, status.Error(codes.Internal, "failed to initialize prepaid account")
	}

	// 3. Create user and wallet identity in local commodore.* tables (owned by this service)
	shortAddr := normalizedAddress
	if len(shortAddr) >= 8 {
		shortAddr = shortAddr[2:8]
	}
	var identityErr error
	txErr := s.withStatusTx(ctx,
		func(err error) error {
			s.logger.WithError(err).Error("Failed to begin transaction")
			return status.Error(codes.Internal, "failed to create wallet account")
		},
		func(err error) error {
			s.logger.WithError(err).Error("Failed to commit transaction")
			return status.Error(codes.Internal, "failed to create wallet account")
		},
		func(tx *sql.Tx) error {
			identityErr = nil
			txQueries := commodoredb.New(tx)

			userID = uuid.NewString()
			if insertErr := txQueries.InsertWalletUser(ctx, commodoredb.InsertWalletUserParams{
				ID:        userID,
				TenantID:  tenantID,
				FirstName: sql.NullString{String: "Wallet " + shortAddr, Valid: true},
			}); insertErr != nil {
				s.logger.WithError(insertErr).Error("Failed to create user")
				return txStatus(status.Error(codes.Internal, "failed to create user"), insertErr)
			}

			if insertErr := txQueries.InsertWalletIdentity(ctx, commodoredb.InsertWalletIdentityParams{
				WalletAddress: normalizedAddress,
				ChainType:     chainType,
				TenantID:      tenantID,
				UserID:        userID,
			}); insertErr != nil {
				if fwdb.SQLState(insertErr) == "23505" {
					// Another replica completed the same wallet signup after both callers
					// converged on Quartermaster's provisioning key. Roll back this local
					// user; the winner is read after the transaction ends.
					identityErr = insertErr
					return errWalletIdentityConflict
				}
				s.logger.WithError(insertErr).Error("Failed to create wallet identity")
				return txStatus(status.Error(codes.Internal, "failed to create wallet identity"), insertErr)
			}
			return nil
		})
	if errors.Is(txErr, errWalletIdentityConflict) {
		var existingTenantID, existingUserID string
		winner, lookupErr := queries.GetWalletIdentityByAddress(ctx, commodoredb.GetWalletIdentityByAddressParams{
			ChainType:     chainType,
			WalletAddress: normalizedAddress,
		})
		if lookupErr == nil {
			existingTenantID = winner.TenantID
			existingUserID = winner.UserID
			return &commodorepb.GetOrCreateWalletUserResponse{
				TenantId: existingTenantID, UserId: existingUserID, IsNew: false,
				BillingModel: "prepaid", WalletAddress: normalizedAddress,
			}, nil
		}
		s.logger.WithError(identityErr).Error("Failed to create wallet identity")
		return nil, status.Error(codes.Internal, "failed to create wallet identity")
	}
	if txErr != nil {
		return nil, txErr
	}
	accountCreated = true

	s.logger.WithFields(logging.Fields{
		"chain_type":     chainType,
		"wallet_address": normalizedAddress,
		"tenant_id":      tenantID,
		"user_id":        userID,
	}).Info("Created new wallet account")

	return &commodorepb.GetOrCreateWalletUserResponse{
		TenantId:      tenantID,
		UserId:        userID,
		IsNew:         true,
		BillingModel:  "prepaid",
		WalletAddress: normalizedAddress,
	}, nil
}

// ============================================================================
// USER SERVICE (Gateway → Commodore for auth flows)
// ============================================================================

// normalizeEmail returns the stored form of an address offered for an account.
func normalizeEmail(email string) (string, error) {
	return hostname.NormalizeAddress(email)
}

// findByStoredEmail runs find with each form the address of an existing account
// may be stored in until one matches, so accounts created before addresses were
// normalized keep working. It returns sql.ErrNoRows when none does.
func findByStoredEmail[T any](email string, find func(sql.NullString) (T, error)) (T, error) {
	var found T
	err := sql.ErrNoRows
	for _, spelling := range hostname.AddressSpellings(email) {
		found, err = find(sql.NullString{String: spelling, Valid: true})
		if !errors.Is(err, sql.ErrNoRows) {
			return found, err
		}
	}
	return found, err
}

func (s *CommodoreServer) passwordMatches(password, hash string) bool {
	if s.checkPassword != nil {
		return s.checkPassword(password, hash)
	}
	return auth.CheckPassword(password, hash)
}

// Login authenticates a user and returns a JWT token
func (s *CommodoreServer) Login(ctx context.Context, req *commodorepb.LoginRequest) (*commodorepb.AuthResponse, error) {
	email := strings.TrimSpace(req.GetEmail())
	password := req.GetPassword()

	if email == "" || password == "" {
		return nil, status.Error(codes.InvalidArgument, "email and password required")
	}

	// Bot protection: Turnstile (primary) or behavioral (fallback)
	if s.turnstileValidator != nil {
		clientIP := ""
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if ips := md.Get("x-client-ip"); len(ips) > 0 {
				clientIP = ips[0]
			} else if ips := md.Get("x-forwarded-for"); len(ips) > 0 {
				clientIP = strings.Split(ips[0], ",")[0]
			}
		}

		turnstileResp, err := s.turnstileValidator.Verify(ctx, req.GetTurnstileToken(), clientIP)
		if err != nil {
			s.logger.WithError(err).Warn("Turnstile verification request failed")
			if !s.turnstileFailOpen {
				return nil, grpcutil.BotCheckFailedError()
			}
		} else if !turnstileResp.Success {
			s.logger.WithFields(logging.Fields{
				"email":       emailpkg.RedactAddress(email),
				"client_ip":   clientIP,
				"error_codes": turnstileResp.ErrorCodes,
			}).Warn("Login Turnstile verification failed")
			return nil, grpcutil.BotCheckFailedError()
		}
	} else {
		// Fallback: behavioral validation when Turnstile not configured
		if !validateBehavior(req) {
			s.logger.WithField("email", emailpkg.RedactAddress(email)).Warn("Login behavioral bot check failed")
			return nil, grpcutil.BotCheckFailedError()
		}
	}

	// Find user by email
	queries := commodoredb.New(s.db)
	userRow, err := findByStoredEmail(email, func(stored sql.NullString) (commodoredb.GetLoginUserByEmailRow, error) {
		return queries.GetLoginUserByEmail(ctx, stored)
	})

	if errors.Is(err, sql.ErrNoRows) {
		// Spend a wrong password's bcrypt work so the answer's timing does not
		// reveal that no account has this email.
		s.passwordMatches(password, auth.DummyPasswordHash)
		return nil, status.Error(codes.Unauthenticated, "invalid credentials")
	}
	if err != nil {
		s.logger.WithError(err).Error("Database error during login")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	user, err := commodoreUserFromLoginRow(userRow)
	if err != nil {
		s.logger.WithError(err).Error("Invalid user record during login")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Verify password. An account without a password (wallet sign-in) is
	// compared against the dummy hash for equal timing and always rejected.
	passwordOK := false
	if user.PasswordHash == "" {
		s.passwordMatches(password, auth.DummyPasswordHash)
	} else {
		passwordOK = s.passwordMatches(password, user.PasswordHash)
	}
	if !passwordOK {
		if recordErr := s.recordLoginFailed(ctx, user.ID, user.TenantID, "password", "invalid_credentials"); recordErr != nil {
			return nil, recordErr
		}
		return nil, status.Error(codes.Unauthenticated, "invalid credentials")
	}

	// Check account status only after proving the password, so login does not
	// leak account state for incorrect credentials.
	if !user.IsActive {
		if recordErr := s.recordLoginFailed(ctx, user.ID, user.TenantID, "password", sharedauthority.ReasonAccountInactive); recordErr != nil {
			return nil, recordErr
		}
		return nil, s.inactiveUserError(ctx, queries, user.TenantID)
	}
	if !user.IsVerified {
		if recordErr := s.recordLoginFailed(ctx, user.ID, user.TenantID, "password", "email_not_verified"); recordErr != nil {
			return nil, recordErr
		}
		return nil, grpcutil.EmailNotVerifiedError()
	}

	var response *commodorepb.AuthResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		var issueErr error
		info := sessionContextFromRequest(ctx, "password", "web")
		info.passwordHash = user.PasswordHash
		response, issueErr = s.issueUserSessionTx(ctx, tx, user.ID, user.TenantID, info)
		return issueErr
	})
	if err != nil {
		return nil, sessionIssueError(err)
	}
	return response, nil
}

// Register creates a new user account
// currentTermsVersion is the Terms of Service and Acceptable Use Policy
// version published on the marketing site (TERMS_VERSION in
// packages/site-config). Email sign-up must accept exactly this version; the
// register page sends it when the user ticks the acceptance checkbox.
const currentTermsVersion = "2026-12-13"

func (s *CommodoreServer) Register(ctx context.Context, req *commodorepb.RegisterRequest) (*commodorepb.RegisterResponse, error) {
	email := strings.TrimSpace(req.GetEmail())
	password := req.GetPassword()

	if email == "" || password == "" {
		return nil, status.Error(codes.InvalidArgument, "email and password required")
	}

	// Bot protection: Turnstile (primary) or behavioral (fallback)
	if s.turnstileValidator != nil {
		// Get client IP from gRPC metadata if available
		clientIP := ""
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if ips := md.Get("x-client-ip"); len(ips) > 0 {
				clientIP = ips[0]
			} else if ips := md.Get("x-forwarded-for"); len(ips) > 0 {
				clientIP = strings.Split(ips[0], ",")[0]
			}
		}

		turnstileResp, err := s.turnstileValidator.Verify(ctx, req.GetTurnstileToken(), clientIP)
		if err != nil {
			s.logger.WithError(err).Warn("Turnstile verification request failed")
			if !s.turnstileFailOpen {
				return nil, grpcutil.BotCheckFailedError()
			}
		} else if !turnstileResp.Success {
			s.logger.WithFields(logging.Fields{
				"email":       emailpkg.RedactAddress(email),
				"client_ip":   clientIP,
				"error_codes": turnstileResp.ErrorCodes,
			}).Warn("Turnstile verification failed")
			return nil, grpcutil.BotCheckFailedError()
		}
	} else {
		// Fallback: behavioral validation when Turnstile not configured
		if !validateBehavior(req) {
			s.logger.WithField("email", emailpkg.RedactAddress(email)).Warn("Behavioral bot check failed")
			return nil, grpcutil.BotCheckFailedError()
		}
	}

	// Checked before any lookup or tenant creation, so a refused sign-up
	// leaves nothing behind.
	switch req.GetTermsVersion() {
	case currentTermsVersion:
	case "":
		return &commodorepb.RegisterResponse{
			Success: false,
			Message: "You must accept the Terms of Service and Acceptable Use Policy to create an account.",
		}, nil
	default:
		return &commodorepb.RegisterResponse{
			Success: false,
			Message: "The Terms of Service have changed since this page was loaded. Reload the page and accept the current version.",
		}, nil
	}

	email, err := normalizeEmail(email)
	if err != nil {
		return &commodorepb.RegisterResponse{Success: false, Message: "enter a valid email address"}, nil //nolint:nilerr // answered in the response
	}
	if s.isDisposableEmail(ctx, email) {
		s.logger.WithField("email", emailpkg.RedactAddress(email)).Info("Refused registration from a disposable email domain")
		s.countSignupRefusal(ctx, signupMethodEmail, signupRefusedDisposable)
		return &commodorepb.RegisterResponse{
			Success: false,
			Message: "disposable email addresses are not accepted",
		}, nil
	}
	blockedErr := s.refuseBlockedSignupEmail(ctx, email)
	if grpcutil.IsSignupRefused(blockedErr) {
		s.countSignupRefusal(ctx, signupMethodEmail, signupRefusedBlocked)
	}
	if blockedErr == nil {
		blockedErr = s.refuseNewAccount(ctx, signupMethodEmail, requestClientIP(ctx))
	}
	if grpcutil.IsSignupRefused(blockedErr) || grpcutil.IsNetworkRefused(blockedErr) || grpcutil.IsSignupsPaused(blockedErr) {
		return &commodorepb.RegisterResponse{Success: false, Message: status.Convert(blockedErr).Message()}, nil
	}
	if blockedErr != nil {
		return nil, blockedErr
	}

	// Everything that can refuse the request itself comes before the lookup, so
	// a refusal never depends on whether the address has an account.
	if !storableName(req.GetFirstName()) || !storableName(req.GetLastName()) {
		return &commodorepb.RegisterResponse{Success: false, Message: "names can have at most 100 characters"}, nil
	}
	hashedPassword, err := auth.HashPassword(password)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to hash password: %v", err)
	}
	answerAt := time.Now().Add(s.registerAnswerTime)

	// An address that delivers to an existing user's mailbox (a +tag, Gmail
	// dots or googlemail.com) is that user, not a new account. So is one stored in
	// another spelling before addresses were normalized. The caller gets the
	// answer of a new account and the owner gets a mail.
	queries := commodoredb.New(s.db)
	owner, err := queries.FindUserIDByCanonicalEmail(ctx, hostname.AddressVariants(req.GetEmail()))
	if err == nil {
		if queueErr := requestAccountMail(ctx, s.db, owner.ID, owner.TenantID, accountEmailPurposeAddressInUse,
			accountMailRequest{Source: addressUsedToRegister}, addressInUseCooldown); queueErr != nil {
			s.logger.WithError(queueErr).Error("Could not queue account mail")
			return nil, status.Error(codes.Internal, "could not queue the email")
		}
		s.kickAccountEmail(owner.ID, owner.TenantID, accountEmailPurposeAddressInUse)
		s.logger.WithField("user_id", owner.ID).Info("Registration for an address that has an account; owner notified")
		return registrationReceived(ctx, answerAt), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Create tenant via Quartermaster
	var tenantID string
	if s.quartermasterClient != nil {
		provisioningKey := "email:" + email
		resp, createErr := s.quartermasterClient.CreateTenant(ctx, &quartermasterpb.CreateTenantRequest{
			Name:            email, // Use email as initial tenant name
			Attribution:     req.GetAttribution(),
			ProvisioningKey: &provisioningKey,
		})
		if createErr != nil {
			s.logger.WithError(createErr).Error("Failed to create tenant via Quartermaster")
			return nil, status.Errorf(codes.Internal, "failed to create tenant: %v", createErr)
		}
		tenantID = resp.GetTenant().GetId()
	} else {
		// Fallback for testing without Quartermaster
		tenantID = uuid.New().String()
		s.logger.Warn("Quartermaster client not available, using generated tenant ID")
	}

	// Check user limit via Purser (if available)
	if s.purserClient != nil {
		limitCheck, limitErr := s.purserClient.CheckUserLimit(ctx, tenantID, email)
		if limitErr != nil {
			s.logger.WithError(limitErr).Warn("Failed to check user limit with Purser, proceeding anyway")
		} else if !limitCheck.GetAllowed() {
			return &commodorepb.RegisterResponse{
				Success: false,
				Message: "tenant user limit reached",
			}, nil
		}
	}

	// Generate verification token
	verificationToken, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate verification token: %v", err)
	}
	// The stored hash only opens the 24h verification window; the account email outbox replaces it with the token
	// it actually emails.
	tokenHash := hashToken(verificationToken)
	tokenExpiry := time.Now().Add(24 * time.Hour)

	// Check if this is the first user for the tenant (becomes owner)
	userCount, err := queries.CountUsersForTenant(ctx, tenantID)
	role := "member"
	if err == nil && userCount == 0 {
		role = "owner"
	}

	// Create user
	userID := uuid.New().String()
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		if insertErr := commodoredb.New(tx).InsertRegisteredUser(ctx, commodoredb.InsertRegisteredUserParams{
			ID:                userID,
			TenantID:          tenantID,
			Email:             sql.NullString{String: email, Valid: true},
			PasswordHash:      sql.NullString{String: hashedPassword, Valid: true},
			FirstName:         sql.NullString{String: req.GetFirstName(), Valid: true},
			LastName:          sql.NullString{String: req.GetLastName(), Valid: true},
			Role:              role,
			Permissions:       getDefaultPermissions(role),
			VerificationToken: sql.NullString{String: tokenHash, Valid: true},
			TokenExpiresAt:    sql.NullTime{Time: tokenExpiry, Valid: true},
			TermsVersion:      sql.NullString{String: currentTermsVersion, Valid: true},
			TermsAcceptedAt:   sql.NullTime{Time: time.Now().UTC(), Valid: true},
		}); insertErr != nil {
			return insertErr
		}
		if enqueueErr := enqueueAccountEmailTx(ctx, tx, userID, tenantID, accountEmailPurposeVerification); enqueueErr != nil {
			return enqueueErr
		}
		return s.enqueueAuthEventTx(ctx, tx, eventAuthRegistered, userID, tenantID, "password", "")
	})

	if err != nil {
		if fwdb.SQLState(err) == "23505" {
			// Concurrent retries converge on Quartermaster's provisioning key and
			// the unique normalized email. The winning request owns the token/email.
			return registrationReceived(ctx, answerAt), nil
		}
		s.logger.WithError(err).Error("Failed to create user")
		return nil, status.Errorf(codes.Internal, "failed to create user: %v", err)
	}

	// The verification email committed with the user; deliver it now, retried by the outbox worker on failure.
	s.kickAccountEmail(userID, tenantID, accountEmailPurposeVerification)

	// Sync to Listmonk (async, best effort)
	if s.listmonkClient != nil {
		go func(email, first, last string) {
			name := strings.TrimSpace(first + " " + last)
			if name == "" {
				name = "Friend"
			}
			if err := s.listmonkClient.Subscribe(context.Background(), email, name, s.defaultMailingListID, true); err != nil {
				s.logger.WithError(err).Warn("Failed to sync new user to Listmonk")
			}
		}(email, req.GetFirstName(), req.GetLastName())
	}

	s.logger.WithFields(logging.Fields{
		"user_id":   userID,
		"tenant_id": tenantID,
		"email":     emailpkg.RedactAddress(email),
		"role":      role,
	}).Info("User registered successfully via gRPC")

	return registrationReceived(ctx, answerAt), nil
}

// registrationReceived is the one answer to an accepted registration, for a new
// address and for one that already has an account. It is not given before
// answerAt, because creating a tenant takes longer than queueing a mail.
func registrationReceived(ctx context.Context, answerAt time.Time) *commodorepb.RegisterResponse {
	timer := time.NewTimer(time.Until(answerAt))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return &commodorepb.RegisterResponse{
		Success: true,
		Message: "Registration received. Please check your email to continue.",
	}
}

// storableName reports whether a first or last name fits its column.
func storableName(name string) bool {
	return utf8.RuneCountInString(name) <= 100 && !strings.ContainsRune(name, 0)
}

// GetMe returns the current user's profile
func (s *CommodoreServer) GetMe(ctx context.Context, req *commodorepb.GetMeRequest) (*commodorepb.User, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	queries := commodoredb.New(s.db)
	userRow, err := queries.GetUserProfile(ctx, commodoredb.GetUserProfileParams{ID: userID, TenantID: tenantID})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "user not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	user, err := commodoreUserFromProfileRow(userRow)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	result := user.toProtoUser("", "")

	// Fetch linked wallets
	walletRows, err := queries.ListUserWallets(ctx, commodoredb.ListUserWalletsParams{UserID: userID, TenantID: tenantID})
	if err != nil {
		s.logger.WithError(err).Warn("Failed to fetch user wallets")
		// Don't fail the whole request - just return user without wallets
	} else {
		for _, walletRow := range walletRows {
			if !walletRow.CreatedAt.Valid {
				continue
			}
			wallet := &commodorepb.WalletIdentity{
				Id:            walletRow.ID,
				WalletAddress: walletRow.WalletAddress,
				CreatedAt:     timestamppb.New(walletRow.CreatedAt.Time),
			}
			if walletRow.LastAuthAt.Valid {
				wallet.LastAuthAt = timestamppb.New(walletRow.LastAuthAt.Time)
			}
			result.Wallets = append(result.Wallets, wallet)
		}
	}

	return result, nil
}

// Logout revokes only the session named by the authenticated caller.
func (s *CommodoreServer) Logout(ctx context.Context, _ *commodorepb.LogoutRequest) (*commodorepb.LogoutResponse, error) {
	if _, _, err := sessionOwner(ctx); err != nil {
		return nil, err
	}
	currentID := ctxkeys.GetSessionID(ctx)
	if _, err := uuid.Parse(currentID); err != nil {
		return nil, status.Error(codes.FailedPrecondition, "refresh this legacy session before signing out")
	}
	_, err := s.revokeSession(ctx, &commodorepb.RevokeSessionRequest{SessionId: currentID}, "logout")
	if err != nil {
		return nil, err
	}
	return &commodorepb.LogoutResponse{Success: true, Message: "signed out of this session"}, nil
}

// ============================================================================
// BROWSER-HANDOFF + DEVICE LOGIN (Tray / CLI)
// ============================================================================
// The tray uses RFC 7636 PKCE over a RFC 8252 loopback redirect. The CLI uses
// the RFC 8628 Device Authorization Grant. Both flows return the same
// AuthResponse shape as Login — short-lived access token + refresh token —
// so the native client holds a real user session, not a long-lived API key.
//
// Identity-bearing fields (user_id, tenant_id) on session-protected RPCs are
// sourced from the gateway's verified JWT context, never from the client body.
// ============================================================================

const (
	authorizationCodeTTL   = 10 * time.Minute
	deviceCodeTTL          = 10 * time.Minute
	deviceCodePollInterval = 5 * time.Second
)

// validateAuthorizationClient checks that the (client_id, redirect_uri) pair
// is one of the known native-client configurations. Fails closed for any
// unknown client_id so callers can't request tokens for clients we don't
// recognize.
func validateAuthorizationClient(clientID, redirectURI string) error {
	switch clientID {
	case "tray-mac":
		u, err := url.Parse(redirectURI)
		if err != nil || u.Scheme != "http" {
			return status.Error(codes.InvalidArgument, "redirect_uri must be an http loopback URL")
		}
		host := u.Hostname()
		if host != "127.0.0.1" && host != "::1" {
			return status.Error(codes.InvalidArgument, "redirect_uri host must be 127.0.0.1 or ::1")
		}
		if u.Path != "/callback" {
			return status.Error(codes.InvalidArgument, "redirect_uri path must be /callback")
		}
		return nil
	default:
		return status.Error(codes.PermissionDenied, "unknown client_id")
	}
}

// CompleteAuthorization persists a single-use PKCE authorization code bound
// to the caller's code_challenge. Called by the gateway on behalf of the
// webapp /authorize page after the signed-in user approves the request.
func (s *CommodoreServer) CompleteAuthorization(ctx context.Context, req *commodorepb.CompleteAuthorizationRequest) (*commodorepb.CompleteAuthorizationResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetClientId() == "" || req.GetRedirectUri() == "" || req.GetCodeChallenge() == "" {
		return nil, status.Error(codes.InvalidArgument, "client_id, redirect_uri and code_challenge required")
	}
	if req.GetCodeChallengeMethod() != "S256" {
		return nil, status.Error(codes.InvalidArgument, "code_challenge_method must be S256")
	}
	if validateErr := validateAuthorizationClient(req.GetClientId(), req.GetRedirectUri()); validateErr != nil {
		return nil, validateErr
	}

	scope := req.GetScope()
	if scope == "" {
		scope = "account"
	}

	code, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate authorization code: %v", err)
	}
	codeHash := hashToken(code)
	expiresAt := time.Now().Add(authorizationCodeTTL)

	var state sql.NullString
	if reqState := req.GetState(); reqState != "" {
		state = sql.NullString{String: reqState, Valid: true}
	}

	requestInfo := sessionContextFromRequest(ctx, "pkce", req.GetClientId())
	err = commodoredb.New(s.db).InsertAuthorizationCode(ctx, commodoredb.InsertAuthorizationCodeParams{
		TenantID:            tenantID,
		UserID:              userID,
		ClientID:            req.GetClientId(),
		CodeHash:            codeHash,
		CodeChallenge:       req.GetCodeChallenge(),
		CodeChallengeMethod: req.GetCodeChallengeMethod(),
		RedirectUri:         req.GetRedirectUri(),
		Scope:               scope,
		State:               state,
		ExpiresAt:           expiresAt,
		DeviceLabel:         requestInfo.DeviceLabel, ClientVersion: requestInfo.ClientVersion,
		RequestIp: requestInfo.IP, UserAgent: requestInfo.UserAgent,
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to persist authorization code")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.CompleteAuthorizationResponse{
		Code:      code,
		ExpiresAt: timestamppb.New(expiresAt),
	}, nil
}

// ExchangeAuthorizationCode redeems a one-time PKCE authorization code for a
// session (access + refresh tokens). The code_verifier is hashed with SHA-256
// and constant-time compared against the stored code_challenge. The code is
// marked consumed in the same transaction that issues the refresh token, so
// a successful exchange is atomic and a second exchange returns AlreadyExists.
func (s *CommodoreServer) ExchangeAuthorizationCode(ctx context.Context, req *commodorepb.ExchangeAuthorizationCodeRequest) (*commodorepb.AuthResponse, error) {
	if req.GetCode() == "" || req.GetCodeVerifier() == "" || req.GetClientId() == "" || req.GetRedirectUri() == "" {
		return nil, status.Error(codes.InvalidArgument, "code, code_verifier, client_id and redirect_uri required")
	}

	codeHash := hashToken(req.GetCode())

	var (
		resp             *commodorepb.AuthResponse
		userID, tenantID string
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "failed to commit: %v", err) },
		func(tx *sql.Tx) error {
			txQueries := commodoredb.New(tx)

			authorizationRow, err := txQueries.LockAuthorizationCode(ctx, codeHash)

			if errors.Is(err, sql.ErrNoRows) {
				return status.Error(codes.Unauthenticated, "invalid or expired authorization code")
			}
			if err != nil {
				return txStatus(status.Errorf(codes.Internal, "database error: %v", err), err)
			}
			if authorizationRow.ConsumedAt.Valid {
				return status.Error(codes.AlreadyExists, "authorization code already used")
			}
			if authorizationRow.ClientID != req.GetClientId() || authorizationRow.RedirectUri != req.GetRedirectUri() {
				return status.Error(codes.PermissionDenied, "client_id or redirect_uri mismatch")
			}
			if authorizationRow.CodeChallengeMethod != "S256" {
				return status.Error(codes.Internal, "unsupported code_challenge_method")
			}

			h := sha256.Sum256([]byte(req.GetCodeVerifier()))
			computed := base64.RawURLEncoding.EncodeToString(h[:])
			if subtle.ConstantTimeCompare([]byte(computed), []byte(authorizationRow.CodeChallenge)) != 1 {
				return status.Error(codes.PermissionDenied, "code_verifier mismatch")
			}

			if execErr := txQueries.ConsumeAuthorizationCode(ctx, authorizationRow.ID); execErr != nil {
				return txStatus(status.Errorf(codes.Internal, "failed to mark code consumed: %v", execErr), execErr)
			}

			userID, tenantID = authorizationRow.UserID, authorizationRow.TenantID
			resp, err = s.issueUserSessionTx(ctx, tx, userID, tenantID, sessionContextFromClientMetadata("pkce", authorizationRow.ClientID, ctxkeys.AuthClientMetadata{DeviceLabel: authorizationRow.DeviceLabel, Version: authorizationRow.ClientVersion, IP: authorizationRow.RequestIp, UserAgent: authorizationRow.UserAgent}))
			return err
		})
	if txErr != nil {
		return nil, txErr
	}
	return resp, nil
}

// txStatusError is returned from a retrying transaction body when a database
// failure maps to a gRPC status. The status is what the caller receives; the
// database cause stays in the error chain so the retry helper can still
// classify SQLSTATE 40001/40P01 and replay the transaction.
type txStatusError struct {
	status error
	cause  error
}

func (e *txStatusError) Error() string { return e.status.Error() }

func (e *txStatusError) Unwrap() error { return e.cause }

func txStatus(st, cause error) error {
	return &txStatusError{status: st, cause: cause}
}

// withStatusTx runs fn in a retrying transaction. fn may run several times, so
// it must only touch the database and state it resets itself. A final failure
// from fn is returned with any txStatusError unwrapped to its gRPC status;
// begin failures (including cancellation while backing off) go through onBegin
// and commit failures through onCommit.
func (s *CommodoreServer) withStatusTx(ctx context.Context, onBegin, onCommit func(error) error, fn func(*sql.Tx) error) error {
	const (
		phaseBegin = iota
		phaseBody
		phaseCommit
	)
	phase := phaseBegin
	var err error
	for {
		phase = phaseBegin
		err = fwdb.WithRetryablePostgresTxWithHook(ctx, s.db, nil, func(error, int) { phase = phaseBegin }, func(tx *sql.Tx) error {
			phase = phaseBody
			if bodyErr := fn(tx); bodyErr != nil {
				return bodyErr
			}
			phase = phaseCommit
			return nil
		})
		recovered, recoveryErr := s.recoverSessionCap(ctx, err)
		if recoveryErr != nil {
			return sessionIssueError(recoveryErr)
		}
		if !recovered {
			break
		}
	}

	if err == nil {
		return nil
	}
	switch phase {
	case phaseBegin:
		return onBegin(err)
	case phaseCommit:
		return onCommit(err)
	}
	if se, ok := errors.AsType[*txStatusError](err); ok {
		return se.status
	}
	return err
}

// Crockford-style base32 alphabet (drops I, L, O, U) so user_codes can be
// read aloud without ambiguity. 32 chars = no modulo bias from random bytes.
var userCodeEncoding = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

// generateUserCode returns an 8-character dash-formatted code (e.g. "9XKM-3PNZ").
func generateUserCode() (string, error) {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	enc := userCodeEncoding.EncodeToString(b[:])
	if len(enc) < 8 {
		return "", fmt.Errorf("unexpected user_code length %d", len(enc))
	}
	return enc[:4] + "-" + enc[4:8], nil
}

// normalizeUserCode strips non-alphanumeric characters, uppercases, and
// re-inserts the canonical dash so a user typing "abcd efgh" or "abcdefgh"
// matches the stored "ABCD-EFGH".
func normalizeUserCode(input string) string {
	var clean strings.Builder
	for _, r := range strings.ToUpper(input) {
		if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') {
			clean.WriteRune(r)
		}
	}
	s := clean.String()
	if len(s) != 8 {
		return ""
	}
	return s[:4] + "-" + s[4:]
}

// StartDeviceAuthorization initiates a device-code grant for a CLI/headless
// client. Returns a (device_code, user_code) pair plus the verification URL.
// No session required — the user authenticates in a browser at /device.
func (s *CommodoreServer) StartDeviceAuthorization(ctx context.Context, req *commodorepb.StartDeviceAuthorizationRequest) (*commodorepb.StartDeviceAuthorizationResponse, error) {
	clientID := req.GetClientId()
	if clientID == "" {
		return nil, status.Error(codes.InvalidArgument, "client_id required")
	}
	// Known device-grant clients. Add new ones explicitly; fail closed for unknowns.
	if clientID != "cli" && clientID != "tray-mac" {
		return nil, status.Error(codes.PermissionDenied, "unknown client_id")
	}

	scope := req.GetScope()
	if scope == "" {
		scope = "account"
	}

	deviceCode, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate device_code: %v", err)
	}
	deviceCodeHash := hashToken(deviceCode)
	expiresAt := time.Now().Add(deviceCodeTTL)

	// Retry up to 5 times on user_code unique violation. Collision odds at
	// 32^8 are vanishingly small, but be defensive in case of clock skew /
	// long-lived pending codes.
	var userCode string
	queries := commodoredb.New(s.db)
	requestInfo := sessionContextFromRequest(ctx, "device_code", clientID)
	const maxAttempts = 5
	for range maxAttempts {
		userCode, err = generateUserCode()
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to generate user_code: %v", err)
		}
		err = queries.InsertDeviceAuthorization(ctx, commodoredb.InsertDeviceAuthorizationParams{
			ClientID:            clientID,
			DeviceCodeHash:      deviceCodeHash,
			UserCode:            userCode,
			Scope:               scope,
			PollIntervalSeconds: int32(deviceCodePollInterval.Seconds()),
			ExpiresAt:           expiresAt,
			DeviceLabel:         requestInfo.DeviceLabel, ClientVersion: requestInfo.ClientVersion,
			RequestIp: requestInfo.IP, UserAgent: requestInfo.UserAgent,
		})
		if err == nil {
			break
		}
		if fwdb.SQLState(err) == "23505" {
			continue
		}
		return nil, status.Errorf(codes.Internal, "failed to persist device_code: %v", err)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to allocate unique user_code: %v", err)
	}

	verificationURI, err := s.deviceVerificationBaseURL()
	if err != nil {
		return nil, err
	}
	verificationURIComplete := verificationURI + "?user_code=" + url.QueryEscape(userCode)

	return &commodorepb.StartDeviceAuthorizationResponse{
		DeviceCode:              deviceCode,
		UserCode:                userCode,
		VerificationUri:         verificationURI,
		VerificationUriComplete: verificationURIComplete,
		ExpiresInSeconds:        int32(deviceCodeTTL.Seconds()),
		IntervalSeconds:         int32(deviceCodePollInterval.Seconds()),
	}, nil
}

// deviceVerificationBaseURL returns the URL the user visits to approve a
// device code.
func (s *CommodoreServer) deviceVerificationBaseURL() (string, error) {
	settings := s.settings()
	if v := strings.TrimRight(strings.TrimSpace(settings.DeviceVerificationURL), "/"); v != "" {
		return v, nil
	}
	baseURL := strings.TrimRight(strings.TrimSpace(settings.Branding.WebAppURL), "/")
	if baseURL == "" {
		return "", status.Error(codes.FailedPrecondition, "WEBAPP_PUBLIC_URL required")
	}
	return baseURL + "/device", nil
}

// PollDeviceAuthorization is called by the CLI on the returned interval. While
// the user_code is unapproved, returns one of the RFC 8628 §3.5 markers:
// AUTHORIZATION_PENDING, SLOW_DOWN, ACCESS_DENIED, EXPIRED_TOKEN. A code that
// does not exist or was issued to another client is RFC 6749 §5.2
// INVALID_GRANT. The markers use codes whose message reaches the gateway. On
// approval returns a normal AuthResponse and consumes the device_code row.
func (s *CommodoreServer) PollDeviceAuthorization(ctx context.Context, req *commodorepb.PollDeviceAuthorizationRequest) (*commodorepb.AuthResponse, error) {
	if req.GetDeviceCode() == "" || req.GetClientId() == "" {
		return nil, status.Error(codes.InvalidArgument, "device_code and client_id required")
	}

	deviceCodeHash := hashToken(req.GetDeviceCode())

	// committedOutcome is the status returned after a transaction that commits a
	// non-approved poll result (expiry, poll timestamp) instead of a session.
	var (
		resp             *commodorepb.AuthResponse
		userID, tenantID string
		committedOutcome error
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "failed to commit: %v", err) },
		func(tx *sql.Tx) error {
			committedOutcome = nil
			resp = nil
			txQueries := commodoredb.New(tx)

			deviceRow, err := txQueries.LockDeviceAuthorizationByHash(ctx, deviceCodeHash)
			if errors.Is(err, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "INVALID_GRANT")
			}
			if err != nil {
				return txStatus(status.Errorf(codes.Internal, "database error: %v", err), err)
			}
			if deviceRow.ClientID != req.GetClientId() {
				return status.Error(codes.NotFound, "INVALID_GRANT")
			}

			now := time.Now()
			if now.After(deviceRow.ExpiresAt) || deviceRow.Status == "expired" {
				if execErr := txQueries.ExpireDeviceAuthorization(ctx, deviceRow.ID); execErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to expire device_code: %v", execErr), execErr)
				}
				committedOutcome = status.Error(codes.FailedPrecondition, "EXPIRED_TOKEN")
				return nil
			}
			if deviceRow.Status == "denied" {
				committedOutcome = status.Error(codes.FailedPrecondition, "ACCESS_DENIED")
				return nil
			}
			if deviceRow.Status == "pending" {
				// SLOW_DOWN: client polled before its returned interval elapsed.
				if deviceRow.LastPolledAt.Valid && now.Sub(deviceRow.LastPolledAt.Time) < time.Duration(deviceRow.PollIntervalSeconds)*time.Second {
					if execErr := txQueries.TouchDeviceAuthorizationPoll(ctx, deviceRow.ID); execErr != nil {
						return txStatus(status.Errorf(codes.Internal, "failed to record poll: %v", execErr), execErr)
					}
					committedOutcome = status.Error(codes.FailedPrecondition, "SLOW_DOWN")
					return nil
				}
				if execErr := txQueries.TouchDeviceAuthorizationPoll(ctx, deviceRow.ID); execErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to record poll: %v", execErr), execErr)
				}
				committedOutcome = status.Error(codes.FailedPrecondition, "AUTHORIZATION_PENDING")
				return nil
			}
			if deviceRow.Status != "approved" || !deviceRow.UserID.Valid || !deviceRow.TenantID.Valid {
				committedOutcome = status.Error(codes.FailedPrecondition, "AUTHORIZATION_PENDING")
				return nil
			}

			// Approved — issue session and consume the row (DELETE so a re-poll
			// returns INVALID_GRANT on missing row).
			userID, tenantID = deviceRow.UserID.String, deviceRow.TenantID.String
			resp, err = s.issueUserSessionTx(ctx, tx, userID, tenantID, sessionContextFromClientMetadata("device_code", deviceRow.ClientID, ctxkeys.AuthClientMetadata{DeviceLabel: deviceRow.DeviceLabel, Version: deviceRow.ClientVersion, IP: deviceRow.RequestIp, UserAgent: deviceRow.UserAgent}))
			if err != nil {
				return err
			}
			if err := txQueries.DeleteDeviceAuthorization(ctx, deviceRow.ID); err != nil {
				return txStatus(status.Errorf(codes.Internal, "failed to consume device_code: %v", err), err)
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}
	if committedOutcome != nil {
		return nil, committedOutcome
	}
	return resp, nil
}

// LookupDeviceAuthorization returns pending device-code metadata for the
// consent page without approving it.
func (s *CommodoreServer) LookupDeviceAuthorization(ctx context.Context, req *commodorepb.LookupDeviceAuthorizationRequest) (*commodorepb.LookupDeviceAuthorizationResponse, error) {
	if _, _, err := extractUserContext(ctx); err != nil {
		return nil, err
	}
	normalized := normalizeUserCode(req.GetUserCode())
	if normalized == "" {
		return nil, status.Error(codes.InvalidArgument, "invalid user_code")
	}

	var (
		deviceRow        commodoredb.LockDeviceAuthorizationByUserCodeRow
		committedOutcome error
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "failed to commit: %v", err) },
		func(tx *sql.Tx) error {
			committedOutcome = nil
			txQueries := commodoredb.New(tx)

			var err error
			deviceRow, err = txQueries.LockDeviceAuthorizationByUserCode(ctx, normalized)
			if errors.Is(err, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "user_code not found")
			}
			if err != nil {
				return txStatus(status.Errorf(codes.Internal, "database error: %v", err), err)
			}

			if time.Now().After(deviceRow.ExpiresAt) {
				if execErr := txQueries.ExpireDeviceAuthorization(ctx, deviceRow.ID); execErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to expire device_code: %v", execErr), execErr)
				}
				committedOutcome = status.Error(codes.FailedPrecondition, "user_code expired")
				return nil
			}
			if deviceRow.Status != "pending" {
				return status.Error(codes.FailedPrecondition, "user_code already resolved")
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}
	if committedOutcome != nil {
		return nil, committedOutcome
	}

	response := &commodorepb.LookupDeviceAuthorizationResponse{
		ClientId:    deviceRow.ClientID,
		Scope:       deviceRow.Scope,
		ExpiresAt:   timestamppb.New(deviceRow.ExpiresAt),
		DeviceLabel: deviceRow.DeviceLabel, ClientVersion: deviceRow.ClientVersion,
		RequestIp: deviceRow.RequestIp, UserAgent: deviceRow.UserAgent,
		RequestedAt: timestamppb.New(deviceRow.CreatedAt),
	}
	if location := s.sessionGeoIP.Lookup(deviceRow.RequestIp); location != nil {
		response.Location = strings.Trim(strings.Join([]string{location.City, location.CountryName}, ", "), ", ")
	}
	return response, nil
}

// ApproveDeviceAuthorization marks a pending device-code row as approved and
// stamps the calling user's identity onto it. Called by the gateway on behalf
// of the webapp /device page after the signed-in user confirms the displayed
// user_code. user_id / tenant_id MUST come from the gateway session.
func (s *CommodoreServer) ApproveDeviceAuthorization(ctx context.Context, req *commodorepb.ApproveDeviceAuthorizationRequest) (*commodorepb.ApproveDeviceAuthorizationResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	normalized := normalizeUserCode(req.GetUserCode())
	if normalized == "" {
		return nil, status.Error(codes.InvalidArgument, "invalid user_code")
	}

	var (
		deviceRow        commodoredb.LockDeviceAuthorizationByUserCodeRow
		committedOutcome error
	)
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "failed to commit: %v", err) },
		func(tx *sql.Tx) error {
			committedOutcome = nil
			txQueries := commodoredb.New(tx)

			var lockErr error
			deviceRow, lockErr = txQueries.LockDeviceAuthorizationByUserCode(ctx, normalized)
			if errors.Is(lockErr, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "user_code not found")
			}
			if lockErr != nil {
				return txStatus(status.Errorf(codes.Internal, "database error: %v", lockErr), lockErr)
			}

			if time.Now().After(deviceRow.ExpiresAt) {
				if execErr := txQueries.ExpireDeviceAuthorization(ctx, deviceRow.ID); execErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to expire device_code: %v", execErr), execErr)
				}
				committedOutcome = status.Error(codes.FailedPrecondition, "user_code expired")
				return nil
			}
			if deviceRow.Status != "pending" {
				return status.Error(codes.FailedPrecondition, "user_code already resolved")
			}

			if approveErr := txQueries.ApproveDeviceAuthorization(ctx, commodoredb.ApproveDeviceAuthorizationParams{
				UserID:   sql.NullString{String: userID, Valid: true},
				TenantID: sql.NullString{String: tenantID, Valid: true},
				ID:       deviceRow.ID,
			}); approveErr != nil {
				return txStatus(status.Errorf(codes.Internal, "failed to approve device_code: %v", approveErr), approveErr)
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}
	if committedOutcome != nil {
		return nil, committedOutcome
	}

	return &commodorepb.ApproveDeviceAuthorizationResponse{
		Success:  true,
		ClientId: deviceRow.ClientID,
	}, nil
}

// VerifyEmail verifies a user's email address with a token
func (s *CommodoreServer) VerifyEmail(ctx context.Context, req *commodorepb.VerifyEmailRequest) (*commodorepb.VerifyEmailResponse, error) {
	token := req.GetToken()
	if token == "" {
		return nil, status.Error(codes.InvalidArgument, "verification token required")
	}

	// Hash token for lookup (stored hashed in DB)
	tokenHash := hashToken(token)

	// Find user by verification token with expiry check
	queries := commodoredb.New(s.db)
	verificationUser, err := queries.GetVerificationUser(ctx, sql.NullString{String: tokenHash, Valid: true})

	if errors.Is(err, sql.ErrNoRows) {
		return s.confirmEmailLink(ctx, queries, tokenHash)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	if err = s.ensureFreeAccountForVerification(ctx, verificationUser.TenantID); err != nil {
		return nil, err
	}

	// Mark verified only after the idempotent Free account exists. If this
	// update fails, the still-valid token can safely retry the same tenant.
	rowsAffected, err := queries.VerifyUserEmail(ctx, commodoredb.VerifyUserEmailParams{
		ID:                verificationUser.ID,
		TenantID:          verificationUser.TenantID,
		VerificationToken: sql.NullString{String: tokenHash, Valid: true},
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to verify email: %v", err)
	}
	if rowsAffected == 0 {
		// A concurrent click on the same link may have verified the row.
		return s.verifyEmailTokenNotPending(ctx, queries, tokenHash)
	}

	return &commodorepb.VerifyEmailResponse{
		Success: true,
		Message: "email verified successfully",
	}, nil
}

func (s *CommodoreServer) ensureFreeAccountForVerification(ctx context.Context, tenantID string) error {
	if s.purserClient == nil {
		return status.Error(codes.Unavailable, "billing setup is temporarily unavailable; retry verification")
	}
	if _, err := s.purserClient.EnsureFreeAccount(ctx, tenantID); err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Free activation failed during email verification")
		return status.Error(codes.Unavailable, "Free account setup is temporarily unavailable; retry verification")
	}
	return nil
}

// verifyEmailTokenNotPending answers a verification token that matches no
// pending account. A verified account keeps the hash of the link that verified
// it, so a repeated click on that link reports the account as already
// verified; any other token stays invalid.
func (s *CommodoreServer) verifyEmailTokenNotPending(ctx context.Context, queries *commodoredb.Queries, tokenHash string) (*commodorepb.VerifyEmailResponse, error) {
	used, err := queries.IsVerificationTokenOfVerifiedUser(ctx, tokenHash)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if used {
		return &commodorepb.VerifyEmailResponse{
			Success:         true,
			AlreadyVerified: true,
			Message:         "email already verified",
		}, nil
	}
	return &commodorepb.VerifyEmailResponse{
		Success: false,
		Message: "invalid or expired verification token",
	}, nil
}

// ResendVerification queues a new verification link. The outbox worker finds
// out whether the address has an unverified account.
func (s *CommodoreServer) ResendVerification(ctx context.Context, req *commodorepb.ResendVerificationRequest) (*commodorepb.ResendVerificationResponse, error) {
	email := strings.TrimSpace(req.GetEmail())
	if email == "" {
		return nil, status.Error(codes.InvalidArgument, "email required")
	}

	if err := s.verifyRecoveryTurnstile(ctx, req.GetTurnstileToken()); err != nil {
		return nil, err
	}

	if err := s.requestAddressMail(ctx, accountEmailPurposeVerificationResend, email); err != nil {
		return nil, err
	}
	return genericResendVerificationResponse(), nil
}

// ForgotPassword queues a password reset link. The outbox worker finds out
// whether the address has an account.
func (s *CommodoreServer) ForgotPassword(ctx context.Context, req *commodorepb.ForgotPasswordRequest) (*commodorepb.ForgotPasswordResponse, error) {
	email := strings.TrimSpace(req.GetEmail())
	if email == "" {
		return nil, status.Error(codes.InvalidArgument, "email required")
	}
	if err := s.verifyRecoveryTurnstile(ctx, req.GetTurnstileToken()); err != nil {
		return nil, err
	}

	if err := s.requestAddressMail(ctx, accountEmailPurposePasswordReset, email); err != nil {
		return nil, err
	}
	return genericForgotPasswordResponse(), nil
}

func (s *CommodoreServer) verifyRecoveryTurnstile(ctx context.Context, token string) error {
	if s.turnstileValidator == nil {
		return nil
	}
	if strings.TrimSpace(token) == "" {
		return grpcutil.BotCheckFailedError()
	}
	clientIP := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if ips := md.Get("x-client-ip"); len(ips) > 0 {
			clientIP = ips[0]
		} else if ips := md.Get("x-forwarded-for"); len(ips) > 0 {
			clientIP = strings.TrimSpace(strings.Split(ips[0], ",")[0])
		}
	}
	turnstileResp, err := s.turnstileValidator.Verify(ctx, token, clientIP)
	if err != nil {
		s.logger.WithError(err).Warn("Turnstile verification request failed")
		if s.turnstileFailOpen {
			return nil
		}
		return grpcutil.BotCheckFailedError()
	}
	if !turnstileResp.Success {
		return grpcutil.BotCheckFailedError()
	}
	return nil
}

func genericResendVerificationResponse() *commodorepb.ResendVerificationResponse {
	return &commodorepb.ResendVerificationResponse{
		Success: true,
		Message: "if an account exists with that email and is unverified, a new verification link will be sent",
	}
}

func genericForgotPasswordResponse() *commodorepb.ForgotPasswordResponse {
	return &commodorepb.ForgotPasswordResponse{
		Success: true,
		Message: "if an account exists with that email, a reset link will be sent",
	}
}

// ResetPassword resets a user's password with a valid token
func (s *CommodoreServer) ResetPassword(ctx context.Context, req *commodorepb.ResetPasswordRequest) (*commodorepb.ResetPasswordResponse, error) {
	token := req.GetToken()
	password := req.GetPassword()

	if token == "" || password == "" {
		return nil, status.Error(codes.InvalidArgument, "token and password required")
	}

	// Hash token for lookup (uses HMAC if PASSWORD_RESET_SECRET is configured)
	tokenHash := s.hashTokenWithSecret(token)

	// Find user by reset token
	queries := commodoredb.New(s.db)
	userID, err := queries.FindUserByResetToken(ctx, sql.NullString{String: tokenHash, Valid: true})

	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResetPasswordResponse{
			Success: false,
			Message: "invalid or expired reset token",
		}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Hash new password
	hashedPassword, err := auth.HashPassword(password)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to hash password: %v", err)
	}

	// Update the password only if this token is still valid, consume it, and
	// end every session opened with the old password, in one transaction.
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		txQueries := commodoredb.New(tx)
		tenantID, resetErr := txQueries.ResetUserPassword(ctx, commodoredb.ResetUserPasswordParams{
			PasswordHash: sql.NullString{String: hashedPassword, Valid: true},
			ID:           userID,
			ResetToken:   sql.NullString{String: tokenHash, Valid: true},
		})
		if resetErr != nil {
			return resetErr
		}
		if lockErr := lockUserRefreshTokensTx(ctx, tx, userID, tenantID); lockErr != nil {
			return lockErr
		}
		if deleteErr := txQueries.DeleteRefreshTokensForUser(ctx, commodoredb.DeleteRefreshTokensForUserParams{
			UserID: userID, TenantID: tenantID,
		}); deleteErr != nil {
			return deleteErr
		}
		return s.revokeUserSessionsTx(ctx, tx, userID, tenantID, internalv1.SessionRevocationReason_SESSION_REVOCATION_REASON_PASSWORD_RESET)
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "failed to update password: %v", err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return &commodorepb.ResetPasswordResponse{
			Success: false,
			Message: "invalid or expired reset token",
		}, nil
	}

	return &commodorepb.ResetPasswordResponse{
		Success: true,
		Message: "password reset successfully",
	}, nil
}

// UpdateMe updates the current user's profile
func (s *CommodoreServer) UpdateMe(ctx context.Context, req *commodorepb.UpdateMeRequest) (*commodorepb.User, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	if req.PhoneNumber != nil && *req.PhoneNumber != "" {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	if req.FirstName == nil && req.LastName == nil {
		return nil, status.Error(codes.InvalidArgument, "no fields to update")
	}
	queries := commodoredb.New(s.db)
	switch {
	case req.FirstName != nil && req.LastName != nil:
		err = queries.UpdateUserName(ctx, commodoredb.UpdateUserNameParams{
			FirstName: sql.NullString{String: *req.FirstName, Valid: true},
			LastName:  sql.NullString{String: *req.LastName, Valid: true},
			ID:        userID, TenantID: tenantID,
		})
	case req.FirstName != nil:
		err = queries.UpdateUserFirstName(ctx, commodoredb.UpdateUserFirstNameParams{
			FirstName: sql.NullString{String: *req.FirstName, Valid: true}, ID: userID, TenantID: tenantID,
		})
	case req.LastName != nil:
		err = queries.UpdateUserLastName(ctx, commodoredb.UpdateUserLastNameParams{
			LastName: sql.NullString{String: *req.LastName, Valid: true}, ID: userID, TenantID: tenantID,
		})
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to update profile: %v", err)
	}

	// Return updated user
	return s.GetMe(ctx, &commodorepb.GetMeRequest{})
}

// UpdateNewsletter updates the user's newsletter subscription in Listmonk (source of truth)
func (s *CommodoreServer) UpdateNewsletter(ctx context.Context, req *commodorepb.UpdateNewsletterRequest) (*commodorepb.UpdateNewsletterResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// Get user email and name from DB
	newsletterUser, err := commodoredb.New(s.db).GetNewsletterUser(ctx, commodoredb.GetNewsletterUserParams{
		ID: userID, TenantID: tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to fetch user: %v", err)
	}

	if !newsletterUser.Email.Valid || newsletterUser.Email.String == "" {
		return nil, status.Error(codes.FailedPrecondition, "email required for newsletter subscription")
	}

	name := strings.TrimSpace(newsletterUser.FirstName.String + " " + newsletterUser.LastName.String)
	if name == "" {
		name = newsletterUser.Email.String
	}

	if s.listmonkClient == nil {
		return nil, status.Error(codes.Unavailable, "newsletter service not configured")
	}

	if req.GetSubscribed() {
		// Subscribe to the newsletter list
		err = s.listmonkClient.Subscribe(ctx, newsletterUser.Email.String, name, s.defaultMailingListID, true)
	} else {
		// Unsubscribe from the newsletter list (not global blocklist)
		// First get the subscriber ID
		info, exists, lookupErr := s.listmonkClient.GetSubscriber(ctx, newsletterUser.Email.String)
		if lookupErr != nil {
			s.logger.WithError(lookupErr).WithField("email", emailpkg.RedactAddress(newsletterUser.Email.String)).Error("Failed to lookup subscriber in Listmonk")
			return nil, status.Errorf(codes.Internal, "failed to lookup subscriber: %v", lookupErr)
		}
		if !exists {
			// Not subscribed anyway, nothing to do
			return &commodorepb.UpdateNewsletterResponse{
				Success: true,
				Message: "newsletter preference updated",
			}, nil
		}
		err = s.listmonkClient.Unsubscribe(ctx, info.ID, s.defaultMailingListID)
	}
	if err != nil {
		s.logger.WithError(err).WithField("email", emailpkg.RedactAddress(newsletterUser.Email.String)).Error("Failed to update newsletter in Listmonk")
		return nil, status.Errorf(codes.Internal, "failed to update newsletter preference: %v", err)
	}

	return &commodorepb.UpdateNewsletterResponse{
		Success: true,
		Message: "newsletter preference updated",
	}, nil
}

// GetNewsletterStatus returns the user's current newsletter subscription status from Listmonk
func (s *CommodoreServer) GetNewsletterStatus(ctx context.Context, req *commodorepb.GetNewsletterStatusRequest) (*commodorepb.GetNewsletterStatusResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// Get user email from DB
	email, err := commodoredb.New(s.db).GetUserEmail(ctx, commodoredb.GetUserEmailParams{ID: userID, TenantID: tenantID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to fetch user: %v", err)
	}

	if !email.Valid || email.String == "" {
		// Wallet-only users can't have newsletter subscription
		return &commodorepb.GetNewsletterStatusResponse{Subscribed: false}, nil
	}

	if s.listmonkClient == nil {
		return nil, status.Error(codes.Unavailable, "newsletter service not configured")
	}

	// Query Listmonk for subscriber info
	info, exists, err := s.listmonkClient.GetSubscriber(ctx, email.String)
	if err != nil {
		s.logger.WithError(err).WithField("email", emailpkg.RedactAddress(email.String)).Warn("Failed to get subscriber from Listmonk")
		return &commodorepb.GetNewsletterStatusResponse{Subscribed: false}, nil
	}

	// If subscriber doesn't exist in Listmonk, return unsubscribed
	if !exists {
		return &commodorepb.GetNewsletterStatusResponse{Subscribed: false}, nil
	}

	// Check if subscribed to the newsletter list specifically
	return &commodorepb.GetNewsletterStatusResponse{Subscribed: info.IsSubscribedToList(s.defaultMailingListID)}, nil
}

// ============================================================================
// WALLET AUTHENTICATION (x402 / agent access)
// ============================================================================

func (s *CommodoreServer) IssueWalletChallenge(ctx context.Context, req *commodorepb.IssueWalletChallengeRequest) (*commodorepb.IssueWalletChallengeResponse, error) {
	normalizedAddr, err := auth.NormalizeEthAddress(req.GetWalletAddress())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid address: %v", err)
	}
	chainID := req.GetChainId()
	switch chainID {
	case 1, 8453, 42161:
	default:
		return nil, status.Error(codes.InvalidArgument, "unsupported wallet login chain")
	}

	settings := s.settings()
	baseURL := strings.TrimRight(strings.TrimSpace(settings.Branding.WebAppURL), "/")
	parsedURL, err := url.Parse(baseURL)
	if err != nil || parsedURL.Host == "" || !walletChallengeOriginAllowed(parsedURL, settings.Development) {
		return nil, status.Error(codes.FailedPrecondition, "WEBAPP_PUBLIC_URL must be an absolute HTTPS URL (HTTP loopback is allowed in development)")
	}
	nonce, err := generateRandomString(24)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to generate wallet challenge")
	}
	issuedAt := time.Now().UTC().Truncate(time.Second)
	expiresAt := issuedAt.Add(5 * time.Minute)
	message := fmt.Sprintf("%s wants you to sign in with your Ethereum account:\n%s\n\nSign in to FrameWorks.\n\nURI: %s\nVersion: 1\nChain ID: %d\nNonce: %s\nIssued At: %s\nExpiration Time: %s",
		parsedURL.Host, normalizedAddr, baseURL, chainID, nonce, issuedAt.Format(time.RFC3339), expiresAt.Format(time.RFC3339))
	messageHash := sha256.Sum256([]byte(message))
	if err := commodoredb.New(s.db).InsertWalletChallenge(ctx, commodoredb.InsertWalletChallengeParams{
		WalletAddress: normalizedAddr, ChainID: int64(chainID), MessageHash: messageHash[:], ExpiresAt: expiresAt,
	}); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to store wallet challenge: %v", err)
	}
	return &commodorepb.IssueWalletChallengeResponse{
		Message:   message,
		ExpiresAt: timestamppb.New(expiresAt),
	}, nil
}

func walletChallengeOriginAllowed(origin *url.URL, development bool) bool {
	if origin == nil || origin.Host == "" {
		return false
	}
	if origin.Scheme == "https" {
		return true
	}
	if origin.Scheme != "http" || !development {
		return false
	}
	host := strings.ToLower(origin.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (s *CommodoreServer) consumeWalletChallenge(ctx context.Context, walletAddress, message string) error {
	messageHash := sha256.Sum256([]byte(message))
	_, err := commodoredb.New(s.db).ConsumeWalletChallenge(ctx, commodoredb.ConsumeWalletChallengeParams{
		WalletAddress: walletAddress, MessageHash: messageHash[:],
	})
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.Unauthenticated, "wallet challenge is invalid, expired, or already used")
	}
	if err != nil {
		return status.Errorf(codes.Internal, "failed to consume wallet challenge: %v", err)
	}
	return nil
}

func (s *CommodoreServer) verifyWalletProof(ctx context.Context, req *commodorepb.WalletLoginRequest) (commodoreUserRecord, string, bool, error) {
	walletAddr := req.GetWalletAddress()
	message := req.GetMessage()
	signature := req.GetSignature()

	if walletAddr == "" || message == "" || signature == "" {
		return commodoreUserRecord{}, "", false, status.Error(codes.InvalidArgument, "wallet_address, message, and signature required")
	}

	// Normalize before signature verification and challenge consumption so all
	// callers share one address identity regardless of checksum casing.
	normalizedAddr, err := auth.NormalizeEthAddress(walletAddr)
	if err != nil {
		return commodoreUserRecord{}, "", false, status.Errorf(codes.InvalidArgument, "invalid address: %v", err)
	}
	valid, err := auth.VerifyEthSignature(normalizedAddr, message, signature)
	if err != nil {
		s.logger.WithError(err).WithField("wallet", normalizedAddr).Warn("Wallet signature verification failed")
		return commodoreUserRecord{}, "", false, status.Errorf(codes.InvalidArgument, "signature verification failed: %v", err)
	}
	if !valid {
		return commodoreUserRecord{}, "", false, status.Error(codes.Unauthenticated, "invalid signature")
	}
	if challengeErr := s.consumeWalletChallenge(ctx, normalizedAddr, message); challengeErr != nil {
		return commodoreUserRecord{}, "", false, challengeErr
	}

	// Resolve or create wallet identity (single source of truth)
	attr := req.GetAttribution()
	if attr == nil {
		attr = &commonpb.SignupAttribution{
			SignupChannel: "wallet",
			SignupMethod:  "wallet_ethereum",
		}
	}
	walletResp, err := s.getOrCreateWalletUser(ctx, &commodorepb.GetOrCreateWalletUserRequest{
		ChainType:     string(auth.ChainEthereum),
		WalletAddress: normalizedAddr,
		Attribution:   attr,
	})
	if err != nil {
		s.observeWalletRefusal(ctx, normalizedAddr, err)
		if code := status.Code(err); code == codes.PermissionDenied || code == codes.Unavailable || code == codes.ResourceExhausted {
			return commodoreUserRecord{}, "", false, err
		}
		return commodoreUserRecord{}, "", false, status.Errorf(codes.Internal, "failed to resolve wallet user: %v", err)
	}

	userID := walletResp.GetUserId()
	tenantID := walletResp.GetTenantId()

	queries := commodoredb.New(s.db)
	profileRow, err := queries.GetUserProfile(ctx, commodoredb.GetUserProfileParams{ID: userID, TenantID: tenantID})
	if err != nil {
		return commodoreUserRecord{}, "", false, status.Errorf(codes.Internal, "failed to fetch user: %v", err)
	}
	profile, err := commodoreUserFromProfileRow(profileRow)
	if err != nil {
		return commodoreUserRecord{}, "", false, status.Errorf(codes.Internal, "failed to fetch user: %v", err)
	}

	return profile, normalizedAddr, walletResp.GetIsNew(), nil

}

// VerifyWalletAuth consumes one signature challenge and records the user's
// sign-in time, without creating an interactive session, refresh credential or
// sign-in event.
func (s *CommodoreServer) VerifyWalletAuth(ctx context.Context, req *commodorepb.WalletLoginRequest) (*commodorepb.WalletAuthResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service authentication required")
	}
	profile, address, _, err := s.verifyWalletProof(ctx, req)
	if err != nil {
		return nil, err
	}
	queries := commodoredb.New(s.db)
	if !profile.IsActive {
		inactiveErr := s.inactiveUserError(ctx, queries, profile.TenantID)
		s.observeWalletRefusal(ctx, address, inactiveErr)
		return nil, inactiveErr
	}
	// A failed write does not refuse a wallet that proved itself.
	if touchErr := queries.TouchUserLastLogin(ctx, commodoredb.TouchUserLastLoginParams{ID: profile.ID, TenantID: profile.TenantID}); touchErr != nil {
		s.logger.WithError(touchErr).Warn("Failed to record the sign-in time of a wallet user")
	}
	return &commodorepb.WalletAuthResponse{User: profile.toProtoUser(profile.ID, profile.TenantID), WalletAddress: address}, nil
}

// WalletLogin authenticates via Ethereum wallet signature
// If the wallet is not linked to any account, creates a new one (auto-provisioning)
func (s *CommodoreServer) WalletLogin(ctx context.Context, req *commodorepb.WalletLoginRequest) (*commodorepb.AuthResponse, error) { //nolint:govet // Challenge consumption is an independent failure scope.
	profile, normalizedAddr, isNewUser, err := s.verifyWalletProof(ctx, req)
	if err != nil {
		return nil, err
	}
	userID, tenantID := profile.ID, profile.TenantID
	queries := commodoredb.New(s.db)

	// Update last_auth_at on wallet identity
	if touchErr := queries.TouchWalletIdentityAuth(ctx, commodoredb.TouchWalletIdentityAuthParams{
		ChainType: string(auth.ChainEthereum), WalletAddress: normalizedAddr,
	}); touchErr != nil {
		s.logger.WithError(touchErr).Debug("Failed to update wallet last_auth_at")
	}

	if !profile.IsActive {
		if recordErr := s.recordLoginFailed(ctx, userID, tenantID, "wallet", sharedauthority.ReasonAccountInactive); recordErr != nil {
			return nil, recordErr
		}
		inactiveErr := s.inactiveUserError(ctx, queries, tenantID)
		s.observeWalletRefusal(ctx, normalizedAddr, inactiveErr)
		return nil, inactiveErr
	}
	var response *commodorepb.AuthResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		var issueErr error
		info := sessionContextFromRequest(ctx, "wallet", "web")
		info.walletAddress = normalizedAddr
		response, issueErr = s.issueUserSessionTx(ctx, tx, userID, tenantID, info)
		return issueErr
	})
	if err != nil {
		return nil, sessionIssueError(err)
	}
	response.IsNewUser = isNewUser
	return response, nil
}

// LinkWallet links a wallet to the authenticated user's account
func (s *CommodoreServer) LinkWallet(ctx context.Context, req *commodorepb.LinkWalletRequest) (*commodorepb.WalletIdentity, error) { //nolint:govet // Challenge consumption is an independent failure scope.
	userID, tenantID, err := extractInteractiveUserContext(ctx)
	if err != nil {
		return nil, err
	}

	walletAddr := req.GetWalletAddress()
	message := req.GetMessage()
	signature := req.GetSignature()

	if walletAddr == "" || message == "" || signature == "" {
		return nil, status.Error(codes.InvalidArgument, "wallet_address, message, and signature required")
	}

	normalizedAddr, err := auth.NormalizeEthAddress(walletAddr)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid address: %v", err)
	}
	valid, err := auth.VerifyEthSignature(normalizedAddr, message, signature)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "signature verification failed: %v", err)
	}
	if !valid {
		return nil, status.Error(codes.Unauthenticated, "invalid signature")
	}
	if challengeErr := s.consumeWalletChallenge(ctx, normalizedAddr, message); challengeErr != nil {
		return nil, challengeErr
	}
	if blockedErr := s.refuseBlockedWallet(ctx, normalizedAddr); blockedErr != nil {
		return nil, blockedErr
	}

	// Check if wallet is already linked to another user
	queries := commodoredb.New(s.db)
	existingWallet, err := queries.GetWalletIdentityByAddress(ctx, commodoredb.GetWalletIdentityByAddressParams{
		ChainType: string(auth.ChainEthereum), WalletAddress: normalizedAddr,
	})
	if err == nil {
		if existingWallet.UserID == userID {
			return nil, status.Error(codes.AlreadyExists, "wallet already linked to your account")
		}
		return nil, status.Error(codes.AlreadyExists, "wallet already linked to another account")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "failed to check wallet: %v", err)
	}

	// Create wallet identity
	var linkedWallet commodoredb.InsertLinkedWalletRow
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		queries := commodoredb.New(tx)
		if limitErr := refuseWalletOverLimit(ctx, queries, tenantID, userID); limitErr != nil {
			return limitErr
		}
		var insertErr error
		linkedWallet, insertErr = queries.InsertLinkedWallet(ctx, commodoredb.InsertLinkedWalletParams{
			TenantID: tenantID, UserID: userID, WalletAddress: normalizedAddr,
		})
		if insertErr != nil {
			return insertErr
		}
		if !linkedWallet.CreatedAt.Valid {
			return errors.New("linked wallet is missing created_at")
		}
		return s.enqueueAuthEventTx(ctx, tx, eventWalletLinked, userID, tenantID, "wallet", linkedWallet.ID)
	})
	if _, _, _, limited := grpcutil.ResourceLimitState(err); limited {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to link wallet: %v", err)
	}

	return &commodorepb.WalletIdentity{
		Id:            linkedWallet.ID,
		WalletAddress: normalizedAddr,
		CreatedAt:     timestamppb.New(linkedWallet.CreatedAt.Time),
	}, nil
}

// UnlinkWallet removes a wallet from the user's account
func (s *CommodoreServer) UnlinkWallet(ctx context.Context, req *commodorepb.UnlinkWalletRequest) (*commodorepb.UnlinkWalletResponse, error) {
	userID, tenantID, err := extractInteractiveUserContext(ctx)
	if err != nil {
		return nil, err
	}

	walletID := req.GetWalletId()
	if walletID == "" {
		return nil, status.Error(codes.InvalidArgument, "wallet_id required")
	}

	txErr := s.withStatusTx(ctx,
		func(error) error { return status.Error(codes.Internal, "failed to begin wallet unlink") },
		func(error) error { return status.Error(codes.Internal, "failed to commit wallet unlink") },
		func(tx *sql.Tx) error {
			txQueries := commodoredb.New(tx)

			// Locking the user serializes concurrent unlink attempts. Without this lock,
			// two requests could each observe another wallet and remove both, locking a
			// wallet-only user out of the account.
			hasPasswordSignin, lockErr := txQueries.LockUserAuthenticationMethods(ctx, commodoredb.LockUserAuthenticationMethodsParams{
				ID: userID, TenantID: tenantID,
			})
			if errors.Is(lockErr, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "user not found")
			} else if lockErr != nil {
				return txStatus(status.Error(codes.Internal, "failed to verify account authentication methods"), lockErr)
			}

			owned, ownedErr := txQueries.UserOwnsWallet(ctx, commodoredb.UserOwnsWalletParams{
				ID: walletID, UserID: userID, TenantID: tenantID,
			})
			if ownedErr != nil {
				return txStatus(status.Error(codes.Internal, "failed to verify wallet ownership"), ownedErr)
			}
			if !owned {
				return status.Error(codes.NotFound, "wallet not found or not owned by you")
			}

			if !hasPasswordSignin.Valid || !hasPasswordSignin.Bool {
				walletCount, countErr := txQueries.CountUserWallets(ctx, commodoredb.CountUserWalletsParams{
					UserID: userID, TenantID: tenantID,
				})
				if countErr != nil {
					return txStatus(status.Error(codes.Internal, "failed to verify account authentication methods"), countErr)
				}
				if walletCount <= 1 {
					return status.Error(codes.FailedPrecondition, "cannot unlink the final wallet until another sign-in method is configured")
				}
			}

			if _, deleteErr := txQueries.DeleteUserWallet(ctx, commodoredb.DeleteUserWalletParams{
				ID: walletID, UserID: userID, TenantID: tenantID,
			}); deleteErr != nil {
				if errors.Is(deleteErr, sql.ErrNoRows) {
					return status.Error(codes.NotFound, "wallet not found or not owned by you")
				}
				return txStatus(status.Error(codes.Internal, "failed to unlink wallet"), deleteErr)
			}
			if revokeErr := s.endSessionsAfterWalletUnlinkTx(ctx, tx, userID, tenantID); revokeErr != nil {
				return txStatus(status.Error(codes.Internal, "failed to end sessions of the unlinked wallet"), revokeErr)
			}
			if eventErr := s.enqueueAuthEventTx(ctx, tx, eventWalletUnlinked, userID, tenantID, "wallet", walletID); eventErr != nil {
				return txStatus(status.Error(codes.Internal, "failed to record wallet unlink"), eventErr)
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	return &commodorepb.UnlinkWalletResponse{
		Success: true,
		Message: "wallet unlinked",
	}, nil
}

// endSessionsAfterWalletUnlinkTx ends every session of the user except the
// interactive session performing the unlink. Sessions do not record which
// wallet opened them, so a session the unlinked wallet's key opened can only
// be ended by ending the others, as a password change does.
func (s *CommodoreServer) endSessionsAfterWalletUnlinkTx(ctx context.Context, tx *sql.Tx, userID, tenantID string) error {
	keepID := uuid.Nil.String()
	if ctxkeys.GetAuthType(ctx) == "jwt" {
		if current, err := uuid.Parse(ctxkeys.GetSessionID(ctx)); err == nil {
			keepID = current.String()
		}
	}
	queries := commodoredb.New(tx)
	rows, err := queries.RevokeOtherAuthSessions(ctx, commodoredb.RevokeOtherAuthSessionsParams{
		TenantID: tenantID, UserID: userID, ID: keepID, RevokeReason: sql.NullString{String: "password_change", Valid: true},
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err = s.finishAuthSessionRevocationTx(ctx, tx, row, internalv1.SessionRevocationReason_SESSION_REVOCATION_REASON_PASSWORD_CHANGE); err != nil {
			return err
		}
	}
	if err = lockUserRefreshTokensTx(ctx, tx, userID, tenantID); err != nil {
		return err
	}
	return queries.DeleteOtherLegacyRefreshTokens(ctx, commodoredb.DeleteOtherLegacyRefreshTokensParams{
		TenantID: tenantID, UserID: userID, SessionID: sql.NullString{String: keepID, Valid: true},
	})
}

// ListWallets returns all wallets linked to the authenticated user
func (s *CommodoreServer) ListWallets(ctx context.Context, req *commodorepb.ListWalletsRequest) (*commodorepb.ListWalletsResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := commodoredb.New(s.db).ListUserWallets(ctx, commodoredb.ListUserWalletsParams{UserID: userID, TenantID: tenantID})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list wallets: %v", err)
	}

	var wallets []*commodorepb.WalletIdentity
	for _, row := range rows {
		if !row.CreatedAt.Valid {
			continue
		}
		w := &commodorepb.WalletIdentity{
			Id:            row.ID,
			WalletAddress: row.WalletAddress,
			CreatedAt:     timestamppb.New(row.CreatedAt.Time),
		}
		if row.LastAuthAt.Valid {
			w.LastAuthAt = timestamppb.New(row.LastAuthAt.Time)
		}
		wallets = append(wallets, w)
	}

	return &commodorepb.ListWalletsResponse{Wallets: wallets}, nil
}

// ============================================================================
// STREAM SERVICE (Gateway → Commodore for stream CRUD)
// ============================================================================

// CreateStream creates a new stream for the authenticated user
func (s *CommodoreServer) CreateStream(ctx context.Context, req *commodorepb.CreateStreamRequest) (*commodorepb.CreateStreamResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}
	liveVideoABR, abrErr := normalizeLiveVideoABR(req.GetLiveVideoAbr())
	if abrErr != nil {
		return nil, status.Error(codes.InvalidArgument, abrErr.Error())
	}

	ladderChoice, err := s.checkTranscodeLadderChoice(ctx, tenantID, req.GetTranscodeLadder())
	if err != nil {
		return nil, err
	}

	if suspendErr := s.refuseBillingSuspended(ctx, tenantID, "create new streams"); suspendErr != nil {
		return nil, suspendErr
	}

	title := req.GetTitle()
	if title == "" {
		title = "Untitled Stream"
	}
	ingestMode := normalizeIngestMode(req.GetIngestMode())
	if ingestMode == "" {
		ingestMode = "push"
	}
	var pullClass pullsource.Class
	var pullSourceURI string
	var legacyPins *commodorepb.PullSourceAllowedClustersInput
	if ingestMode == "pull" {
		if req.GetPullSource() == nil || strings.TrimSpace(req.GetPullSource().GetSourceUri()) == "" {
			return nil, status.Error(codes.InvalidArgument, "pull_source.source_uri required for pull streams")
		}
		if pullSourceURI, err = s.admitCustomerAddress(ctx, tenantID, customeraddress.PullSource, req.GetPullSource().GetSourceUri()); err != nil {
			return nil, err
		}
		if pullClass, err = classifyPullSourceURI(pullSourceURI); err != nil {
			return nil, err
		}
		legacyPins = req.GetPullSource().GetAllowedClusters()
	} else if ingestMode != "push" {
		return nil, status.Errorf(codes.InvalidArgument, "unsupported ingest_mode %q", req.GetIngestMode())
	}
	placementPlan, err := s.prepareStreamPlacement(ctx, tenantID, req.GetSourceLocation(), legacyPins, ingestMode == "pull" && pullClass == pullsource.ClassPrivate)
	if err != nil {
		return nil, err
	}
	// The legacy pin column mirrors the restricted clusters so replicas that
	// still read pins enforce the same cluster set.
	pullAllowedClusterIDs := legacyPinColumn(placementPlan.location)

	var created commodoredb.CreateUserStreamProcedureRow
	var placementResult placementpolicy.SystemApplyResult
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error {
			return status.Errorf(codes.Internal, "failed to commit stream creation: %v", err)
		},
		func(tx *sql.Tx) error {
			txQueries := commodoredb.New(tx)
			placementResult = placementpolicy.SystemApplyResult{}

			if limitErr := refuseStreamOverLimit(ctx, txQueries, tenantID); limitErr != nil {
				return limitErr
			}

			// Keep stream creation and requested initial state atomic. Pull streams
			// must not leak as push streams if source persistence fails.
			var err error
			created, err = txQueries.CreateUserStreamProcedure(ctx, commodoredb.CreateUserStreamProcedureParams{
				TenantID: tenantID, UserID: userID, Title: title,
			})
			if err != nil {
				s.logger.WithError(err).Error("Failed to create stream")
				return txStatus(status.Errorf(codes.Internal, "failed to create stream: %v", err), err)
			}
			if ladderChoice != "" {
				if ladderErr := txQueries.SetCreatedStreamTranscodeLadder(ctx, commodoredb.SetCreatedStreamTranscodeLadderParams{TranscodeLadder: ladderChoice, StreamID: created.StreamID, TenantID: tenantID}); ladderErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to set stream ladder: %v", ladderErr), ladderErr)
				}
			}
			if liveVideoABR != "INHERIT" {
				if err = txQueries.SetCreatedStreamLiveVideoABR(ctx, commodoredb.SetCreatedStreamLiveVideoABRParams{
					LiveVideoAbr: liveVideoABR, ID: created.StreamID, TenantID: tenantID,
				}); err != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to set stream ABR: %v", err), err)
				}
			}
			if ingestMode == "pull" {
				var encURI string
				encURI, err = s.pullSourceEncryptor.Encrypt(pullSourceURI)
				if err != nil {
					return status.Errorf(codes.Internal, "failed to encrypt pull source: %v", err)
				}
				err = txQueries.MarkCreatedStreamPull(ctx, commodoredb.MarkCreatedStreamPullParams{
					ID: created.StreamID, TenantID: tenantID,
				})
				if err == nil {
					err = txQueries.InsertCreatedPullSource(ctx, commodoredb.InsertCreatedPullSourceParams{
						StreamID:          created.StreamID,
						SourceUriEnc:      encURI,
						Enabled:           pullSourceEnabled(req.GetPullSource()),
						AllowedClusterIds: pullAllowedClusterIDs,
					})
				}
				if err != nil {
					s.logger.WithError(err).WithField("stream_id", created.StreamID).Error("Failed to persist pull source")
					return txStatus(status.Errorf(codes.Internal, "failed to persist pull source: %v", err), err)
				}
			}
			if placementPlan.needsApply() {
				if placementResult, err = applyStreamPlacement(ctx, tx, tenantID, created.StreamID, userID, placementPlan); err != nil {
					return err
				}
			}

			// Update description if provided
			if req.GetDescription() != "" {
				err = txQueries.SetCreatedStreamDescription(ctx, commodoredb.SetCreatedStreamDescriptionParams{
					Description: sql.NullString{String: req.GetDescription(), Valid: true}, ID: created.StreamID,
				})
				if err != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to update stream description: %v", err), err)
				}
			}

			// Update recording setting if requested
			if req.GetIsRecording() {
				err = txQueries.EnableCreatedStreamRecording(ctx, created.StreamID)
				if err != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to enable recording: %v", err), err)
				}
			}

			changedFields := []string{"title"}
			if liveVideoABR != "INHERIT" {
				changedFields = append(changedFields, "live_video_abr")
			}
			if req.GetDescription() != "" {
				changedFields = append(changedFields, "description")
			}
			if req.GetIsRecording() {
				changedFields = append(changedFields, "is_recording_enabled")
			}
			if ingestMode == "pull" {
				changedFields = append(changedFields, "ingest_mode", "pull_source")
			}
			if placementResult.Changed {
				changedFields = append(changedFields, "source_location")
			}
			if eventErr := s.enqueueEventTx(ctx, tx, s.buildStreamChangeEvent(eventStreamCreated, tenantID, userID, created.StreamID, changedFields),
				&domainEvent{msg: &publicv1.StreamCreated{StreamId: created.StreamID, Name: title, PlaybackId: created.PlaybackID}, aggregateID: created.StreamID}); eventErr != nil {
				return txStatus(status.Errorf(codes.Internal, "failed to record stream creation: %v", eventErr), eventErr)
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	resp := &commodorepb.CreateStreamResponse{
		Id:             created.StreamID,
		StreamKey:      created.StreamKey,
		PlaybackId:     created.PlaybackID,
		Title:          title,
		Description:    req.GetDescription(),
		Status:         "offline",
		IngestMode:     ingestMode,
		SourceLocation: sourceLocationToProto(placementpolicy.SourceLocationOf(placementResult.Policy)),
	}
	if placementResult.Changed {
		resp.SourceLocationWarnings = mediaPlacementWarnings(placementResult.Previous, placementResult.Policy)
	}
	if ingestMode == "pull" {
		resp.PullSource = buildPullSourceView(req.GetPullSource().GetSourceUri(), pullSourceEnabled(req.GetPullSource()), pullClass, pullAllowedClusterIDs)
	}

	// Populate cluster-level base domains from Quartermaster routing data.
	if route, err := s.resolveClusterRouteForTenant(ctx, tenantID); err == nil && route.clusterSlug != "" && route.baseURL != "" {
		ingest := fmt.Sprintf("edge-ingest.%s.%s", route.clusterSlug, route.baseURL)
		edge := fmt.Sprintf("edge-egress.%s.%s", route.clusterSlug, route.baseURL)
		play := fmt.Sprintf("foghorn.%s.%s", route.clusterSlug, route.baseURL)
		resp.IngestDomain = &ingest
		resp.EdgeDomain = &edge
		resp.PlayDomain = &play

		if route.clusterName != "" {
			resp.PreferredClusterLabel = &route.clusterName
		}

		// Official cluster domains (geographic coverage from billing tier)
		if route.officialClusterSlug != "" && route.officialBaseURL != "" {
			offIngest := fmt.Sprintf("edge-ingest.%s.%s", route.officialClusterSlug, route.officialBaseURL)
			offEdge := fmt.Sprintf("edge-egress.%s.%s", route.officialClusterSlug, route.officialBaseURL)
			offPlay := fmt.Sprintf("foghorn.%s.%s", route.officialClusterSlug, route.officialBaseURL)
			resp.OfficialIngestDomain = &offIngest
			resp.OfficialEdgeDomain = &offEdge
			resp.OfficialPlayDomain = &offPlay
			if route.officialClusterName != "" {
				resp.OfficialClusterLabel = &route.officialClusterName
			}
		}
	}

	// Add global root and tenant alias domain fields.
	s.populateTieredDomains(ctx, tenantID, resp)

	return resp, nil
}

// populateTieredDomains adds the three-tier URL surface to a
// CreateStreamResponse: global root entrypoints (default for free /
// platform-official tier) and per-tenant alias entrypoints (paid tier
// with active alias). Cluster-concrete fields are populated upstream;
// this function leaves them alone.
func (s *CommodoreServer) populateTieredDomains(ctx context.Context, tenantID string, resp *commodorepb.CreateStreamResponse) {
	rootDomain := s.settings().rootDomain()
	if rootDomain == "" {
		return
	}
	// Global root entrypoints: always populated when configured.
	gIngest := "edge-ingest." + rootDomain
	gEdge := "edge-egress." + rootDomain
	gPlay := "foghorn." + rootDomain
	gLivepeer := "livepeer." + rootDomain
	resp.GlobalIngestDomain = &gIngest
	resp.GlobalEdgeDomain = &gEdge
	resp.GlobalPlayDomain = &gPlay
	resp.GlobalLivepeerDomain = &gLivepeer

	// Tenant alias entrypoints are only safe once Navigator has at
	// least one DNS member published for the alias. A cert_issued row
	// alone only means ACME finished.
	if s.navigatorClient == nil {
		return
	}
	aliasCtx, aliasCancel := context.WithTimeout(ctx, 2*time.Second)
	defer aliasCancel()
	aliasResp, aliasErr := s.navigatorClient.GetTenantAliasStatus(aliasCtx, &dnspb.GetTenantAliasStatusRequest{TenantId: tenantID})
	if aliasErr != nil || aliasResp == nil || !aliasResp.GetFound() || aliasResp.GetStatus() != "cert_issued" || !aliasResp.GetDnsReady() {
		return
	}
	tenantZone := pkgdns.TenantAliasZoneLabel + "." + rootDomain
	apex := aliasResp.GetSubdomain() + "." + tenantZone
	tIngest := "edge-ingest." + apex
	tEdge := "edge-egress." + apex
	tPlay := "foghorn." + apex
	tLivepeer := "livepeer." + apex
	resp.TenantIngestDomain = &tIngest
	resp.TenantEdgeDomain = &tEdge
	resp.TenantPlayDomain = &tPlay
	resp.TenantLivepeerDomain = &tLivepeer
}

// GetStream retrieves a specific stream
func (s *CommodoreServer) GetStream(ctx context.Context, req *commodorepb.GetStreamRequest) (*commodorepb.Stream, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:read"); permissionErr != nil {
		return nil, permissionErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}

	stream, err := s.queryStream(ctx, streamID, userID, tenantID)
	if err != nil {
		return nil, err
	}
	redactStreamKeysForCaller(ctx, stream)
	return stream, nil
}

// ListStreams returns all streams for the authenticated user with keyset pagination
func (s *CommodoreServer) ListStreams(ctx context.Context, req *commodorepb.ListStreamsRequest) (*commodorepb.ListStreamsResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:read"); permissionErr != nil {
		return nil, permissionErr
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	// Optional name search — makes the streams picker account-wide (not just the
	// first page), filtering by title/internal_name server-side.
	var searchLike string
	if search := strings.TrimSpace(req.GetSearch()); search != "" {
		searchLike = "%" + strings.ToLower(search) + "%"
	}

	queries := commodoredb.New(s.db)
	var total int32
	if searchLike != "" {
		total, err = queries.CountStreamsForUserSearch(ctx, commodoredb.CountStreamsForUserSearchParams{
			UserID: userID, TenantID: tenantID, Title: searchLike,
		})
	} else {
		total, err = queries.CountStreamsForUser(ctx, commodoredb.CountStreamsForUserParams{
			UserID: userID, TenantID: tenantID,
		})
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	var streams []*commodorepb.Stream
	applySearch := searchLike != ""
	rowLimit := int32(params.Limit + 1)
	appendConfig := func(config commodoredb.StreamConfigRow) error {
		stream, mapErr := s.streamFromConfigRow(config)
		if mapErr != nil {
			return mapErr
		}
		streams = append(streams, stream)
		return nil
	}
	if params.Direction == pagination.Forward {
		if params.Cursor == nil {
			rows, queryErr := queries.ListStreamsForward(ctx, commodoredb.ListStreamsForwardParams{
				UserID: userID, TenantID: tenantID, ApplySearch: applySearch,
				SearchLike: searchLike, RowLimit: rowLimit,
			})
			if queryErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
			}
			for _, row := range rows {
				if mapErr := appendConfig(row.Config()); mapErr != nil {
					return nil, status.Errorf(codes.Internal, "scan stream: %v", mapErr)
				}
			}
		} else {
			rows, queryErr := queries.ListStreamsForwardAfter(ctx, commodoredb.ListStreamsForwardAfterParams{
				UserID: userID, TenantID: tenantID, ApplySearch: applySearch, SearchLike: searchLike,
				CursorTime: params.Cursor.Timestamp, CursorID: params.Cursor.ID, RowLimit: rowLimit,
			})
			if queryErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
			}
			for _, row := range rows {
				if mapErr := appendConfig(row.Config()); mapErr != nil {
					return nil, status.Errorf(codes.Internal, "scan stream: %v", mapErr)
				}
			}
		}
	} else if params.Cursor == nil {
		rows, queryErr := queries.ListStreamsBackward(ctx, commodoredb.ListStreamsBackwardParams{
			UserID: userID, TenantID: tenantID, ApplySearch: applySearch,
			SearchLike: searchLike, RowLimit: rowLimit,
		})
		if queryErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
		}
		for _, row := range rows {
			if mapErr := appendConfig(row.Config()); mapErr != nil {
				return nil, status.Errorf(codes.Internal, "scan stream: %v", mapErr)
			}
		}
	} else {
		rows, queryErr := queries.ListStreamsBackwardBefore(ctx, commodoredb.ListStreamsBackwardBeforeParams{
			UserID: userID, TenantID: tenantID, ApplySearch: applySearch, SearchLike: searchLike,
			CursorTime: params.Cursor.Timestamp, CursorID: params.Cursor.ID, RowLimit: rowLimit,
		})
		if queryErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
		}
		for _, row := range rows {
			if mapErr := appendConfig(row.Config()); mapErr != nil {
				return nil, status.Errorf(codes.Internal, "scan stream: %v", mapErr)
			}
		}
	}

	var route *clusterRoute
	routeAttempted := false
	for _, stream := range streams {
		if !routeAttempted {
			routeAttempted = true
			if resolved, routeErr := s.resolveClusterRouteForTenant(ctx, tenantID); routeErr == nil {
				route = resolved
			}
		}
		if route != nil {
			s.populateStreamOriginRegion(ctx, tenantID, stream, route)
		}
	}

	// Detect hasMore and trim results
	hasMore := len(streams) > params.Limit
	if hasMore {
		streams = streams[:params.Limit]
	}

	// Reverse results if backward pagination
	if params.Direction == pagination.Backward && len(streams) > 0 {
		for i, j := 0, len(streams)-1; i < j; i, j = i+1, j-1 {
			streams[i], streams[j] = streams[j], streams[i]
		}
	}
	if err := s.attachStreamSourceLocations(ctx, tenantID, streams); err != nil {
		return nil, err
	}
	redactStreamKeysForCaller(ctx, streams...)

	// Build cursors from results
	var startCursor, endCursor string
	if len(streams) > 0 {
		first := streams[0]
		last := streams[len(streams)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.StreamId)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.StreamId)
	}

	// Build response with proper hasNextPage/hasPreviousPage
	resp := &commodorepb.ListStreamsResponse{
		Streams: streams,
		Pagination: &commonpb.CursorPaginationResponse{
			TotalCount: total,
		},
	}
	if startCursor != "" {
		resp.Pagination.StartCursor = &startCursor
	}
	if endCursor != "" {
		resp.Pagination.EndCursor = &endCursor
	}
	if params.Direction == pagination.Forward {
		resp.Pagination.HasNextPage = hasMore
		resp.Pagination.HasPreviousPage = params.Cursor != nil
	} else {
		resp.Pagination.HasPreviousPage = hasMore
		resp.Pagination.HasNextPage = params.Cursor != nil
	}

	return resp, nil
}

// UpdateStream updates a stream's properties
func (s *CommodoreServer) UpdateStream(ctx context.Context, req *commodorepb.UpdateStreamRequest) (*commodorepb.Stream, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	if !globalid.IsUUID(streamID) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}

	// Verify ownership and fetch immutable ingest mode for validation.
	queries := commodoredb.New(s.db)
	currentState, err := queries.GetStreamUpdateState(ctx, commodoredb.GetStreamUpdateStateParams{
		ID: streamID, UserID: userID, TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if req.IngestMode != nil {
		requestedMode := normalizeIngestMode(req.GetIngestMode())
		if requestedMode == "" {
			requestedMode = "push"
		}
		if requestedMode != currentState.IngestMode {
			return nil, status.Error(codes.InvalidArgument, "ingest_mode cannot be changed after stream creation")
		}
	}

	pullSource := req.GetPullSource()
	locationInput := req.GetSourceLocation()
	if pullSource != nil && currentState.IngestMode != "pull" {
		return nil, status.Error(codes.InvalidArgument, "pull_source can only be updated on pull streams")
	}
	// A source_uri is checked in full below, whether or not it is enabled.
	if pullSource != nil && (pullSource.Enabled == nil || pullSource.GetEnabled()) && strings.TrimSpace(pullSource.GetSourceUri()) == "" {
		if verifyErr := s.requireVerifiedForAddress(ctx, tenantID, customeraddress.PullSource); verifyErr != nil {
			return nil, verifyErr
		}
	}
	if locationInput != nil && currentState.IngestMode == "mist_native" {
		return nil, status.Error(codes.InvalidArgument, "a managed stream's source location is declared by bootstrap")
	}
	// Pull-source update intent: we resolve the target state by per-field
	// preserve-or-replace, so the gRPC + GraphQL surface can express "only
	// change enabled" without wiping placement, "only change the location"
	// without touching the URI, etc.
	type pullSourceWritePlan struct {
		writeURI        bool
		encryptedURI    string
		writeEnabled    bool
		enabledValue    bool
		writeAllowed    bool
		allowedClusters []string
	}
	var pullPlan pullSourceWritePlan
	var placementPlan *streamPlacementPlan
	if currentState.IngestMode == "pull" && (pullSource != nil || locationInput != nil) {
		// Load current pull-source row once so every "field unset = preserve"
		// branch can fall back to a real stored value.
		currentURI, currentEnabled, _, loadErr := s.loadPullSourceState(ctx, streamID, userID, tenantID)
		if loadErr != nil {
			return nil, loadErr
		}

		newURI := currentURI
		sourceURIChanged := strings.TrimSpace(pullSource.GetSourceUri()) != ""
		if sourceURIChanged {
			newURI = pullSource.GetSourceUri()
		}

		newEnabled := currentEnabled
		enabledChanged := false
		if pullSource != nil && pullSource.Enabled != nil && pullSource.GetEnabled() != currentEnabled {
			newEnabled = pullSource.GetEnabled()
			enabledChanged = true
		}

		switch {
		case sourceURIChanged:
			if newURI, err = s.admitCustomerAddress(ctx, tenantID, customeraddress.PullSource, newURI); err != nil {
				return nil, err
			}
		case enabledChanged && newEnabled:
			if blockedErr := s.refuseBlockedTargetURI(ctx, blocklistPointPullSource, newURI); blockedErr != nil {
				return nil, blockedErr
			}
		}

		// Placement is revalidated when the URI or the location changes. A pure
		// enabled toggle never re-runs Quartermaster lookups.
		legacyPins := pullSource.GetAllowedClusters()
		if sourceURIChanged || legacyPins != nil || locationInput != nil {
			class, classErr := classifyPullSourceURI(newURI)
			if classErr != nil {
				return nil, classErr
			}
			if placementPlan, err = s.prepareStreamPlacement(ctx, tenantID, locationInput, legacyPins, class == pullsource.ClassPrivate); err != nil {
				return nil, err
			}
		}

		if sourceURIChanged {
			encURI, encErr := s.pullSourceEncryptor.Encrypt(newURI)
			if encErr != nil {
				return nil, status.Errorf(codes.Internal, "failed to encrypt pull source: %v", encErr)
			}
			pullPlan.writeURI = true
			pullPlan.encryptedURI = encURI
		}
		if enabledChanged {
			pullPlan.writeEnabled = true
			pullPlan.enabledValue = newEnabled
		}
		if placementPlan != nil && placementPlan.write {
			// The legacy pin column mirrors the restricted clusters.
			pullPlan.writeAllowed = true
			pullPlan.allowedClusters = legacyPinColumn(placementPlan.location)
		}
	} else if locationInput != nil {
		if placementPlan, err = s.prepareStreamPlacement(ctx, tenantID, locationInput, nil, false); err != nil {
			return nil, err
		}
	}

	updateParams := commodoredb.UpdateStreamFieldsParams{
		StreamID: streamID, UserID: userID, TenantID: tenantID,
	}
	applyStreamUpdate := false
	changedFields := []string{}
	if req.TranscodeLadder != nil {
		choice, choiceErr := s.checkTranscodeLadderChoice(ctx, tenantID, req.GetTranscodeLadder())
		if choiceErr != nil {
			return nil, choiceErr
		}
		updateParams.ApplyTranscodeLadder = true
		updateParams.TranscodeLadder = choice
		applyStreamUpdate = true
		changedFields = append(changedFields, "transcode_ladder")
	}
	if req.LiveVideoAbr != nil {
		liveVideoABR, abrErr := normalizeLiveVideoABR(req.GetLiveVideoAbr())
		if abrErr != nil {
			return nil, status.Error(codes.InvalidArgument, abrErr.Error())
		}
		updateParams.ApplyLiveVideoAbr = true
		updateParams.LiveVideoAbr = liveVideoABR
		applyStreamUpdate = true
		changedFields = append(changedFields, "live_video_abr")
	}

	if req.Name != nil {
		updateParams.ApplyTitle = true
		updateParams.Title = *req.Name
		applyStreamUpdate = true
		changedFields = append(changedFields, "title")
	}
	if req.Description != nil {
		updateParams.ApplyDescription = true
		updateParams.Description = sql.NullString{String: *req.Description, Valid: true}
		applyStreamUpdate = true
		changedFields = append(changedFields, "description")
	}
	if req.Record != nil {
		updateParams.ApplyRecording = true
		updateParams.RecordingEnabled = *req.Record
		applyStreamUpdate = true
		changedFields = append(changedFields, "is_recording_enabled")
	}
	// A chapter interval lies within the dvrpolicy chapter bounds; 0 clears it.
	// The DB CHECK enforces the same bounds, and rejecting here gives callers a
	// clean InvalidArgument.
	if req.DvrChapterIntervalSeconds != nil {
		if iv := req.GetDvrChapterIntervalSeconds(); iv != 0 && !dvrpolicy.ValidChapterInterval(iv) {
			return nil, status.Errorf(codes.InvalidArgument,
				"dvr_chapter_interval_seconds must be between %d and %d, or 0 to clear it",
				dvrpolicy.MinChapterIntervalSeconds, dvrpolicy.MaxChapterIntervalSeconds)
		}
	}
	if req.DvrChapterMode != nil {
		normalized := strings.ToLower(strings.TrimSpace(req.GetDvrChapterMode()))
		if normalized == "fixed_interval" {
			// The interval comes in this request or is already on the row.
			supplied := req.DvrChapterIntervalSeconds != nil && req.GetDvrChapterIntervalSeconds() != 0
			if !supplied {
				existing, lookupErr := queries.GetStreamDVRChapterInterval(ctx, commodoredb.GetStreamDVRChapterIntervalParams{
					ID: streamID, TenantID: tenantID,
				})
				if lookupErr != nil || !existing.Valid || !dvrpolicy.ValidChapterInterval(existing.Int32) {
					return nil, status.Errorf(codes.InvalidArgument,
						"dvr_chapter_mode='fixed_interval' requires dvr_chapter_interval_seconds between %d and %d",
						dvrpolicy.MinChapterIntervalSeconds, dvrpolicy.MaxChapterIntervalSeconds)
				}
			}
		}
	}
	if req.DvrChapterMode != nil {
		// Empty/NONE → set NULL so the CHECK constraint accepts no-chapter
		// streams. Validated values land verbatim; the CHECK enforces the
		// allowed set on write.
		updateParams.ApplyChapterMode = true
		mode := strings.TrimSpace(req.GetDvrChapterMode())
		if mode != "" && strings.ToLower(mode) != "none" {
			updateParams.ChapterMode = sql.NullString{String: mode, Valid: true}
		}
		// Only fixed_interval uses the interval column; any other mode clears
		// it so a previous fixed interval cannot reappear on a later switch.
		if !strings.EqualFold(mode, "fixed_interval") {
			updateParams.ApplyChapterInterval = true
			updateParams.ChapterInterval = sql.NullInt32{}
		}
		applyStreamUpdate = true
		changedFields = append(changedFields, "dvr_chapter_mode")
	}
	if req.DvrChapterIntervalSeconds != nil {
		updateParams.ApplyChapterInterval = true
		if iv := req.GetDvrChapterIntervalSeconds(); iv > 0 {
			updateParams.ChapterInterval = sql.NullInt32{Int32: iv, Valid: true}
		}
		applyStreamUpdate = true
		changedFields = append(changedFields, "dvr_chapter_interval_seconds")
	}
	if req.Monitoring != nil {
		// Tri-state nullable column: INHERIT -> NULL, ON -> true, OFF -> false.
		updateParams.ApplyMonitoring = true
		switch req.GetMonitoring() {
		case commodorepb.MonitoringToggle_MONITORING_TOGGLE_ON:
			updateParams.MonitoringEnabled = sql.NullBool{Bool: true, Valid: true}
		case commodorepb.MonitoringToggle_MONITORING_TOGGLE_OFF:
			updateParams.MonitoringEnabled = sql.NullBool{Bool: false, Valid: true}
		}
		applyStreamUpdate = true
		changedFields = append(changedFields, "monitoring_enabled")
	}

	if !applyStreamUpdate && pullSource == nil && placementPlan == nil {
		return s.queryStream(ctx, streamID, userID, tenantID)
	}

	pullSourceUpdated := false
	var placementResult placementpolicy.SystemApplyResult
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "failed to commit stream update: %v", err) },
		func(tx *sql.Tx) error {
			pullSourceUpdated = false
			placementResult = placementpolicy.SystemApplyResult{}
			attemptChangedFields := append([]string(nil), changedFields...)
			txQueries := commodoredb.New(tx)

			// Placement locks the tenant policy before the stream row, the same order a
			// reviewed placement apply uses, so it runs before the stream row update.
			if placementPlan.needsApply() {
				var placementErr error
				if placementResult, placementErr = applyStreamPlacement(ctx, tx, tenantID, streamID, userID, placementPlan); placementErr != nil {
					return placementErr
				}
			}
			if applyStreamUpdate {
				rows, updateErr := txQueries.UpdateStreamFields(ctx, updateParams)
				if updateErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to update stream: %v", updateErr), updateErr)
				}
				if rows == 0 {
					return status.Error(codes.NotFound, "stream not found")
				}
			}

			if currentState.IngestMode == "pull" {
				if pullPlan.writeURI || pullPlan.writeEnabled || pullPlan.writeAllowed {
					rows, updateErr := txQueries.UpdatePullSourceFields(ctx, commodoredb.UpdatePullSourceFieldsParams{
						ApplyUri:          pullPlan.writeURI,
						SourceUriEnc:      pullPlan.encryptedURI,
						ApplyEnabled:      pullPlan.writeEnabled,
						Enabled:           pullPlan.enabledValue,
						ApplyAllowed:      pullPlan.writeAllowed,
						AllowedClusterIds: pullPlan.allowedClusters,
						StreamID:          streamID,
					})
					if updateErr != nil {
						return txStatus(status.Errorf(codes.Internal, "failed to update pull source: %v", updateErr), updateErr)
					}
					if rows == 0 {
						return status.Error(codes.NotFound, "pull source not found")
					}
					pullSourceUpdated = true
				}
			}
			if placementResult.Changed {
				attemptChangedFields = append(attemptChangedFields, "source_location")
			}
			if pullSourceUpdated {
				attemptChangedFields = append(attemptChangedFields, "pull_source")
			}
			if len(attemptChangedFields) > 0 {
				if eventErr := s.enqueueStreamUpdatedTx(ctx, tx, tenantID, userID, streamID, attemptChangedFields); eventErr != nil {
					return txStatus(status.Errorf(codes.Internal, "failed to record stream update: %v", eventErr), eventErr)
				}
			}
			return nil
		})
	if txErr != nil {
		return nil, txErr
	}

	if req.Record != nil && req.GetRecord() && (!currentState.IsRecordingEnabled.Valid || !currentState.IsRecordingEnabled.Bool) {
		go s.startDVRAfterStreamUpdate(userID, tenantID, streamID, currentState.InternalName)
	}

	stream, err := s.queryStream(ctx, streamID, userID, tenantID)
	if err == nil && placementResult.Changed {
		stream.SourceLocationWarnings = mediaPlacementWarnings(placementResult.Previous, placementResult.Policy)
	}
	return stream, err
}

func (s *CommodoreServer) startDVRAfterStreamUpdate(userID, tenantID, streamID, internalName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, userID)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)

	_, err := s.StartDVR(ctx, &sharedpb.StartDVRRequest{
		StreamId:     &streamID,
		InternalName: internalName,
	})
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"stream_id":     streamID,
			"internal_name": internalName,
		}).Warn("DVR start after stream update failed")
	}
}

// DeleteStream deletes a stream
func (s *CommodoreServer) DeleteStream(ctx context.Context, req *commodorepb.DeleteStreamRequest) (*commodorepb.DeleteStreamResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	if !globalid.IsUUID(streamID) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}

	queries := commodoredb.New(s.db)
	stream, err := queries.GetStreamForDeletion(ctx, commodoredb.GetStreamForDeletionParams{
		ID: streamID, UserID: userID, TenantID: tenantID,
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// PHASE 1 (deleting): in ONE local tx, SOFT-delete the stream (deleted_at set → excluded from all serving/
	// listing/resolve reads) + enqueue ingest revocation and thumbnail cleanup. We do NOT
	// hard-delete the stream row yet: the deletion is not "done" until the SERVING authority (Foghorn) durably holds
	// the tombstone. No RPC is held across this tx.
	txErr := s.withStatusTx(ctx,
		func(err error) error { return status.Errorf(codes.Internal, "failed to begin transaction: %v", err) },
		func(err error) error { return status.Errorf(codes.Internal, "failed to commit: %v", err) },
		func(tx *sql.Tx) error {
			return s.startStreamDeletionTx(ctx, tx, streamID, tenantID)
		})
	if txErr != nil {
		return nil, txErr
	}

	// The TERMINAL stream_deleted event is emitted by finalizeStreamDeletion (below, or by the outbox convergence)
	// — ONLY after Foghorn acks the tombstone — never here at soft-delete time, so a pending deletion is never
	// reported as done. Child-media (clip/DVR) deletion is NOT done here best-effort anymore: it is part of the
	// durable stream-cleanup obligation (dispatchStreamCleanupOutboxRow → deleteStreamChildMedia), so finalization
	// is gated on every child being gone and a delivery outage can never strand surviving clips/DVR.

	// PHASE 2 (tombstoned → deleted) runs inline only while it is a fixed amount of work: the thumbnail tombstone
	// (one RPC per owning cell, concurrently) and the finalize. A stream that still owns clips or DVR recordings
	// returns deletion_pending and its child cascade runs in the stream-cleanup worker, kicked now, because the
	// cascade is one Foghorn delete per child and grows with the stream's media. We NEVER report "deleted" while
	// any child (or the tombstone) is unacknowledged.
	deletionStatus, message := s.completeStreamDeletionInline(ctx, streamID, tenantID)

	return &commodorepb.DeleteStreamResponse{
		Message:        message,
		StreamId:       streamID,
		StreamTitle:    stream.Title,
		DeletedAt:      timestamppb.Now(),
		DeletionStatus: deletionStatus,
	}, nil
}

// startStreamDeletionTx is phase 1 of a stream deletion: it hides the stream and
// records, in the same transaction, the ingest stop and the cleanup that the
// workers deliver.
func (s *CommodoreServer) startStreamDeletionTx(ctx context.Context, tx *sql.Tx, streamID, tenantID string) error {
	txQueries := commodoredb.New(tx)
	if deleteErr := txQueries.SoftDeleteStream(ctx, commodoredb.SoftDeleteStreamParams{ID: streamID, TenantID: tenantID}); deleteErr != nil {
		return txStatus(status.Errorf(codes.Internal, "failed to soft-delete stream: %v", deleteErr), deleteErr)
	}
	target := commodoredb.LiveStreamMediaAuthorityTarget(streamID)
	if stopErr := txQueries.EnqueueMediaAuthorityObligation(ctx, commodoredb.EnqueueMediaAuthorityObligationParams{
		Lane: commodoredb.MediaAuthorityLaneIngestRevocation, TargetKey: target.Key, TargetKind: target.Kind,
		TenantID: tenantID, Reason: "stream_deleted", SourceService: "commodore", SourceEventID: "stream-deleted-stop:" + streamID,
	}); stopErr != nil {
		return txStatus(status.Errorf(codes.Internal, "failed to record stream ingest stop: %v", stopErr), stopErr)
	}
	if _, retainErr := txQueries.RetainDeletedStreamMediaPlacementPolicy(ctx, commodoredb.RetainDeletedStreamMediaPlacementPolicyParams{TenantID: tenantID, StreamID: streamID}); retainErr != nil {
		return txStatus(status.Error(codes.Internal, "failed to retain stream placement policy"), retainErr)
	}

	// Enqueue the cleanup obligation ATOMICALLY with the soft-delete (idempotent on re-delete). The stream-cleanup
	// outbox worker durably delivers it to Foghorn and finalizes the deletion on a positive ack.
	if oErr := s.enqueueStreamCleanupOutbox(ctx, tx, streamID, tenantID); oErr != nil {
		return txStatus(status.Errorf(codes.Internal, "failed to record stream cleanup obligation: %v", oErr), oErr)
	}
	return nil
}

// errParentStreamDeleted fences child-media creation (clip/DVR) against a concurrent stream deletion.
var errParentStreamDeleted = errors.New("parent stream is being deleted")

// fenceParentStreamLive LOCKS the parent stream row FOR UPDATE inside the caller's transaction and returns
// errParentStreamDeleted if the stream is soft-deleted or already gone. DeleteStream's phase-1 UPDATE locks the same
// row, so relative to THIS Commodore transaction the child either commits before the delete or observes the tombstone
// and is refused. This synchronous fence does not span the cross-service creation (Commodore's business row commits
// separately from Foghorn's artifact insert); a child that slips through — created against a stream deleted after this
// check — is durably compensated by the stream-cleanup obligation, whose child-media cascade deletes every enumerated
// clip/DVR before finalization. streamID may be empty (a parentless VOD artifact) → no fence; tenant_id scopes the
// lookup per the repo tenant-isolation rule.
func fenceParentStreamLive(ctx context.Context, tx *sql.Tx, tenantID, streamID string) error {
	if strings.TrimSpace(streamID) == "" {
		return nil
	}
	live, err := commodoredb.New(tx).FenceParentStreamLive(ctx, commodoredb.FenceParentStreamLiveParams{
		ID: streamID, TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return errParentStreamDeleted
	}
	if err != nil {
		return err
	}
	if !live {
		return errParentStreamDeleted
	}
	return nil
}

// finalizeStreamDeletion completes a two-phase stream deletion after the serving authority (Foghorn) has acked the
// thumbnail-cleanup obligation. It runs the hard-delete, the outbox completion, and the TERMINAL stream_deleted
// event ENQUEUE in ONE transaction, so a crash cannot leave a deleted stream without its event (or an event without
// the delete). Idempotent — a re-run after the row is gone deletes zero rows, marks nothing, and (guarded on
// RowsAffected) does not re-emit. stream_deleted and stream.deleted are enqueued in that transaction.
// finalizeStreamDeletion runs the hard-delete + outbox completion + terminal event in one transaction. leaseToken
// FENCES the outbox-completion when set (the outbox-worker convergence path): a stale worker whose lease was
// re-claimed cannot complete a row a peer owns. An empty token is the synchronous DeleteStream fast-path (not a
// claimed worker), which is not fenced.
// claimTenantID is the tenant of the CLAIMED outbox row (decoded from the opaque claim identity on the worker path, or
// the request tenant on the synchronous path); it fences the ownership CAS on tenant in addition to stream_id + lease
// token. It is REQUIRED: an empty tenant fails the finalize (leaving the row for lease-expiry/retry) rather than
// settling tenantlessly — the tenant is NOT NULL on the row and always present in a well-formed claim.
// It runs one transaction attempt: on the worker path the outbox worker replays settlement, and the fast path
// replays it itself, so a retryable failure is never replayed by two layers at once.
func (s *CommodoreServer) finalizeStreamDeletion(ctx context.Context, streamID, claimTenantID, leaseToken string) error {
	if claimTenantID == "" {
		return fmt.Errorf("finalize stream deletion for %s: missing tenant in claim identity", streamID)
	}
	err := fwdb.WithPostgresTx(ctx, s.db, nil,
		func(tx *sql.Tx) error {
			// OWNERSHIP GATE: settle the outbox row FIRST, token-fenced, and REQUIRE it to affect a row.
			// A leased worker whose lease lapsed (the row was re-claimed with a NEW token) — or any duplicate finalize after a
			// peer already completed the row — matches zero rows here and must NOT hard-delete the stream or emit the terminal
			// event. Only the tx that flips this pending row to completed owns the finalization; everything below runs for
			// that single winner, atomically with the settlement. ($2 = '' is the synchronous DeleteStream fast-path, which
			// still requires a pending row so a converged re-run is a clean no-op.)
			// RETURNING the obligation's tenant_id makes it the authoritative attribution for the rest of this tx — the
			// value captured at enqueue time — and lets every query below fence on the owning tenant, not just the (globally
			// unique) stream_id. Zero rows → sql.ErrNoRows → not our obligation, commit nothing.
			queries := commodoredb.New(tx)
			tenantID, err := queries.SettleStreamCleanupForFinalization(ctx, commodoredb.SettleStreamCleanupForFinalizationParams{
				StreamID:   streamID,
				LeaseToken: leaseToken,
				TenantID:   claimTenantID,
			})
			if errors.Is(err, sql.ErrNoRows) {
				// Not our obligation (lease lost, or a peer/fast-path already finalized) — commit nothing.
				return errStreamCleanupNotOwned
			}
			if err != nil {
				return fmt.Errorf("settle stream cleanup outbox: %w", err)
			}

			pendingStop, err := queries.HasUnsettledStreamIngestRevocation(ctx, commodoredb.HasUnsettledStreamIngestRevocationParams{
				TenantID: claimTenantID, TargetKey: commodoredb.LiveStreamMediaAuthorityTarget(streamID).Key,
			})
			if err != nil {
				return fmt.Errorf("read stream ingest stop: %w", err)
			}
			if pendingStop {
				// Revocation delivery reads the retained stream identity and historical cells.
				return errStreamIngestStopPending
			}

			// We own the finalization. Read attribution (user) from the still-soft-deleted row (present until the DELETE
			// below), tenant-fenced, so the terminal event carries tenant/user, then hard-delete and emit — all atomic with
			// the settlement above.
			userID, sErr := queries.GetStreamFinalizationUser(ctx, commodoredb.GetStreamFinalizationUserParams{
				StreamID: streamID,
				TenantID: tenantID,
			})
			if sErr != nil && !errors.Is(sErr, sql.ErrNoRows) {
				return fmt.Errorf("read finalize attribution: %w", sErr)
			}
			// Finalization also covers deletion jobs created before retention was installed.
			if _, retentionErr := queries.RetainDeletedStreamMediaPlacementPolicy(ctx, commodoredb.RetainDeletedStreamMediaPlacementPolicyParams{TenantID: tenantID, StreamID: streamID}); retentionErr != nil {
				return fmt.Errorf("retain finalized stream placement policy: %w", retentionErr)
			}
			n, err := queries.HardDeleteFinalizedStream(ctx, commodoredb.HardDeleteFinalizedStreamParams{
				StreamID: streamID,
				TenantID: tenantID,
			})
			if err != nil {
				return fmt.Errorf("hard-delete finalized stream: %w", err)
			}
			// Enqueue the terminal event ONLY when THIS call performed the hard-delete (RowsAffected > 0), atomically with
			// it — so a converged re-run never double-emits and a crash never suppresses it. Emitting at soft-delete time
			// would tell consumers "deleted" while the saga still reports pending.
			if n > 0 && tenantID != "" {
				if err := s.enqueueEventTx(ctx, tx, s.buildStreamChangeEvent(eventStreamDeleted, tenantID, userID, streamID, nil),
					&domainEvent{msg: &publicv1.StreamDeleted{StreamId: streamID}, aggregateID: streamID}); err != nil {
					return fmt.Errorf("enqueue terminal stream_deleted event: %w", err)
				}
			}
			return nil
		})
	if errors.Is(err, errStreamCleanupNotOwned) {
		return nil
	}
	return err
}

// errStreamCleanupNotOwned rolls back a finalize whose token-fenced settlement
// matched no outbox row, so nothing is committed for an obligation this caller lost.
var errStreamCleanupNotOwned = errors.New("stream cleanup obligation not owned")

// RefreshStreamKey generates a new stream key
func (s *CommodoreServer) RefreshStreamKey(ctx context.Context, req *commodorepb.RefreshStreamKeyRequest) (*commodorepb.RefreshStreamKeyResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	readQueries := commodoredb.New(s.db)
	if validationErr := requirePushStream(ctx, readQueries, streamID, userID, tenantID); validationErr != nil {
		return nil, validationErr
	}

	// Generate new stream key
	newStreamKey, err := generateStreamKey()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate stream key: %v", err)
	}

	// Update the stream (a deletion-pending stream is not actionable — do not rotate its key).
	// stream_updated (stream_key) and stream.key_rotated commit with the new key.
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		queries := commodoredb.New(tx)
		var stopTarget commodoredb.LockIngestStopTargetRow
		if req.GetEndActiveSession() {
			var lockErr error
			stopTarget, lockErr = queries.LockIngestStopTarget(ctx, commodoredb.LockIngestStopTargetParams{TenantID: tenantID, UserID: userID, StreamID: streamID})
			if errors.Is(lockErr, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "stream not found")
			}
			if lockErr != nil {
				return txStatus(status.Error(codes.Internal, "failed to lock ingest owner"), lockErr)
			}
			if stopTarget.IngestMode != "push" {
				return ingestStopModeError(stopTarget.IngestMode)
			}
		}

		rows, refreshErr := commodoredb.New(tx).RefreshPrimaryStreamKey(ctx, commodoredb.RefreshPrimaryStreamKeyParams{
			StreamKey: newStreamKey, ID: streamID, UserID: userID, TenantID: tenantID,
		})
		if refreshErr != nil {
			return status.Errorf(codes.Internal, "failed to refresh stream key: %v", refreshErr)
		}
		if rows == 0 {
			return status.Error(codes.NotFound, "stream not found")
		}
		if enqueueErr := s.enqueueEventTx(ctx, tx, s.buildStreamChangeEvent(eventStreamUpdated, tenantID, userID, streamID, []string{"stream_key"}),
			&domainEvent{msg: &publicv1.StreamKeyRotated{StreamId: streamID}, aggregateID: streamID}); enqueueErr != nil {
			return status.Errorf(codes.Internal, "failed to record stream key rotation: %v", enqueueErr)
		}
		if req.GetEndActiveSession() {
			if _, enqueueErr := enqueueIngestStop(ctx, queries, tenantID, stopTarget, true); enqueueErr != nil {
				return enqueueErr
			}
		}

		return nil
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "failed to refresh stream key: %v", err)
	}

	// Get playback ID
	playbackID, err := readQueries.GetStreamPlaybackID(ctx, commodoredb.GetStreamPlaybackIDParams{
		ID: streamID, UserID: userID, TenantID: tenantID,
	})
	if err != nil {
		s.logger.WithError(err).Warn("Failed to get playback ID for refreshed stream key")
	}

	return &commodorepb.RefreshStreamKeyResponse{
		Message:           "Stream key refreshed successfully",
		StreamId:          streamID,
		StreamKey:         newStreamKey,
		PlaybackId:        playbackID,
		OldKeyInvalidated: true,
	}, nil
}

// ============================================================================
// STREAM KEY SERVICE (legacy single-key compatibility)
// ============================================================================

func requirePushStream(ctx context.Context, queries *commodoredb.Queries, streamID, userID, tenantID string) error {
	if !globalid.IsUUID(streamID) {
		return status.Error(codes.NotFound, "stream not found")
	}
	mode, err := queries.GetStreamIngestModeForUser(ctx, commodoredb.GetStreamIngestModeForUserParams{
		ID: streamID, UserID: userID, TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return status.Errorf(codes.Internal, "database error: %v", err)
	}
	if normalizeIngestMode(mode) != "push" {
		return status.Error(codes.FailedPrecondition, "stream keys are only available for push streams")
	}
	return nil
}

// CreateStreamKey retains the legacy RPC with an explicit rotation instruction.
func (s *CommodoreServer) CreateStreamKey(ctx context.Context, req *commodorepb.CreateStreamKeyRequest) (*commodorepb.StreamKeyResponse, error) {
	if err := s.requireLegacyStreamKeyOwner(ctx, req.GetStreamId()); err != nil {
		return nil, err
	}
	return nil, status.Error(codes.FailedPrecondition, "a stream has one key; use refreshStreamKey")
}

func (s *CommodoreServer) requireLegacyStreamKeyOwner(ctx context.Context, streamID string) error {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return err
	}
	if err := requireTenantStreamPermission(ctx, "streams:write"); err != nil {
		return err
	}
	if streamID == "" {
		return status.Error(codes.InvalidArgument, "stream_id required")
	}
	return requirePushStream(ctx, commodoredb.New(s.db), streamID, userID, tenantID)
}

// ListStreamKeys projects the current primary credential for older SDK lines.
func (s *CommodoreServer) ListStreamKeys(ctx context.Context, req *commodorepb.ListStreamKeysRequest) (*commodorepb.ListStreamKeysResponse, error) {
	if err := s.requireLegacyStreamKeyOwner(ctx, req.GetStreamId()); err != nil {
		return nil, err
	}
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}
	if params.Cursor != nil {
		if params.Cursor.IsSortKey {
			return nil, status.Error(codes.InvalidArgument, "invalid stream key cursor")
		}
	}
	row, err := commodoredb.New(s.db).GetCurrentPrimaryStreamKey(ctx, commodoredb.GetCurrentPrimaryStreamKeyParams{ID: req.GetStreamId(), UserID: userID, TenantID: tenantID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return nil, status.Error(codes.Internal, "database returned stream without timestamps")
	}
	key := &commodorepb.StreamKey{Id: row.ID, TenantId: row.TenantID, UserId: row.UserID, StreamId: row.ID, KeyValue: row.StreamKey, KeyName: "Primary Key", IsActive: true, CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time)}
	page := &commonpb.CursorPaginationResponse{TotalCount: 1}
	included := true
	if params.Cursor != nil {
		cmp := row.CreatedAt.Time.Compare(params.Cursor.Timestamp)
		if cmp == 0 {
			cmp = strings.Compare(row.ID, params.Cursor.ID)
		}
		if params.Direction == pagination.Forward {
			included = cmp < 0
			page.HasPreviousPage = true
		} else {
			included = cmp > 0
			page.HasNextPage = true
		}
	}
	result := &commodorepb.ListStreamKeysResponse{StreamKeys: []*commodorepb.StreamKey{}, Pagination: page}
	if included {
		result.StreamKeys = append(result.StreamKeys, key)
		cursor := pagination.EncodeCursor(row.CreatedAt.Time, row.ID)
		page.StartCursor, page.EndCursor = &cursor, &cursor
	}
	return result, nil
}

// DeactivateStreamKey retains the legacy RPC with an explicit rotation instruction.
func (s *CommodoreServer) DeactivateStreamKey(ctx context.Context, req *commodorepb.DeactivateStreamKeyRequest) (*emptypb.Empty, error) {
	if err := s.requireLegacyStreamKeyOwner(ctx, req.GetStreamId()); err != nil {
		return nil, err
	}
	return nil, status.Error(codes.FailedPrecondition, "a stream has one key; use refreshStreamKey")
}

// ============================================================================
// PUSH TARGET SERVICE (Gateway → Commodore for multistream management)
// ============================================================================

const maxPushTargetNameBytes = 255

// maskTargetURI is retained as the package-local boundary used by Commodore
// handlers and their tests. The shared implementation is also used by Bridge's
// Demo Mode so every external response follows the same redaction contract.
func maskTargetURI(uri string) string {
	return restream.MaskTargetURI(uri)
}

// validatePushTargetURI checks that the URI is a valid push target.
func validatePushTargetURI(uri string) error {
	return validatePushTargetURIWithPolicy(uri, restream.DestinationPolicy{})
}

func validatePushTargetURIWithPolicy(uri string, policy restream.DestinationPolicy) error {
	_, err := restream.ParsePushTargetURI(uri, policy)
	return err
}

func normalizePushTargetName(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("name required")
	}
	if len(value) > maxPushTargetNameBytes {
		return "", fmt.Errorf("name exceeds %d bytes", maxPushTargetNameBytes)
	}
	return value, nil
}

func normalizePushTargetPlatform(value string) (string, error) {
	value, ok := restream.NormalizePlatform(value)
	if !ok {
		return "", errors.New("platform must be twitch, youtube, facebook, kick, x, or custom")
	}
	return value, nil
}

func normalizePushTargetVideoChoice(value string) (string, error) {
	value = strings.ToUpper(strings.TrimSpace(value))
	if value == "" {
		value = "AUTO"
	}
	switch value {
	case "AUTO", "SOURCE_VIDEO", "PROCESSED_VIDEO":
		return value, nil
	default:
		return "", errors.New("video_choice must be AUTO, SOURCE_VIDEO, or PROCESSED_VIDEO")
	}
}

func normalizeLiveVideoABR(value string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "INHERIT":
		return "INHERIT", nil
	case "OFF":
		return "OFF", nil
	default:
		return "", errors.New("live_video_abr must be INHERIT or OFF")
	}
}

func (s *CommodoreServer) pushTargetResponse(
	id, streamID string,
	platform sql.NullString,
	name, targetURI, videoChoice string,
	isEnabled sql.NullBool,
	targetStatus sql.NullString, reasonCode string, lastError sql.NullString,
	lastPushedAt, createdAt, updatedAt sql.NullTime,
) (*commodorepb.PushTarget, error) {
	decryptedURI, err := s.fieldEncryptor.Decrypt(targetURI)
	if err != nil {
		s.observeFieldDecryptFailure("push_target_uri", targetURI)
		s.logger.WithError(err).WithField("push_target_id", id).Warn("Failed to decrypt target_uri")
		return nil, fmt.Errorf("decrypt push target %s: %w", id, err)
	}
	// dialableURI keeps such a target from every edge, so no edge reports on it.
	if _, hostErr := hostname.NormalizeURI(strings.TrimSpace(decryptedURI)); hostErr != nil && isEnabled.Bool {
		const rejected = commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_DESTINATION_REJECTED
		targetStatus = sql.NullString{String: "failed", Valid: true}
		reasonCode = pushTargetStatusReasonCode(rejected)
		lastError = sql.NullString{String: pushTargetStatusReasonMessage(rejected), Valid: true}
	}
	return pushTargetMetadataResponse(id, streamID, platform, name, maskTargetURI(decryptedURI), videoChoice, isEnabled,
		targetStatus, reasonCode, lastError, lastPushedAt, createdAt, updatedAt)
}

func pushTargetMetadataResponse(
	id, streamID string,
	platform sql.NullString,
	name, maskedTargetURI, videoChoice string,
	isEnabled sql.NullBool,
	targetStatus sql.NullString, reasonCode string, lastError sql.NullString,
	lastPushedAt, createdAt, updatedAt sql.NullTime,
) (*commodorepb.PushTarget, error) {
	if !createdAt.Valid || !updatedAt.Valid {
		return nil, fmt.Errorf("push target %s has NULL timestamps", id)
	}
	target := &commodorepb.PushTarget{
		Id: id, StreamId: streamID, Platform: platform.String, Name: name,
		TargetUri: maskedTargetURI, IsEnabled: isEnabled.Bool,
		VideoChoice: videoChoice,
		Status:      targetStatus.String, ReasonCode: reasonCode, CreatedAt: timestamppb.New(createdAt.Time),
		UpdatedAt: timestamppb.New(updatedAt.Time),
	}
	if lastError.Valid {
		target.LastError = lastError.String
	}
	if lastPushedAt.Valid {
		target.LastPushedAt = timestamppb.New(lastPushedAt.Time)
	}
	return target, nil
}

// normalizeTargetURI returns the stored form of a push target URI.
func normalizeTargetURI(raw string) (string, error) {
	uri, err := hostname.NormalizeURI(strings.TrimSpace(raw))
	if err != nil {
		return "", status.Error(codes.InvalidArgument, "invalid target_uri: the host is not a valid name")
	}
	return uri, nil
}

// dialableURI returns the form of a stored source or target URI that leaves
// Commodore. A row can hold a host in another spelling than hostname.Normalize
// gives; an edge would then connect to a name other than the one the blocklist
// and address checks judged. ok is false for a host without a valid form, which
// is never sent.
func (s *CommodoreServer) dialableURI(kind, id, stored string) (uri string, ok bool) {
	uri, err := hostname.NormalizeURI(strings.TrimSpace(stored))
	if err != nil {
		s.logger.WithField("kind", kind).WithField("id", id).Warn("Withheld a stored address whose host is not a valid name")
		return "", false
	}
	return uri, true
}

// sameTargetURI compares a stored push target with one in stored form.
func sameTargetURI(stored, targetURI string) bool {
	normalized, err := hostname.NormalizeURI(strings.TrimSpace(stored))
	return err == nil && normalized == targetURI
}

func (s *CommodoreServer) CreatePushTarget(ctx context.Context, req *commodorepb.CreatePushTargetRequest) (*commodorepb.PushTarget, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	name, validationErr := normalizePushTargetName(req.GetName())
	if validationErr != nil {
		return nil, status.Error(codes.InvalidArgument, validationErr.Error())
	}
	targetURI, err := s.admitCustomerAddress(ctx, tenantID, customeraddress.PushTarget, req.GetTargetUri())
	if err != nil {
		return nil, err
	}
	platform, validationErr := normalizePushTargetPlatform(req.GetPlatform())
	if validationErr != nil {
		return nil, status.Error(codes.InvalidArgument, validationErr.Error())
	}
	videoChoice, validationErr := normalizePushTargetVideoChoice(req.GetVideoChoice())
	if validationErr != nil {
		return nil, status.Error(codes.InvalidArgument, validationErr.Error())
	}
	if strings.HasPrefix(strings.ToLower(targetURI), "srt://") && videoChoice != "AUTO" {
		return nil, status.Error(codes.InvalidArgument, "video_choice is available for RTMP targets only")
	}

	queries := commodoredb.New(s.db)
	tenantManager := canManageTenantStreams(ctx, tenantID, "streams:write")
	exists, err := queries.StreamExistsForPushTargetManager(ctx, commodoredb.StreamExistsForPushTargetManagerParams{
		StreamID: streamID, UserID: userID, TenantID: tenantID, TenantManager: tenantManager,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !exists {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	id := uuid.New().String()
	now := time.Now()

	encryptedURI, err := s.fieldEncryptor.Encrypt(targetURI)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to encrypt target_uri: %v", err)
	}

	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		// The duplicate check and the counts are read under the tenant's lock,
		// so two concurrent requests cannot both pass them.
		q := commodoredb.New(tx)
		if lockErr := q.LockTenantResourceLimits(ctx, tenantID); lockErr != nil {
			return lockErr
		}
		existingTargets, listErr := q.ListPushTargets(ctx, commodoredb.ListPushTargetsParams{
			StreamID: streamID, TenantID: tenantID, UserID: userID, TenantManager: tenantManager,
		})
		if listErr != nil {
			return listErr
		}
		for _, existing := range existingTargets {
			plain, decryptErr := s.fieldEncryptor.Decrypt(existing.TargetUri)
			if decryptErr != nil {
				s.observeFieldDecryptFailure("push_target_uri", existing.TargetUri)
				s.logger.WithField("push_target_id", existing.ID).Warn("Skipping undecryptable sibling during push-target duplicate check")
				continue
			}
			if sameTargetURI(plain, targetURI) {
				return status.Error(codes.AlreadyExists, "target_uri is already configured for this stream")
			}
		}
		if limitErr := refusePushTargetOverLimit(ctx, q, tenantID, len(existingTargets)); limitErr != nil {
			return limitErr
		}
		if insertErr := q.InsertPushTarget(ctx, commodoredb.InsertPushTargetParams{
			ID: id, TenantID: tenantID, StreamID: streamID,
			Platform: sql.NullString{String: platform, Valid: true}, Name: name,
			TargetUri: encryptedURI, VideoChoice: videoChoice, CreatedAt: sql.NullTime{Time: now, Valid: true},
		}); insertErr != nil {
			return insertErr
		}
		return s.enqueueStreamUpdatedTx(ctx, tx, tenantID, userID, streamID, []string{"push_targets"})
	})
	if code := status.Code(err); code == codes.AlreadyExists || code == codes.ResourceExhausted {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create push target: %v", err)
	}

	return &commodorepb.PushTarget{
		Id:          id,
		StreamId:    streamID,
		Platform:    platform,
		Name:        name,
		TargetUri:   maskTargetURI(targetURI),
		IsEnabled:   true,
		Status:      "idle",
		ReasonCode:  "unspecified",
		VideoChoice: videoChoice,
		CreatedAt:   timestamppb.New(now),
		UpdatedAt:   timestamppb.New(now),
	}, nil
}

func (s *CommodoreServer) ListPushTargets(ctx context.Context, req *commodorepb.ListPushTargetsRequest) (*commodorepb.ListPushTargetsResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:read"); permissionErr != nil {
		return nil, permissionErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	if !globalid.IsUUID(streamID) {
		return &commodorepb.ListPushTargetsResponse{}, nil
	}

	rows, err := commodoredb.New(s.db).ListPushTargets(ctx, commodoredb.ListPushTargetsParams{
		StreamID: streamID, TenantID: tenantID, UserID: userID, TenantManager: canManageTenantStreams(ctx, tenantID, "streams:read"),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	targets := make([]*commodorepb.PushTarget, 0, len(rows))
	for _, row := range rows {
		target, mapErr := s.pushTargetResponse(
			row.ID, row.StreamID, row.Platform, row.Name, row.TargetUri, row.VideoChoice, row.IsEnabled,
			row.Status, row.ReasonCode, row.LastError, row.LastPushedAt, row.CreatedAt, row.UpdatedAt,
		)
		if mapErr != nil {
			target, mapErr = pushTargetMetadataResponse(
				row.ID, row.StreamID, row.Platform, row.Name, "", row.VideoChoice, row.IsEnabled,
				row.Status, row.ReasonCode, row.LastError, row.LastPushedAt, row.CreatedAt, row.UpdatedAt,
			)
			if mapErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", mapErr)
			}
			if target.GetLastError() == "" {
				target.LastError = "target credentials are unavailable"
			}
		}
		targets = append(targets, target)
	}

	return &commodorepb.ListPushTargetsResponse{PushTargets: targets}, nil
}

func (s *CommodoreServer) UpdatePushTarget(ctx context.Context, req *commodorepb.UpdatePushTargetRequest) (*commodorepb.PushTarget, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}

	id := req.GetId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id required")
	}
	if !globalid.IsUUID(id) {
		return nil, status.Error(codes.NotFound, "push target not found")
	}
	// Disabling or renaming a target stays open; enabling one restreams. A new
	// address is checked below, whether or not it is enabled.
	if req.IsEnabled != nil && req.GetIsEnabled() && req.TargetUri == nil {
		if verifyErr := s.requireVerifiedForAddress(ctx, tenantID, customeraddress.PushTarget); verifyErr != nil {
			return nil, verifyErr
		}
	}

	tenantManager := canManageTenantStreams(ctx, tenantID, "streams:write")
	params := commodoredb.UpdatePushTargetFieldsParams{ID: id, TenantID: tenantID, UserID: userID, TenantManager: tenantManager}
	if req.Name != nil {
		name, validationErr := normalizePushTargetName(req.GetName())
		if validationErr != nil {
			return nil, status.Error(codes.InvalidArgument, validationErr.Error())
		}
		params.ApplyName = true
		params.Name = name
	}
	if req.TargetUri != nil {
		targetURI, admitErr := s.admitCustomerAddress(ctx, tenantID, customeraddress.PushTarget, req.GetTargetUri())
		if admitErr != nil {
			return nil, admitErr
		}
		siblings, siblingErr := commodoredb.New(s.db).ListPushTargetSiblingsForOwner(ctx, commodoredb.ListPushTargetSiblingsForOwnerParams{
			ID: id, TenantID: tenantID, UserID: userID, TenantManager: tenantManager,
		})
		if siblingErr != nil {
			return nil, status.Errorf(codes.Internal, "database error checking duplicate target: %v", siblingErr)
		}
		for _, sibling := range siblings {
			if sibling.ID == id {
				continue
			}
			plain, decryptErr := s.fieldEncryptor.Decrypt(sibling.TargetUri)
			if decryptErr != nil {
				s.observeFieldDecryptFailure("push_target_uri", sibling.TargetUri)
				s.logger.WithField("push_target_id", sibling.ID).Warn("Skipping undecryptable sibling during push-target duplicate check")
				continue
			}
			if sameTargetURI(plain, targetURI) {
				return nil, status.Error(codes.AlreadyExists, "target_uri is already configured for this stream")
			}
		}
		encURI, encErr := s.fieldEncryptor.Encrypt(targetURI)
		if encErr != nil {
			return nil, status.Errorf(codes.Internal, "failed to encrypt target_uri: %v", encErr)
		}
		params.ApplyTargetUri = true
		params.TargetUri = encURI
	}
	if req.IsEnabled != nil {
		params.ApplyEnabled = true
		params.IsEnabled = req.GetIsEnabled()
	}
	if req.VideoChoice != nil {
		videoChoice, validationErr := normalizePushTargetVideoChoice(req.GetVideoChoice())
		if validationErr != nil {
			return nil, status.Error(codes.InvalidArgument, validationErr.Error())
		}
		params.ApplyVideoChoice = true
		params.VideoChoice = videoChoice
	} else if params.ApplyTargetUri && strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.GetTargetUri())), "srt://") {
		params.ApplyVideoChoice = true
		params.VideoChoice = "AUTO"
	}

	var row commodoredb.UpdatePushTargetFieldsRow
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		if params.ApplyEnabled && params.IsEnabled {
			if limitErr := refuseEnablingOverLimit(ctx, commodoredb.New(tx), id, tenantID, userID, tenantManager); limitErr != nil {
				return limitErr
			}
		}
		var updateErr error
		row, updateErr = s.updatePushTargetTx(ctx, tx, params)
		return updateErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "push target not found")
	}
	if code := status.Code(err); code == codes.InvalidArgument || code == codes.ResourceExhausted {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	target, err := s.pushTargetResponse(
		row.ID, row.StreamID, row.Platform, row.Name, row.TargetUri, row.VideoChoice, row.IsEnabled,
		row.Status, row.ReasonCode, row.LastError, row.LastPushedAt, row.CreatedAt, row.UpdatedAt,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return target, nil
}

// updatePushTargetTx writes the selected fields and records the stream change.
// params.UserID is the caller. A change to neither the URI nor the video choice
// needs no decryption, so a target whose URI cannot be read can be disabled.
func (s *CommodoreServer) updatePushTargetTx(ctx context.Context, tx *sql.Tx, params commodoredb.UpdatePushTargetFieldsParams) (commodoredb.UpdatePushTargetFieldsRow, error) {
	row, err := commodoredb.New(tx).UpdatePushTargetFields(ctx, params)
	if err != nil {
		return row, err
	}
	if row.VideoChoice != "AUTO" && (params.ApplyTargetUri || params.ApplyVideoChoice) {
		plainURI, decryptErr := s.fieldEncryptor.Decrypt(row.TargetUri)
		if decryptErr != nil {
			return row, decryptErr
		}
		if strings.HasPrefix(strings.ToLower(plainURI), "srt://") {
			return row, status.Error(codes.InvalidArgument, "video_choice is available for RTMP targets only")
		}
	}
	return row, s.enqueueStreamUpdatedTx(ctx, tx, params.TenantID, params.UserID, row.StreamID, []string{"push_targets"})
}

func (s *CommodoreServer) DeletePushTarget(ctx context.Context, req *commodorepb.DeletePushTargetRequest) (*commodorepb.DeletePushTargetResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:write"); permissionErr != nil {
		return nil, permissionErr
	}

	id := req.GetId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id required")
	}
	if !globalid.IsUUID(id) {
		return nil, status.Error(codes.NotFound, "push target not found")
	}

	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		streamID, deleteErr := commodoredb.New(tx).DeletePushTarget(ctx, commodoredb.DeletePushTargetParams{
			ID: id, TenantID: tenantID, UserID: userID, TenantManager: canManageTenantStreams(ctx, tenantID, "streams:write"),
		})
		if deleteErr != nil {
			return deleteErr
		}
		return s.enqueueStreamUpdatedTx(ctx, tx, tenantID, userID, streamID, []string{"push_targets"})
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "push target not found")
		}
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.DeletePushTargetResponse{
		Message:   "Push target deleted",
		Id:        id,
		DeletedAt: timestamppb.Now(),
	}, nil
}

// GetStreamPushTargets is an internal RPC called by Foghorn when a stream goes live.
// Returns unmasked target URIs for Helmsman to push to.
func (s *CommodoreServer) GetStreamPushTargets(ctx context.Context, req *commodorepb.GetStreamPushTargetsRequest) (*commodorepb.GetStreamPushTargetsResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "GetStreamPushTargets requires service token auth")
	}
	streamID := req.GetStreamId()
	tenantID := req.GetTenantId()
	if streamID == "" || tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id and tenant_id required")
	}
	if !globalid.IsUUID(streamID) {
		return &commodorepb.GetStreamPushTargetsResponse{PushTargetsComplete: proto.Bool(true)}, nil
	}
	if s.tenantAccountUnverified(ctx, tenantID) {
		return &commodorepb.GetStreamPushTargetsResponse{PushTargetsComplete: proto.Bool(true)}, nil
	}

	rows, err := commodoredb.New(s.db).ListEnabledPushTargets(ctx, commodoredb.ListEnabledPushTargetsParams{
		StreamID: streamID, TenantID: tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	targets := make([]*commodorepb.PushTargetInternal, 0, len(rows))
	complete := true
	for _, row := range rows {
		t := commodorepb.PushTargetInternal{
			Id: row.ID, Platform: row.Platform.String, Name: row.Name, TargetUri: row.TargetUri, VideoChoice: row.VideoChoice,
		}
		decrypted, decErr := s.fieldEncryptor.Decrypt(t.TargetUri)
		if decErr != nil {
			complete = false
			s.observeFieldDecryptFailure("push_target_uri", t.TargetUri)
			s.logger.WithError(decErr).WithField("push_target_id", t.Id).Warn("Failed to decrypt target_uri")
			t.TargetUri = ""
			targets = append(targets, &t)
			continue
		}
		var dialable bool
		if t.TargetUri, dialable = s.dialableURI("push_target", t.Id, decrypted); dialable {
			targets = append(targets, &t)
		}
	}

	return &commodorepb.GetStreamPushTargetsResponse{PushTargets: targets, PushTargetsComplete: proto.Bool(complete)}, nil
}

// UpdatePushTargetStatus is an internal RPC called by Foghorn to update push target status
// based on PUSH_OUT_START / PUSH_END trigger events.
func (s *CommodoreServer) UpdatePushTargetStatus(ctx context.Context, req *commodorepb.UpdatePushTargetStatusRequest) (*commodorepb.PushTarget, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "UpdatePushTargetStatus requires service token auth")
	}
	id := req.GetId()
	tenantID := req.GetTenantId()
	if id == "" || tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "id and tenant_id required")
	}
	statusValue := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	if !map[string]bool{"pending": true, "pushing": true, "retrying": true, "stopping": true, "idle": true, "failed": true}[statusValue] {
		return nil, status.Error(codes.InvalidArgument, "unsupported push target status")
	}

	params := commodoredb.UpdatePushTargetStatusParams{
		ID: id, TenantID: tenantID,
		Status:     sql.NullString{String: statusValue, Valid: true},
		ReasonCode: pushTargetStatusReasonCode(req.GetReason()),
		MarkPushed: statusValue == "pushing",
	}
	if message := pushTargetStatusReasonMessage(req.GetReason()); message != "" {
		params.ApplyLastError = true
		params.LastError = sql.NullString{String: message, Valid: true}
	} else if req.LastError != nil {
		params.ApplyLastError = true
		message := sanitizePushTargetStatusError(req.GetLastError())
		params.LastError = sql.NullString{String: message, Valid: message != ""}
	} else {
		params.ApplyLastError = true
	}

	row, err := s.updatePushTargetStatusTx(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "push target not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	target, err := s.pushTargetResponse(
		row.ID, row.StreamID, row.Platform, row.Name, row.TargetUri, row.VideoChoice, row.IsEnabled,
		row.Status, row.ReasonCode, row.LastError, row.LastPushedAt, row.CreatedAt, row.UpdatedAt,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return target, nil
}

// updatePushTargetStatusTx writes a status report and, only when the status
// differs from the stored one, records stream_updated (push_target_status)
// and multistream.status_changed in the same transaction. Foghorn repeats
// reports for an unchanged status, and those commit without an event. A
// target whose stream is pending deletion changes status without an event.
func (s *CommodoreServer) updatePushTargetStatusTx(ctx context.Context, params commodoredb.UpdatePushTargetStatusParams) (commodoredb.UpdatePushTargetStatusRow, error) {
	var row commodoredb.UpdatePushTargetStatusRow
	err := s.withEventTx(ctx, func(tx *sql.Tx) error {
		queries := commodoredb.New(tx)
		previous, lockErr := queries.LockPushTargetStatus(ctx, commodoredb.LockPushTargetStatusParams{ID: params.ID, TenantID: params.TenantID})
		if lockErr != nil {
			return lockErr
		}
		var updateErr error
		row, updateErr = queries.UpdatePushTargetStatus(ctx, params)
		if updateErr != nil {
			return updateErr
		}
		if previous.String == row.Status.String {
			return nil
		}
		ownerID, ownerErr := queries.GetPushTargetStreamOwner(ctx, commodoredb.GetPushTargetStreamOwnerParams{
			StreamID: row.StreamID, TenantID: params.TenantID,
		})
		if errors.Is(ownerErr, sql.ErrNoRows) {
			return nil
		}
		if ownerErr != nil {
			return ownerErr
		}
		return s.enqueueEventTx(ctx, tx,
			s.buildStreamChangeEvent(eventStreamUpdated, params.TenantID, ownerID, row.StreamID, []string{"push_target_status"}),
			&domainEvent{msg: &publicv1.MultistreamStatusChanged{
				StreamId:       row.StreamID,
				TargetId:       row.ID,
				TargetName:     row.Name,
				Status:         multistreamStatus(row.Status.String),
				PreviousStatus: multistreamStatus(previous.String),
			}, aggregateID: row.ID})
	})
	return row, err
}

func multistreamStatus(value string) publicv1.MultistreamStatus {
	switch value {
	case "idle":
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_IDLE
	case "pending":
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_PENDING
	case "pushing":
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_PUSHING
	case "retrying":
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_RETRYING
	case "stopping":
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_STOPPING
	case "failed":
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_FAILED
	default:
		return publicv1.MultistreamStatus_MULTISTREAM_STATUS_UNSPECIFIED
	}
}

func pushTargetStatusReasonMessage(reason commodorepb.PushTargetStatusReason) string {
	switch reason {
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_DESTINATION_REJECTED:
		return restream.ErrPushTargetDestination.Error()
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_NETWORK_ERROR,
		commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_PROCESS_ERROR:
		return "restream delivery interrupted"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CAPACITY_EXHAUSTED:
		return "delivery capacity exhausted"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CONFIGURATION_ERROR:
		return "restream target configuration is invalid"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_EDGE_UPGRADE_REQUIRED:
		return "edge sidecar upgrade required for restream activation"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_MEDIA_SELECTION_FAILED:
		return "no compatible video and audio tracks for this destination"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_BLOCKED_DESTINATION:
		return "destination host is not allowed on this platform"
	default:
		return ""
	}
}

func pushTargetStatusReasonCode(reason commodorepb.PushTargetStatusReason) string {
	switch reason {
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CONNECTED:
		return "connected"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_COMPLETED:
		return "completed"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_DESTINATION_REJECTED:
		return "destination_rejected"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_NETWORK_ERROR:
		return "network_error"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_PROCESS_ERROR:
		return "process_error"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CAPACITY_EXHAUSTED:
		return "capacity_exhausted"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_CONFIGURATION_ERROR:
		return "configuration_error"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_EDGE_UPGRADE_REQUIRED:
		return "edge_upgrade_required"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_MEDIA_SELECTION_FAILED:
		return "media_selection_failed"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_BLOCKED_DESTINATION:
		return "blocked_destination"
	case commodorepb.PushTargetStatusReason_PUSH_TARGET_STATUS_REASON_STOPPED:
		return "stopped"
	default:
		return "unspecified"
	}
}

func sanitizePushTargetStatusError(raw string) string {
	switch strings.TrimSpace(raw) {
	case "delivery capacity exhausted",
		restream.ErrPushTargetDestination.Error(),
		"restream target configuration is invalid",
		"edge sidecar upgrade required for restream activation",
		"target push did not become active",
		"restream delivery interrupted",
		"restream push failed":
		return strings.TrimSpace(raw)
	case "":
		return ""
	default:
		return "restream push failed"
	}
}

// ============================================================================
// DEVELOPER SERVICE (Gateway → Commodore for API token management)
// ============================================================================

// maxAPITokenLifetime bounds an API token's expiry. A token that should
// outlive it is created without an expiry and revoked explicitly.
const maxAPITokenLifetime = 3650 * 24 * time.Hour

// CreateAPIToken creates a new API token
func (s *CommodoreServer) CreateAPIToken(ctx context.Context, req *commodorepb.CreateAPITokenRequest) (*commodorepb.CreateAPITokenResponse, error) {
	userID, tenantID, err := extractInteractiveUserContext(ctx)
	if err != nil {
		return nil, err
	}

	tokenID := uuid.New().String()
	tokenSuffix, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate API token: %v", err)
	}
	tokenValue := "fw_" + tokenSuffix
	tokenHash := hashToken(tokenValue)
	tokenName := req.GetTokenName()
	if tokenName == "" {
		tokenName = "API Token " + time.Now().Format("2006-01-02")
	}

	permissions := req.GetPermissions()
	if len(permissions) == 0 {
		permissions = []string{"streams:read"}
	}
	permissions, err = normalizeAPITokenPermissions(permissions)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	var expiresAt sql.NullTime
	if req.GetExpiresAt() != nil {
		expiresAt = sql.NullTime{Time: req.GetExpiresAt().AsTime(), Valid: true}
		now := time.Now()
		if !expiresAt.Time.After(now) {
			return nil, status.Error(codes.InvalidArgument, "token expiry must be in the future")
		}
		if expiresAt.Time.Sub(now) > maxAPITokenLifetime {
			return nil, status.Errorf(codes.InvalidArgument, "token expiry must be at most %d days from now; omit the expiry for a token that does not expire", int(maxAPITokenLifetime/(24*time.Hour)))
		}
	}

	created := &publicv1.ApiTokenCreated{TokenId: tokenID, Name: tokenName, Permissions: permissions}
	if expiresAt.Valid {
		created.ExpiresAt = timestamppb.New(expiresAt.Time)
	}
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		queries := commodoredb.New(tx)
		if limitErr := refuseAPITokenOverLimit(ctx, queries, tenantID); limitErr != nil {
			return limitErr
		}
		if insertErr := queries.InsertAPIToken(ctx, commodoredb.InsertAPITokenParams{
			TokenID: tokenID, TenantID: tenantID, UserID: userID, TokenHash: tokenHash,
			TokenName: tokenName, Permissions: permissions, ExpiresAt: expiresAt,
		}); insertErr != nil {
			return insertErr
		}
		return s.enqueueEventTx(ctx, tx, s.buildAuthEvent(ctx, eventTokenCreated, userID, tenantID, "api_token", "", tokenID, ""),
			&domainEvent{msg: created, aggregateID: tokenID})
	})
	if _, _, _, limited := grpcutil.ResourceLimitState(err); limited {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create API token: %v", err)
	}

	resp := &commodorepb.CreateAPITokenResponse{
		Id:          tokenID,
		TokenValue:  tokenValue,
		TokenName:   tokenName,
		Permissions: permissions,
		CreatedAt:   timestamppb.Now(),
		Message:     "API token created successfully",
	}
	if expiresAt.Valid {
		resp.ExpiresAt = timestamppb.New(expiresAt.Time)
	}

	return resp, nil
}

// ListAPITokens lists the caller's tokens, or the tenant-wide revocation
// population when the caller is an owner/admin.
func (s *CommodoreServer) ListAPITokens(ctx context.Context, req *commodorepb.ListAPITokensRequest) (*commodorepb.ListAPITokensResponse, error) {
	userID, tenantID, err := extractInteractiveUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	queries := commodoredb.New(s.db)
	tenantManager := canManageDeveloperTokens(ctx, userID, tenantID)
	total, err := queries.CountAPITokensForUser(ctx, commodoredb.CountAPITokensForUserParams{UserID: userID, TenantID: tenantID, TenantManager: tenantManager})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	var tokens []*commodorepb.APITokenInfo
	appendToken := func(id, name string, permissions []string, tokenStatus string, lastUsedAt, expiresAt, createdAt sql.NullTime) error {
		if !createdAt.Valid {
			return fmt.Errorf("API token %s has NULL created_at", id)
		}
		token := &commodorepb.APITokenInfo{
			Id: id, TokenName: name, Permissions: permissions, Status: tokenStatus,
			CreatedAt: timestamppb.New(createdAt.Time),
		}
		if lastUsedAt.Valid {
			token.LastUsedAt = timestamppb.New(lastUsedAt.Time)
		}
		if expiresAt.Valid {
			token.ExpiresAt = timestamppb.New(expiresAt.Time)
		}
		tokens = append(tokens, token)
		return nil
	}
	rowLimit := int32(params.Limit + 1)
	if params.Direction == pagination.Forward {
		if params.Cursor == nil {
			rows, queryErr := queries.ListAPITokensForward(ctx, commodoredb.ListAPITokensForwardParams{UserID: userID, TenantID: tenantID, TenantManager: tenantManager, RowLimit: rowLimit})
			if queryErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
			}
			for _, row := range rows {
				if rowErr := appendToken(row.ID, row.TokenName, row.Permissions, row.Status, row.LastUsedAt, row.ExpiresAt, row.CreatedAt); rowErr != nil {
					return nil, status.Errorf(codes.Internal, "database error: %v", rowErr)
				}
			}
		} else {
			rows, queryErr := queries.ListAPITokensForwardAfter(ctx, commodoredb.ListAPITokensForwardAfterParams{
				UserID: userID, TenantID: tenantID, TenantManager: tenantManager, CursorTime: params.Cursor.Timestamp, CursorID: params.Cursor.ID, RowLimit: rowLimit,
			})
			if queryErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
			}
			for _, row := range rows {
				if rowErr := appendToken(row.ID, row.TokenName, row.Permissions, row.Status, row.LastUsedAt, row.ExpiresAt, row.CreatedAt); rowErr != nil {
					return nil, status.Errorf(codes.Internal, "database error: %v", rowErr)
				}
			}
		}
	} else if params.Cursor == nil {
		rows, queryErr := queries.ListAPITokensBackward(ctx, commodoredb.ListAPITokensBackwardParams{UserID: userID, TenantID: tenantID, TenantManager: tenantManager, RowLimit: rowLimit})
		if queryErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
		}
		for _, row := range rows {
			if rowErr := appendToken(row.ID, row.TokenName, row.Permissions, row.Status, row.LastUsedAt, row.ExpiresAt, row.CreatedAt); rowErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", rowErr)
			}
		}
	} else {
		rows, queryErr := queries.ListAPITokensBackwardBefore(ctx, commodoredb.ListAPITokensBackwardBeforeParams{
			UserID: userID, TenantID: tenantID, TenantManager: tenantManager, CursorTime: params.Cursor.Timestamp, CursorID: params.Cursor.ID, RowLimit: rowLimit,
		})
		if queryErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
		}
		for _, row := range rows {
			if rowErr := appendToken(row.ID, row.TokenName, row.Permissions, row.Status, row.LastUsedAt, row.ExpiresAt, row.CreatedAt); rowErr != nil {
				return nil, status.Errorf(codes.Internal, "database error: %v", rowErr)
			}
		}
	}

	// Detect hasMore and trim results
	hasMore := len(tokens) > params.Limit
	if hasMore {
		tokens = tokens[:params.Limit]
	}

	// Reverse results if backward pagination
	if params.Direction == pagination.Backward && len(tokens) > 0 {
		for i, j := 0, len(tokens)-1; i < j; i, j = i+1, j-1 {
			tokens[i], tokens[j] = tokens[j], tokens[i]
		}
	}

	// Build cursors from results
	var startCursor, endCursor string
	if len(tokens) > 0 {
		first := tokens[0]
		last := tokens[len(tokens)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	// Build response with proper hasNextPage/hasPreviousPage
	resp := &commodorepb.ListAPITokensResponse{
		Tokens: tokens,
		Pagination: &commonpb.CursorPaginationResponse{
			TotalCount: total,
		},
	}
	if startCursor != "" {
		resp.Pagination.StartCursor = &startCursor
	}
	if endCursor != "" {
		resp.Pagination.EndCursor = &endCursor
	}
	if params.Direction == pagination.Forward {
		resp.Pagination.HasNextPage = hasMore
		resp.Pagination.HasPreviousPage = params.Cursor != nil
	} else {
		resp.Pagination.HasPreviousPage = hasMore
		resp.Pagination.HasNextPage = params.Cursor != nil
	}

	return resp, nil
}

// RevokeAPIToken revokes an API token
func (s *CommodoreServer) RevokeAPIToken(ctx context.Context, req *commodorepb.RevokeAPITokenRequest) (*commodorepb.RevokeAPITokenResponse, error) {
	userID, tenantID, err := extractInteractiveUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if !globalid.IsUUID(req.GetTokenId()) {
		return nil, status.Error(codes.NotFound, "token not found")
	}

	tenantManager := canManageDeveloperTokens(ctx, userID, tenantID)
	var revoked commodoredb.RevokeAPITokenRow
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		var revokeErr error
		revoked, revokeErr = s.revokeAPITokenTx(ctx, tx, commodoredb.RevokeAPITokenParams{
			TokenID: req.GetTokenId(), UserID: userID, TenantID: tenantID, TenantManager: tenantManager,
		})
		return revokeErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "token not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.RevokeAPITokenResponse{
		Message:   "Token revoked successfully",
		TokenId:   req.GetTokenId(),
		TokenName: revoked.TokenName,
		RevokedAt: timestamppb.Now(),
	}, nil
}

// revokeAPITokenTx deactivates a token and records its revocation events.
// params.UserID is the caller. Revoking an already inactive token changes
// nothing and records nothing.
func (s *CommodoreServer) revokeAPITokenTx(ctx context.Context, tx *sql.Tx, params commodoredb.RevokeAPITokenParams) (commodoredb.RevokeAPITokenRow, error) {
	revoked, err := commodoredb.New(tx).RevokeAPIToken(ctx, params)
	if err != nil || !revoked.WasActive.Bool {
		return revoked, err
	}
	return revoked, s.enqueueEventTx(ctx, tx, s.buildAuthEvent(ctx, eventTokenRevoked, params.UserID, params.TenantID, "api_token", "", params.TokenID, ""),
		&domainEvent{msg: &publicv1.ApiTokenRevoked{TokenId: params.TokenID}, aggregateID: params.TokenID})
}

// ============================================================================
// HELPER FUNCTIONS
// ============================================================================

const (
	// Replays of a rotated refresh token within this window are treated as
	// concurrent-tab races, not theft. A loser gets a retryable response
	// without minting another refresh head.
	refreshTokenReuseGracePeriod = 10 * time.Minute

	eventAuthLoginSucceeded     = "auth_login_succeeded"
	eventAuthLoginFailed        = "auth_login_failed"
	eventAuthRegistered         = "auth_registered"
	eventAuthTokenRefreshed     = "auth_token_refreshed"
	eventMistAdminSessionMinted = "mist_admin_session_minted"
	eventTokenCreated           = "token_created"
	eventTokenRevoked           = "token_revoked"
	eventWalletLinked           = "wallet_linked"
	eventWalletUnlinked         = "wallet_unlinked"
	eventStreamCreated          = "stream_created"
	eventStreamUpdated          = "stream_updated"
	eventStreamDeleted          = "stream_deleted"
	eventArtifactRegistered     = "artifact_registered"
	eventPlaybackPolicyChanged  = "playback_policy_changed"
	// eventStreamPlaybackPolicyAppliedToExisting is the internal audit summary
	// of a stream policy change that also rewrote the stream's existing media.
	eventStreamPlaybackPolicyAppliedToExisting = "stream_playback_policy_applied_to_existing"
)

func (s *CommodoreServer) buildAuthEvent(ctx context.Context, eventType, userID, tenantID, authType, walletID, tokenID, errMsg string) *ipcpb.ServiceEvent {
	payload := &ipcpb.AuthEvent{
		UserId:   userID,
		TenantId: tenantID,
		AuthType: authType,
		WalletId: walletID,
		IpBucket: authIPBucket(sessionContextFromRequest(ctx, "", "").IP),
		TokenId:  tokenID,
		Error:    errMsg,
	}
	return &ipcpb.ServiceEvent{
		EventType:    eventType,
		Timestamp:    timestamppb.Now(),
		Source:       commodoreEventSource,
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: "user",
		ResourceId:   userID,
		Payload:      &ipcpb.ServiceEvent_AuthEvent{AuthEvent: payload},
	}
}

// enqueueAuthEventTx records an authentication event in the transaction that
// commits the session, credential, or identity change it describes.
func (s *CommodoreServer) enqueueAuthEventTx(ctx context.Context, exec commodoredb.DBTX, eventType, userID, tenantID, authType, walletID string) error {
	return s.enqueueEventTx(ctx, exec, s.buildAuthEvent(ctx, eventType, userID, tenantID, authType, walletID, "", ""), nil)
}

// recordLoginFailed records a rejected sign-in. The event is the rejection's
// only durable effect, so it commits in its own transaction and a failure to
// record it fails the sign-in.
func (s *CommodoreServer) recordLoginFailed(ctx context.Context, userID, tenantID, authType, reason string) error {
	if err := s.enqueueEventOwnTx(ctx, s.buildAuthEvent(ctx, eventAuthLoginFailed, userID, tenantID, authType, "", "", reason), nil); err != nil {
		s.logger.WithError(err).WithField("user_id", userID).Error("Failed to record rejected sign-in")
		return status.Error(codes.Internal, "failed to record sign-in attempt")
	}
	return nil
}

func (s *CommodoreServer) buildMistAdminSessionMintedEvent(userID, tenantID, nodeID, clusterID string) *ipcpb.ServiceEvent {
	payload := &ipcpb.AuthEvent{
		UserId:   userID,
		TenantId: tenantID,
		AuthType: "mist_admin_session",
	}
	return &ipcpb.ServiceEvent{
		EventType:       eventMistAdminSessionMinted,
		Timestamp:       timestamppb.Now(),
		Source:          commodoreEventSource,
		TenantId:        tenantID,
		UserId:          userID,
		ResourceType:    "infrastructure_node",
		ResourceId:      nodeID,
		SourceClusterId: clusterID,
		Payload:         &ipcpb.ServiceEvent_AuthEvent{AuthEvent: payload},
	}
}

// buildStreamChangeEvent constructs the legacy stream service event.
func (s *CommodoreServer) buildStreamChangeEvent(eventType, tenantID, userID, streamID string, changedFields []string) *ipcpb.ServiceEvent {
	return &ipcpb.ServiceEvent{
		EventType:    eventType,
		Timestamp:    timestamppb.Now(),
		Source:       commodoreEventSource,
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: "stream",
		ResourceId:   streamID,
		Payload:      &ipcpb.ServiceEvent_StreamChangeEvent{StreamChangeEvent: &ipcpb.StreamChangeEvent{StreamId: streamID, ChangedFields: changedFields}},
	}
}

// enqueueStreamUpdatedTx records stream_updated and stream.updated for a
// change to the stream or one of its sub-resources, named by changedFields.
func (s *CommodoreServer) enqueueStreamUpdatedTx(ctx context.Context, exec commodoredb.DBTX, tenantID, userID, streamID string, changedFields []string) error {
	return s.enqueueEventTx(ctx, exec, s.buildStreamChangeEvent(eventStreamUpdated, tenantID, userID, streamID, changedFields),
		&domainEvent{msg: &publicv1.StreamUpdated{StreamId: streamID, ChangedFields: changedFields}, aggregateID: streamID})
}

func (s *CommodoreServer) buildArtifactEvent(eventType, tenantID, userID string, artifactType ipcpb.ArtifactEvent_ArtifactType, artifactID, streamID, status string, expiresAt *int64) *ipcpb.ServiceEvent {
	payload := &ipcpb.ArtifactEvent{
		ArtifactType: artifactType,
		ArtifactId:   artifactID,
		StreamId:     streamID,
		Status:       status,
	}
	if expiresAt != nil {
		payload.ExpiresAt = expiresAt
	}
	return &ipcpb.ServiceEvent{
		EventType:    eventType,
		Timestamp:    timestamppb.Now(),
		Source:       commodoreEventSource,
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: "artifact",
		ResourceId:   artifactID,
		Payload:      &ipcpb.ServiceEvent_ArtifactEvent{ArtifactEvent: payload},
	}
}

// GetStreamsBatch retrieves multiple streams by IDs in a single query
func (s *CommodoreServer) GetStreamsBatch(ctx context.Context, req *commodorepb.GetStreamsBatchRequest) (*commodorepb.GetStreamsBatchResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if permissionErr := requireTenantStreamPermission(ctx, "streams:read"); permissionErr != nil {
		return nil, permissionErr
	}

	streamIDs := slices.DeleteFunc(slices.Clone(req.GetStreamIds()), func(id string) bool { return !globalid.IsUUID(id) })
	if len(streamIDs) == 0 {
		return &commodorepb.GetStreamsBatchResponse{}, nil
	}

	rows, err := commodoredb.New(s.db).GetStreamsConfigBatch(ctx, commodoredb.GetStreamsConfigBatchParams{
		Column1: streamIDs, UserID: userID, TenantID: tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	streams := make([]*commodorepb.Stream, 0, len(rows))
	var route *clusterRoute
	routeAttempted := false
	for _, row := range rows {
		stream, err := s.streamFromConfigRow(row.Config())
		if err != nil {
			s.logger.WithError(err).Error("Error scanning stream in batch")
			return nil, status.Errorf(codes.Internal, "scan stream batch: %v", err)
		}
		if !routeAttempted {
			routeAttempted = true
			if resolved, routeErr := s.resolveClusterRouteForTenant(ctx, tenantID); routeErr == nil {
				route = resolved
			}
		}
		if route != nil {
			s.populateStreamOriginRegion(ctx, tenantID, stream, route)
		}
		streams = append(streams, stream)
	}
	if err := s.attachStreamSourceLocations(ctx, tenantID, streams); err != nil {
		return nil, err
	}
	redactStreamKeysForCaller(ctx, streams...)
	return &commodorepb.GetStreamsBatchResponse{Streams: streams}, nil
}

func (s *CommodoreServer) queryStream(ctx context.Context, streamID, userID, tenantID string) (*commodorepb.Stream, error) {
	if !globalid.IsUUID(streamID) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	row, err := commodoredb.New(s.db).GetStreamConfig(ctx, commodoredb.GetStreamConfigParams{
		ID: streamID, UserID: userID, TenantID: tenantID,
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	stream, err := s.streamFromConfigRow(row.Config())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "map stream: %v", err)
	}
	if err := s.attachStreamSourceLocations(ctx, tenantID, []*commodorepb.Stream{stream}); err != nil {
		return nil, err
	}
	s.populateStreamOriginRegion(ctx, tenantID, stream, nil)
	return stream, nil
}

func (s *CommodoreServer) populateStreamOriginRegion(ctx context.Context, tenantID string, stream *commodorepb.Stream, route *clusterRoute) {
	if stream == nil {
		return
	}
	if route == nil {
		var err error
		route, err = s.resolveClusterRouteForTenant(ctx, tenantID)
		if err != nil {
			return
		}
	}
	stream.StreamOriginRegion = streamOriginRegionForRoute(route, stream.GetActiveIngestClusterId())
}

// buildStreamThumbnailAssets projects ThumbnailAssets for a live stream from
// (active_ingest_cluster_id, stream_id) via the in-process clusterurls
// resolver. Returns nil when the stream has never been live or the cluster
// is unknown to the resolver. No I/O: the resolver is a map lookup.
//
// active_ingest is authoritative for a live stream's thumbnail: Foghorn stores
// LIVE thumbnails on the INGEST cell (a local mint — they are ephemeral
// derivatives served while the stream is live, not durable media), so the
// object always lives on active_ingest's Chandler. There is no official-cluster
// resolution or remote drop for live, so a cross-cell-ingest stream still gets a
// working URL. (Artifacts differ: they persist durably on the tenant's official
// cluster and record thumbnail_serving_cluster_id for their URL.)
func (s *CommodoreServer) buildStreamThumbnailAssets(activeIngest sql.NullString, streamID string) *sharedpb.ThumbnailAssets {
	if s.clusterURLs == nil || !activeIngest.Valid || activeIngest.String == "" || streamID == "" {
		return nil
	}
	return s.clusterURLs.BuildThumbnailAssets(activeIngest.String, streamID)
}

// buildArtifactThumbnailAssets projects ThumbnailAssets for a clip/DVR/VOD
// artifact. Returns nil unless has_thumbnails is TRUE and a cluster is
// known. Caller supplies COALESCE(thumbnail_serving_cluster_id,
// storage_cluster_id, origin_cluster_id) — the authoritative serving cluster
// where the thumbnail bytes actually live, falling back to byte-storage/origin
// only for legacy rows not yet projected with the serving cluster.
func (s *CommodoreServer) buildArtifactThumbnailAssets(hasThumbnails bool, cluster sql.NullString, assetKey string) *sharedpb.ThumbnailAssets {
	if !hasThumbnails || s.clusterURLs == nil || !cluster.Valid || cluster.String == "" || assetKey == "" {
		return nil
	}
	return s.clusterURLs.BuildThumbnailAssets(cluster.String, assetKey)
}

func posterOnlyThumbnailAssets(assets *sharedpb.ThumbnailAssets) *sharedpb.ThumbnailAssets {
	if assets == nil || assets.GetPosterUrl() == "" {
		return nil
	}
	return &sharedpb.ThumbnailAssets{
		PosterUrl: assets.GetPosterUrl(),
		AssetKey:  assets.GetAssetKey(),
	}
}

// monitoringToggleFromNullBool maps the nullable commodore.streams.monitoring_
// enabled column to the wire enum: NULL -> INHERIT, true -> ON, false -> OFF.
func monitoringToggleFromNullBool(b sql.NullBool) commodorepb.MonitoringToggle {
	switch {
	case !b.Valid:
		return commodorepb.MonitoringToggle_MONITORING_TOGGLE_INHERIT
	case b.Bool:
		return commodorepb.MonitoringToggle_MONITORING_TOGGLE_ON
	default:
		return commodorepb.MonitoringToggle_MONITORING_TOGGLE_OFF
	}
}

// streamFromConfigRow maps the shared generated stream projection. Operational
// state still comes from the Periscope data plane.
func (s *CommodoreServer) streamFromConfigRow(row commodoredb.StreamConfigRow) (*commodorepb.Stream, error) {
	if !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return nil, fmt.Errorf("stream %s has NULL timestamps", row.ID)
	}
	stream := &commodorepb.Stream{
		StreamId: row.ID, InternalName: row.InternalName, StreamKey: row.StreamKey,
		PlaybackId: row.PlaybackID, Title: row.Title,
		IsRecordingEnabled: row.IsRecordingEnabled.Bool,
		IsRecording:        row.IsRecordingEnabled.Bool,
		IngestMode:         row.IngestMode, Monitoring: monitoringToggleFromNullBool(row.MonitoringEnabled),
		LiveVideoAbr: row.LiveVideoABR, TranscodeLadder: row.TranscodeLadder,
		CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
	}
	if row.Description.Valid {
		stream.Description = row.Description.String
	}
	if row.ActiveIngestClusterID.Valid {
		stream.ActiveIngestClusterId = row.ActiveIngestClusterID.String
	}
	if stream.IngestMode == "" {
		stream.IngestMode = "push"
	}
	if stream.IngestMode == "pull" && row.SourceURIEnc.Valid {
		sourceURI, err := s.pullSourceEncryptor.Decrypt(row.SourceURIEnc.String)
		if err != nil {
			s.observeFieldDecryptFailure("pull_source_uri", row.SourceURIEnc.String)
			return nil, err
		}
		class, classErr := pullsource.Classify(sourceURI)
		if classErr != nil {
			s.logger.WithError(classErr).WithField("stream_id", stream.StreamId).Debug("pull source classification failed")
		}
		stream.PullSource = buildPullSourceView(sourceURI, row.PullEnabled.Bool, class, row.PullAllowedClusterIDs)
	}
	if stream.IngestMode == "mist_native" && row.ManagedSourceKind.Valid {
		stream.ManagedSource = &commodorepb.ManagedSourceView{
			SourceKind:        row.ManagedSourceKind.String,
			AlwaysOn:          row.ManagedAlwaysOn,
			PlacementCount:    row.ManagedPlacementCount.Int32,
			AllowedClusterIds: row.ManagedAllowedClusterIDs,
		}
	}

	stream.ThumbnailAssets = s.buildStreamThumbnailAssets(row.ActiveIngestClusterID, stream.StreamId)
	if row.DVRChapterMode.Valid {
		stream.DvrChapterMode = row.DVRChapterMode.String
	}
	if row.DVRChapterIntervalSeconds.Valid && row.DVRChapterIntervalSeconds.Int32 > 0 {
		v := row.DVRChapterIntervalSeconds.Int32
		stream.DvrChapterIntervalSeconds = &v
	}
	if row.DVRRetentionDaysOverride.Valid {
		v := row.DVRRetentionDaysOverride.Int32
		stream.DvrRetentionDaysOverride = &v
	}
	if row.ClipRetentionDaysOverride.Valid {
		v := row.ClipRetentionDaysOverride.Int32
		stream.ClipRetentionDaysOverride = &v
	}

	return stream, nil
}

func extractUserContext(ctx context.Context) (userID, tenantID string, err error) {
	userID = middleware.GetUserID(ctx)
	tenantID = middleware.GetTenantID(ctx)
	if userID == "" || tenantID == "" {
		return "", "", status.Error(codes.Unauthenticated, "missing user context")
	}
	return userID, tenantID, nil
}

func canManageTenantStreams(ctx context.Context, tenantID, requiredPermission string) bool {
	if ctxkeys.GetAuthType(ctx) == "api_token" && !hasDelegatedPermission(ctxkeys.GetPermissions(ctx), requiredPermission) {
		return false
	}
	decision := authz.Default.Can(ctx, authz.Identity{
		UserID:           ctxkeys.GetUserID(ctx),
		TenantID:         ctxkeys.GetTenantID(ctx),
		Role:             ctxkeys.GetRole(ctx),
		Permissions:      ctxkeys.GetPermissions(ctx),
		PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}, authz.ActionManageStreams, authz.Resource{OwnerTenantID: tenantID})
	return decision.Allow
}

func requireTenantStreamPermission(ctx context.Context, requiredPermission string) error {
	if ctxkeys.GetAuthType(ctx) == "api_token" && !hasDelegatedPermission(ctxkeys.GetPermissions(ctx), requiredPermission) {
		return status.Errorf(codes.PermissionDenied, "API token requires %s scope", requiredPermission)
	}
	return nil
}

// redactStreamKeysForCaller clears the publishing key from streams returned to
// an API token without streams:write. A stream key lets its holder publish to
// the stream, so it is a write credential, not readable stream metadata.
func redactStreamKeysForCaller(ctx context.Context, streams ...*commodorepb.Stream) {
	if requireTenantStreamPermission(ctx, "streams:write") == nil {
		return
	}
	for _, stream := range streams {
		if stream != nil {
			stream.StreamKey = ""
		}
	}
}

func extractInteractiveUserContext(ctx context.Context) (userID, tenantID string, err error) {
	if ctxkeys.GetAuthType(ctx) == "api_token" {
		return "", "", status.Error(codes.PermissionDenied, "API tokens cannot manage sign-in credentials")
	}
	return extractUserContext(ctx)
}

func canManageDeveloperTokens(ctx context.Context, userID, tenantID string) bool {
	return authz.Default.Can(ctx, authz.Identity{
		UserID:           userID,
		TenantID:         tenantID,
		Role:             ctxkeys.GetRole(ctx),
		PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}, authz.ActionManageDeveloperTokens, authz.Resource{OwnerTenantID: tenantID}).Allow
}

var allowedAPITokenPermissions = map[string]struct{}{
	"account:read": {}, "analytics:read": {},
	"billing:read": {}, "billing:write": {},
	"consultant:use": {}, "developer:read": {}, "developer:write": {},
	"infrastructure:read": {}, "infrastructure:write": {},
	"placement:read": {}, "placement:write": {},
	"mcp:high-risk": {}, "security:read": {}, "security:write": {},
	"settings:write": {}, "streams:read": {}, "streams:write": {},
	"support:read": {}, "support:write": {},
}

func normalizeAPITokenPermissions(permissions []string) ([]string, error) {
	seen := make(map[string]struct{}, len(permissions))
	normalized := make([]string, 0, len(permissions))
	for _, permission := range permissions {
		permission = strings.TrimSpace(permission)
		if _, ok := allowedAPITokenPermissions[permission]; !ok {
			return nil, fmt.Errorf("unsupported API token permission %q", permission)
		}
		if _, ok := seen[permission]; ok {
			continue
		}
		seen[permission] = struct{}{}
		normalized = append(normalized, permission)
	}
	if len(normalized) == 0 {
		return nil, fmt.Errorf("at least one API token permission is required")
	}
	sort.Strings(normalized)
	return normalized, nil
}

// billingSuspensionError refuses an action of a tenant that billing suspended.
// A top-up does not lift the suspension of an arrangement that ended.
func billingSuspensionError(grantExpired bool, action string) error {
	if grantExpired {
		return status.Error(codes.FailedPrecondition, "billing arrangement has expired - choose a plan to "+action)
	}
	return status.Error(codes.PermissionDenied, "account suspended - please top up your balance to "+action)
}

// refuseBillingSuspended refuses action while billing suspends the tenant.
func (s *CommodoreServer) refuseBillingSuspended(ctx context.Context, tenantID, action string) error {
	suspended, grantExpired, err := s.isTenantSuspended(ctx, tenantID)
	if err != nil {
		return err
	}
	if suspended {
		return billingSuspensionError(grantExpired, action)
	}
	return nil
}

// isTenantSuspended reports whether the tenant's subscription is suspended, and
// whether that is because an operator grant ended.
// Purser answers it; when Purser cannot, the tenant's current media authority
// decides while it is valid, because it carries the billing decision Purser
// last published. Without either answer the decision is unknown, which is an
// Unavailable error, never "not suspended".
func (s *CommodoreServer) isTenantSuspended(ctx context.Context, tenantID string) (suspended, grantExpired bool, err error) {
	// Purser not wired up at all is a deployment shape (dev stacks), not a
	// failed lookup.
	if s.purserClient == nil {
		return false, false, nil
	}

	billingStatus, err := s.purserClient.GetTenantAdmissionStatus(ctx, tenantID)
	if err == nil {
		return billingStatus.GetIsSuspended(), billingStatus.GetGrantExpired(), nil
	}
	suspended, known, authorityErr := s.lastKnownTenantSuspension(ctx, tenantID)
	fields := logging.Fields{"tenant_id": tenantID, "error": err}
	if known {
		fields["suspended"] = suspended
		s.logger.WithFields(fields).Warn("Purser admission status unavailable; using the current tenant authority's billing decision")
		return suspended, false, nil
	}
	if authorityErr != nil {
		fields["authority_error"] = authorityErr
	}
	s.logger.WithFields(fields).Warn("Purser admission status unavailable and no valid tenant authority; suspension is unknown")
	return false, false, status.Error(codes.Unavailable, "billing status is temporarily unavailable; retry shortly")
}

func generateStreamKey() (string, error) {
	token, err := generateSecureToken(16)
	if err != nil {
		return "", err
	}
	return "sk_" + token, nil
}

const artifactInternalNameLength = 32
const artifactPlaybackIDLength = 16

const alphaNumCharset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func generateRandomString(length int) (string, error) {
	if length <= 0 {
		return "", nil
	}
	b := make([]byte, length)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand.Read failed: %w", err)
	}
	for i := range b {
		b[i] = alphaNumCharset[int(b[i])%len(alphaNumCharset)]
	}
	return string(b), nil
}

func generateArtifactInternalName() (string, error) {
	return generateRandomString(artifactInternalNameLength)
}

func generateArtifactPlaybackID() (string, error) {
	return generateRandomString(artifactPlaybackIDLength)
}

func (s *CommodoreServer) identifierExists(ctx context.Context, identifier string) (bool, error) {
	return commodoredb.New(s.db).ArtifactIdentifierExists(ctx, identifier)
}

func (s *CommodoreServer) generateUniqueArtifactIdentifiers(ctx context.Context) (string, string, error) {
	const maxAttempts = 10
	for i := 0; i < maxAttempts; i++ {
		internalName, err := generateArtifactInternalName()
		if err != nil {
			return "", "", fmt.Errorf("failed to generate internal name: %w", err)
		}
		exists, err := s.identifierExists(ctx, internalName)
		if err != nil {
			return "", "", err
		}
		if exists {
			continue
		}

		playbackID, err := generateArtifactPlaybackID()
		if err != nil {
			return "", "", fmt.Errorf("failed to generate playback ID: %w", err)
		}
		exists, err = s.identifierExists(ctx, playbackID)
		if err != nil {
			return "", "", err
		}
		if exists {
			continue
		}

		return internalName, playbackID, nil
	}
	return "", "", fmt.Errorf("failed to generate unique artifact identifiers")
}

func generateSecureToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand.Read failed: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func getDefaultPermissions(role string) []string {
	switch role {
	case "owner", "admin":
		return []string{"read", "write", "admin"}
	case "member":
		return []string{"read", "write"}
	default:
		return []string{"read"}
	}
}

// ============================================================================
// CLIP SERVICE (Commodore → Foghorn proxy)
// ============================================================================

// CreateClip registers clip in business registry and orchestrates creation via Foghorn
func (s *CommodoreServer) CreateClip(ctx context.Context, req *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, error) {
	// Get user and tenant context from metadata
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	if suspendErr := s.refuseBillingSuspended(ctx, tenantID, "create clips"); suspendErr != nil {
		return nil, suspendErr
	}

	streamID := req.GetStreamId()
	if streamID == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_id required")
	}
	if !globalid.IsUUID(streamID) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}

	// Resolve internal_name and active ingest cluster for routing
	source, err := commodoredb.New(s.db).GetClipSourceStream(ctx, commodoredb.GetClipSourceStreamParams{
		ID: streamID, TenantID: tenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "stream not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Route to the cluster where the stream is ingesting while its lease is
	// fresh. Otherwise a range given in Unix time goes to the cell whose
	// recording holds it (resolveHistoricalClipOrigin), and any other request
	// to the tenant route.
	var foghornClient *foghornclient.GRPCClient
	var clipClusterID string
	now := time.Now()
	if freshClusterID, ok := selectActiveIngestCluster(source.ActiveIngestClusterID, source.ActiveIngestClusterUpdatedAt, now); ok {
		foghornClient, err = s.resolveFoghornForCluster(ctx, freshClusterID, tenantID)
		if err == nil {
			clipClusterID = freshClusterID
		} else {
			s.logger.WithFields(logging.Fields{
				"tenant_id":                  tenantID,
				"stream_id":                  streamID,
				"active_ingest_cluster_id":   freshClusterID,
				"active_ingest_cluster_time": source.ActiveIngestClusterUpdatedAt.Time,
				"error":                      err,
			}).Warn("Failed to resolve active ingest cluster for clip, falling back to tenant route")
		}
	} else if startMs, endMs, historical := historicalClipRange(req, now); historical {
		foghornClient, clipClusterID, err = s.resolveHistoricalClipOrigin(ctx, tenantID, streamID, source.InternalName, startMs, endMs)
		if err != nil {
			return nil, err
		}
	}
	if foghornClient == nil {
		var clipRoute *clusterRoute
		foghornClient, clipRoute, err = s.resolveFoghornForTenant(ctx, tenantID)
		if clipRoute != nil {
			clipClusterID = clipRoute.clusterID
		}
	}
	if err != nil {
		return nil, err
	}

	// Generate clip hash (Commodore is authoritative)
	clipHash, err := artifactid.New()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate clip hash: %v", err)
	}
	clipID := uuid.New().String()
	artifactInternalName, playbackID, err := s.generateUniqueArtifactIdentifiers(ctx)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id":     tenantID,
			"internal_name": source.InternalName,
			"error":         err,
		}).Error("Failed to generate artifact identifiers for clip")
		return nil, status.Errorf(codes.Internal, "failed to generate clip identifiers: %v", err)
	}

	// A date the customer sets is the clip's own retention and only the plan's
	// cap limits it. Otherwise the per-class cascade decides (per-stream override
	// → tenant per-class default → system default, clamped by the tier cap).
	var (
		choiceDays     *int32
		retentionUntil *time.Time
		retentionKnown bool
		foghornDays    int32 // 0 = no expiry
	)
	if req.ExpiresAt != nil {
		requested := time.Unix(*req.ExpiresAt, 0)
		if !requested.After(now) {
			return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future")
		}
		var until time.Time
		until, retentionKnown = s.clipExpiryDate(ctx, tenantID, requested, now)
		retentionUntil = &until
		foghornDays = daysUntil(until)
	} else if choiceDays = s.retentionAtCreation(ctx, commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_CLIP, tenantID, streamID); choiceDays != nil {
		retentionKnown = true
		foghornDays = *choiceDays
		if foghornDays > 0 {
			until := now.Add(time.Duration(foghornDays) * 24 * time.Hour)
			retentionUntil = &until
		}
	}

	// Store the original request as JSON for audit. Includes the media-time
	// fields (start_ms/stop_ms) so relative-mode requests are fully captured.
	// The clip's stored start_time/duration hold the fulfilled range Foghorn
	// harvested (written once, after the call); requested_params preserves what
	// was asked for.
	requestedParams := map[string]any{"mode": req.Mode.String()}
	if req.StartUnix != nil {
		requestedParams["start_unix"] = *req.StartUnix
	}
	if req.StopUnix != nil {
		requestedParams["stop_unix"] = *req.StopUnix
	}
	if req.StartMs != nil {
		requestedParams["start_ms"] = *req.StartMs
	}
	if req.StopMs != nil {
		requestedParams["stop_ms"] = *req.StopMs
	}
	if req.DurationSec != nil {
		requestedParams["duration_sec"] = *req.DurationSec
	}
	paramsJSON, err := json.Marshal(requestedParams)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal clip params: %v", err)
	}

	// Carry the logical media cluster as well as the generated hash: the
	// selected control service can serve several private clusters.
	foghornReq := &sharedpb.CreateClipRequest{
		TenantId:           tenantID,
		ClusterId:          clipClusterID,
		StreamInternalName: source.InternalName,
		ClipHash:           &clipHash, // Pass the hash we generated
		PlaybackId:         &playbackID,
		InternalName:       &artifactInternalName,
		Mode:               req.GetMode(),
		ProcessesJson:      s.resolveProcessesJSON(ctx, tenantID, streamID, clipClusterID, "clip"),
	}
	if streamID != "" {
		foghornReq.StreamId = &streamID
	}
	if req.Format != "" {
		foghornReq.Format = req.Format
	}
	foghornReq.StartUnix = req.StartUnix
	foghornReq.StopUnix = req.StopUnix
	foghornReq.StartMs = req.StartMs
	foghornReq.StopMs = req.StopMs
	foghornReq.DurationSec = req.DurationSec
	if retentionUntil != nil {
		t := retentionUntil.Unix()
		foghornReq.ExpiresAt = &t
	}
	// Foghorn writes the date above; the days carry the same horizon for a cell
	// that reads only them. 0 = no expiry.
	foghornReq.RetentionDays = &foghornDays

	// Durable creation intent BEFORE the cross-service call. Keyed by the same
	// (tenant, kind, clip_hash) identity Foghorn dedups on, it captures everything
	// needed to finish the commodore.clips row (the fulfilled timing is fetched
	// from Foghorn on convergence). A crash or a lost/ambiguous response then
	// leaves a recoverable intent instead of a live Foghorn clip with no catalog
	// row — the sweep completes it (committed) or removes the catalog-only row (aborted).
	intentRequestID := uuid.New().String()
	var retentionUnix *int64
	if retentionUntil != nil {
		u := retentionUntil.Unix()
		retentionUnix = &u
	}
	var policyPtr *string
	if source.PlaybackPolicy != "" {
		v := source.PlaybackPolicy
		policyPtr = &v
	}
	var secretPtr *string
	if source.PlaybackWebhookSecretEnc.Valid {
		v := source.PlaybackWebhookSecretEnc.String
		secretPtr = &v
	}
	intentPayload := clipCreationPayload{
		ClipID:           clipID,
		UserID:           userID,
		StreamID:         streamID,
		InternalName:     artifactInternalName,
		PlaybackID:       playbackID,
		Title:            req.Title,
		Description:      req.Description,
		ClipMode:         req.Mode.String(),
		RequestedParams:  string(paramsJSON),
		OriginClusterID:  clipClusterID,
		RetentionUnixSec: retentionUnix,

		RetentionChoiceDays: choiceDays, RetentionUnresolved: !retentionKnown, RetentionDateChosen: req.ExpiresAt != nil,

		RequiresAuth:     source.RequiresAuth,
		PlaybackPolicy:   policyPtr,
		WebhookSecretEnc: secretPtr,
	}
	persistedRequestID, intentErr := upsertCreationIntent(ctx, s.db, tenantID, creationIntentKindClip, clipHash, intentRequestID, clipClusterID, intentPayload)
	if intentErr != nil {
		return nil, status.Errorf(codes.Internal, "failed to record clip creation intent: %v", intentErr)
	}
	// A retry of the same (tenant, clip) reuses the intent's ALREADY-PERSISTED
	// request_id; keying Foghorn on a freshly minted one would mismatch the ledger.
	intentRequestID = persistedRequestID

	// Carry the intent request_id so Foghorn keys its command ledger on it — the
	// sweep resolves this attempt's outcome by request_id, not by artifact presence.
	foghornReq.RequestId = &intentRequestID
	foghornReq.Actor = s.requestActor(ctx)

	// Call Foghorn for artifact lifecycle management.
	resp, trailers, err := foghornClient.CreateClip(ctx, foghornReq)
	if err != nil {
		// An RPC error does NOT prove rejection: Foghorn may have committed the
		// clip before the response was lost. Only a DEFINITIVE rejection (an
		// application-level negative response) may abort now; an ambiguous error
		// leaves the intent PENDING for the sweep. Never compensate-delete here —
		// deleting a clip Foghorn committed is exactly the phantom this avoids.
		if creationCreateErrorIsDefinitive(err) {
			if abErr := s.abortCreationIntent(ctx,
				creationIntentRow{tenantID: tenantID, kind: creationIntentKindClip, artifactHash: clipHash, originClusterID: clipClusterID},
				"", "foghorn rejected clip create", true); abErr != nil && !errors.Is(abErr, errIntentCASMiss) {
				s.logger.WithError(abErr).WithField("clip_hash", clipHash).Warn("Failed to abort clip creation intent")
			}
		}
		logFoghornCallFailure(s.logger.WithField("clip_hash", clipHash), err, "Failed to create clip artifact via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	// Foghorn durably holds the clip. Register commodore.clips with the fulfilled
	// range Foghorn harvested (the single authoritative source of
	// start_time/duration). On a local write failure or a missing range we do NOT
	// fail the create or delete the Foghorn artifact: the intent stays pending and
	// the convergence sweep completes the catalog row from Foghorn's authoritative
	// timing.
	startTime, duration, haveTiming := fulfilledClipTiming(resp)
	if !haveTiming {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"clip_hash": clipHash,
		}).Warn("Foghorn clip commit returned no fulfilled timing; catalog row deferred to convergence sweep")
		return resp, nil
	}
	// Write the clips row and terminalize the intent through the shared terminalizer,
	// under the same per-artifact advisory lock + deletion-marker check the sweep and
	// delete paths use (so this create cannot insert a live row behind a deletion
	// marker). On any failure the intent stays pending and the sweep completes it.
	clipRow := creationIntentRow{tenantID: tenantID, kind: creationIntentKindClip, artifactHash: clipHash, originClusterID: clipClusterID}
	if cErr := s.commitCreationIntent(ctx, clipRow, "", clipCatalogRowMutator(clipRow, intentPayload, startTime, duration)); cErr != nil && !errors.Is(cErr, errIntentCASMiss) {
		s.logger.WithError(cErr).WithField("clip_hash", clipHash).Warn("Clip registry write failed after Foghorn commit; left to convergence sweep")
		return resp, nil
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"clip_hash":     clipHash,
		"clip_id":       clipID,
		"internal_name": source.InternalName,
		"start_time":    startTime,
		"duration":      duration,
		"partial":       resp.GetPartial(),
	}).Info("Registered clip in business registry")

	return resp, nil
}

// fulfilledClipTiming returns the authoritative start_time/duration (ms) Foghorn
// harvested for the clip. Foghorn always reports a fulfilled range for a
// successful clip (it alone resolves relative/media-time anchors and best-effort
// coverage), so ok=false means the fields are absent — a contract violation the
// caller fails closed on rather than persisting request-derived timing.
func fulfilledClipTiming(resp *sharedpb.CreateClipResponse) (startTimeMs, durationMs int64, ok bool) {
	startTimeMs, durationMs = resp.GetEffectiveStartMs(), resp.GetEffectiveDurationMs()
	return startTimeMs, durationMs, startTimeMs > 0 && durationMs > 0
}

// GetClip returns tenant-scoped lifecycle and storage metadata from the artifact catalog.
func (s *CommodoreServer) GetClip(ctx context.Context, req *sharedpb.GetClipRequest) (*sharedpb.ClipInfo, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if scopeErr := requireTenantStreamPermission(ctx, "streams:read"); scopeErr != nil {
		return nil, scopeErr
	}
	clipHash := req.GetClipHash()
	if clipHash == "" {
		return nil, status.Error(codes.InvalidArgument, "clip_hash is required")
	}

	row, err := commodoredb.New(s.db).GetClipRegistry(ctx, commodoredb.GetClipRegistryParams{
		TenantID: tenantID, ClipHash: clipHash,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "clip not found")
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	if !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return nil, status.Error(codes.Internal, "database returned clip without timestamps")
	}
	clip := &sharedpb.ClipInfo{
		Id:         row.ID,
		ClipHash:   row.ClipHash,
		PlaybackId: row.PlaybackID,
		StreamId:   row.CStreamID,
		StartTime:  row.StartTime / 1000, // Convert ms to seconds
		Duration:   row.Duration / 1000,  // Convert ms to seconds
		Status:     row.Status,
		CreatedAt:  timestamppb.New(row.CreatedAt.Time),
		UpdatedAt:  timestamppb.New(row.UpdatedAt.Time),
	}
	if row.ProcessingWaitReason.Valid {
		clip.ProcessingWaitReason = &row.ProcessingWaitReason.String
	}
	if row.Title.Valid {
		clip.Title = row.Title.String
	}
	if row.Description.Valid {
		clip.Description = row.Description.String
	}
	if row.ClipMode.Valid {
		clip.ClipMode = &row.ClipMode.String
	}
	if row.RequestedParams != "" {
		requestedParams := row.RequestedParams
		clip.RequestedParams = &requestedParams
	}
	if row.RetentionSource != "" {
		src := row.RetentionSource
		clip.RetentionSource = &src
	}
	if row.SizeBytes.Valid {
		size := row.SizeBytes.Int64
		clip.SizeBytes = &size
	}
	if row.RetentionUntil.Valid {
		expiresAt := timestamppb.New(row.RetentionUntil.Time)
		clip.ExpiresAt = expiresAt
	}
	clip.StorageClusterId = row.StorageClusterID
	if row.ErrorMessage.Valid {
		clip.ErrorMessage = &row.ErrorMessage.String
	}
	if row.StorageLocation.Valid {
		clip.StorageLocation = &row.StorageLocation.String
	}
	if row.SyncStatus.Valid {
		clip.SyncStatus = &row.SyncStatus.String
	}
	if row.IsSynced.Valid {
		clip.IsSynced = &row.IsSynced.Bool
	}
	if row.IsFinalized.Valid {
		clip.IsFinalized = &row.IsFinalized.Bool
	}
	thumbnailCluster := sql.NullString{String: row.ThumbnailCluster, Valid: row.ThumbnailCluster != ""}
	clip.ThumbnailAssets = s.buildArtifactThumbnailAssets(row.HasThumbnails, thumbnailCluster, clipHash)

	return clip, nil
}

// DeleteClip proxies clip deletion to Foghorn
func (s *CommodoreServer) DeleteClip(ctx context.Context, req *sharedpb.DeleteClipRequest) (*sharedpb.DeleteClipResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// Look up the clip's origin cluster for cluster-aware routing
	route, routeErr := commodoredb.New(s.db).GetClipDeletionRoute(ctx, commodoredb.GetClipDeletionRouteParams{
		ClipHash: req.ClipHash, TenantID: tenantID,
	})
	if routeErr != nil && !errors.Is(routeErr, sql.ErrNoRows) {
		s.logger.WithError(routeErr).WithField("clip_hash", req.ClipHash).Debug("Clip deletion route lookup failed; falling back to tenant route")
	}

	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, route.OriginClusterID.String)
	if err != nil {
		return nil, err
	}

	// The catalog deletion is projected by the Foghorn artifact reconciler, the sole revision authority:
	// Foghorn soft-deletes its media-plane row (bumping catalog_revision) and commits artifact_deleted,
	// attributed to userID, in that transaction; the reconciler writes the durable tombstone marker at
	// that authoritative revision. Commodore performs no local catalog mutation, so no non-authoritative
	// revision can beat a stalled snapshot and resurrect the asset.
	resp, trailers, err := foghornClient.DeleteClip(ctx, req.ClipHash, &tenantID, userID)
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("clip_hash", req.ClipHash), err, "Failed to delete clip via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	return resp, nil
}

// ============================================================================
// DVR SERVICE (Commodore → Foghorn proxy)
// ============================================================================

// StopDVR proxies DVR stop to Foghorn
func (s *CommodoreServer) StopDVR(ctx context.Context, req *sharedpb.StopDVRRequest) (*sharedpb.StopDVRResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	route, routeErr := commodoredb.New(s.db).GetDVRDeletionRoute(ctx, commodoredb.GetDVRDeletionRouteParams{
		DvrHash: req.DvrHash, TenantID: tenantID,
	})
	var streamID *string
	if routeErr == nil && route.StreamID != "" {
		streamID = &route.StreamID
	}

	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, route.OriginClusterID.String)
	if err != nil {
		return nil, err
	}

	resp, trailers, err := foghornClient.StopDVR(ctx, req.DvrHash, &tenantID, streamID)
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("dvr_hash", req.DvrHash), err, "Failed to stop DVR via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	return resp, nil
}

// DeleteDVR proxies DVR deletion to Foghorn
func (s *CommodoreServer) DeleteDVR(ctx context.Context, req *sharedpb.DeleteDVRRequest) (*sharedpb.DeleteDVRResponse, error) {
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// Look up the DVR's origin cluster for cluster-aware routing
	route, routeErr := commodoredb.New(s.db).GetDVRDeletionRoute(ctx, commodoredb.GetDVRDeletionRouteParams{
		DvrHash: req.DvrHash, TenantID: tenantID,
	})
	if routeErr != nil && !errors.Is(routeErr, sql.ErrNoRows) {
		s.logger.WithError(routeErr).WithField("dvr_hash", req.DvrHash).Debug("DVR deletion route lookup failed; falling back to tenant route")
	}

	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, route.OriginClusterID.String)
	if err != nil {
		return nil, err
	}

	// The catalog deletion of the parent DVR AND its chapters is projected by the Foghorn artifact
	// reconciler, the sole revision authority: Foghorn soft-deletes the parent and cascades its child
	// chapter artifacts (bumping each row's catalog_revision), committing artifact_deleted, attributed
	// to userID, in that transaction; the reconciler writes a durable tombstone marker for each at its
	// authoritative revision — removing the business row and the dvr_chapter_playback mapping in the
	// same projection. Commodore performs no local catalog mutation, so no non-authoritative revision
	// can resurrect a deleted asset.
	resp, trailers, err := foghornClient.DeleteDVR(ctx, req.DvrHash, &tenantID, userID)
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("dvr_hash", req.DvrHash), err, "Failed to delete DVR via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	return resp, nil
}

// ResolveViewerEndpoint proxies viewer endpoint resolution to Foghorn
// and enriches the response with stream metadata from Commodore's database
func (s *CommodoreServer) ResolveViewerEndpoint(ctx context.Context, req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
	contentID := req.GetContentId()
	if normalized, ok, err := s.normalizeArtifactPlaybackID(ctx, contentID); err != nil {
		return nil, err
	} else if ok {
		contentID = normalized
	}

	// The content owner supplies routing authority. An authenticated viewer's
	// own tenant must not select a coordinator lacking that content's policy.
	foghornClient, _, err := s.resolveFoghornForContent(ctx, contentID)
	if err != nil {
		return nil, err
	}

	outCtx := ctx
	if md, ok := metadata.FromIncomingContext(ctx); ok && md != nil {
		forward := metadata.MD{}
		for _, key := range []string{"x-payment", "payment-signature"} {
			if values := md.Get(key); len(values) > 0 {
				forward.Set(key, values...)
			}
		}
		if len(forward) > 0 {
			if existing, ok := metadata.FromOutgoingContext(ctx); ok {
				forward = metadata.Join(existing, forward)
			}
			outCtx = metadata.NewOutgoingContext(ctx, forward)
		}
	}

	resp, trailers, err := foghornClient.ResolveViewer(outCtx, &sharedpb.ViewerEndpointRequest{
		ContentId: contentID, ViewerIp: req.ViewerIp, ViewerToken: req.ViewerToken, Protocol: req.GetProtocol(),
		ViewerOrigin: req.ViewerOrigin, ViewerReferer: req.ViewerReferer, ViewerUserAgent: req.ViewerUserAgent,
		OwnerPreviewToken: s.ownerPreviewToken(ctx),
	})
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("operation", "resolve_viewer"), err, "Failed to resolve viewer endpoint from Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	// Enrich metadata with stream info from Commodore's database
	// For live streams, Foghorn doesn't have title/description - we do
	if resp.Metadata != nil {
		isLive := resp.Metadata.GetIsLive() || strings.EqualFold(resp.Metadata.GetContentType(), "live")
		if !isLive {
			return resp, nil
		}
		streamID := resp.Metadata.GetStreamId()
		tenantID := resp.Metadata.GetTenantId()
		// Enrichment is tenant-scoped only. If Foghorn didn't resolve a tenant we
		// skip rather than run an unscoped stream lookup — no cross-tenant read path
		// (mirrors finalizeIngestResponse).
		if streamID != "" && tenantID != "" {
			metadataRow, err := commodoredb.New(s.db).GetStreamDisplayMetadata(ctx, commodoredb.GetStreamDisplayMetadataParams{
				ID: streamID, TenantID: tenantID,
			})
			if err == nil {
				if metadataRow.Title != "" {
					resp.Metadata.Title = &metadataRow.Title
				}
				if metadataRow.Description.Valid && metadataRow.Description.String != "" {
					resp.Metadata.Description = &metadataRow.Description.String
				}
			}
			// Silently ignore errors - enrichment is best-effort, don't fail the request
		}
	}

	return resp, nil
}

func (s *CommodoreServer) normalizeArtifactPlaybackID(ctx context.Context, contentID string) (string, bool, error) {
	if s == nil || s.db == nil || contentID == "" {
		return "", false, nil
	}
	playbackID, err := commodoredb.New(s.db).NormalizeArtifactPlaybackID(ctx, contentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, status.Errorf(codes.Internal, "database error normalizing artifact playback id: %v", err)
	}
	return playbackID, true, nil
}

// ResolveIngestEndpoint proxies ingest endpoint resolution to Foghorn
// and enriches the response with stream metadata from Commodore's database
func (s *CommodoreServer) ResolveIngestEndpoint(ctx context.Context, req *sharedpb.IngestEndpointRequest) (*sharedpb.IngestEndpointResponse, error) {
	if _, err := placement.IngestProtocolName(req.GetProtocol()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	tenantID := ctxkeys.GetTenantID(ctx)

	// Routing always follows the stream key, never the caller.
	//
	// The key identifies the stream, so it is the only input that can honour the
	// active ingest lease and reach the stream owner's placement. Routing by the
	// caller's tenant instead — which an optional JWT makes the common SDK case —
	// would hand an owner an endpoint on their primary cluster while the lease
	// sits elsewhere, and PUSH_REWRITE would then reject the publish as a
	// duplicate; for a non-owner it would resolve against the wrong tenant
	// entirely. Authentication decides what metadata comes back, in
	// finalizeIngestResponse below, and nothing else.
	foghornClient, _, err := s.resolveFoghornForStreamKey(ctx, req.StreamKey)
	if err != nil {
		return nil, err
	}

	resp, trailers, err := foghornClient.ResolveIngestEndpoint(ctx, req.StreamKey, req.ViewerIp, req.GetProtocol())
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("operation", "resolve_ingest"), err, "Failed to resolve ingest endpoint from Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	s.finalizeIngestResponse(ctx, tenantID, resp)

	return resp, nil
}

// finalizeIngestResponse enriches ingest metadata with tenant-scoped stream info
// and, for any non-owner resolve (anonymous, or an authenticated caller whose
// tenant does not match the stream's), strips fields a bare key-holder must not
// receive. Extracted from ResolveIngestEndpoint so the trust boundary is
// unit-testable without a live Foghorn.
func (s *CommodoreServer) finalizeIngestResponse(ctx context.Context, callerTenantID string, resp *sharedpb.IngestEndpointResponse) {
	if resp == nil || resp.Metadata == nil {
		return
	}
	md := resp.Metadata

	// Ownership is tenant match, not merely "is authenticated": resolveIngestEndpoint
	// is an allowlisted query that accepts an optional JWT, so an authenticated caller
	// from another tenant must NOT be treated as the owner.
	isOwner := callerTenantID != "" && callerTenantID == md.TenantId

	// Title/description are authoritative from Commodore's own tenant-scoped lookup
	// below — never trusted from the upstream (Foghorn) response. Clear any echoed
	// values first so a non-owner cannot retain metadata we did not derive under
	// their own tenant scope.
	md.Title = nil
	md.Description = nil

	// Enrich metadata with stream info from Commodore's database (best-effort).
	// Scope to the CALLER's tenant when authenticated, so a signed-in non-owner
	// cannot read another tenant's stream row; anonymous callers scope to the
	// tenant Foghorn resolved from the key. If neither is known, skip — never an
	// unscoped query.
	if md.StreamId != "" {
		scopeTenant := callerTenantID
		if scopeTenant == "" {
			scopeTenant = md.TenantId
		}
		if scopeTenant != "" {
			metadataRow, err := commodoredb.New(s.db).GetStreamDisplayMetadata(ctx, commodoredb.GetStreamDisplayMetadataParams{
				ID: md.StreamId, TenantID: scopeTenant,
			})
			if err == nil {
				if metadataRow.Title != "" {
					md.Title = &metadataRow.Title
				}
				if metadataRow.Description.Valid && metadataRow.Description.String != "" {
					md.Description = &metadataRow.Description.String
				}
			}
			// Silently ignore errors - enrichment is best-effort
		}
	}

	// The echoed stream key and owning tenant are returned ONLY to the owning
	// tenant. An anonymous caller or an authenticated caller whose tenant does not
	// match the resolved stream's tenant is not the owner and receives neither — a
	// bare key-holder already has the key and must not learn tenancy.
	if !isOwner {
		stripSensitiveIngestMetadata(md)
	}
}

// stripSensitiveIngestMetadata clears fields a non-owner ingest resolve must not
// return: the echoed stream key and the owning tenant ID. Callers decide who is a
// non-owner (anonymous, or an authenticated caller whose tenant does not match).
func stripSensitiveIngestMetadata(md *sharedpb.IngestMetadata) {
	if md == nil {
		return
	}
	md.StreamKey = ""
	md.TenantId = ""
}

// ============================================================================
// NODE MANAGEMENT SERVICE (Commodore → Foghorn proxy)
// ============================================================================

const privateNodeAccessDenied = "private infrastructure access denied"

func hasDelegatedPermission(permissions []string, required string) bool {
	return auth.PermissionGranted(permissions, required)
}

func requireNodeAction(ctx context.Context, ownerTenantID, permission string, action authz.Action) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	if ctxkeys.GetAuthType(ctx) == "api_token" && !hasDelegatedPermission(ctxkeys.GetPermissions(ctx), permission) {
		return status.Error(codes.PermissionDenied, privateNodeAccessDenied)
	}
	decision := authz.Default.Can(ctx, authz.Identity{
		UserID:           ctxkeys.GetUserID(ctx),
		TenantID:         ctxkeys.GetTenantID(ctx),
		Role:             ctxkeys.GetRole(ctx),
		Permissions:      ctxkeys.GetPermissions(ctx),
		PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}, action, authz.Resource{OwnerTenantID: ownerTenantID})
	if !decision.Allow {
		return status.Error(codes.PermissionDenied, privateNodeAccessDenied)
	}
	return nil
}

func (s *CommodoreServer) authorizeNodeAction(ctx context.Context, nodeID, permission string, action authz.Action) (*quartermasterpb.NodeOwnerResponse, error) {
	// Reject insufficient roles and scopes before looking up private inventory.
	if err := requireNodeAction(ctx, ctxkeys.GetTenantID(ctx), permission, action); err != nil {
		return nil, err
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id is required")
	}
	if s.quartermasterClient == nil {
		return nil, status.Error(codes.Unavailable, "quartermaster not available")
	}

	owner, err := s.quartermasterClient.GetNodeOwner(ctx, nodeID)
	if err != nil {
		if status.Code(err) == codes.NotFound && ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) {
			return nil, status.Error(codes.PermissionDenied, privateNodeAccessDenied)
		}
		return nil, err
	}
	if owner == nil {
		return nil, status.Error(codes.Unavailable, "node ownership unavailable")
	}
	if err := requireNodeAction(ctx, owner.GetOwnerTenantId(), permission, action); err != nil {
		return nil, err
	}
	return owner, nil
}

// resolveFoghornForNode routes using the ownership record already authorized for this action.
func (s *CommodoreServer) resolveFoghornForNode(owner *quartermasterpb.NodeOwnerResponse) (*foghornclient.GRPCClient, error) {
	foghornAddr := owner.GetFoghornGrpcAddr()
	if foghornAddr == "" {
		return nil, status.Errorf(codes.Unavailable, "no foghorn registered for cluster %s", owner.ClusterId)
	}

	client, err := s.foghornPool.GetOrCreate(owner.ClusterId, foghornAddr)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "foghorn connection failed for cluster %s: %v", owner.ClusterId, err)
	}
	return client, nil
}

// SetNodeOperationalMode proxies mode changes to Foghorn via the node's cluster.
func (s *CommodoreServer) SetNodeOperationalMode(ctx context.Context, req *foghorncontrolpb.SetNodeModeRequest) (*foghorncontrolpb.SetNodeModeResponse, error) {
	_, _, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	owner, authErr := s.authorizeNodeAction(ctx, req.GetNodeId(), "infrastructure:write", authz.ActionManageEdgeCluster)
	if authErr != nil {
		return nil, authErr
	}

	foghornClient, err := s.resolveFoghornForNode(owner)
	if err != nil {
		return nil, err
	}

	// The caller may name the node by its registry UUID; Foghorn knows the logical ID.
	req.NodeId = owner.GetNodeId()
	resp, trailers, err := foghornClient.SetNodeMode(ctx, req)
	if err != nil {
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	return resp, nil
}

// GetNodeHealth proxies health queries to Foghorn via the node's cluster.
func (s *CommodoreServer) GetNodeHealth(ctx context.Context, req *foghorncontrolpb.GetNodeHealthRequest) (*foghorncontrolpb.GetNodeHealthResponse, error) {
	_, _, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	owner, authErr := s.authorizeNodeAction(ctx, req.GetNodeId(), "infrastructure:read", authz.ActionReadPrivateInfrastructure)
	if authErr != nil {
		return nil, authErr
	}

	foghornClient, err := s.resolveFoghornForNode(owner)
	if err != nil {
		return nil, err
	}

	req.NodeId = owner.GetNodeId()
	resp, trailers, err := foghornClient.GetNodeHealth(ctx, req)
	if err != nil {
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	return resp, nil
}

// ============================================================================
// SERVER SETUP
// ============================================================================

func commodoreServiceOnlyMethods() []string {
	return []string{
		commodorepb.InternalService_ValidateAPIToken_FullMethodName,
		commodorepb.InternalService_ValidateSession_FullMethodName,
		commodorepb.InternalService_VerifyWalletAuth_FullMethodName,
		commodorepb.InternalService_ListRecentSessionRevocations_FullMethodName,
		commodorepb.InternalService_ResolveStreamContext_FullMethodName,
		commodorepb.InternalService_ListManagedStreams_FullMethodName,
		commodorepb.InternalService_ResolveInternalName_FullMethodName,
		commodorepb.InternalService_RecordSigningKeyUse_FullMethodName,
		commodorepb.InternalService_RecordStreamActiveCluster_FullMethodName,
		commodorepb.InternalService_RegisterStreamThumbnailServingCell_FullMethodName,
		commodorepb.InternalService_ClearStreamActiveCluster_FullMethodName,
		commodorepb.InternalService_SyncActiveIngestPlacement_FullMethodName,
		commodorepb.InternalService_ListStreamMonitoring_FullMethodName,
		commodorepb.InternalService_ResolvePullSourceByInternalName_FullMethodName,
		commodorepb.InternalService_RegisterDVR_FullMethodName,
		commodorepb.InternalService_UpdateDVRRetention_FullMethodName,
		commodorepb.InternalService_MintChapterPlaybackID_FullMethodName,
		commodorepb.InternalService_GetTenantProcessesJSON_FullMethodName,
		commodorepb.InternalService_TerminateTenantStreams_FullMethodName,
		commodorepb.InternalService_InvalidateTenantCache_FullMethodName,
		commodorepb.InternalService_RequestMediaAuthorityRefresh_FullMethodName,
		commodorepb.InternalService_GetTenantUserCount_FullMethodName,
		commodorepb.InternalService_GetTenantPrimaryUser_FullMethodName,
		commodorepb.InternalService_GetTenantFreeEligibility_FullMethodName,
		commodorepb.InternalService_GetOrCreateWalletUser_FullMethodName,
		commodorepb.InternalService_ValidateMistAdminSession_FullMethodName,
		commodorepb.InternalService_UpdateArtifactCatalogSnapshot_FullMethodName,
		commodorepb.InternalService_CreateUserInTenant_FullMethodName,
		commodorepb.InternalService_RecordPullSourceEvent_FullMethodName,
		commodorepb.InternalService_RequestMediaAuthorityReplay_FullMethodName,
		commodorepb.InternalService_FetchMediaAuthority_FullMethodName,
		commodorepb.InternalService_ReportMediaAuthorityUse_FullMethodName,
		commodorepb.InternalService_ReportMediaCellPlacementCapability_FullMethodName,
		commodorepb.InternalService_GetStreamAbuseContexts_FullMethodName,
		commodorepb.InternalService_ListEnforcedBlocklist_FullMethodName,
		commodorepb.InternalService_CheckBlocklist_FullMethodName,
		commodorepb.InternalService_ReportBlocklistHits_FullMethodName,
		commodorepb.InternalService_ValidateOperatorReadToken_FullMethodName,
		commodorepb.InternalService_ListWithheldAssetKeys_FullMethodName,
		commodorepb.PushTargetService_GetStreamPushTargets_FullMethodName,
		commodorepb.PushTargetService_UpdatePushTargetStatus_FullMethodName,
		erasurepb.TenantErasureAuthorityService_ConfirmErasure_FullMethodName,
		erasurepb.TenantErasureAuthorityService_ListErasedTenants_FullMethodName,
	}
}

func commodoreAuthConfig(cfg CommodoreServerConfig, server *CommodoreServer) middleware.GRPCAuthConfig {
	return middleware.GRPCAuthConfig{
		ServiceToken:         cfg.ServiceToken,
		ServiceTokenAccepted: cfg.ServiceTokenAccepted,
		JWTSecret:            cfg.JWTSecret,
		ValidateSession:      server.checkSession,
		DelegatedJWTAudience: "commodore",
		MetadataPolicy:       cfg.MetadataPolicy,
		Logger:               cfg.Logger,
		SkipMethods: []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
		},
		ServiceOnlyMethods: commodoreServiceOnlyMethods(),
	}
}

// commodoreAccessInterceptors decide, in order, whether a unary call reaches
// its handler.
func commodoreAccessInterceptors(cfg CommodoreServerConfig, server *CommodoreServer) []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		middleware.GRPCAuthInterceptor(commodoreAuthConfig(cfg, server)),
		middleware.RequestTenantInterceptor(),
		server.refuseSuspendedDelegation,
		middleware.DelegatedJWTReplayInterceptor(cfg.DB, "commodore"),
		middleware.TenantIDFormatInterceptor(),
	}
}

// NewGRPCServer creates a new gRPC server for Commodore with all services registered
func NewGRPCServer(ctx context.Context, cfg CommodoreServerConfig) (*grpc.Server, error) {
	commodoreServer := NewCommodoreServer(cfg)
	grpcAuthCfg := commodoreAuthConfig(cfg, commodoreServer)

	// GRPCMetricsInterceptor sits outermost so Unauthenticated /
	// PermissionDenied rejections from authentication still show up in
	// commodore_grpc_requests_total.
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(append([]grpc.UnaryServerInterceptor{
			middleware.GRPCMetricsInterceptor(cfg.Metrics.GRPCRequests, cfg.Metrics.GRPCDuration),
			unaryInterceptor(cfg.Logger),
		}, commodoreAccessInterceptors(cfg, commodoreServer)...)...),
		grpc.ChainStreamInterceptor(
			middleware.GRPCStreamAuthInterceptor(grpcAuthCfg),
			middleware.DelegatedJWTStreamReplayInterceptor(cfg.DB, "commodore"),
		),
	}
	tlsCfg := grpcutil.ServerTLSConfig{
		CertFile:      cfg.CertFile,
		KeyFile:       cfg.KeyFile,
		AllowInsecure: cfg.AllowInsecure,
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := grpcutil.WaitForServerTLSFiles(waitCtx, tlsCfg, cfg.Logger); err != nil {
		return nil, fmt.Errorf("wait for Commodore gRPC TLS files: %w", err)
	}
	tlsOpt, err := grpcutil.ServerTLS(tlsCfg, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Commodore gRPC TLS: %w", err)
	}
	if tlsOpt != nil {
		opts = append(opts, tlsOpt)
	}

	server := grpcutil.NewServer(opts...)

	workers := cfg.Workers
	if workers == nil {
		workers = fwserver.NewWorkers()
	}
	commodoreServer.startWorkers(ctx, workers)

	registerCommodoreServices(server, commodoreServer)

	// Register gRPC health checking service
	hs := health.NewServer()
	fwserver.RegisterHealthServer(server, hs)
	reflection.Register(server)

	return server, nil
}

func registerCommodoreServices(server *grpc.Server, commodoreServer *CommodoreServer) {
	commodorepb.RegisterInternalServiceServer(server, commodoreServer)
	commodorepb.RegisterUserServiceServer(server, commodoreServer)
	commodorepb.RegisterStreamServiceServer(server, commodoreServer)
	commodorepb.RegisterStreamKeyServiceServer(server, commodoreServer)
	commodorepb.RegisterDeveloperServiceServer(server, commodoreServer)
	// ClipService, DVRService, ViewerService, and VodService proxy to Foghorn via gRPC
	commodorepb.RegisterClipServiceServer(server, commodoreServer)
	commodorepb.RegisterDVRServiceServer(server, commodoreServer)
	commodorepb.RegisterViewerServiceServer(server, commodoreServer)
	commodorepb.RegisterVodServiceServer(server, commodoreServer)
	commodorepb.RegisterNodeManagementServiceServer(server, commodoreServer)
	commodorepb.RegisterPushTargetServiceServer(server, commodoreServer)
	commodorepb.RegisterPlaybackAccessControlServiceServer(server, commodoreServer)
	erasurepb.RegisterTenantErasureServiceServer(server, commodoreServer.tenantErasure(commodoreServer.db))
	erasurepb.RegisterTenantErasureAuthorityServiceServer(server, erasureAuthority{server: commodoreServer})
}

// startWorkers runs the server's background workers in workers, so the process can stop them before it closes the
// database pool they use. ctx is the server's build context, cancelled when shutdown starts.
func (s *CommodoreServer) startWorkers(ctx context.Context, workers *fwserver.Workers) {
	// Background worker that replays per-cluster invalidation rows whose
	// synchronous Foghorn dispatch failed or returned a partial-success
	// response (NodesFailed > 0). Runs until the process stops its workers.
	goBackground(workers, s.runInvalidationOutboxWorker)

	// Drain commodore.stream_cleanup_outbox: durably deliver a deleted stream's thumbnail-cleanup obligation to
	// Foghorn, retried until acked, so a live stream's thumbnails never leak on a best-effort delivery failure.
	goBackground(workers, s.runStreamCleanupOutboxWorker)

	// Drain commodore.account_email_outbox: verification emails retry through SMTP outages instead of being
	// attempted once and lost.
	goBackground(workers, s.runAccountEmailOutboxWorker)
	goBackground(workers, s.runDisposableDomainRefresh)
	goBackground(workers, s.runBlocklistHitFlush)
	goBackground(workers, s.runSignupRefusalFlush)
	goBackground(workers, s.runAuthCodeRetention)
	goBackground(workers, s.runWalletChallengeRetention)
	goBackground(workers, s.runSessionSecurityRetention)
	goBackground(workers, s.runSessionRetention)

	// Drain commodore.service_event_outbox to Decklog: a Decklog outage degrades to
	// outbox-backlog growth rather than dropped events.
	goBackground(workers, s.runServiceEventOutboxWorker)

	// Drain pending artifact creation intents. Converges every create whose
	// cross-service Foghorn response was lost or ambiguous to a durable terminal
	// outcome — a live catalog row (Foghorn committed) or a clean row absence
	// (Foghorn rejected; no tombstone, since an aborted create never had a Foghorn
	// revision) — so no Clip/VOD/DVR creation strands one plane.
	goBackground(workers, s.runCreationIntentSweep)

	// Settle assets whose retention at the media cell is unknown or falls short of
	// the customer's choice.
	workers.Go(s.runRetentionSweep)

	// Retry tenant closures whose Quartermaster teardown has not completed.
	workers.Go(func(context.Context) { s.runTenantAccountClosures(fwdb.WithBackgroundPool(ctx)) })

	// Continue the erasure of closed accounts, service by service.
	workers.Go(func(context.Context) { s.runTenantErasures(fwdb.WithBackgroundPool(ctx)) })

	// Deliver suspension changes Quartermaster has not confirmed.
	workers.Go(func(context.Context) { s.runTenantSuspensionDeliveries(fwdb.WithBackgroundPool(ctx)) })

	// Compile and deliver signed authorities to each target Foghorn control cell.
	goBackground(workers, s.runMediaAuthorityWorkers)
	goBackground(workers, s.runMediaAuthorityReconciler)
	goBackground(workers, s.runMediaAuthorityRetention)
}

// unaryInterceptor logs gRPC requests
func unaryInterceptor(logger logging.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		grpcutil.LogCall(ctx, logger, info.FullMethod, start, err)
		return resp, grpcutil.SanitizeError(err)
	}
}

// ============================================================================
// HELPER FUNCTIONS
// ============================================================================

// hashToken creates a SHA-256 hash of a token for secure storage (fallback when no secret configured)
func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// hashTokenWithSecret creates an HMAC-SHA256 hash of a token using the configured secret
// Falls back to plain SHA-256 if no secret is configured
func (s *CommodoreServer) hashTokenWithSecret(token string) string {
	if len(s.passwordResetSecret) > 0 {
		h := hmac.New(sha256.New, s.passwordResetSecret)
		h.Write([]byte(token))
		return hex.EncodeToString(h.Sum(nil))
	}
	// Fallback to plain hash if no secret configured
	return hashToken(token)
}

// sendVerificationEmail sends an email verification link
func (s *CommodoreServer) sendVerificationEmail(email, token string) error {
	settings := s.settings()
	if settings.SMTPHost == "" {
		s.logger.Warn("SMTP not configured, skipping verification email")
		return nil
	}

	baseURL, err := validatedAccountEmailBaseURL(settings.Branding.WebAppURL, settings.Development)
	if err != nil {
		return err
	}
	message, err := settings.renderVerificationEmail(baseURL, token)
	if err != nil {
		return err
	}
	message.To = email
	return settings.sendMail(message)
}

// sendMail delivers one message through the configured SMTP server. Load
// applies the SMTP_PORT and FROM_EMAIL defaults.
func (r RuntimeSettings) sendMail(message emailpkg.Message) error {
	return r.sendMailContext(context.Background(), message)
}

func (r RuntimeSettings) sendMailContext(ctx context.Context, message emailpkg.Message) error {
	fromName := strings.TrimSpace(r.FromName)
	if fromName == "" {
		fromName = "FrameWorks"
	}
	sender := emailpkg.NewSender(emailpkg.Config{
		Host:          r.SMTPHost,
		Port:          r.SMTPPort,
		User:          r.SMTPUser,
		Password:      r.SMTPPassword,
		From:          r.FromEmail,
		FromName:      fromName,
		AllowInsecure: r.SMTPAllowInsecure,
	})
	return sender.Send(ctx, message)
}

// ============================================================================
// VOD SERVICE (Gateway → Commodore → Foghorn proxy)
// User-initiated video uploads (distinct from clips/DVR which are stream-derived)
// ============================================================================

// CreateVodUpload registers VOD in business registry and initiates multipart upload via Foghorn
func (s *CommodoreServer) CreateVodUpload(ctx context.Context, req *sharedpb.CreateVodUploadRequest) (*sharedpb.CreateVodUploadResponse, error) {
	// Get user and tenant context from metadata
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	if filenameErr := vodupload.ValidateFilename(req.GetFilename()); filenameErr != nil {
		return nil, status.Error(codes.InvalidArgument, filenameErr.Error())
	}

	ladderChoice, err := s.checkTranscodeLadderChoice(ctx, tenantID, req.GetTranscodeLadder())
	if err != nil {
		return nil, err
	}

	foghornClient, vodRoute, err := s.resolveFoghornForTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	if suspendErr := s.refuseBillingSuspended(ctx, tenantID, "upload videos"); suspendErr != nil {
		return nil, suspendErr
	}

	// Generate VOD hash (Commodore is authoritative)
	vodHash, err := artifactid.New()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate VOD hash: %v", err)
	}
	vodID := uuid.New().String()
	artifactInternalName, playbackID, err := s.generateUniqueArtifactIdentifiers(ctx)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"filename":  req.Filename,
			"error":     err,
		}).Error("Failed to generate artifact identifiers for VOD upload")
		return nil, status.Errorf(codes.Internal, "failed to generate VOD identifiers: %v", err)
	}

	// Resolve retention via the per-class cascade. VOD has no per-stream
	// override (uploads aren't bound to a stream); cascade collapses to
	// tenant per-class default → system default (keep forever), clamped
	// by the tier cap (Free=30d, paid=uncapped).
	keepOriginal, originalErr := s.resolveKeepVodOriginal(ctx, tenantID, req.KeepOriginal)
	if originalErr != nil {
		return nil, status.Error(codes.Internal, "original policy lookup failed")
	}
	choiceDays := s.retentionAtCreation(ctx, commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD, tenantID, "")
	var resolvedDays int32 // 0 = no expiry
	if choiceDays != nil {
		resolvedDays = *choiceDays
	}
	var retentionUntil sql.NullTime
	if resolvedDays > 0 {
		retentionUntil = sql.NullTime{Valid: true, Time: time.Now().UTC().Add(time.Duration(resolvedDays) * 24 * time.Hour)}
	}

	// Register the vod_assets business row AND its durable creation intent in ONE
	// transaction, BEFORE the Foghorn call. Writing them together closes the
	// crash-between-them window that would otherwise leave a catalog-only phantom
	// (a vod_assets row with no intent to reconcile it). The intent guards the row:
	// an ambiguous Foghorn error must NOT drop it (Foghorn may have committed the
	// artifact + multipart + outbox before the response was lost); only the sweep
	// (or a definitive rejection here) removes it.
	intentRequestID := uuid.New().String()
	regErr := fwdb.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if execErr := commodoredb.New(tx).InsertVODUploadRegistration(ctx, commodoredb.InsertVODUploadRegistrationParams{
			ID:              vodID,
			TenantID:        tenantID,
			UserID:          userID,
			VodHash:         vodHash,
			InternalName:    artifactInternalName,
			PlaybackID:      playbackID,
			Title:           sql.NullString{String: req.GetTitle(), Valid: true},
			Description:     sql.NullString{String: req.GetDescription(), Valid: true},
			Filename:        req.Filename,
			TranscodeLadder: ladderChoice,
			ContentType:     sql.NullString{String: req.GetContentType(), Valid: true},
			SizeBytes:       sql.NullInt64{Int64: req.SizeBytes, Valid: true},
			OriginClusterID: sql.NullString{String: vodRoute.clusterID, Valid: true},
			RetentionUntil:  retentionUntil,

			RetentionChoiceDays: nullableDays(choiceDays), RetentionUnresolved: choiceDays == nil,
		}); execErr != nil {
			return execErr
		}
		// A retry of the same (tenant, vod) reuses the intent's ALREADY-PERSISTED
		// request_id; keying Foghorn on a freshly minted one would mismatch the ledger.
		persisted, upErr := upsertCreationIntent(ctx, tx, tenantID, creationIntentKindVOD, vodHash, intentRequestID, vodRoute.clusterID, nil)
		if upErr != nil {
			return upErr
		}
		intentRequestID = persisted
		return nil
	})
	if regErr != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"filename":  req.Filename,
			"error":     regErr,
		}).Error("Failed to register VOD asset + creation intent")
		return nil, status.Errorf(codes.Internal, "failed to register VOD asset: %v", regErr)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id": tenantID,
		"vod_hash":  vodHash,
		"vod_id":    vodID,
		"filename":  req.Filename,
	}).Info("Registered VOD asset in business registry")

	// Build Foghorn request with pre-generated hash. request_id keys Foghorn's
	// command ledger so the sweep resolves this attempt by request_id.
	foghornReq := &sharedpb.CreateVodUploadRequest{
		KeepOriginal:    &keepOriginal,
		TranscodeLadder: req.GetTranscodeLadder(),
		TenantId:        tenantID,
		UserId:          userID,
		Filename:        req.Filename,
		SizeBytes:       req.SizeBytes,
		ContentType:     req.ContentType,
		Title:           req.Title,
		Description:     req.Description,
		VodHash:         &vodHash, // Pass the hash we generated
		PlaybackId:      &playbackID,
		InternalName:    &artifactInternalName,
		ClusterId:       vodRoute.clusterID,
		RetentionDays:   &resolvedDays,
		RequestId:       &intentRequestID,
		Actor:           s.requestActor(ctx),
	}

	// Call Foghorn for S3 multipart upload setup
	resp, trailers, err := foghornClient.CreateVodUpload(ctx, foghornReq)
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("vod_hash", vodHash), err, "Failed to create VOD upload via Foghorn")
		// An RPC error does NOT prove rejection. Only a DEFINITIVE rejection aborts
		// now (proven not-created): the shared terminalizer removes the catalog-only
		// row and aborts the intent atomically. An ambiguous error leaves both the row
		// and the pending intent so the sweep can converge once Foghorn's actual state
		// is known. No tombstone is written — an aborted create never had a Foghorn
		// artifact/revision.
		if creationCreateErrorIsDefinitive(err) {
			if abErr := s.abortCreationIntent(context.Background(),
				creationIntentRow{tenantID: tenantID, kind: creationIntentKindVOD, artifactHash: vodHash, originClusterID: vodRoute.clusterID},
				"", "foghorn rejected vod upload create", true); abErr != nil && !errors.Is(abErr, errIntentCASMiss) {
				s.logger.WithError(abErr).WithField("vod_hash", vodHash).Warn("Failed to abort VOD creation intent")
			}
		}
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	if cErr := s.commitCreationIntent(ctx,
		creationIntentRow{tenantID: tenantID, kind: creationIntentKindVOD, artifactHash: vodHash, originClusterID: vodRoute.clusterID},
		"", nil); cErr != nil && !errors.Is(cErr, errIntentCASMiss) {
		s.logger.WithError(cErr).WithField("vod_hash", vodHash).Warn("Failed to mark VOD creation intent committed")
	}

	if resp != nil && resp.PlaybackId == "" {
		resp.PlaybackId = playbackID
	}
	if resp != nil {
		resp.UploadId = vodUploadSessionID(vodHash, resp.GetUploadId())
	}
	return resp, nil
}

// CompleteVodUpload finalizes multipart upload via Foghorn
func (s *CommodoreServer) CompleteVodUpload(ctx context.Context, req *sharedpb.CompleteVodUploadRequest) (*sharedpb.CompleteVodUploadResponse, error) {
	// Get tenant context from metadata (for logging/verification)
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if partsErr := vodupload.ValidateProtoParts(req.GetParts()); partsErr != nil {
		return nil, status.Error(codes.InvalidArgument, partsErr.Error())
	}

	vodRoute, err := s.resolveVodUploadRoute(ctx, tenantID, req.GetUploadId())
	if err != nil {
		return nil, err
	}

	if suspendErr := s.refuseBillingSuspended(ctx, tenantID, "complete uploads"); suspendErr != nil {
		return nil, suspendErr
	}

	processesJSON, err := s.resolveVODProcessesJSON(ctx, tenantID, vodRoute.clusterID, vodRoute.artifactHash)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "resolve upload processing: %v", err)
	}

	// Forward to Foghorn (it manages S3 multipart completion and lifecycle state)
	foghornReq := &sharedpb.CompleteVodUploadRequest{
		TenantId:      tenantID,
		UploadId:      vodRoute.storageUploadID,
		Parts:         req.Parts,
		ProcessesJson: processesJSON,
		Actor:         s.requestActor(ctx),
	}

	resp, trailers, err := vodRoute.client.CompleteVodUpload(ctx, foghornReq)
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("upload_id", req.UploadId), err, "Failed to complete VOD upload via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	if resp.GetAsset().GetArtifactHash() != vodRoute.artifactHash {
		return nil, status.Error(codes.Internal, "upload owner returned inconsistent artifact identity")
	}
	playbackID, lookupErr := commodoredb.New(s.db).GetVODPlaybackID(ctx, commodoredb.GetVODPlaybackIDParams{
		TenantID: tenantID, VodHash: vodRoute.artifactHash,
	})
	if lookupErr != nil {
		return nil, status.Error(codes.Unavailable, "completed upload metadata unavailable")
	}
	resp.Asset.PlaybackId = &playbackID

	s.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"upload_id":     req.UploadId,
		"artifact_hash": resp.GetAsset().GetArtifactHash(),
	}).Info("Completed VOD upload")

	return resp, nil
}

// GetVodUploadStatus reads media upload state from Foghorn, then validates and
// enriches the response with Commodore-owned VOD registry metadata.
func (s *CommodoreServer) GetVodUploadStatus(ctx context.Context, req *sharedpb.GetVodUploadStatusRequest) (*sharedpb.GetVodUploadStatusResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetUploadId() == "" {
		return nil, status.Error(codes.InvalidArgument, "upload_id is required")
	}

	vodRoute, err := s.resolveVodUploadRoute(ctx, tenantID, req.GetUploadId())
	if err != nil {
		return nil, err
	}

	resp, trailers, err := vodRoute.client.GetVodUploadStatus(ctx, tenantID, vodRoute.storageUploadID)
	if err != nil {
		s.logger.WithError(err).WithField("upload_id", req.UploadId).Warn("Failed to read VOD upload status via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}
	if resp == nil || resp.ArtifactHash != vodRoute.artifactHash {
		return nil, status.Error(codes.NotFound, "upload not found")
	}

	playbackID, err := commodoredb.New(s.db).GetVODPlaybackID(ctx, commodoredb.GetVODPlaybackIDParams{
		TenantID: tenantID, VodHash: resp.ArtifactHash,
	})
	if errors.Is(err, sql.ErrNoRows) {
		s.logger.WithFields(logging.Fields{
			"tenant_id":      tenantID,
			"upload_id":      req.UploadId,
			"artifact_hash":  resp.ArtifactHash,
			"foghorn_status": resp.State.String(),
		}).Warn("Foghorn VOD upload status has no matching Commodore VOD registry row")
		return nil, status.Error(codes.NotFound, "upload not found")
	}
	if err != nil {
		s.logger.WithError(err).WithField("artifact_hash", resp.ArtifactHash).Error("Failed to enrich VOD upload status")
		return nil, status.Error(codes.Internal, "failed to enrich upload status")
	}
	resp.PlaybackId = playbackID
	resp.UploadId = req.UploadId
	return resp, nil
}

// AbortVodUpload cancels multipart upload via Foghorn
func (s *CommodoreServer) AbortVodUpload(ctx context.Context, req *sharedpb.AbortVodUploadRequest) (*sharedpb.AbortVodUploadResponse, error) {
	// Get tenant context from metadata
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	vodRoute, err := s.resolveVodUploadRoute(ctx, tenantID, req.GetUploadId())
	if err != nil {
		return nil, err
	}

	// Forward to Foghorn (it manages S3 multipart abort and lifecycle state)
	resp, trailers, err := vodRoute.client.AbortVodUpload(ctx, tenantID, vodRoute.storageUploadID, s.requestActor(ctx))
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("upload_id", req.UploadId), err, "Failed to abort VOD upload via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	// No business-row cleanup here: Foghorn's abort deletes the artifact and the reconciler
	// projects that deletion through UpdateArtifactCatalogSnapshot (deleted=true), which removes
	// the catalog row and writes the tombstone marker. Deleting it here would race that projection.

	s.logger.WithFields(logging.Fields{
		"tenant_id": tenantID,
		"upload_id": req.UploadId,
	}).Info("Aborted VOD upload")

	return resp, nil
}

// ListStorageArtifacts returns the account storage browser's canonical
// registry projection. This is intentionally served from Commodore instead of
// Bridge joining one page each of clips/DVR/VOD, so search, sorting, and
// pagination run against the full tenant dataset.
// maxBatchArtifactHashes bounds a batch exact-hash lookup so a pathological caller can't ask for
// an unbounded ANY() list. Top Assets enrichment is at most a page of ranked assets.
const maxBatchArtifactHashes = 500

// cleanArtifactHashes trims, drops empty entries, and de-duplicates a batch hash filter
// (preserving first-seen order). An all-whitespace input returns an empty slice; the caller must
// treat "batch requested but nothing valid" as match-nothing, NOT as an unfiltered query. The
// caller rejects an oversized request BEFORE calling this (no silent truncation).
func cleanArtifactHashes(hashes []string) []string {
	if len(hashes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(hashes))
	out := make([]string, 0, len(hashes))
	for _, h := range hashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}

func (s *CommodoreServer) ListStorageArtifacts(ctx context.Context, req *commodorepb.ListStorageArtifactsRequest) (*commodorepb.ListStorageArtifactsResponse, error) {
	_, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetTenantId() != "" && req.GetTenantId() != tenantID {
		return nil, status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	// Reject an oversized batch outright rather than silently truncating it (which would return a
	// plausible-but-partial result the caller can't distinguish from a complete one).
	if len(req.GetArtifactHashes()) > maxBatchArtifactHashes {
		return nil, status.Errorf(codes.InvalidArgument, "artifact_hashes batch too large (%d > %d)", len(req.GetArtifactHashes()), maxBatchArtifactHashes)
	}

	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	offset := int(req.GetOffset())
	if offset < 0 {
		offset = 0
	}

	// status is a closed set (the derived lifecycle status). Reject unknown values rather than
	// silently returning an empty catalog for a typo.
	switch strings.TrimSpace(req.GetStatus()) {
	case "", "ready", "failed", "processing", "expired":
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unknown status filter %q (want ready|failed|processing|expired)", req.GetStatus())
	}

	normalizedKinds := make([]string, 0, len(req.GetKinds()))
	for _, kind := range req.GetKinds() {
		normalized := strings.ToLower(strings.TrimSpace(kind))
		switch normalized {
		case "vod", "dvr", "chapter", "clip":
			normalizedKinds = append(normalizedKinds, normalized)
		default:
			return nil, status.Errorf(codes.InvalidArgument, "unknown kind filter %q (want vod|dvr|chapter|clip)", kind)
		}
	}
	var artifactHashes []string
	if len(req.GetArtifactHashes()) > 0 {
		artifactHashes = cleanArtifactHashes(req.GetArtifactHashes())
		if len(artifactHashes) > 0 {
			limit = len(artifactHashes)
		}
	}
	sortField := "created_at"
	switch req.GetSortField() {
	case "title", "kind", "size_bytes", "expires_at":
		sortField = req.GetSortField()
	}
	sortDirection := "DESC"
	if strings.EqualFold(req.GetSortDirection(), "asc") {
		sortDirection = "ASC"
	}
	catalog, err := commodoredb.New(s.db).ListStorageArtifactCatalog(ctx, commodoredb.StorageArtifactFilter{
		TenantID:       tenantID,
		StreamID:       req.GetStreamId(),
		Status:         strings.TrimSpace(req.GetStatus()),
		ArtifactHash:   strings.TrimSpace(req.GetArtifactHash()),
		ArtifactHashes: artifactHashes,
		Search:         strings.TrimSpace(req.GetSearch()),
		Kinds:          normalizedKinds,
		SortField:      sortField,
		SortDirection:  sortDirection,
		Limit:          limit,
		Offset:         offset,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "storage artifact catalog query: %v", err)
	}

	artifacts := make([]*commodorepb.StorageArtifactInfo, 0, len(catalog.Rows))
	for _, row := range catalog.Rows {
		artifact, mapErr := s.storageArtifactFromCatalogRow(row)
		if mapErr != nil {
			return nil, mapErr
		}
		artifacts = append(artifacts, artifact)
	}
	total := catalog.Total
	kindCounts := catalog.KindCounts
	hasNext := len(artifacts) > limit
	if hasNext {
		artifacts = artifacts[:limit]
	}

	if parentErr := populateChapterParentRecordings(ctx, commodoredb.New(s.db), tenantID, artifacts); parentErr != nil {
		return nil, parentErr
	}

	return &commodorepb.ListStorageArtifactsResponse{
		Artifacts:   artifacts,
		TotalCount:  total,
		HasNextPage: hasNext,
		KindCounts:  kindCounts,
	}, nil
}

// DeleteVodAsset deletes a VOD asset via Foghorn
func (s *CommodoreServer) DeleteVodAsset(ctx context.Context, req *sharedpb.DeleteVodAssetRequest) (*sharedpb.DeleteVodAssetResponse, error) {
	// Get tenant context from metadata
	userID, tenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}

	// Look up origin cluster for cluster-aware routing
	originClusterID, routeErr := commodoredb.New(s.db).GetVODOriginCluster(ctx, commodoredb.GetVODOriginClusterParams{
		VodHash: req.ArtifactHash, TenantID: tenantID,
	})
	if routeErr != nil && !errors.Is(routeErr, sql.ErrNoRows) {
		s.logger.WithError(routeErr).WithField("artifact_hash", req.ArtifactHash).Debug("VOD deletion route lookup failed; falling back to tenant route")
	}

	foghornClient, err := s.resolveFoghornForArtifact(ctx, tenantID, originClusterID.String)
	if err != nil {
		return nil, err
	}

	// Foghorn handles S3 deletion and lifecycle state. The catalog deletion is projected by the Foghorn
	// artifact reconciler, the sole revision authority: Foghorn soft-deletes its media-plane row (bumping
	// catalog_revision) and commits artifact_deleted, attributed to userID, in that transaction; the
	// reconciler writes the durable tombstone marker at that authoritative revision — removing the
	// business row and any dvr_chapter_playback mapping. Commodore performs no local catalog mutation.
	resp, trailers, err := foghornClient.DeleteVodAsset(ctx, tenantID, req.ArtifactHash, userID)
	if err != nil {
		logFoghornCallFailure(s.logger.WithField("artifact_hash", req.ArtifactHash), err, "Failed to delete VOD asset via Foghorn")
		return nil, grpcutil.PropagateError(ctx, err, trailers)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"artifact_hash": req.ArtifactHash,
	}).Info("Deleted VOD asset")

	return resp, nil
}

// tenantControlFanoutTargets resolves current access and execution history
// through the inventory owner, without invoking tenant admission or Purser.
func (s *CommodoreServer) tenantControlFanoutTargets(ctx context.Context, tenantID string) ([]clusterFanoutTarget, error) {
	return s.tenantCellTargets(ctx, tenantID, nil)
}

// tenantCellTargets is tenantControlFanoutTargets plus the cells of other
// clusters that are known to hold something of the tenant.
func (s *CommodoreServer) tenantCellTargets(ctx context.Context, tenantID string, clusters []string) ([]clusterFanoutTarget, error) {
	lookupBudget := routeBuildTimeout / 3
	if deadline, ok := ctx.Deadline(); ok {
		lookupBudget = min(lookupBudget, time.Until(deadline)/3)
	}
	historyCtx, historyCancel := context.WithTimeout(ctx, lookupBudget)
	cells, historyErr := commodoredb.New(s.db).ListAccountIngestCells(historyCtx, commodoredb.ListAccountIngestCellsParams{TenantID: tenantID, StreamID: ""})
	historyCancel()
	for _, cluster := range clusters {
		if !slices.Contains(cells, cluster) {
			cells = append(cells, cluster)
		}
	}
	lookup := s.controlRecipientLookup
	if lookup == nil && s.quartermasterClient != nil {
		lookup = s.quartermasterClient.GetTenantControlRecipients
	}
	var inventory *quartermasterpb.GetTenantControlRecipientsResponse
	var inventoryErr error
	if lookup == nil {
		inventoryErr = status.Error(codes.Unavailable, "control recipient inventory unavailable")
	} else {
		inventoryCtx, cancel := context.WithTimeout(ctx, lookupBudget)
		inventory, inventoryErr = lookup(inventoryCtx, &quartermasterpb.GetTenantControlRecipientsRequest{TenantId: tenantID, HistoricalClusterIds: cells})
		cancel()
		if inventoryErr == nil && (inventory == nil || !inventory.GetComplete() || len(inventory.GetUnresolvedClusterIds()) > 0) {
			inventoryErr = status.Error(codes.Unavailable, "control recipient inventory incomplete")
		}
	}

	seen := map[string]bool{}
	mapped := map[string]string{}
	var targets []clusterFanoutTarget
	add := func(cell string) {
		if cell != "" && !seen[cell] {
			targets = append(targets, clusterFanoutTarget{clusterID: cell})
			seen[cell] = true
		}
	}
	var malformedErr error
	for _, recipient := range inventory.GetRecipients() {
		if strings.TrimSpace(recipient.GetCellId()) == "" {
			malformedErr = status.Error(codes.Unavailable, "control recipient has no canonical cell identity")
			continue
		}
		add(recipient.GetCellId())
		for _, clusterID := range recipient.GetSourceClusterIds() {
			mapped[clusterID] = recipient.GetCellId()
		}
	}
	// A complete owner response classifies historical central clusters out and
	// maps removed private clusters to their controller. During an inventory
	// failure, still attempt unmapped recorded cells as partial progress.
	if inventoryErr != nil {
		for _, cell := range cells {
			if canonical := mapped[cell]; canonical != "" {
				cell = canonical
			}
			add(cell)
		}
	}

	coverageErr := errors.Join(historyErr, inventoryErr, malformedErr)
	if coverageErr != nil {
		s.routeCacheMu.Lock()
		delete(s.routeCache, tenantID)
		s.routeCacheMu.Unlock()
	}
	return targets, coverageErr
}

type tenantControlDelivery[T any] struct {
	response T
	err      error
}

func dispatchTenantControl[T any](
	ctx context.Context, s *CommodoreServer, targets []clusterFanoutTarget,
	deliver func(context.Context, *foghornclient.GRPCClient) (T, error),
) []tenantControlDelivery[T] {
	return dispatchTenantControlTargets(ctx, s, targets, func(callCtx context.Context, client *foghornclient.GRPCClient, _ clusterFanoutTarget) (T, error) {
		return deliver(callCtx, client)
	})
}

func dispatchTenantControlTargets[T any](
	ctx context.Context, s *CommodoreServer, targets []clusterFanoutTarget,
	deliver func(context.Context, *foghornclient.GRPCClient, clusterFanoutTarget) (T, error),
) []tenantControlDelivery[T] {
	results := make([]tenantControlDelivery[T], len(targets))
	workers := min(8, len(targets))
	jobs := make(chan int)
	var calls sync.WaitGroup
	for range workers {
		calls.Add(1)
		go func() {
			defer calls.Done()
			for index := range jobs {
				target := targets[index]
				callCtx, cancel := ctx, context.CancelFunc(func() {})
				if deadline, ok := ctx.Deadline(); ok {
					// Reserve a share for later waves when early cells hang.
					rounds := (len(targets) - index + workers - 1) / workers
					callCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(rounds))
				}
				var client *foghornclient.GRPCClient
				if callCtx.Err() != nil {
					results[index].err = callCtx.Err()
				} else if target.addr == "" {
					client, results[index].err = s.resolveFoghornForClusterDirect(callCtx, target.clusterID)
				} else {
					client, results[index].err = s.foghornPool.GetOrCreate(foghornPoolKey(target.clusterID, target.addr), target.addr)
				}
				if results[index].err == nil {
					results[index].response, results[index].err = deliver(callCtx, client, target)
				}
				cancel()
				if results[index].err != nil {
					s.forgetFoghornDiscovery(target.clusterID)
				}
			}
		}()
	}
dispatch:
	for index := range targets {
		select {
		case jobs <- index:
		case <-ctx.Done():
			for pending := index; pending < len(targets); pending++ {
				results[pending].err = ctx.Err()
			}
			break dispatch
		}
	}
	close(jobs)
	calls.Wait()
	return results
}

// TerminateTenantStreams delivers a suspended tenant's durable stop to entitled
// and recorded ingest cells. Partial progress is retained and incomplete coverage retries.
func (s *CommodoreServer) TerminateTenantStreams(ctx context.Context, req *foghorncontrolpb.TerminateTenantStreamsRequest) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
	if err := requireServiceAuthentication(ctx, "TerminateTenantStreams"); err != nil {
		return nil, err
	}
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id": req.TenantId,
		"reason":    req.Reason,
	}).Info("Received tenant stream termination request from Purser")

	targets, inventoryErr := s.tenantControlFanoutTargets(ctx, req.TenantId)

	var totalStreams, totalSessions int32
	var allStreamNames []string
	var lastErr error
	failures := 0
	if inventoryErr != nil {
		failures++
		lastErr = inventoryErr
	}
	results := dispatchTenantControl(ctx, s, targets, func(
		callCtx context.Context, client *foghornclient.GRPCClient,
	) (*foghorncontrolpb.TerminateTenantStreamsResponse, error) {
		response, _, callErr := client.TerminateTenantStreams(callCtx, req.TenantId, req.Reason)
		return response, callErr
	})
	for i, result := range results {
		if result.response != nil {
			totalStreams += result.response.StreamsTerminated
			totalSessions += result.response.SessionsTerminated
			allStreamNames = append(allStreamNames, result.response.StreamNames...)
		}
		if result.err != nil {
			s.logger.WithError(result.err).WithFields(logging.Fields{
				"tenant_id": req.TenantId, "cluster_id": targets[i].clusterID,
			}).Warn("Failed to terminate tenant streams on cluster")
			s.routeCacheMu.Lock()
			delete(s.routeCache, req.TenantId)
			s.routeCacheMu.Unlock()
			lastErr = result.err
			failures++
		}
	}

	progress := &foghorncontrolpb.TerminateTenantStreamsResponse{StreamsTerminated: totalStreams, SessionsTerminated: totalSessions, StreamNames: allStreamNames}
	if failures > 0 {
		s.logger.WithError(lastErr).WithFields(logging.Fields{"tenant_id": req.TenantId, "pending_failures": failures, "known_cells": len(targets)}).Warn("Tenant termination has incomplete recipient discovery or delivery")
		return nil, grpcutil.PendingStreamStop(progress)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":           req.TenantId,
		"streams_terminated":  totalStreams,
		"sessions_terminated": totalSessions,
		"clusters_contacted":  len(targets),
	}).Info("Tenant streams terminated across all clusters")

	return &foghorncontrolpb.TerminateTenantStreamsResponse{
		StreamsTerminated:  totalStreams,
		SessionsTerminated: totalSessions,
		StreamNames:        allStreamNames,
	}, nil
}

// InvalidateTenantCache clears cached suspension status for a tenant (called on reactivation)
func (s *CommodoreServer) InvalidateTenantCache(ctx context.Context, req *foghorncontrolpb.InvalidateTenantCacheRequest) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	if err := requireServiceAuthentication(ctx, "InvalidateTenantCache"); err != nil {
		return nil, err
	}
	if req.TenantId == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	s.tenantSuspensions.invalidate(req.TenantId)

	s.logger.WithFields(logging.Fields{
		"tenant_id": req.TenantId,
		"reason":    req.Reason,
	}).Info("Received tenant cache invalidation request from Purser")

	targets, inventoryErr := s.tenantControlFanoutTargets(ctx, req.TenantId)
	var totalInvalidated int32
	var lastErr error
	failures := 0
	if inventoryErr != nil {
		failures++
		lastErr = inventoryErr
	}
	results := dispatchTenantControl(ctx, s, targets, func(
		callCtx context.Context, client *foghornclient.GRPCClient,
	) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
		response, _, callErr := client.InvalidateTenantCache(callCtx, req.TenantId, req.Reason)
		return response, callErr
	})
	for i, result := range results {
		if result.response != nil {
			totalInvalidated += result.response.EntriesInvalidated
		}
		if result.err != nil {
			s.logger.WithError(result.err).WithFields(logging.Fields{"tenant_id": req.TenantId, "cluster_id": targets[i].clusterID}).Warn("Failed to invalidate tenant cache on cluster")
			s.routeCacheMu.Lock()
			delete(s.routeCache, req.TenantId)
			s.routeCacheMu.Unlock()
			lastErr = result.err
			failures++
		}
	}

	if failures > 0 {
		s.logger.WithError(lastErr).WithFields(logging.Fields{"tenant_id": req.TenantId, "pending_failures": failures, "known_cells": len(targets)}).Warn("Tenant cache invalidation is incomplete")
		return nil, status.Errorf(codes.Unavailable, "cache invalidation recipient discovery or delivery is incomplete: %v", lastErr)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":           req.TenantId,
		"entries_invalidated": totalInvalidated,
		"clusters_contacted":  len(targets),
	}).Info("Tenant cache invalidated across all clusters")

	return &foghorncontrolpb.InvalidateTenantCacheResponse{
		EntriesInvalidated: totalInvalidated,
	}, nil
}

// ============================================================================
// CROSS-SERVICE: BILLING DATA ACCESS
// Called by Purser to avoid cross-service database access.
// ============================================================================

// GetTenantUserCount returns active and total user counts for a tenant.
// Called by Purser billing job for user-based billing calculations.
func (s *CommodoreServer) GetTenantUserCount(ctx context.Context, req *commodorepb.GetTenantUserCountRequest) (*commodorepb.GetTenantUserCountResponse, error) {
	if err := requireServiceAuthentication(ctx, "GetTenantUserCount"); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	counts, err := commodoredb.New(s.db).GetTenantUserCounts(ctx, tenantID)

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Failed to get tenant user count")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &commodorepb.GetTenantUserCountResponse{
		ActiveCount: counts.ActiveCount,
		TotalCount:  counts.TotalCount,
	}, nil
}

// GetTenantPrimaryUser returns the primary user info for a tenant.
// Called by Purser billing job for billing notifications and invoices.
// Returns the first owner/admin user, or the first user if no privileged user exists.
func (s *CommodoreServer) GetTenantPrimaryUser(ctx context.Context, req *commodorepb.GetTenantPrimaryUserRequest) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	if err := requireServiceAuthentication(ctx, "GetTenantPrimaryUser"); err != nil {
		return nil, err
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	primary, err := commodoredb.New(s.db).GetTenantPrimaryUser(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no users found for tenant")
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Failed to get tenant primary user")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	verifiedMailbox := false
	if primary.FreeTierEligible {
		emails, emailErr := commodoredb.New(s.db).ListVerifiedAdminEmails(ctx, tenantID)
		if emailErr != nil {
			s.logger.WithError(emailErr).WithField("tenant_id", tenantID).Error("Failed to list verified tenant emails")
			return nil, status.Error(codes.Internal, "failed to read the tenant's verified emails")
		}
		verifiedMailbox = slices.ContainsFunc(emails, func(email string) bool { return !emailpkg.IsDisposableAddress(email) })
	}

	// Build display name
	name := ""
	if primary.FirstName.Valid && primary.FirstName.String != "" {
		name = primary.FirstName.String
	}
	if primary.LastName.Valid && primary.LastName.String != "" {
		if name != "" {
			name += " "
		}
		name += primary.LastName.String
	}

	return &commodorepb.GetTenantPrimaryUserResponse{
		UserId:           primary.ID,
		Email:            primary.Email,
		Name:             name,
		FreeTierEligible: primary.FreeTierEligible,
		VerifiedMailbox:  verifiedMailbox,
	}, nil
}

// CreateUserInTenant creates a user in an existing tenant without triggering
// tenant creation or billing initialization. SERVICE_TOKEN auth only.
func (s *CommodoreServer) CreateUserInTenant(ctx context.Context, req *commodorepb.CreateUserInTenantRequest) (*commodorepb.CreateUserInTenantResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "CreateUserInTenant requires service token auth")
	}

	tenantID := req.GetTenantId()
	password := req.GetPassword()

	if tenantID == "" || strings.TrimSpace(req.GetEmail()) == "" || password == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id, email, and password are required")
	}
	email, err := normalizeEmail(req.GetEmail())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "email is not a valid address")
	}

	role := req.GetRole()
	if role == "" {
		role = "owner"
	}
	allowedRoles := map[string]bool{"owner": true, "member": true}
	if !allowedRoles[role] {
		return nil, status.Errorf(codes.InvalidArgument, "role must be 'owner' or 'member', got %q", role)
	}

	// Verify tenant exists via Quartermaster
	if s.quartermasterClient == nil {
		return nil, status.Error(codes.FailedPrecondition, "Quartermaster client not available, cannot verify tenant exists")
	}
	if _, tenantErr := s.quartermasterClient.GetTenant(ctx, tenantID); tenantErr != nil {
		return nil, status.Errorf(codes.NotFound, "tenant %s not found in Quartermaster: %v", tenantID, tenantErr)
	}

	queries := commodoredb.New(s.db)
	_, err = findByStoredEmail(req.GetEmail(), func(stored sql.NullString) (string, error) {
		return queries.FindUserIDByEmail(ctx, stored)
	})
	if err == nil {
		return nil, status.Error(codes.AlreadyExists, "user with this email already exists")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	hashedPassword, err := auth.HashPassword(password)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to hash password: %v", err)
	}

	userID := uuid.New().String()
	now := time.Now()
	permissions := getDefaultPermissions(role)

	err = queries.InsertVerifiedTenantUser(ctx, commodoredb.InsertVerifiedTenantUserParams{
		ID: userID, TenantID: tenantID,
		Email:        sql.NullString{String: email, Valid: true},
		PasswordHash: sql.NullString{String: hashedPassword, Valid: true},
		FirstName:    sql.NullString{String: req.GetFirstName(), Valid: true},
		LastName:     sql.NullString{String: req.GetLastName(), Valid: true},
		Role:         role, Permissions: permissions, CreatedAt: sql.NullTime{Time: now, Valid: true},
	})
	if err != nil {
		if state := fwdb.SQLState(err); state == "23514" {
			closed, closureErr := queries.IsTenantAccountClosed(ctx, tenantID)
			if closureErr == nil && closed {
				return nil, status.Error(codes.FailedPrecondition, "tenant account is permanently closed")
			}
		}
		return nil, status.Errorf(codes.Internal, "failed to create user: %v", err)
	}

	s.logger.WithFields(logging.Fields{
		"user_id":   userID,
		"tenant_id": tenantID,
		"email":     emailpkg.RedactAddress(email),
		"role":      role,
	}).Info("User created in existing tenant via CreateUserInTenant")

	return &commodorepb.CreateUserInTenantResponse{
		User: &commodorepb.User{
			Id:          userID,
			TenantId:    tenantID,
			Email:       &email,
			FirstName:   req.GetFirstName(),
			LastName:    req.GetLastName(),
			Role:        role,
			Permissions: permissions,
			IsActive:    true,
			IsVerified:  true,
			CreatedAt:   timestamppb.New(now),
			UpdatedAt:   timestamppb.New(now),
		},
	}, nil
}

func (s *CommodoreServer) storageArtifactFromCatalogRow(row commodoredb.StorageArtifactRow) (*commodorepb.StorageArtifactInfo, error) {
	artifact := &commodorepb.StorageArtifactInfo{
		Kind:             row.Kind,
		Id:               row.ID,
		ArtifactHash:     row.ArtifactHash,
		StreamTitle:      row.StreamTitle,
		Title:            row.Title,
		SecondaryLabel:   row.SecondaryLabel,
		Status:           row.Status.String,
		CreatedAt:        timestamppb.New(row.CreatedAt),
		UpdatedAt:        timestamppb.New(row.UpdatedAt),
		StorageClusterId: row.StorageClusterID,
		HasThumbnails:    row.HasThumbnails,
	}
	if row.PlaybackID != "" {
		artifact.PlaybackId = &row.PlaybackID
	}
	if row.StreamID != "" {
		artifact.StreamId = &row.StreamID
	}
	if row.OriginalSizeBytes.Valid {
		value := row.OriginalSizeBytes.Int64
		artifact.OriginalSizeBytes = &value
	}
	if row.SizeBytes.Valid {
		value := row.SizeBytes.Int64
		artifact.SizeBytes = &value
	}
	if row.StorageLocation.Valid && row.StorageLocation.String != "" {
		value := row.StorageLocation.String
		artifact.StorageLocation = &value
	}
	if row.ExpiresAt.Valid {
		artifact.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
	}
	if row.RetentionSource != "" {
		artifact.RetentionSource = &row.RetentionSource
	}
	if row.OriginType != "" {
		artifact.OriginType = &row.OriginType
	}
	if row.OriginID != "" {
		artifact.OriginId = &row.OriginID
	}
	if row.Description != "" {
		artifact.Description = &row.Description
	}
	if row.ProcessingWaitReason != "" {
		artifact.ProcessingWaitReason = &row.ProcessingWaitReason
	}
	if row.ErrorMessage != "" {
		artifact.ErrorMessage = &row.ErrorMessage
	}
	if row.DurationMs.Valid {
		value := row.DurationMs.Int64
		artifact.DurationMs = &value
	}
	if row.Tracks.Valid && row.Tracks.String != "" {
		parsed, trackErr := commodoreclient.UnmarshalMediaTracks([]byte(row.Tracks.String))
		if trackErr != nil {
			return nil, status.Errorf(codes.Internal, "decode tracks for %s: %v", row.ArtifactHash, trackErr)
		}
		artifact.Tracks = parsed
	}
	if row.SyncStatus.Valid && row.SyncStatus.String != "" {
		value := row.SyncStatus.String
		artifact.SyncStatus = &value
	}
	if row.IsSynced.Valid {
		value := row.IsSynced.Bool
		artifact.IsSynced = &value
	}
	if row.IsFinalized.Valid {
		value := row.IsFinalized.Bool
		artifact.IsFinalized = &value
	}
	artifact.ThumbnailAssets = s.buildArtifactThumbnailAssets(
		row.HasThumbnails,
		sql.NullString{String: row.ThumbnailServingCluster, Valid: row.ThumbnailServingCluster != ""},
		row.ArtifactHash,
	)
	return artifact, nil
}
