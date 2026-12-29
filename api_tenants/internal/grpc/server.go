package grpc

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	quartermasterdb "frameworks/api_tenants/internal/database/quartermasterdb"
	geobucket "frameworks/api_tenants/internal/geo"
	"frameworks/api_tenants/internal/serviceeventoutbox"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/billingentitlements"
	commodoreclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	purserclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	pkgmesh "github.com/Livepeer-FrameWorks/monorepo/pkg/mesh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pullsource"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"

	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// QuartermasterServer implements the Quartermaster gRPC services
type QuartermasterServer struct {
	quartermasterpb.UnimplementedTenantServiceServer
	quartermasterpb.UnimplementedBootstrapServiceServer
	quartermasterpb.UnimplementedNodeServiceServer
	quartermasterpb.UnimplementedClusterServiceServer
	quartermasterpb.UnimplementedMeshServiceServer
	quartermasterpb.UnimplementedServiceRegistryServiceServer
	quartermasterpb.UnimplementedIngressServiceServer
	db *sql.DB
	// backgroundDB serves the workers' queries, so work that holds every one of
	// its connections cannot make a request wait. Nil uses db for both.
	backgroundDB *sql.DB
	logger       logging.Logger
	// lookupHost resolves a service's advertised hostname to associate it with a node; nil uses the system resolver.
	lookupHost                  func(ctx context.Context, host string) ([]string, error)
	peerWatch                   *peerWatchHub
	membershipWatch             *peerWatchHub
	navigatorClient             *navigator.Client
	decklogClient               *decklogclient.BatchedClient
	purserClient                *purserclient.GRPCClient // For billing status lookups (cross-service via gRPC, not DB)
	mediaAuthorityRefreshClient mediaAuthorityRefreshClient
	confirmErasure              erasureserver.Confirm
	tenantMailbox               tenantMailboxClient
	consentReviewKeyID          string
	consentReviewPrivateKey     ed25519.PrivateKey
	geoipReader                 *geoip.Reader
	metrics                     *ServerMetrics
	// serviceTokens recognise a service on the enrollment methods, which the auth interceptor lets anyone call.
	serviceTokens auth.ServiceTokens

	// tenantAdmission answers ValidateTenant's billing lookups from Purser;
	// nil when no Purser client is configured.
	tenantAdmission *tenantAdmissionCache

	// quartermasterGRPCAddr is the address enrolling nodes should use to
	// reach this Quartermaster once they have mesh connectivity. Returned in
	// BootstrapInfrastructureNodeResponse so enrolling nodes can persist it
	// alongside their private key.
	quartermasterGRPCAddr string

	// platformRootDomain is the physical/platform DNS root (BRAND_DOMAIN),
	// used to synthesize per-instance physical endpoints
	// (<service>.<node>.infra.<root>). It is independent of any media-cluster
	// base_url so physical identity does not vary per logical assignment.
	platformRootDomain string

	// physicalEndpointStaleSeconds is the health-freshness window DiscoverServices
	// uses to gate public_instance_host, sourced from the SAME config Navigator uses
	// for physical DNS publication (NAVIGATOR_DNS_HEALTH_STALE_SECONDS) so the two
	// can't drift and hand Foghorn a hostname Navigator has already pruned.
	physicalEndpointStaleSeconds       int
	clusterAccessMaterializationSecret string

	// ensuredEdgeServices holds the edge service types ReportAliveNodes has
	// already ensured in the service catalog during this process.
	ensuredEdgeServices sync.Map

	// eventTokenHasher hashes the calling API token for domain event actor
	// attribution with Bridge's usage hash secret. Emitting a domain event
	// without it fails the mutation's transaction.
	eventTokenHasher *events.TokenHasher

	// instanceHealthProber checks discovered instances now and persists the
	// result, returning the new status per instance ID. Nil disables
	// on-discovery probing.
	instanceHealthProber InstanceHealthProber
}

// InstanceHealthProber checks service instances now and persists each result,
// returning the new health status per instance ID.
type InstanceHealthProber func(ctx context.Context, rows []quartermasterdb.ServiceDiscoveryRow) map[string]string

const (
	livepeerGatewayServiceType     = "livepeer-gateway"
	foghornListenerInternalControl = "internal_control"
	navigatorDNSSyncTimeout        = 30 * time.Second
	tenantDNSEntitlementHandoffKey = billingentitlements.TenantDNSHandoffKey
	navigatorDNSSyncConcurrency    = 4
	syncMeshSlowLogThreshold       = time.Second
	meshTopologyWarmInterval       = 15 * time.Second
	meshTopologyPlannerVersion     = "mesh-v1"
	// defaultPhysicalEndpointStaleSeconds matches Navigator's code default for
	// NAVIGATOR_DNS_HEALTH_STALE_SECONDS; the configured value (e.g. base.env's 90)
	// overrides it via SetPhysicalEndpointStaleSeconds.
	defaultPhysicalEndpointStaleSeconds = 300
	// foghornEdgeSnapshotInterval is how often Foghorn re-reports every known
	// edge through ReportAliveNodes (runEdgeQuartermasterPublisher in
	// api_balancing/cmd/foghorn), the longest gap between reports of an
	// unchanged edge.
	foghornEdgeSnapshotInterval = 60 * time.Second
	// foghornEdgeReportGap is the longest time between two stored reports of
	// an unchanged edge when none is lost: the interval plus the time Foghorn
	// lets one report run. Reports land around the exact interval, so a
	// refresh bound built from the interval alone lets one lost report reach
	// the stale bound.
	foghornEdgeReportGap = foghornEdgeSnapshotInterval + 10*time.Second
	// edgeHeartbeatReaderWindow is the shortest last_heartbeat freshness
	// window applied to a node only Foghorn reports: the web console counts a
	// heartbeat as recent for 5 minutes. The 90 s windows of the GraphQL
	// resource-snapshot fallback and `mesh wg audit` judge only nodes running
	// Privateer, whose SyncMesh refreshes the heartbeat itself.
	edgeHeartbeatReaderWindow = 5 * time.Minute
	// meshHeartbeatReaderWindow is the last_heartbeat and snapshot_at
	// freshness window of the GraphQL resource-snapshot fallback
	// (liveNodeFreshnessWindow) and of `mesh wg audit`.
	meshHeartbeatReaderWindow = 90 * time.Second
	// privateerSyncInterval is Privateer's default SyncMesh interval, the
	// longest gap between syncs of a running agent.
	privateerSyncInterval = 30 * time.Second
)

// Node liveness rows are rewritten only when a reported value changes or when
// the stored stamp is old enough that, after one lost or late report, a reader
// could otherwise see it go stale.
var (
	edgeHeartbeatRefreshAfterSeconds          = quartermasterdb.HealthRefreshAfterSeconds(int(edgeHeartbeatReaderWindow/time.Second), foghornEdgeReportGap)
	controlCellObservationRefreshAfterSeconds = quartermasterdb.HealthRefreshAfterSeconds(int(controlCellObservationWindow/time.Second), foghornEdgeReportGap)
	meshHeartbeatRefreshAfterSeconds          = quartermasterdb.HealthRefreshAfterSeconds(int(meshHeartbeatReaderWindow/time.Second), privateerSyncInterval)
)

// SetQuartermasterGRPCAddr configures the gRPC address this Quartermaster
// advertises to freshly-enrolled nodes via BootstrapInfrastructureNodeResponse.
// Called during startup once the listener address is known.
func (s *QuartermasterServer) SetQuartermasterGRPCAddr(addr string) {
	s.quartermasterGRPCAddr = addr
}

// SetPlatformRootDomain configures the physical/platform DNS root used to
// synthesize per-instance physical endpoints. The value is normalized to a bare
// hostname (scheme/path stripped).
func (s *QuartermasterServer) SetPlatformRootDomain(rootDomain string) {
	s.platformRootDomain = dns.NormalizeDomainScope(rootDomain)
}

// SetPhysicalEndpointStaleSeconds configures the health-freshness window used to
// gate public_instance_host, sourced from Navigator's NAVIGATOR_DNS_HEALTH_STALE_SECONDS
// so the two stay in lockstep. Non-positive values keep the default.
func (s *QuartermasterServer) SetPhysicalEndpointStaleSeconds(seconds int) {
	if seconds > 0 {
		s.physicalEndpointStaleSeconds = seconds
	}
}

// SetInstanceHealthProber configures the on-discovery health check for
// Livepeer gateways (see DiscoverServices).
func (s *QuartermasterServer) SetInstanceHealthProber(prober InstanceHealthProber) {
	s.instanceHealthProber = prober
}

// SetClusterAccessMaterializationSecret configures the key shared with Purser
// that authenticates cluster-access materialization and revocation proofs. An
// empty secret rejects every proof.
func (s *QuartermasterServer) SetClusterAccessMaterializationSecret(secret string) {
	s.clusterAccessMaterializationSecret = strings.TrimSpace(secret)
}

// SetEventTokenHasher configures the hasher for domain event actor
// attribution.
func (s *QuartermasterServer) SetEventTokenHasher(hasher *events.TokenHasher) {
	s.eventTokenHasher = hasher
}

// NewQuartermasterServer creates a new Quartermaster gRPC server
func NewQuartermasterServer(db *sql.DB, logger logging.Logger, navigatorClient *navigator.Client, decklogClient *decklogclient.BatchedClient, purserClient *purserclient.GRPCClient, geoipReader *geoip.Reader, metrics *ServerMetrics) *QuartermasterServer {
	server := &QuartermasterServer{
		db:                           db,
		logger:                       logger,
		peerWatch:                    newPeerWatchHub(),
		membershipWatch:              newPeerWatchHub(),
		navigatorClient:              navigatorClient,
		decklogClient:                decklogClient,
		purserClient:                 purserClient,
		geoipReader:                  geoipReader,
		metrics:                      metrics,
		physicalEndpointStaleSeconds: defaultPhysicalEndpointStaleSeconds,
	}
	if purserClient != nil {
		server.tenantAdmission = newTenantAdmissionCache(purserClient.GetTenantAdmissionStatus, tenantAdmissionFreshFor, tenantAdmissionLastGoodFor)
	}
	return server
}

// mapToStruct converts a map[string]any to a protobuf Struct
func mapToStruct(m map[string]any) *structpb.Struct {
	if m == nil {
		return nil
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil
	}
	return s
}

func marshalStringMapJSON(m map[string]string) (*string, error) {
	if len(m) == 0 {
		return nil, nil
	}

	encoded, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}

	value := string(encoded)
	return &value, nil
}

func marshalStringSliceJSON(values []string) (*string, error) {
	if len(values) == 0 {
		return nil, nil
	}

	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}

	value := string(encoded)
	return &value, nil
}

func validString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: true}
}

func optionalString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return validString(*value)
}

func validBool(value bool) sql.NullBool {
	return sql.NullBool{Bool: value, Valid: true}
}

func validInt32(value int32) sql.NullInt32 {
	return sql.NullInt32{Int32: value, Valid: true}
}

func unmarshalStringMapJSON(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}

	var metadata map[string]string
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

func unmarshalStringSliceJSON(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}

	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	return values
}

// decodeIngressDomainsStrict unmarshals a JSONB domains column, failing closed on
// a malformed value. A literal JSON `null` unmarshals into a nil slice with no
// error, so it would read as "no domains" and silently suppress a physical
// endpoint's public_instance_host synthesis or mislead Navigator's prune — the
// same fail-open an object-shaped value already avoids (it errors). A
// desired-state ingress row must carry a domains array; absent/empty (SQL NULL or
// `[]`) is legitimately no domains, but a non-array value is rejected.
func decodeIngressDomainsStrict(raw []byte) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	if trimmed == "null" {
		return nil, fmt.Errorf("domains is JSON null, expected an array")
	}
	var domains []string
	if err := json.Unmarshal([]byte(trimmed), &domains); err != nil {
		return nil, err
	}
	return domains, nil
}

func normalizeStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	normalized := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		normalized = append(normalized, trimmed)
	}
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

func buildAdvertiseAddr(host sql.NullString, port sql.NullInt32) (string, bool) {
	if !host.Valid || !port.Valid {
		return "", false
	}

	cleanHost := strings.TrimSpace(host.String)
	if cleanHost == "" {
		return "", false
	}
	if strings.HasPrefix(cleanHost, "[") && strings.HasSuffix(cleanHost, "]") {
		cleanHost = strings.TrimPrefix(strings.TrimSuffix(cleanHost, "]"), "[")
	}
	if port.Int32 <= 0 || port.Int32 > 65535 {
		return "", false
	}

	return net.JoinHostPort(cleanHost, fmt.Sprintf("%d", port.Int32)), true
}

func isLoopbackAddress(host string) bool {
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}

// ValidateTenant validates a tenant and returns its features/limits
// Billing info is fetched via Purser gRPC (no cross-service DB access)
func (s *QuartermasterServer) ValidateTenant(ctx context.Context, req *quartermasterpb.ValidateTenantRequest) (*quartermasterpb.ValidateTenantResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return &quartermasterpb.ValidateTenantResponse{
			Valid: false,
			Error: "tenant_id required",
		}, nil
	}
	if _, err := authorizeTenantReadActor(ctx, tenantID); err != nil {
		return nil, err
	}

	// Query ONLY quartermaster.tenants (no cross-service DB access)
	queries := quartermasterdb.New(s.db)
	var tenant quartermasterdb.ValidateTenantRecordRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		tenant, queryErr = queries.ValidateTenantRecord(ctx, tenantID)
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return &quartermasterpb.ValidateTenantResponse{
			Valid: false,
			Error: "Tenant not found",
		}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Database error validating tenant")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !tenant.IsActive.Valid {
		return nil, status.Error(codes.Internal, "database error: tenant is_active is NULL")
	}

	// Get billing info via Purser gRPC (cross-service API call, not DB join)
	var billingModel, collectionProvider, tierName string
	var isSuspended, grantExpired, isBalanceNegative, billingStatusUnavailable bool
	var collectionReady, accountUnverified bool
	var billingReadAt *timestamppb.Timestamp

	if s.tenantAdmission != nil {
		billingStatus, err := s.tenantAdmission.status(ctx, tenantID)
		if err != nil {
			s.logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"error":     err,
			}).Warn("Failed to get billing status from Purser")
			billingStatusUnavailable = true
		} else {
			billingModel = billingStatus.BillingModel
			isSuspended = billingStatus.IsSuspended
			grantExpired = billingStatus.GetGrantExpired()
			isBalanceNegative = billingStatus.IsBalanceNegative
			collectionReady = billingStatus.CollectionReady
			collectionProvider = billingStatus.CollectionProvider
			tierName = billingStatus.TierName
			billingReadAt = billingStatus.GetReadAt()
			accountUnverified = billingStatus.GetAccountUnverified()
		}
	} else {
		billingStatusUnavailable = true
	}

	active := tenant.IsActive.Bool && !tenant.OperatorSuspended
	return &quartermasterpb.ValidateTenantResponse{
		Valid:                    active,
		TenantId:                 tenantID,
		TenantName:               tenant.Name,
		IsActive:                 active,
		OperatorSuspended:        tenant.OperatorSuspended,
		RateLimitPerMinute:       tenant.RateLimitPerMinute,
		RateLimitBurst:           tenant.RateLimitBurst,
		BillingModel:             billingModel,
		IsSuspended:              isSuspended,
		GrantExpired:             grantExpired,
		IsBalanceNegative:        isBalanceNegative,
		BillingStatusUnavailable: billingStatusUnavailable,
		CollectionReady:          collectionReady,
		CollectionProvider:       collectionProvider,
		TierName:                 tierName,
		BillingReadAt:            billingReadAt,
		AccountUnverified:        accountUnverified,
	}, nil
}

// GetTenant retrieves tenant details by ID
func (s *QuartermasterServer) GetTenant(ctx context.Context, req *quartermasterpb.GetTenantRequest) (*quartermasterpb.GetTenantResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	privateInfrastructure, err := authorizeTenantReadActor(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	row, err := quartermasterdb.New(s.db).GetTenantRecord(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		return &quartermasterpb.GetTenantResponse{Error: "Tenant not found"}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Database error getting tenant")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !row.PrimaryColor.Valid || !row.SecondaryColor.Valid || !row.DeploymentTier.Valid ||
		!row.DeploymentModel.Valid || !row.IsActive.Valid || !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return nil, status.Error(codes.Internal, "database error: tenant has NULL required fields")
	}

	tenant := quartermasterpb.Tenant{
		Id:                          row.ID,
		Name:                        row.Name,
		PrimaryColor:                row.PrimaryColor.String,
		SecondaryColor:              row.SecondaryColor.String,
		DeploymentTier:              row.DeploymentTier.String,
		CustomSubdomainEnabled:      row.CustomSubdomainEnabled,
		CustomDomainEnabled:         row.CustomDomainEnabled,
		BillingEntitlementsObserved: row.BillingEntitlementsObserved,
		DeploymentModel:             row.DeploymentModel.String,
		KafkaBrokers:                row.KafkaBrokers,
		IsActive:                    row.IsActive.Bool,
		MonitoringEnabled:           row.MonitoringEnabled,
		CreatedAt:                   timestamppb.New(row.CreatedAt.Time),
		UpdatedAt:                   timestamppb.New(row.UpdatedAt.Time),
		RateLimitPerMinute:          row.RateLimitPerMinute,
		RateLimitBurst:              row.RateLimitBurst,
	}

	// Set optional fields
	if row.Subdomain.Valid {
		tenant.Subdomain = &row.Subdomain.String
	}
	if row.CustomDomain.Valid {
		tenant.CustomDomain = &row.CustomDomain.String
	}
	if row.LogoUrl.Valid {
		tenant.LogoUrl = &row.LogoUrl.String
	}
	if row.PrimaryClusterID.Valid {
		tenant.PrimaryClusterId = &row.PrimaryClusterID.String
	}
	if row.OfficialClusterID.Valid {
		tenant.OfficialClusterId = &row.OfficialClusterID.String
	}
	if row.KafkaTopicPrefix.Valid {
		tenant.KafkaTopicPrefix = &row.KafkaTopicPrefix.String
	}
	if row.DatabaseUrl.Valid {
		tenant.DatabaseUrl = &row.DatabaseUrl.String
	}
	if !privateInfrastructure {
		tenant.PrimaryClusterId = nil
		tenant.OfficialClusterId = nil
		tenant.KafkaBrokers = nil
		tenant.KafkaTopicPrefix = nil
		tenant.DatabaseUrl = nil
	}

	return &quartermasterpb.GetTenantResponse{Tenant: &tenant}, nil
}

// GetClusterRouting returns the best cluster for a tenant's stream.
// Returns routing and entitlement limits; Foghorn enforces admission capacity.
func (s *QuartermasterServer) GetClusterRouting(ctx context.Context, req *quartermasterpb.GetClusterRoutingRequest) (*quartermasterpb.ClusterRoutingResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	privateInfrastructure, err := authorizeTenantReadActor(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	// Get tenant's primary (preferred) cluster, official cluster, and deployment tier
	queries := quartermasterdb.New(s.db)
	var routingSelection quartermasterdb.GetTenantRoutingSelectionRow
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		routingSelection, queryErr = queries.GetTenantRoutingSelection(ctx, tenantID)
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "Tenant not found")
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Database error getting tenant cluster info")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !routingSelection.PrimaryClusterID.Valid || !routingSelection.DeploymentTier.Valid {
		return nil, status.Error(codes.Internal, "database error: tenant routing fields are NULL")
	}
	primaryClusterID := routingSelection.PrimaryClusterID.String
	officialClusterID := routingSelection.OfficialClusterID

	// Get the selected active cluster. If a tenant's preferred grant
	// expired or was revoked between reconciliation passes, route new work to
	// the still-entitled platform-official cluster instead of turning a stale
	// preference into a tenant-wide outage.
	var cluster quartermasterdb.GetTenantPrimaryClusterRoutingRow
	loadRoutingCluster := func(clusterID string) error {
		return database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var queryErr error
			cluster, queryErr = queries.GetTenantPrimaryClusterRouting(ctx, quartermasterdb.GetTenantPrimaryClusterRoutingParams{
				TenantID: tenantID, ClusterID: clusterID,
			})
			return queryErr
		})
	}
	err = loadRoutingCluster(primaryClusterID)
	if errors.Is(err, sql.ErrNoRows) && officialClusterID != "" && officialClusterID != primaryClusterID {
		s.logger.WithFields(logging.Fields{
			"tenant_id":            tenantID,
			"preferred_cluster_id": primaryClusterID,
			"official_cluster_id":  officialClusterID,
		}).Warn("Preferred cluster is no longer routable; falling back to the platform-official cluster")
		if officialErr := loadRoutingCluster(officialClusterID); officialErr == nil {
			primaryClusterID = officialClusterID
			err = nil
		} else {
			err = officialErr
		}
	}

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no active entitled cluster is available for this tenant")
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"cluster_id": primaryClusterID,
			"error":      err,
		}).Error("Database error getting cluster routing")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !cluster.MaxConcurrentStreams.Valid || !cluster.HealthStatus.Valid {
		return nil, status.Error(codes.Internal, "database error: cluster routing fields are NULL")
	}

	resp := quartermasterpb.ClusterRoutingResponse{
		ClusterId:    cluster.ClusterID,
		ClusterName:  cluster.ClusterName,
		ClusterType:  cluster.ClusterType,
		BaseUrl:      cluster.BaseUrl,
		KafkaBrokers: cluster.KafkaBrokers,
		TopicPrefix:  cluster.TopicPrefix,
		MaxStreams:   cluster.MaxConcurrentStreams.Int32,
		HealthStatus: cluster.HealthStatus.String,
	}
	if cluster.DatabaseUrl.Valid {
		resp.DatabaseUrl = &cluster.DatabaseUrl.String
	}
	if cluster.PeriscopeUrl.Valid {
		resp.PeriscopeUrl = &cluster.PeriscopeUrl.String
	}

	if privateInfrastructure {
		// Surface access-specific runtime cap overrides so Foghorn can enforce
		// them at trigger time. Plan-level Free caps come from Purser tier
		// entitlements; an empty tenant_cluster_access.resource_limits column
		// means "no cluster override". Stored bandwidth caps are not enforced
		// or surfaced on the typed response.
		tenantResourceLimits, limitsErr := queries.GetTenantClusterResourceLimits(ctx, quartermasterdb.GetTenantClusterResourceLimitsParams{
			TenantID: tenantID, ClusterID: primaryClusterID,
		})
		if limitsErr == nil && len(tenantResourceLimits) > 0 {
			var limits map[string]any
			if json.Unmarshal(tenantResourceLimits, &limits) == nil {
				caps := &tenantlimitspb.TenantResourceLimits{}
				if v, ok := limits["max_streams"].(float64); ok && v > 0 {
					caps.MaxStreams = int32(v)
				}
				if v, ok := limits["max_viewers"].(float64); ok && v > 0 {
					caps.MaxViewers = int32(v)
				}
				if caps.MaxStreams > 0 || caps.MaxViewers > 0 {
					resp.TenantResourceLimits = caps
				}
			}
		}

		// Resolve Foghorn gRPC address via service_cluster_assignments (best-effort)
		foghorn, foghornErr := queries.GetHealthyFoghornAddressForCluster(ctx, primaryClusterID)
		if foghornErr == nil {
			if addr, ok := buildAdvertiseAddr(foghorn.AdvertiseHost, foghorn.Port); ok {
				resp.FoghornGrpcAddr = &addr
			}
		} else if !errors.Is(foghornErr, sql.ErrNoRows) {
			s.logger.WithError(foghornErr).WithField("cluster_id", primaryClusterID).Warn("Failed to resolve primary Foghorn address")
		}
	}

	slug := dns.SanitizeLabel(resp.ClusterId)
	resp.ClusterSlug = &slug

	// Official identity is explicit even when the official and preferred
	// clusters are the same. Consumers compare this authority independently
	// from the selected route; omitting it turns equality into "unknown".
	if officialClusterID != "" {
		if officialClusterID == primaryClusterID {
			resp.OfficialClusterId = &officialClusterID
			offSlug := dns.SanitizeLabel(officialClusterID)
			resp.OfficialClusterSlug = &offSlug
			resp.OfficialBaseUrl = &resp.BaseUrl
			resp.OfficialClusterName = &resp.ClusterName
			if resp.FoghornGrpcAddr != nil {
				officialFoghornAddr := resp.GetFoghornGrpcAddr()
				resp.OfficialFoghornGrpcAddr = &officialFoghornAddr
			}
		} else {
			var officialCluster quartermasterdb.GetTenantPrimaryClusterRoutingRow
			officialErr := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
				var queryErr error
				officialCluster, queryErr = queries.GetTenantPrimaryClusterRouting(ctx, quartermasterdb.GetTenantPrimaryClusterRoutingParams{
					TenantID: tenantID, ClusterID: officialClusterID,
				})
				return queryErr
			})
			if officialErr != nil {
				if errors.Is(officialErr, sql.ErrNoRows) {
					s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "cluster_id": officialClusterID}).Warn("Official cluster is not currently entitled and routable")
				} else {
					s.logger.WithError(officialErr).WithFields(logging.Fields{"tenant_id": tenantID, "cluster_id": officialClusterID}).Warn("Failed to resolve entitled official cluster")
				}
			} else {
				resp.OfficialClusterId = &officialClusterID
				offSlug := dns.SanitizeLabel(officialClusterID)
				resp.OfficialClusterSlug = &offSlug
				resp.OfficialBaseUrl = &officialCluster.BaseUrl
				resp.OfficialClusterName = &officialCluster.ClusterName

				if privateInfrastructure {
					// Resolve official cluster's Foghorn address via assignments
					offFoghorn, offFoghornErr := queries.GetHealthyFoghornAddressForCluster(ctx, officialClusterID)
					if offFoghornErr == nil {
						if addr, ok := buildAdvertiseAddr(offFoghorn.AdvertiseHost, offFoghorn.Port); ok {
							resp.OfficialFoghornGrpcAddr = &addr
						}
					} else if !errors.Is(offFoghornErr, sql.ErrNoRows) {
						s.logger.WithError(offFoghornErr).WithField("cluster_id", officialClusterID).Warn("Failed to resolve official Foghorn address")
					}
				}
			}
		}
	}

	// Member-facing callers need only public DNS routing facts. Returning before
	// the peer query both redacts control-plane topology and prevents a transient
	// private-inventory failure from breaking the dashboard's streaming config.
	if !privateInfrastructure {
		resp.ClusterId = ""
		resp.OfficialClusterId = nil
		resp.PeriscopeUrl = nil
		resp.DatabaseUrl = nil
		resp.KafkaBrokers = nil
		resp.TopicPrefix = ""
		resp.MaxStreams = 0
		resp.CurrentStreams = 0
		resp.HealthStatus = ""
		resp.FoghornGrpcAddr = nil
		resp.OfficialFoghornGrpcAddr = nil
		resp.TenantResourceLimits = nil
		return &resp, nil
	}

	// Build cluster_peers: all clusters this tenant has access to. This list is
	// admission input, not optional decoration: returning a confident empty list
	// on a database failure would make Commodore erase a previously valid
	// official-cluster identity during refresh.
	// Resolves Foghorn gRPC address per peer so Commodore can route commands to
	// any cluster. region_id / cell_id / cluster_class / health_status ride
	// along so Commodore's plan-aware route filter can reject ineligible peers
	// without a second round-trip.
	peerRows, peerErr := loadTenantRoutingPeers(ctx, queries, tenantID)
	if peerErr != nil {
		s.logger.WithError(peerErr).WithField("tenant_id", tenantID).Error("Failed to resolve tenant routing peers")
		return nil, status.Errorf(codes.Internal, "database error resolving tenant routing peers: %v", peerErr)
	}
	for _, peerRow := range peerRows {
		foghornGrpcAddr, _ := buildAdvertiseAddr(peerRow.FoghornAdvertiseHost, peerRow.FoghornPort)
		role := routingPeerRole(peerRow.ClusterID, primaryClusterID, officialClusterID)
		resp.ClusterPeers = append(resp.ClusterPeers, &clusterpeerpb.TenantClusterPeer{
			ClusterId:               peerRow.ClusterID,
			ClusterSlug:             dns.SanitizeLabel(peerRow.ClusterID),
			BaseUrl:                 peerRow.BaseUrl,
			ClusterName:             peerRow.ClusterName,
			Role:                    role,
			ClusterType:             peerRow.ClusterType,
			FoghornGrpcAddr:         foghornGrpcAddr,
			S3Bucket:                peerRow.S3Bucket,
			S3Endpoint:              peerRow.S3Endpoint,
			S3Region:                peerRow.S3Region,
			S3Prefix:                peerRow.S3Prefix,
			S3PrefixPresent:         peerRow.S3PrefixPresent,
			RegionId:                peerRow.RegionID,
			CellId:                  peerRow.CellID,
			ClusterClass:            peerRow.ClusterClass,
			ControlCellId:           peerRow.ControlCellID,
			EligibleServingCellIds:  append([]string(nil), peerRow.EligibleServingCellIds...),
			HealthStatus:            peerRow.HealthStatus,
			DeploymentModel:         peerRow.DeploymentModel,
			OwnerTenantId:           peerRow.OwnerTenantID,
			AccessLevel:             peerRow.AccessLevel,
			AccessActive:            true,
			SubscriptionStatus:      "active",
			AccessSource:            clusterAccessSourceProto(peerRow.AccessSource),
			AllowPrivatePullSources: peerRow.AllowPrivatePullSources,
		})
		if strings.TrimSpace(peerRow.ResourceLimits) != "" && strings.TrimSpace(peerRow.ResourceLimits) != "{}" {
			var values map[string]int32
			if decodeErr := json.Unmarshal([]byte(peerRow.ResourceLimits), &values); decodeErr != nil {
				s.logger.WithError(decodeErr).WithField("cluster_id", peerRow.ClusterID).Warn("Failed to decode routing-peer resource limits")
			} else if values["max_streams"] > 0 || values["max_viewers"] > 0 {
				resp.ClusterPeers[len(resp.ClusterPeers)-1].ResourceLimits = &tenantlimitspb.TenantResourceLimits{
					MaxStreams: values["max_streams"], MaxViewers: values["max_viewers"],
				}
			}
		}
		if peerRow.AccessExpiresAt.Valid {
			resp.ClusterPeers[len(resp.ClusterPeers)-1].AccessExpiresAt = timestamppb.New(peerRow.AccessExpiresAt.Time)
		}
	}

	return &resp, nil
}

// ensureServiceExists atomically gets or creates a service catalog entry in its own retrying transaction.
func (s *QuartermasterServer) ensureServiceExists(ctx context.Context, serviceType, protocol string) (string, error) {
	var serviceID string
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		var err error
		serviceID, err = s.ensureServiceExistsTx(ctx, tx, serviceType, protocol)
		return err
	})
	if err != nil {
		return "", err
	}
	return serviceID, nil
}

// ensureServiceExistsTx gets or creates a service catalog entry inside the caller's transaction. A transaction-scoped
// advisory lock keyed on the service type serializes concurrent callers, so two of them cannot both see no row and
// both insert; the lock is held until the caller's transaction ends. The provisioning reconciler writes the same row
// without that lock, so the insert keeps a row it committed in between.
func (s *QuartermasterServer) ensureServiceExistsTx(ctx context.Context, tx *sql.Tx, serviceType, protocol string) (string, error) {
	queries := quartermasterdb.New(tx)
	if err := queries.LockServiceType(ctx, serviceType); err != nil {
		return "", txStatusErrorf(err, codes.Internal, "failed to acquire advisory lock: %v", err)
	}
	serviceID, err := queries.FindServiceID(ctx, serviceType)
	if errors.Is(err, sql.ErrNoRows) {
		serviceID = serviceType
		if err = queries.CreateServiceCatalogEntry(ctx, quartermasterdb.CreateServiceCatalogEntryParams{
			ServiceID: serviceID, Name: serviceType, ServiceType: serviceType, Protocol: protocol,
		}); err != nil {
			s.logger.WithError(err).WithField("service_type", serviceType).Error("Failed to create service")
			return "", txStatusErrorf(err, codes.Internal, "failed to create service: %v", err)
		}
		return serviceID, nil
	}
	if err != nil {
		return "", txStatusErrorf(err, codes.Internal, "database error: %v", err)
	}
	return serviceID, nil
}

// errServiceOnTerminalNode refuses a registration whose node is evicted or
// retired. A replacement server is registered as its own node first.
var errServiceOnTerminalNode = status.Error(codes.FailedPrecondition, "the node of this service is evicted or retired")

// BootstrapService handles service registration with idempotent instance management
func (s *QuartermasterServer) BootstrapService(ctx context.Context, req *quartermasterpb.BootstrapServiceRequest) (*quartermasterpb.BootstrapServiceResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "BootstrapService"); err != nil {
		return nil, err
	}
	serviceType := req.GetType()
	if serviceType == "" {
		return nil, status.Error(codes.InvalidArgument, "type required")
	}

	token := req.GetToken()

	var (
		clusterID                string
		registrationClusterID    string
		proto                    string
		advHost                  string
		serviceID                string
		instanceID               string
		port                     int32
		isFoghornControlListener bool
		resolvedNodeID           *string
		ownerTenantID            sql.NullString
	)
	// register runs against the token transaction when a token is present
	// (replayed as a whole on retryable errors) and against the pool otherwise,
	// where tx is nil. Every value used after it returns is reassigned on each run.
	register := func(queries *quartermasterdb.Queries, tx *sql.Tx) error {
		// 1. Resolve cluster from token, request, or fallback (single cluster only)
		var tokenBoundClusterID, tokenTenantID string

		if token != "" {
			tokenRow, err := queries.LockServiceBootstrapToken(ctx, hashBootstrapToken(token))
			if errors.Is(err, sql.ErrNoRows) || tokenRow.Kind != "service" || time.Now().After(tokenRow.ExpiresAt) {
				// A failed lookup leaves tokenRow zero-valued; keep its cause so a
				// retryable database error replays instead of reading as a bad token.
				return txStatusErrorf(err, codes.Unauthenticated, "invalid bootstrap token")
			}
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "database error: %v", err)
			}
			tokenBoundClusterID = tokenRow.ClusterID
			tokenTenantID = tokenRow.TenantID.String
		}

		// Priority: token-bound cluster > request cluster_id > single active cluster fallback
		requestClusterID := req.GetClusterId()

		if tokenBoundClusterID != "" {
			// Token is bound to a cluster - use it (and validate request match if provided)
			if requestClusterID != "" && requestClusterID != tokenBoundClusterID {
				return status.Errorf(codes.InvalidArgument, "request cluster_id '%s' does not match token-bound cluster '%s'", requestClusterID, tokenBoundClusterID)
			}
			clusterID = tokenBoundClusterID
		} else if requestClusterID != "" {
			// No token-bound cluster, but request provides cluster_id - validate it exists and is active
			isActive, err := queries.GetClusterActiveState(ctx, requestClusterID)
			if errors.Is(err, sql.ErrNoRows) {
				return status.Errorf(codes.NotFound, "cluster '%s' not found", requestClusterID)
			}
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "database error: %v", err)
			}
			if !isActive.Valid {
				return status.Errorf(codes.Internal, "database error: cluster '%s' is_active is NULL", requestClusterID)
			}
			if !isActive.Bool {
				return status.Errorf(codes.FailedPrecondition, "cluster '%s' is not active", requestClusterID)
			}
			clusterID = requestClusterID
		} else {
			// No token-bound cluster and no request cluster_id
			// Fallback: only allow if exactly 1 active platform cluster exists.
			// Customer clusters are never chosen and do not count.
			activeClusters, err := queries.ListActivePlatformClusterIDs(ctx)
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "database error: %v", err)
			}
			if len(activeClusters) == 0 {
				return status.Error(codes.Unavailable, "cluster_id required: no active platform cluster available")
			}
			if len(activeClusters) > 1 {
				return status.Errorf(codes.InvalidArgument, "cluster_id required: multiple active platform clusters exist (%d)", len(activeClusters))
			}
			clusterID = activeClusters[0]
			s.logger.WithField("cluster_id", clusterID).Debug("Auto-selected single active platform cluster for bootstrap")
		}

		// 2. Derive protocol and advertise host
		proto = strings.ToLower(strings.TrimSpace(req.GetProtocol()))
		if proto == "" {
			proto = "http"
		}

		var nodeIP string
		registrationClusterID = clusterID
		if req.NodeId == nil && dns.IsPoolAssignedServiceType(serviceType) {
			return status.Errorf(codes.InvalidArgument, "node_id required for pool-assigned service %q", serviceType)
		}
		if req.NodeId != nil {
			node, err := queries.GetNodeBootstrapLocation(ctx, *req.NodeId)
			if errors.Is(err, sql.ErrNoRows) {
				return status.Errorf(codes.NotFound, "node '%s' not found", *req.NodeId)
			}
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "database error: %v", err)
			}
			nodeClusterID := node.ClusterID
			nodeClusterActive, err := queries.GetClusterActiveState(ctx, nodeClusterID)
			if errors.Is(err, sql.ErrNoRows) || (nodeClusterActive.Valid && !nodeClusterActive.Bool) {
				return status.Errorf(codes.InvalidArgument, "node '%s' belongs to inactive or unknown cluster '%s'", *req.NodeId, nodeClusterID)
			}
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "database error: %v", err)
			}
			if !nodeClusterActive.Valid {
				return status.Errorf(codes.Internal, "database error: cluster '%s' is_active is NULL", nodeClusterID)
			}
			if !dns.IsPoolAssignedServiceType(serviceType) && nodeClusterID != clusterID {
				return status.Errorf(codes.InvalidArgument, "node '%s' belongs to cluster '%s', not '%s'", *req.NodeId, nodeClusterID, clusterID)
			}
			if nodeClusterID != "" {
				registrationClusterID = nodeClusterID
			}
			if node.NodeIP.Valid {
				nodeIP = strings.TrimSpace(node.NodeIP.String)
			}
		}

		if err := s.refuseSuspended(ctx, queries, codes.FailedPrecondition, []string{clusterID, registrationClusterID}, tokenTenantID); err != nil {
			return err
		}

		requestedAdvertiseHost := req.GetAdvertiseHost()
		if requestedAdvertiseHost == "" {
			requestedAdvertiseHost = req.GetHost()
		}

		// Loopback node addresses are namespace-local; prefer an explicit service
		// host so local Docker services remain reachable from Quartermaster.
		if req.NodeId != nil && nodeIP != "" && !isLoopbackAddress(nodeIP) {
			advHost = nodeIP
		} else {
			advHost = requestedAdvertiseHost
		}
		if advHost == "" {
			advHost = nodeIP
		}
		if advHost == "" {
			return status.Error(codes.InvalidArgument, "advertise_host or host required (or provide node_id with a registered node address)")
		}

		// 3. Get or create service record (serialized via advisory lock to prevent TOCTOU races)
		defaultProtocol := strings.ToLower(strings.TrimSpace(req.GetProtocol()))
		if defaultProtocol == "" {
			defaultProtocol = "http"
		}
		var err error
		if tx != nil {
			serviceID, err = s.ensureServiceExistsTx(ctx, tx, serviceType, defaultProtocol)
		} else {
			serviceID, err = s.ensureServiceExists(ctx, serviceType, defaultProtocol)
		}
		if err != nil {
			return err
		}

		// 4. Normalize service ID for instance naming
		sluggedID := strings.ToLower(strings.TrimSpace(serviceID))
		sluggedID = strings.ReplaceAll(sluggedID, " ", "-")
		sluggedID = strings.ReplaceAll(sluggedID, "_", "-")
		instanceID = fmt.Sprintf("inst-%s-%s", sluggedID, uuid.NewString()[:8])

		healthEndpoint := req.HealthEndpoint
		port = req.GetPort()
		metadataJSON, err := marshalStringMapJSON(req.GetMetadata())
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid metadata: %v", err)
		}
		if req.GetClearMetadata() {
			emptyMetadata := "{}"
			metadataJSON = &emptyMetadata
		}
		metadata := req.GetMetadata()
		isFoghornControlListener = serviceID == "foghorn" && proto == "grpc" && metadata["foghorn_listener"] == foghornListenerInternalControl
		requestedInstanceID := strings.TrimSpace(metadata["instance_id"])
		if isFoghornControlListener && requestedInstanceID != "" {
			instanceID = requestedInstanceID
		}

		// 5a. Auto-associate with node by IP when no explicit node_id provided.
		// If advHost is a hostname, resolve it to an IP first.
		resolvedNodeID = req.NodeId
		if resolvedNodeID == nil && advHost != "" {
			matchIP := advHost
			if net.ParseIP(matchIP) == nil {
				lookupHost := s.lookupHost
				if lookupHost == nil {
					lookupHost = net.DefaultResolver.LookupHost
				}
				if addrs, lookupErr := lookupHost(ctx, matchIP); lookupErr == nil && len(addrs) > 0 {
					matchIP = addrs[0]
				}
			}
			if net.ParseIP(matchIP) != nil {
				matchedNodeID, matchErr := queries.FindNodeByClusterIP(ctx, quartermasterdb.FindNodeByClusterIPParams{
					ClusterID: registrationClusterID, Ip: matchIP,
				})
				if matchErr != nil && !errors.Is(matchErr, sql.ErrNoRows) {
					return txStatusErrorf(matchErr, codes.Internal, "auto-associate service with node: %v", matchErr)
				}
				if matchedNodeID != "" {
					resolvedNodeID = &matchedNodeID
					s.logger.WithFields(logging.Fields{
						"service_type": serviceType,
						"node_id":      matchedNodeID,
						"advHost":      advHost,
						"resolvedIP":   matchIP,
					}).Debug("Auto-associated service with node via IP match")
				}
			}
		}

		if resolvedNodeID != nil {
			if err = s.refuseForeignService(ctx, queries, *resolvedNodeID, serviceID, serviceType); err != nil {
				return err
			}
		}

		// 5b. Idempotent registration: check for existing instance
		var existingID, existingInstanceID string
		var existingErr error
		if isFoghornControlListener && requestedInstanceID != "" {
			row, queryErr := queries.FindServiceInstanceByRequestedID(ctx, quartermasterdb.FindServiceInstanceByRequestedIDParams{
				ServiceID: serviceID, ClusterID: registrationClusterID, Protocol: proto, InstanceID: requestedInstanceID,
			})
			existingID, existingInstanceID, existingErr = row.ID, row.InstanceID, queryErr
		} else if resolvedNodeID != nil && isFoghornControlListener {
			row, queryErr := queries.FindServiceInstanceByNodeHost(ctx, quartermasterdb.FindServiceInstanceByNodeHostParams{
				ServiceID: serviceID, ClusterID: registrationClusterID, Protocol: proto, Port: port,
				NodeID: *resolvedNodeID, AdvertiseHost: advHost,
			})
			existingID, existingInstanceID, existingErr = row.ID, row.InstanceID, queryErr
		} else if resolvedNodeID != nil {
			row, queryErr := queries.FindServiceInstanceByNode(ctx, quartermasterdb.FindServiceInstanceByNodeParams{
				ServiceID: serviceID, ClusterID: registrationClusterID, Protocol: proto, Port: port, NodeID: *resolvedNodeID,
			})
			existingID, existingInstanceID, existingErr = row.ID, row.InstanceID, queryErr
		} else {
			row, queryErr := queries.FindServiceInstanceByHost(ctx, quartermasterdb.FindServiceInstanceByHostParams{
				ServiceID: serviceID, ClusterID: registrationClusterID, Protocol: proto, Port: port, AdvertiseHost: advHost,
			})
			existingID, existingInstanceID, existingErr = row.ID, row.InstanceID, queryErr
		}
		if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
			return txStatusErrorf(existingErr, codes.Internal, "failed to lookup existing service instance: %v", existingErr)
		}
		registeredNodeID := ""
		if resolvedNodeID != nil {
			registeredNodeID = *resolvedNodeID
		}

		if existingID != "" {
			// Update existing row
			written, writeErr := queries.UpdateBootstrappedServiceInstance(ctx, quartermasterdb.UpdateBootstrappedServiceInstanceParams{
				AdvertiseHost: advHost, HealthEndpoint: healthEndpoint, Version: req.GetVersion(),
				NodeID: resolvedNodeID, Metadata: metadataJSON, Protocol: proto, Port: port, ID: existingID,
			})
			if writeErr != nil {
				s.logger.WithError(writeErr).Error("Failed to update service instance")
				return txStatusErrorf(writeErr, codes.Internal, "failed to update service instance: %v", writeErr)
			}
			if !written {
				return errServiceOnTerminalNode
			}
			instanceID = existingInstanceID
			s.logger.WithFields(logging.Fields{
				"service_type":     serviceType,
				"service_id":       serviceID,
				"instance_id":      instanceID,
				"cluster_id":       registrationClusterID,
				"logical_cluster":  clusterID,
				"node_id":          registeredNodeID,
				"protocol":         proto,
				"advertise_host":   advHost,
				"port":             port,
				"health_endpoint":  req.GetHealthEndpoint(),
				"registration_op":  "update",
				"health_status":    "unknown",
				"last_check_reset": true,
			}).Info("Service instance registered")
		} else {
			// Insert new row
			written, writeErr := queries.CreateBootstrappedServiceInstance(ctx, quartermasterdb.CreateBootstrappedServiceInstanceParams{
				InstanceID: instanceID, ClusterID: registrationClusterID, NodeID: resolvedNodeID,
				ServiceID: serviceID, Protocol: proto, AdvertiseHost: advHost, HealthEndpoint: healthEndpoint,
				Version: req.GetVersion(), Port: port, Metadata: metadataJSON,
			})
			if writeErr != nil {
				s.logger.WithError(writeErr).Error("Failed to create service instance")
				return txStatusErrorf(writeErr, codes.Internal, "failed to create service instance: %v", writeErr)
			}
			if !written {
				return errServiceOnTerminalNode
			}
			s.logger.WithFields(logging.Fields{
				"service_type":    serviceType,
				"service_id":      serviceID,
				"instance_id":     instanceID,
				"cluster_id":      registrationClusterID,
				"logical_cluster": clusterID,
				"node_id":         registeredNodeID,
				"protocol":        proto,
				"advertise_host":  advHost,
				"port":            port,
				"health_endpoint": req.GetHealthEndpoint(),
				"registration_op": "create",
				"health_status":   "unknown",
			}).Info("Service instance registered")
		}

		// 6. Look up cluster owner tenant for dual-tenant attribution
		var ownerErr error
		ownerTenantID, ownerErr = queries.GetClusterOwnerTenantID(ctx, clusterID)
		if ownerErr != nil && !errors.Is(ownerErr, sql.ErrNoRows) {
			return txStatusErrorf(ownerErr, codes.Internal, "resolve cluster owner for service attribution: %v", ownerErr)
		}

		if token != "" {
			rowsAffected, err := queries.ConsumeServiceBootstrapToken(ctx, hashBootstrapToken(token))
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "failed to consume bootstrap token: %v", err)
			}
			if rowsAffected != 1 {
				return status.Error(codes.Unauthenticated, "invalid bootstrap token")
			}
		}
		return nil
	}
	if token != "" {
		err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			return register(quartermasterdb.New(s.db).WithTx(tx), tx)
		})
		if err != nil {
			return nil, retryableTxStatus(err, "failed to commit bootstrap transaction")
		}
	} else if err := register(quartermasterdb.New(s.db), nil); err != nil {
		return nil, err
	}

	// Best-effort cleanup — runs outside the transaction so failures
	// don't abort the already-committed bootstrap.
	cleanupQueries := quartermasterdb.New(s.db)
	if cleanupErr := cleanupQueries.StopDuplicateServiceInstances(ctx, quartermasterdb.StopDuplicateServiceInstancesParams{
		ServiceID: serviceID, ClusterID: registrationClusterID, InstanceID: instanceID,
		Protocol: proto, AdvertiseHost: advHost, Port: port,
	}); cleanupErr != nil {
		s.logger.WithError(cleanupErr).WithField("instance_id", instanceID).Warn("Failed to stop duplicate service instances")
	}
	if isFoghornControlListener {
		if cleanupErr := cleanupQueries.StopStaleFoghornControlListeners(ctx, quartermasterdb.StopStaleFoghornControlListenersParams{
			ServiceID: serviceID, ClusterID: registrationClusterID, InstanceID: instanceID,
			Protocol: proto, AdvertiseHost: advHost, Port: port,
		}); cleanupErr != nil {
			s.logger.WithError(cleanupErr).WithField("instance_id", instanceID).Warn("Failed to stop stale Foghorn listeners")
		}
	}

	resp := &quartermasterpb.BootstrapServiceResponse{
		ServiceId:  serviceID,
		InstanceId: instanceID,
		ClusterId:  clusterID,
	}
	if ownerTenantID.Valid && ownerTenantID.String != "" {
		resp.OwnerTenantId = &ownerTenantID.String
	}
	if resolvedNodeID != nil {
		resp.NodeId = resolvedNodeID
		if node, nodeErr := s.queryNode(ctx, *resolvedNodeID); nodeErr == nil {
			resp.Node = node
		}
	}
	if advHost != "" && port > 0 {
		addr := net.JoinHostPort(advHost, strconv.Itoa(int(port)))
		resp.AdvertiseAddr = &addr
	}

	// A (re)registered pool/physical instance changes DNS membership: the node-keyed
	// infra record and the pooled record of every media cluster it is assigned to
	// serve. Wake by served cluster (with a physical-only fallback for a brand-new
	// gateway that has no assignment yet) instead of waiting for the reconcile tick.
	if dns.IsPhysicalEndpointServiceType(serviceType) || dns.IsPoolAssignedServiceType(serviceType) {
		s.fireNavigatorSyncForPoolClusters(serviceType, s.servedClustersForInstanceName(ctx, instanceID, serviceType))
	}
	return resp, nil
}

// nodeOwnerRecord resolves a node by its logical ID, or by its registry UUID
// when no logical ID matches. Its NodeID is the logical one.
func (s *QuartermasterServer) nodeOwnerRecord(ctx context.Context, nodeID string) (quartermasterdb.GetNodeOwnerRecordRow, error) {
	queries := quartermasterdb.New(s.db)
	row, err := queries.GetNodeOwnerRecord(ctx, nodeID)
	if !errors.Is(err, sql.ErrNoRows) {
		return row, err
	}
	registryID, parseErr := uuid.Parse(nodeID)
	if parseErr != nil {
		return row, err
	}
	logicalID, err := queries.GetNodeIDByRegistryID(ctx, registryID.String())
	if err != nil {
		return row, err
	}
	return queries.GetNodeOwnerRecord(ctx, logicalID)
}

// GetNodeOwner returns the owner tenant for a node
func (s *QuartermasterServer) GetNodeOwner(ctx context.Context, req *quartermasterpb.GetNodeOwnerRequest) (*quartermasterpb.NodeOwnerResponse, error) {
	nodeID := req.GetNodeId()
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id required")
	}

	row, err := s.nodeOwnerRecord(ctx, nodeID)

	if errors.Is(err, sql.ErrNoRows) {
		if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) {
			return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		return nil, status.Error(codes.NotFound, "Node not found")
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"node_id": nodeID,
			"error":   err,
		}).Error("Database error getting node owner")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if authErr := requireOwnedResourceActor(ctx, row.OwnerTenantID, authz.ActionReadPrivateInfrastructure); authErr != nil {
		return nil, authErr
	}
	resp := quartermasterpb.NodeOwnerResponse{
		NodeId: row.NodeID, ClusterId: row.ClusterID, ClusterName: row.ClusterName,
		NodeStatus: row.NodeStatus, ClusterIsActive: row.ClusterIsActive,
	}

	if row.OwnerTenantID.Valid {
		resp.OwnerTenantId = &row.OwnerTenantID.String
	}
	if row.Name.Valid {
		resp.TenantName = &row.Name.String
	}
	if addr, ok := buildAdvertiseAddr(row.FoghornHost, row.FoghornPort); ok {
		resp.FoghornGrpcAddr = &addr
	}

	return &resp, nil
}

// Recovery probes run on their own deadline, so a result reaches the store even after the
// discovery that asked has answered. Discovery waits for them at most a quarter of its caller's
// remaining deadline, and never longer than recoveryProbeMaxWait.
const (
	recoveryProbeTimeout = 5 * time.Second
	recoveryProbeMaxWait = 250 * time.Millisecond
)

// recoverUnhealthyGateways checks running Livepeer gateways that are marked
// unhealthy now, instead of leaving them out until the next health poll. A
// restarted gateway answers its probe at once and is offered on the discovery
// that finds it. A gateway that does not answer within the wait is answered
// from its stored health: a caller (Foghorn asks with a 1 s deadline) that saw
// no answer in time would take Quartermaster as unreachable and keep the dead
// gateway it last knew. The probe still completes and persists its result for
// the next discovery; callers cache a miss for a few seconds, which bounds how
// often this probes. It reports whether any instance came back healthy in time.
func (s *QuartermasterServer) recoverUnhealthyGateways(ctx context.Context, serviceType string, rows []quartermasterdb.ServiceDiscoveryRow) bool {
	if serviceType != livepeerGatewayServiceType || s.instanceHealthProber == nil {
		return false
	}
	var suspect []quartermasterdb.ServiceDiscoveryRow
	for _, row := range rows {
		if (row.Status == "running" || row.Status == "active") && row.HealthStatus != "healthy" {
			suspect = append(suspect, row)
		}
	}
	if len(suspect) == 0 {
		return false
	}
	wait := recoveryProbeMaxWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/4)
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryProbeTimeout)
	done := make(chan map[string]string, 1)
	go func() {
		defer cancel()
		done <- s.instanceHealthProber(probeCtx, suspect)
	}()
	var results map[string]string
	timer := time.NewTimer(max(wait, 0))
	defer timer.Stop()
	select {
	case results = <-done:
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
	recovered := false
	for instanceID, health := range results {
		if health == "healthy" {
			recovered = true
			s.logger.WithField("instance_id", instanceID).Info("Livepeer gateway healthy again on discovery probe")
		}
	}
	return recovered
}

// DiscoverServices finds instances of a service type with cursor pagination
func (s *QuartermasterServer) DiscoverServices(ctx context.Context, req *quartermasterpb.ServiceDiscoveryRequest) (*quartermasterpb.ServiceDiscoveryResponse, error) {
	serviceType := req.GetServiceType()
	if serviceType == "" {
		return nil, status.Error(codes.InvalidArgument, "service_type required")
	}
	if topology.IsInfraKind(serviceType) {
		return nil, status.Error(codes.InvalidArgument, "infra providers are not service-discoverable")
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", err)
	}

	tenantID := middleware.GetTenantID(ctx)
	isPool := dns.IsPoolAssignedServiceType(serviceType)
	if isPool && req.GetClusterId() == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required for pool-assigned service discovery")
	}

	// public_instance_host is per-node physical infrastructure identity, surfaced
	// only to service callers (e.g. Foghorn's broadcaster fanout) — the same
	// boundary ListServiceInstancesByType enforces. Tenant/user discovery gets only
	// the pooled public_host.
	isServiceCaller := ctxkeys.GetAuthType(ctx) == "service"
	physicalSynthesis := isServiceCaller && isPool && dns.IsPhysicalEndpointServiceType(serviceType)

	// For physical-endpoint service types, gate public_instance_host
	// advertisement on a DESIRED physical ingress site existing for the exact
	// FQDN — so a consumer (Foghorn) is not handed a per-instance hostname before
	// the node is even provisioned for it (this is desired ingress state, not
	// proof the cert is applied). Loaded before the main query so it doesn't run
	// on an open rows handle. A gate-read failure propagates as a discovery error
	// (below) so the caller retries rather than caching an empty fanout.
	var provisionedPhysical map[string]struct{}
	if physicalSynthesis {
		var pErr error
		if provisionedPhysical, pErr = s.provisionedPhysicalEndpointFQDNs(ctx); pErr != nil {
			// Don't quietly suppress public_instance_host on a transient gate
			// read failure — that looks like "no physical gateway" to Foghorn,
			// which would cache the empty set and force local AV for the TTL.
			// Surface the error so the caller retries instead of caching.
			return nil, status.Errorf(codes.Internal, "physical endpoint gate lookup failed: %v", pErr)
		}
	}

	scope := quartermasterdb.DiscoveryScopeDefault
	if isServiceCaller {
		scope = quartermasterdb.DiscoveryScopeService
	} else if tenantID != "" {
		scope = quartermasterdb.DiscoveryScopeTenant
	}
	filter := quartermasterdb.ServiceDiscoveryFilter{ServiceType: serviceType, TenantID: tenantID, ClusterID: req.GetClusterId(),
		Scope: scope, Pool: isPool, Physical: physicalSynthesis, StaleThreshold: int32(s.physicalEndpointStaleSeconds),
		Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, err := quartermasterdb.New(s.db).DiscoverServicesPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if s.recoverUnhealthyGateways(ctx, serviceType, rows) {
		if rows, err = quartermasterdb.New(s.db).DiscoverServicesPage(ctx, filter); err != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", err)
		}
	}
	var instances []*quartermasterpb.ServiceInstance
	for _, row := range rows {
		inst := quartermasterpb.ServiceInstance{Id: row.ID, InstanceId: row.InstanceID, ServiceId: row.ServiceID,
			ClusterId: row.ClusterID, Protocol: row.Protocol, Status: row.Status, HealthStatus: row.HealthStatus,
			Metadata: unmarshalStringMapJSON(row.Metadata), CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt)}
		physicalClusterID := inst.Metadata[servicedefs.LivepeerGatewayMetadataPhysicalClusterID]
		authControlCellID := inst.Metadata[servicedefs.LivepeerGatewayMetadataAuthControlCellID]
		delete(inst.Metadata, servicedefs.LivepeerGatewayMetadataPhysicalClusterID)
		delete(inst.Metadata, servicedefs.LivepeerGatewayMetadataAuthControlCellID)
		if row.NodeID.Valid {
			inst.NodeId = &row.NodeID.String
		}
		if row.AdvertiseHost.Valid {
			inst.Host = &row.AdvertiseHost.String
		}
		if row.Port.Valid {
			inst.Port = &row.Port.Int32
		}
		if row.HealthEndpoint.Valid {
			inst.HealthEndpoint = &row.HealthEndpoint.String
		}
		if row.LastHealthCheck.Valid {
			inst.LastHealthCheck = timestamppb.New(row.LastHealthCheck.Time)
		}

		if isPool {
			// Synthesize the per-assignment public_host. For an M:N pool, the
			// same physical instance returns a different public_host per
			// requested cluster, so this cannot be stored as static metadata.
			if publicHost := synthesizePublicHost(serviceType, inst.ClusterId, row.ClusterName.String, row.ClusterBaseURL.String); publicHost != "" {
				if inst.Metadata == nil {
					inst.Metadata = map[string]string{}
				}
				inst.Metadata[servicedefs.LivepeerGatewayMetadataPublicHost] = publicHost
			}
			// Synthesize the physical endpoint <service>.<node>.infra.<root>.
			// Unlike public_host, this is anchored on the physical node, not the
			// logical assignment, so a consumer (e.g. Foghorn broadcaster fanout)
			// can address this specific instance for failover. Only emitted for
			// service types that actually provision an infra DNS/ingress/TLS
			// contract — otherwise the metadata would advertise a non-routable
			// name.
			// Advertise public_instance_host only for an instance Navigator will
			// actually publish a physical A record for, mirroring
			// ListServiceInstancesByType's eligibility contract: running/active +
			// healthy + fresh (window from the same config Navigator uses) and
			// node-active + external_ip + desired ingress (the
			// provisionedPhysical gate). Without this, Foghorn could fan out to a
			// hostname with no DNS record (a non-routable broadcaster).
			physicallyEligible := (inst.Status == "running" || inst.Status == "active") &&
				inst.HealthStatus == "healthy" && row.HealthFresh
			if isServiceCaller && physicallyEligible && row.NodeID.Valid && dns.IsPhysicalEndpointServiceType(serviceType) {
				if instanceHost, ok := dns.InfraInstanceFQDN(serviceType, row.NodeID.String, s.platformRootDomain); ok {
					if _, provisioned := provisionedPhysical[strings.ToLower(instanceHost)]; provisioned {
						if inst.Metadata == nil {
							inst.Metadata = map[string]string{}
						}
						inst.Metadata[servicedefs.LivepeerGatewayMetadataPublicInstanceHost] = instanceHost
						if serviceType == "livepeer-gateway" && physicalClusterID != "" && authControlCellID != "" {
							inst.Metadata[servicedefs.LivepeerGatewayMetadataPhysicalClusterID] = physicalClusterID
							inst.Metadata[servicedefs.LivepeerGatewayMetadataAuthControlCellID] = authControlCellID
						}
					}
				}
			}
		}

		instances = append(instances, &inst)
	}
	// Determine pagination info
	resultsLen := len(instances)
	if resultsLen > params.Limit {
		instances = instances[:params.Limit] // Remove the extra item
	}

	// Reverse results for backward pagination to maintain consistent order
	if params.Direction == pagination.Backward {
		slices.Reverse(instances)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(instances) > 0 {
		first := instances[0]
		last := instances[len(instances)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	// Build response with cursor pagination
	resp := &quartermasterpb.ServiceDiscoveryResponse{
		Instances:  instances,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(instances)), startCursor, endCursor),
	}

	return resp, nil
}

// ============================================================================
// SERVICE POOL MANAGEMENT
// ============================================================================

func (s *QuartermasterServer) GetServicePoolStatus(ctx context.Context, req *quartermasterpb.GetServicePoolStatusRequest) (*quartermasterpb.GetServicePoolStatusResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "GetServicePoolStatus"); err != nil {
		return nil, err
	}
	serviceType, err := resolveAssignmentServiceType(req.GetServiceType())
	if err != nil {
		return nil, err
	}

	rows, err := quartermasterdb.New(s.db).ListServicePoolStatus(ctx, serviceType)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	clusterMap := make(map[string]*quartermasterpb.ServicePoolClusterEntry)
	seenInstances := make(map[string]bool)
	var total, unassigned, assigned int32
	var assignments []*quartermasterpb.ServiceInstanceAssignment

	for _, row := range rows {
		id, instanceID, host, instStatus, assignedCluster := row.ID, row.InstanceID, row.Host, row.Status, row.AssignedCluster
		port, createdAt := row.Port, row.CreatedAt

		// Count unique instances
		if !seenInstances[id] {
			seenInstances[id] = true
			total++
			if assignedCluster == "" {
				unassigned++
			}
		}

		// Track assignments
		if assignedCluster != "" {
			if !seenInstances[id+":counted"] {
				seenInstances[id+":counted"] = true
				assigned++
			}
			assignments = append(assignments, &quartermasterpb.ServiceInstanceAssignment{
				InstanceId: id,
				ClusterId:  assignedCluster,
				IsActive:   true,
				CreatedAt:  timestamppb.New(createdAt),
			})
		}

		// Group assignments by logical cluster for the pool-status response.
		clusterID := assignedCluster
		entry, ok := clusterMap[clusterID]
		if !ok {
			entry = &quartermasterpb.ServicePoolClusterEntry{ClusterId: clusterID}
			clusterMap[clusterID] = entry
		}
		entry.InstanceCount++
		entry.Instances = append(entry.Instances, &quartermasterpb.ServiceInstance{
			Id:         id,
			InstanceId: instanceID,
			ClusterId:  clusterID,
			Host:       &host,
			Port:       &port,
			Status:     instStatus,
			CreatedAt:  timestamppb.New(createdAt),
		})
	}

	clusters := make([]*quartermasterpb.ServicePoolClusterEntry, 0, len(clusterMap))
	for _, entry := range clusterMap {
		clusters = append(clusters, entry)
	}

	return &quartermasterpb.GetServicePoolStatusResponse{
		Total:       total,
		Unassigned:  unassigned,
		Assigned:    assigned,
		Clusters:    clusters,
		Assignments: assignments,
	}, nil
}

func resolveAssignmentServiceType(svcType string) (string, error) {
	if t := strings.TrimSpace(svcType); t != "" {
		if !dns.IsPoolAssignedServiceType(t) {
			return "", status.Errorf(codes.InvalidArgument, "service_type %q is not pool-assigned", t)
		}
		return t, nil
	}
	return "", status.Error(codes.InvalidArgument, "service_type required")
}

func (s *QuartermasterServer) AddToServicePool(ctx context.Context, req *quartermasterpb.AddToServicePoolRequest) (*quartermasterpb.AddToServicePoolResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "AddToServicePool"); err != nil {
		return nil, err
	}
	serviceType, err := resolveAssignmentServiceType(req.GetServiceType())
	if err != nil {
		return nil, err
	}

	var affectedClusters []string
	var released int64
	var poolErr error
	if ids := req.GetInstanceIds(); len(ids) > 0 {
		// DELETE ... RETURNING captures the affected clusters atomically with the
		// mutation, so a failed read can't commit the change without a wake.
		affectedClusters, released, poolErr = quartermasterdb.New(s.db).ReleaseServicePoolInstances(ctx, quartermasterdb.ServicePoolInstancesParams{
			InstanceIDs: ids, ServiceType: serviceType,
		})
		if poolErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", poolErr)
		}
	} else if req.GetCount() > 0 && req.GetFromClusterId() != "" {
		affectedClusters = []string{req.GetFromClusterId()}
		// Remove N oldest assignments from a specific cluster.
		released, poolErr = quartermasterdb.New(s.db).ReleaseOldestServicePoolInstances(ctx, quartermasterdb.ReleaseOldestServicePoolParams{
			ClusterID: req.GetFromClusterId(), Count: req.GetCount(), ServiceType: serviceType,
		})
		if poolErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", poolErr)
		}
	} else {
		return nil, status.Error(codes.InvalidArgument, "provide instance_ids or (count + from_cluster_id)")
	}

	// Pool membership shrank for these clusters; wake Navigator to drop them now.
	s.fireNavigatorSyncForPoolClusters(serviceType, affectedClusters)
	return &quartermasterpb.AddToServicePoolResponse{Released: int32(released)}, nil
}

func (s *QuartermasterServer) DrainServiceInstance(ctx context.Context, req *quartermasterpb.DrainServiceInstanceRequest) (*quartermasterpb.DrainServiceInstanceResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "DrainServiceInstance"); err != nil {
		return nil, err
	}
	instanceID := req.GetInstanceId()
	if instanceID == "" {
		return nil, status.Error(codes.InvalidArgument, "instance_id required")
	}
	serviceType, err := resolveAssignmentServiceType(req.GetServiceType())
	if err != nil {
		return nil, err
	}

	// DELETE ... RETURNING captures the served clusters atomically with the mutation,
	// so a failed read can never commit the drain without waking those clusters.
	drainedClusters, _, err := quartermasterdb.New(s.db).DrainServicePoolInstance(ctx, quartermasterdb.ServicePoolInstanceParams{
		InstanceID: instanceID, ServiceType: serviceType,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if len(drainedClusters) == 0 {
		return nil, status.Errorf(codes.NotFound, "instance not found or not a %s instance", serviceType)
	}

	// Wake every cluster this instance served so their pooled records drop it now.
	s.fireNavigatorSyncForPoolClusters(serviceType, drainedClusters)
	return &quartermasterpb.DrainServiceInstanceResponse{PreviousClusterId: drainedClusters[0]}, nil
}

func (s *QuartermasterServer) AssignServiceToCluster(ctx context.Context, req *quartermasterpb.AssignServiceToClusterRequest) (*emptypb.Empty, error) {
	if err := requireServiceOrPlatformOperator(ctx, "AssignServiceToCluster"); err != nil {
		return nil, err
	}
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	serviceType, err := resolveAssignmentServiceType(req.GetServiceType())
	if err != nil {
		return nil, err
	}

	queries := quartermasterdb.New(s.db)
	exists, existsErr := queries.ServicePoolClusterActive(ctx, clusterID)
	if existsErr != nil || !exists {
		return nil, status.Error(codes.NotFound, "cluster not found or inactive")
	}

	if ids := req.GetInstanceIds(); len(ids) > 0 {
		for _, instID := range ids {
			// ON CONFLICT preserves the existing source: a runtime
			// AssignServiceToCluster against a GitOps-owned row reactivates
			// without flipping ownership. Only explicit adopt/unmanage
			// operations flip provenance.
			affected, err := queries.AssignServicePoolInstance(ctx, quartermasterdb.AssignServicePoolInstanceParams{
				ClusterID: clusterID, InstanceID: instID, ServiceType: serviceType,
			})
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to assign instance %s: %v", instID, err)
			}
			if affected == 0 {
				return nil, status.Errorf(codes.NotFound, "%s instance %s not found or not running", serviceType, instID)
			}
		}
	} else if count := req.GetCount(); count > 0 {
		// Same ON CONFLICT contract as the instance-ids branch: preserve
		// existing source on reactivation.
		affected, err := queries.AssignServicePoolCount(ctx, quartermasterdb.AssignServicePoolCountParams{
			ClusterID: clusterID, Count: count, ServiceType: serviceType,
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to assign %s instances: %v", serviceType, err)
		}
		if affected < int64(count) {
			return nil, status.Errorf(codes.FailedPrecondition, "assigned %d %s instances, requested %d", affected, serviceType, count)
		}
	} else {
		return nil, status.Error(codes.InvalidArgument, "provide instance_ids or count")
	}

	// SCA is the pooled-DNS membership for this media cluster; wake Navigator so
	// livepeer.<cluster>/foghorn.<cluster>/… (and the node-keyed physical records)
	// converge on the assignment immediately, not on the next reconcile tick.
	s.fireNavigatorSyncForPoolClusters(serviceType, []string{clusterID})
	return &emptypb.Empty{}, nil
}

func (s *QuartermasterServer) UnassignServiceFromCluster(ctx context.Context, req *quartermasterpb.UnassignServiceFromClusterRequest) (*emptypb.Empty, error) {
	if err := requireServiceOrPlatformOperator(ctx, "UnassignServiceFromCluster"); err != nil {
		return nil, err
	}
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	ids := req.GetInstanceIds()
	if len(ids) == 0 {
		return nil, status.Error(codes.InvalidArgument, "instance_ids required")
	}
	serviceType, err := resolveAssignmentServiceType(req.GetServiceType())
	if err != nil {
		return nil, err
	}

	err = quartermasterdb.New(s.db).UnassignServicePoolInstances(ctx, quartermasterdb.UnassignServicePoolParams{
		ClusterID: clusterID, InstanceIDs: ids, ServiceType: serviceType,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unassign: %v", err)
	}

	// The cluster lost pooled-DNS members; wake Navigator to drop them now.
	s.fireNavigatorSyncForPoolClusters(serviceType, []string{clusterID})
	return &emptypb.Empty{}, nil
}

// EnableSelfHosting creates a tenant's private cluster, assigns it to a shared
// Foghorn (least-loaded running instance), and returns an enrollment token.
func (s *QuartermasterServer) EnableSelfHosting(ctx context.Context, req *quartermasterpb.EnableSelfHostingRequest) (*quartermasterpb.EnableSelfHostingResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageEdgeCluster); err != nil {
		return nil, err
	}
	if err := s.requireSelfHostingStanding(ctx, tenantID); err != nil {
		return nil, err
	}

	clusterName := req.GetClusterName()
	if clusterName == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_name required")
	}

	userID := middleware.GetUserID(ctx)
	queries := quartermasterdb.New(s.db)

	// Generate cluster ID from name
	clusterID := strings.ToLower(strings.ReplaceAll(clusterName, " ", "-"))
	suffix, err := generateSecureToken(4)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate cluster ID suffix: %v", err)
	}
	clusterID = fmt.Sprintf("%s-%s", clusterID, suffix)

	id := uuid.New().String()
	now := time.Now()
	requestedRegion := strings.TrimSpace(req.GetRegion())
	clientIPForSelection := strings.TrimSpace(req.GetClientIp())
	if requestedRegion != "" {
		clientIPForSelection = ""
	}
	if requestedRegion == "" {
		preferredRegion, regionErr := queries.GetTenantPreferredClusterRegion(ctx, tenantID)
		if regionErr != nil && !errors.Is(regionErr, sql.ErrNoRows) {
			return nil, status.Errorf(codes.Internal, "failed to resolve tenant preferred cluster region: %v", regionErr)
		}
		requestedRegion = strings.TrimSpace(preferredRegion.String)
	}

	controlCell, err := s.selectFoghornControlCell(ctx, req.GetControlClusterId(), requestedRegion, clientIPForSelection)
	if err != nil {
		return nil, err
	}

	// Create bootstrap token
	tokenID := uuid.New().String()
	token, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate token: %v", err)
	}
	expiresAt := now.Add(30 * 24 * time.Hour)

	if err = s.createOwnedPrivateCluster(ctx, ownedPrivateClusterCreate{
		operation: "self-hosting enable", id: id, clusterID: clusterID, clusterName: clusterName,
		tenantID: tenantID, userID: userID, shortDescription: req.ShortDescription, controlCell: controlCell,
		createdAt: now, tokenID: tokenID, token: token, tokenExpiresAt: expiresAt,
	}); err != nil {
		return nil, err
	}

	// The cluster now has a pooled foghorn assignment; wake foghorn.<cluster> now.
	s.fireNavigatorSyncForPoolClusters("foghorn", []string{clusterID})

	cluster, err := s.queryCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	foghornPort, err := s.clusterFoghornExternalGRPCPort(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.EnableSelfHostingResponse{
		Cluster: cluster,
		BootstrapToken: &quartermasterpb.BootstrapToken{
			Id:        tokenID,
			Token:     token,
			Kind:      "edge_node",
			Name:      fmt.Sprintf("Bootstrap token for %s", clusterName),
			TenantId:  &tenantID,
			ClusterId: &clusterID,
			ExpiresAt: timestamppb.New(expiresAt),
			CreatedAt: timestamppb.New(now),
		},
		FoghornAddr: publicFoghornGRPCAddr(clusterID, controlCell.baseURL, foghornPort),
	}, nil
}

// CreateEnrollmentToken creates a bootstrap token for a cluster lifecycle actor.
func (s *QuartermasterServer) CreateEnrollmentToken(ctx context.Context, req *quartermasterpb.CreateEnrollmentTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	if err := requireDelegatedAPITokenPermission(ctx, authz.ActionManageEdgeCluster); err != nil {
		return nil, err
	}

	callerTenantID := middleware.GetTenantID(ctx)
	serviceAuth := ctxkeys.GetAuthType(ctx) == "service"
	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = callerTenantID
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	providerActor, err := s.hasProviderLifecycleAuthority(ctx, callerTenantID)
	if err != nil {
		return nil, err
	}
	lifecycleActor := serviceAuth || providerActor
	if callerTenantID != "" && tenantID != callerTenantID && !lifecycleActor {
		return nil, status.Error(codes.PermissionDenied, "tenant_id does not match caller tenant")
	}
	if !lifecycleActor {
		if actorErr := requireTenantResourceActor(ctx, tenantID, authz.ActionManageEdgeCluster); actorErr != nil {
			return nil, actorErr
		}
	}

	var authorized bool
	queries := quartermasterdb.New(s.db)
	if lifecycleActor {
		err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var queryErr error
			authorized, queryErr = queries.ActiveClusterExists(ctx, clusterID)
			return queryErr
		})
	} else {
		err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var queryErr error
			authorized, queryErr = queries.TenantOwnsActiveCluster(ctx, clusterID, tenantID)
			return queryErr
		})
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !authorized {
		return nil, status.Error(codes.PermissionDenied, "cluster lifecycle access required")
	}
	if !lifecycleActor {
		if standingErr := s.requireSelfHostingStanding(ctx, tenantID); standingErr != nil {
			return nil, standingErr
		}
	}
	// Marks a tenant-issued token, which needs its tenant to own the cluster
	// when it is used (TenantEdgeTokenLostOwner).
	createdBy := sql.NullString{}
	if !lifecycleActor {
		createdBy = validString(tenantID)
	}

	// Parse TTL (default 30 days)
	ttl := 30 * 24 * time.Hour
	if req.GetTtl() != "" {
		parsed, parseErr := time.ParseDuration(req.GetTtl())
		if parseErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid ttl: %v", parseErr)
		}
		ttl = parsed
	}

	tokenName := req.GetName()
	if tokenName == "" {
		tokenName = fmt.Sprintf("Enrollment token for %s", clusterID)
	}

	tokenID := uuid.New().String()
	token, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate token: %v", err)
	}
	now := time.Now()
	expiresAt := now.Add(ttl)

	// The cluster lock orders the insert before or after a concurrent disable or
	// owner change.
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		active, lockErr := txQueries.LockClusterActive(ctx, clusterID)
		if lockErr != nil {
			return txStatusErrorf(lockErr, codes.Internal, "lock token cluster: %v", lockErr)
		}
		if active && !lifecycleActor {
			if active, lockErr = txQueries.TenantOwnsActiveCluster(ctx, clusterID, tenantID); lockErr != nil {
				return txStatusErrorf(lockErr, codes.Internal, "check token cluster owner: %v", lockErr)
			}
		}
		if !active {
			return status.Error(codes.PermissionDenied, "cluster lifecycle access required")
		}
		if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, []string{clusterID}, tenantID); suspendedErr != nil {
			return suspendedErr
		}
		if createErr := txQueries.CreateEdgeBootstrapTokenRecord(ctx, quartermasterdb.CreateEdgeBootstrapTokenRecordParams{
			ID: tokenID, TokenHash: hashBootstrapToken(token), TokenPrefix: tokenPrefix(token),
			Name: tokenName, TenantID: tenantID, ClusterID: validString(clusterID), CreatedBy: createdBy, ExpiresAt: expiresAt,
		}); createErr != nil {
			return txStatusErrorf(createErr, codes.Internal, "failed to create token: %v", createErr)
		}
		return s.emitClusterEventTx(ctx, tx, eventEnrollmentTokenCreated, tenantID, middleware.GetUserID(ctx), clusterID, "enrollment_token", tokenID, "", "", "")
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit enrollment token")
	}

	return &quartermasterpb.CreateBootstrapTokenResponse{
		Token: &quartermasterpb.BootstrapToken{
			Id:        tokenID,
			Token:     token,
			Kind:      "edge_node",
			Name:      tokenName,
			TenantId:  &tenantID,
			ClusterId: &clusterID,
			ExpiresAt: timestamppb.New(expiresAt),
			CreatedAt: timestamppb.New(now),
		},
	}, nil
}

// ============================================================================
// TENANT SERVICE - Additional Methods
// ============================================================================

// ResolveTenant resolves a tenant by subdomain or platform-managed domain for
// service discovery and authenticated operator diagnostics.
func (s *QuartermasterServer) ResolveTenant(ctx context.Context, req *quartermasterpb.ResolveTenantRequest) (*quartermasterpb.ResolveTenantResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ResolveTenant"); err != nil {
		return nil, err
	}
	subdomain := req.GetSubdomain()
	domain := req.GetDomain()

	if subdomain == "" && domain == "" {
		return nil, status.Error(codes.InvalidArgument, "subdomain or domain required")
	}

	var tenantID, tenantName string
	var primaryClusterID sql.NullString
	queries := quartermasterdb.New(s.db)
	var err error
	if subdomain != "" {
		row, queryErr := queries.ResolveTenantBySubdomain(ctx, subdomain)
		tenantID, tenantName, primaryClusterID, err = row.ID, row.Name, row.PrimaryClusterID, queryErr
	} else {
		row, queryErr := queries.ResolveTenantByCustomDomain(ctx, domain)
		tenantID, tenantName, primaryClusterID, err = row.ID, row.Name, row.PrimaryClusterID, queryErr
	}
	if errors.Is(err, sql.ErrNoRows) {
		return &quartermasterpb.ResolveTenantResponse{Found: false, Error: "Tenant not found"}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	resp := &quartermasterpb.ResolveTenantResponse{
		Found:      true,
		TenantId:   tenantID,
		TenantName: tenantName,
	}
	if primaryClusterID.Valid {
		resp.PrimaryClusterId = primaryClusterID.String
	}

	return resp, nil
}

// ResolveTenantAliases maps each requested bootstrap alias to its persisted
// tenant UUID via quartermaster.bootstrap_tenant_aliases. Aliases that do not
// have a row yet are returned in the `unknown` list rather than failing the
// whole call — callers (Purser/Commodore bootstrap) render a precise error
// telling the operator to run quartermaster bootstrap first.
//
// SERVICE_TOKEN auth: the alias→UUID handoff is service-to-service only.
func (s *QuartermasterServer) ResolveTenantAliases(ctx context.Context, req *quartermasterpb.ResolveTenantAliasesRequest) (*quartermasterpb.ResolveTenantAliasesResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ResolveTenantAliases requires service token auth")
	}
	aliases := req.GetAliases()
	if len(aliases) == 0 {
		return &quartermasterpb.ResolveTenantAliasesResponse{Mapping: map[string]string{}}, nil
	}

	rows, err := quartermasterdb.New(s.db).ResolveBootstrapTenantAliases(ctx, aliases)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "query alias map: %v", err)
	}
	mapping := make(map[string]string, len(aliases))
	for _, row := range rows {
		mapping[row.Alias] = row.TenantID
	}

	var unknown []string
	for _, a := range aliases {
		if _, ok := mapping[a]; !ok {
			unknown = append(unknown, a)
		}
	}
	return &quartermasterpb.ResolveTenantAliasesResponse{Mapping: mapping, Unknown: unknown}, nil
}

// ListTenants lists all tenants with pagination
func (s *QuartermasterServer) ListTenants(ctx context.Context, req *quartermasterpb.ListTenantsRequest) (*quartermasterpb.ListTenantsResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListTenants"); err != nil {
		return nil, err
	}
	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", err)
	}

	filter := quartermasterdb.TenantListFilter{Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, err := quartermasterdb.New(s.db).ListTenantsPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var tenants []*quartermasterpb.Tenant
	for _, row := range rows {
		tenant := &quartermasterpb.Tenant{Id: row.ID, Name: row.Name, PrimaryColor: row.PrimaryColor,
			SecondaryColor: row.SecondaryColor, DeploymentTier: row.DeploymentTier, DeploymentModel: row.DeploymentModel,
			CustomSubdomainEnabled: row.CustomSubdomainEnabled, CustomDomainEnabled: row.CustomDomainEnabled,
			BillingEntitlementsObserved: row.BillingEntitlementsObserved,
			KafkaBrokers:                row.KafkaBrokers, IsActive: row.IsActive, MonitoringEnabled: row.MonitoringEnabled,
			CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt)}
		if row.Subdomain.Valid {
			tenant.Subdomain = &row.Subdomain.String
		}
		if row.CustomDomain.Valid {
			tenant.CustomDomain = &row.CustomDomain.String
		}
		if row.LogoURL.Valid {
			tenant.LogoUrl = &row.LogoURL.String
		}
		if row.PrimaryClusterID.Valid {
			tenant.PrimaryClusterId = &row.PrimaryClusterID.String
		}
		if row.OfficialClusterID.Valid {
			tenant.OfficialClusterId = &row.OfficialClusterID.String
		}
		if row.KafkaTopicPrefix.Valid {
			tenant.KafkaTopicPrefix = &row.KafkaTopicPrefix.String
		}
		if row.DatabaseURL.Valid {
			tenant.DatabaseUrl = &row.DatabaseURL.String
		}
		tenants = append(tenants, tenant)
	}

	// Determine pagination info
	resultsLen := len(tenants)
	if resultsLen > params.Limit {
		tenants = tenants[:params.Limit]
	}

	// Reverse results for backward pagination to maintain consistent order
	if params.Direction == pagination.Backward {
		slices.Reverse(tenants)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(tenants) > 0 {
		first := tenants[0]
		last := tenants[len(tenants)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	resp := &quartermasterpb.ListTenantsResponse{
		Tenants:    tenants,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(tenants)), startCursor, endCursor),
	}

	return resp, nil
}

// ============================================================================
// CROSS-SERVICE: BILLING BATCH PROCESSING
// ============================================================================

// ListActiveTenants returns active tenants for cross-service batch processing.
// Purser consumes tenant_ids; Skipper consumes tenants for monitoring policy.
func (s *QuartermasterServer) ListActiveTenants(ctx context.Context, req *quartermasterpb.ListActiveTenantsRequest) (*quartermasterpb.ListActiveTenantsResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListActiveTenants"); err != nil {
		return nil, err
	}
	rows, err := quartermasterdb.New(s.db).ListActiveTenantRecords(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var tenantIDs []string
	var tenants []*quartermasterpb.ActiveTenant
	for _, row := range rows {
		tenantIDs = append(tenantIDs, row.ID)
		tenants = append(tenants, &quartermasterpb.ActiveTenant{
			TenantId:          row.ID,
			MonitoringEnabled: row.MonitoringEnabled,
		})
	}

	return &quartermasterpb.ListActiveTenantsResponse{
		TenantIds: tenantIDs,
		Tenants:   tenants,
	}, nil
}

// CreateTenant creates a new tenant
func (s *QuartermasterServer) CreateTenant(ctx context.Context, req *quartermasterpb.CreateTenantRequest) (*quartermasterpb.CreateTenantResponse, error) { //nolint:govet // Provisioning transaction branches use local error scopes.
	if err := requireServiceOrPlatformOperator(ctx, "CreateTenant"); err != nil {
		return nil, err
	}
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name required")
	}

	subdomain := strings.ToLower(strings.TrimSpace(req.GetSubdomain()))
	if subdomain != "" {
		if dns.IsReservedTenantSlug(subdomain, s.activeClusterSlugs(ctx)) {
			return nil, status.Errorf(codes.InvalidArgument, "subdomain %q is reserved or invalid", subdomain)
		}
	} else {
		generatedSubdomain, genErr := s.generateAvailableTenantSubdomain(ctx, name)
		if genErr != nil {
			return nil, status.Errorf(codes.Internal, "generate tenant subdomain: %v", genErr)
		}
		subdomain = generatedSubdomain
	}

	userID := middleware.GetUserID(ctx)
	tenantID := uuid.New().String()
	now := time.Now()

	provisioningKey := strings.TrimSpace(req.GetProvisioningKey())
	if len(provisioningKey) > 255 {
		return nil, status.Error(codes.InvalidArgument, "provisioning_key is too long")
	}

	// Self-signup paths omit the tier; default to 'free' so the column never
	// holds '' (Purser stamps the billing-derived tier afterwards).
	deploymentTier := strings.ToLower(strings.TrimSpace(req.GetDeploymentTier()))
	if deploymentTier == "" {
		deploymentTier = "free"
	}

	changedFields := []string{"name"}
	if subdomain != "" {
		changedFields = append(changedFields, "subdomain")
	}
	if req.GetCustomDomain() != "" {
		changedFields = append(changedFields, "custom_domain")
	}
	if req.GetLogoUrl() != "" {
		changedFields = append(changedFields, "logo_url")
	}
	if req.GetPrimaryColor() != "" {
		changedFields = append(changedFields, "primary_color")
	}
	if req.GetSecondaryColor() != "" {
		changedFields = append(changedFields, "secondary_color")
	}
	if req.GetDeploymentTier() != "" {
		changedFields = append(changedFields, "deployment_tier")
	}
	if req.GetDeploymentModel() != "" {
		changedFields = append(changedFields, "deployment_model")
	}

	// Start a transaction to ensure atomicity for tenant creation and auto-subscription
	var defaultClusterID sql.NullString
	var existingTenantID string
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		queries := quartermasterdb.New(tx)
		defaultClusterID = sql.NullString{}

		if provisioningKey != "" {
			// Serialize all replicas on the caller's durable idempotency identity.
			// A retry after a lost response returns the original tenant rather than
			// creating an orphan in this cross-service signup saga.
			if lockErr := queries.LockTenantProvisioningKey(ctx, provisioningKey); lockErr != nil {
				return txStatusErrorf(lockErr, codes.Internal, "lock tenant provisioning: %v", lockErr)
			}
			var lookupErr error
			existingTenantID, lookupErr = queries.FindTenantIDByProvisioningKey(ctx, validString(provisioningKey))
			if lookupErr == nil {
				return errTenantProvisioningKeyExists
			}
			if !errors.Is(lookupErr, sql.ErrNoRows) {
				return txStatusErrorf(lookupErr, codes.Internal, "lookup tenant provisioning key: %v", lookupErr)
			}
		}

		// 1. Insert into quartermaster.tenants
		createParams := quartermasterdb.CreateTenantRecordParams{
			ID: tenantID, Name: name, Subdomain: validString(subdomain), CustomDomain: optionalString(req.CustomDomain),
			LogoUrl: optionalString(req.LogoUrl), PrimaryColor: validString(req.GetPrimaryColor()),
			SecondaryColor: validString(req.GetSecondaryColor()), DeploymentTier: validString(deploymentTier),
			DeploymentModel: validString(req.GetDeploymentModel()), CreatedAt: now,
		}
		var err error
		if provisioningKey == "" {
			err = queries.CreateTenantRecord(ctx, createParams)
		} else {
			err = queries.CreateTenantRecordWithProvisioningKey(ctx, quartermasterdb.CreateTenantRecordWithProvisioningKeyParams{
				ID: createParams.ID, Name: createParams.Name, Subdomain: createParams.Subdomain,
				CustomDomain: createParams.CustomDomain, LogoUrl: createParams.LogoUrl,
				PrimaryColor: createParams.PrimaryColor, SecondaryColor: createParams.SecondaryColor,
				DeploymentTier: createParams.DeploymentTier, DeploymentModel: createParams.DeploymentModel,
				CreatedAt: createParams.CreatedAt, ProvisioningKey: validString(provisioningKey),
			})
		}

		if err != nil {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to create tenant")
			return txStatusErrorf(err, codes.Internal, "failed to create tenant: %v", err)
		}

		attribution := req.GetAttribution()
		if attribution != nil && attribution.GetSignupChannel() != "" {
			metadataJSON := attribution.GetMetadataJson()
			if metadataJSON == "" || !json.Valid([]byte(metadataJSON)) {
				metadataJSON = "{}"
			}
			// Attribution is best effort: a failed insert must not block signup, and a savepoint keeps the
			// transaction usable after it.
			failed, abort := database.TryInSavepoint(ctx, tx, func() error {
				return queries.CreateTenantAttribution(ctx, quartermasterdb.CreateTenantAttributionParams{
					TenantID: tenantID, SignupChannel: attribution.GetSignupChannel(), SignupMethod: validString(attribution.GetSignupMethod()),
					UtmSource: validString(attribution.GetUtmSource()), UtmMedium: validString(attribution.GetUtmMedium()),
					UtmCampaign: validString(attribution.GetUtmCampaign()), UtmContent: validString(attribution.GetUtmContent()),
					UtmTerm: validString(attribution.GetUtmTerm()), HttpReferer: validString(attribution.GetHttpReferer()),
					LandingPage: validString(attribution.GetLandingPage()), ReferralCode: validString(attribution.GetReferralCode()),
					IsAgent: validBool(attribution.GetIsAgent()), Metadata: metadataJSON,
				})
			})
			if abort != nil {
				return txStatusErrorf(abort, codes.Internal, "record tenant attribution: %v", abort)
			}
			if failed != nil {
				s.logger.WithError(failed).WithField("tenant_id", tenantID).Warn("Failed to insert tenant attribution")
			}
			if attribution.GetReferralCode() != "" {
				failed, abort = database.TryInSavepoint(ctx, tx, func() error {
					return queries.IncrementReferralCodeUsage(ctx, attribution.GetReferralCode())
				})
				if abort != nil {
					return txStatusErrorf(abort, codes.Internal, "record referral code usage: %v", abort)
				}
				if failed != nil {
					s.logger.WithError(failed).WithField("referral_code", attribution.GetReferralCode()).Warn("Failed to increment referral code usage")
				}
			}
		}

		// 2. Find the default cluster for auto-subscription
		defaultCluster, defaultClusterErr := queries.GetDefaultActiveClusterID(ctx)
		err = defaultClusterErr
		if err == nil {
			defaultClusterID = validString(defaultCluster)
		}

		if errors.Is(err, sql.ErrNoRows) {
			s.logger.WithField("tenant_id", tenantID).Warn("No default cluster found for auto-subscription. Tenant created without default cluster access.")
			// This is not a fatal error for tenant creation, just a warning. Continue without subscription.
		} else if err != nil {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to query default cluster during tenant creation")
			return txStatusErrorf(err, codes.Internal, "failed to find default cluster for auto-subscription: %v", err)
		} else if defaultClusterID.Valid {
			// 3. Auto-subscribe the new tenant to the default cluster
			err = queries.GrantDefaultClusterAccess(ctx, quartermasterdb.GrantDefaultClusterAccessParams{
				TenantID: tenantID, ClusterID: defaultClusterID.String, CreatedAt: now,
			})
			if err != nil {
				s.logger.WithError(err).WithFields(logging.Fields{
					"tenant_id":  tenantID,
					"cluster_id": defaultClusterID.String,
				}).Error("Failed to auto-subscribe tenant to default cluster")
				return txStatusErrorf(err, codes.Internal, "failed to auto-subscribe tenant to default cluster: %v", err)
			}

			// 4. Set official_cluster_id to the default cluster (billing-tier coverage)
			if clusterErr := queries.SetTenantOfficialCluster(ctx, quartermasterdb.SetTenantOfficialClusterParams{
				ClusterID: validString(defaultClusterID.String), TenantID: tenantID,
			}); clusterErr != nil {
				s.logger.WithError(clusterErr).WithFields(logging.Fields{
					"tenant_id":  tenantID,
					"cluster_id": defaultClusterID.String,
				}).Error("Failed to set official_cluster_id for new tenant")
				return txStatusErrorf(clusterErr, codes.Internal, "failed to set official_cluster_id: %v", clusterErr)
			}
		}

		if domain := strings.TrimSpace(req.GetCustomDomain()); domain != "" {
			if enqErr := s.enqueueCustomDomainTransition(ctx, tx, tenantID, "", domain); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue navigator custom-domain transition: %v", enqErr)
			}
		}

		// Durable subdomain-alias ensure for paid+active tenants (no-op for free).
		// The subdomain was generated/validated above; generate-if-missing covers
		// the case a paid tenant was created without one.
		if enqErr := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias ensure: %v", enqErr)
		}
		if defaultClusterID.Valid {
			if enqErr := s.enqueueTenantAliasClusterEnsureTx(ctx, tx, tenantID, defaultClusterID.String); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias cluster authority: %v", enqErr)
			}
		}

		if enqErr := s.emitTenantEventTx(ctx, tx, eventTenantCreated, tenantID, userID, changedFields, req.GetAttribution()); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_created: %v", enqErr)
		}
		if defaultClusterID.Valid {
			if enqErr := s.emitClusterEventTx(ctx, tx, eventTenantClusterAssigned, tenantID, userID, defaultClusterID.String, "cluster", defaultClusterID.String, "", "", ""); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_cluster_assigned: %v", enqErr)
			}
		}
		return nil
	})
	if errors.Is(err, errTenantProvisioningKeyExists) {
		existing, getErr := s.GetTenant(ctx, &quartermasterpb.GetTenantRequest{TenantId: existingTenantID})
		if getErr != nil {
			return nil, getErr
		}
		return &quartermasterpb.CreateTenantResponse{Tenant: existing.GetTenant()}, nil
	}
	if err != nil {
		if _, ok := status.FromError(err); !ok {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to commit transaction for tenant creation and auto-subscription")
		}
		return nil, retryableTxStatus(err, "failed to commit tenant creation")
	}

	tenant := &quartermasterpb.Tenant{
		Id:                    tenantID,
		Name:                  name,
		Subdomain:             &subdomain,
		CustomDomain:          req.CustomDomain,
		LogoUrl:               req.LogoUrl,
		PrimaryColor:          req.GetPrimaryColor(),
		SecondaryColor:        req.GetSecondaryColor(),
		DeploymentTier:        req.GetDeploymentTier(),
		DeploymentModel:       req.GetDeploymentModel(),
		PrimaryDeploymentTier: req.GetPrimaryDeploymentTier(),
		IsActive:              true,
		CreatedAt:             timestamppb.New(now),
		UpdatedAt:             timestamppb.New(now),
	}

	return &quartermasterpb.CreateTenantResponse{Tenant: tenant}, nil
}

// errTenantProvisioningKeyExists rolls back CreateTenant when the provisioning
// key already names a tenant; the caller returns that tenant instead.
var errTenantProvisioningKeyExists = errors.New("tenant provisioning key already used")

// UpdateTenant updates a tenant's properties
func (s *QuartermasterServer) UpdateTenant(ctx context.Context, req *quartermasterpb.UpdateTenantRequest) (*quartermasterpb.Tenant, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if req.DeploymentTier != nil {
		return nil, status.Error(codes.InvalidArgument, "deployment_tier must be changed through ApplyTenantBillingEntitlements")
	}
	if req.PrimaryClusterId != nil {
		return nil, status.Error(codes.InvalidArgument, "primary_cluster_id must be changed through UpdateTenantCluster")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageTenantSettings); err != nil {
		return nil, err
	}
	if ctxkeys.GetAuthType(ctx) != "service" && (req.DeploymentModel != nil || req.IsActive != nil) {
		return nil, status.Error(codes.PermissionDenied, "deployment, billing, activity, and primary cluster fields are service managed")
	}

	userID := middleware.GetUserID(ctx)
	var tenantUpdate quartermasterdb.TenantUpdate
	changedFields := []string{}
	var previousCustomDomain sql.NullString
	var previousSubdomain sql.NullString

	if req.Name != nil {
		tenantUpdate.Name = req.Name
		changedFields = append(changedFields, "name")
	}
	if req.Subdomain != nil {
		subdomain := strings.ToLower(strings.TrimSpace(*req.Subdomain))
		if subdomain != "" && dns.IsReservedTenantSlug(subdomain, s.activeClusterSlugs(ctx)) {
			return nil, status.Errorf(codes.InvalidArgument, "subdomain %q is reserved or invalid", subdomain)
		}
		tenantUpdate.SubdomainSet = true
		if subdomain == "" {
			tenantUpdate.Subdomain = nil
		} else {
			tenantUpdate.Subdomain = &subdomain
		}
		changedFields = append(changedFields, "subdomain")
	}
	if req.CustomDomain != nil {
		tenantUpdate.CustomDomain = req.CustomDomain
		changedFields = append(changedFields, "custom_domain")
	}
	if req.LogoUrl != nil {
		tenantUpdate.LogoURL = req.LogoUrl
		changedFields = append(changedFields, "logo_url")
	}
	if req.PrimaryColor != nil {
		tenantUpdate.PrimaryColor = req.PrimaryColor
		changedFields = append(changedFields, "primary_color")
	}
	if req.SecondaryColor != nil {
		tenantUpdate.SecondaryColor = req.SecondaryColor
		changedFields = append(changedFields, "secondary_color")
	}
	if req.DeploymentModel != nil {
		deploymentModel := strings.TrimSpace(*req.DeploymentModel)
		tenantUpdate.DeploymentModel = &deploymentModel
		changedFields = append(changedFields, "deployment_model")
	}
	if req.IsActive != nil {
		tenantUpdate.IsActive = req.IsActive
		changedFields = append(changedFields, "is_active")
	}
	if req.MonitoringEnabled != nil {
		tenantUpdate.MonitoringEnabled = req.MonitoringEnabled
		changedFields = append(changedFields, "monitoring_enabled")
	}

	if len(changedFields) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no fields to update")
	}

	// Wrap the tenant UPDATE and its outbox emits in one transaction so a
	// crash between mutation and emit can't leave the row updated without
	// the corresponding service-event durable.
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		queries := quartermasterdb.New(tx)
		previousCustomDomain, previousSubdomain = sql.NullString{}, sql.NullString{}

		// Read previous values FOR UPDATE inside the tx so concurrent updates to
		// the same tenant serialize. Reading the previous subdomain before the
		// transaction (and without a lock) would let a concurrent a->b and a->c
		// race both observe "a", enqueuing a retire only for "a" and orphaning
		// the intermediate label.
		if req.CustomDomain != nil || req.Subdomain != nil {
			previous, scanErr := queries.LockTenantPreviousValues(ctx, tenantID)
			if scanErr == nil {
				previousCustomDomain, previousSubdomain = previous.CustomDomain, previous.Subdomain
			}
			if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				return txStatusErrorf(scanErr, codes.Internal, "previous-value lookup: %v", scanErr)
			}
		}

		rows, err := queries.UpdateTenantFields(ctx, tenantID, tenantUpdate)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to update tenant: %v", err)
		}

		if rows == 0 {
			return status.Error(codes.NotFound, "tenant not found")
		}

		if len(changedFields) > 0 {
			if enqErr := s.emitTenantEventTx(ctx, tx, eventTenantUpdated, tenantID, userID, changedFields, nil); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_updated: %v", enqErr)
			}
		}
		// Custom-domain lifecycle hand-off is durable: enqueue the desired
		// Navigator action inside the same tx as the tenants UPDATE so a
		// Navigator outage cannot leave QM saying the tenant has a custom
		// domain while Navigator has no verification/cert lifecycle row. Free
		// tenants still skip; the drain worker will replay until Navigator
		// accepts. Tear-down of an old domain rides the outbox too so it never
		// stays mounted on Navigator after QM clears it.
		if req.CustomDomain != nil {
			if enqErr := s.enqueueCustomDomainTransition(ctx, tx, tenantID, previousCustomDomain.String, strings.TrimSpace(*req.CustomDomain)); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue navigator custom-domain transition: %v", enqErr)
			}
		} else if req.IsActive != nil {
			if enqErr := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue navigator custom-domain desired state: %v", enqErr)
			}
		}

		// Enqueue the desired Navigator alias action(s) in the same tx so a
		// Navigator outage can't lose the intent. On a rename the old label is
		// retired so its Bunny records are cleared (Navigator overwrites the alias
		// label in place and keeps no memory of the old one).
		if req.Subdomain != nil {
			if enqErr := s.enqueueTenantAliasForSubdomainUpdate(ctx, tx, tenantID, previousSubdomain.String, *req.Subdomain); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias subdomain change: %v", enqErr)
			}
		} else if req.IsActive != nil {
			downgrade := req.IsActive != nil && !*req.IsActive
			if enqErr := s.enqueueTenantAliasForTierChange(ctx, tx, tenantID, downgrade); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias tier change: %v", enqErr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit tenant update")
	}

	// Fetch updated tenant
	resp, err := s.GetTenant(ctx, &quartermasterpb.GetTenantRequest{TenantId: tenantID})
	if err != nil {
		return nil, err
	}
	return resp.Tenant, nil
}

// ApplyTenantBillingEntitlements materializes Purser's effective DNS grants.
// The observed timestamp is captured by Purser before reading its authority
// tables; an older concurrent apply therefore cannot overwrite newer state.
func (s *QuartermasterServer) ApplyTenantBillingEntitlements(ctx context.Context, req *quartermasterpb.ApplyTenantBillingEntitlementsRequest) (*quartermasterpb.ApplyTenantBillingEntitlementsResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ApplyTenantBillingEntitlements requires service token auth")
	}
	tenantID := strings.TrimSpace(req.GetTenantId())
	tier := strings.TrimSpace(req.GetDeploymentTier())
	if tenantID == "" || tier == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and deployment_tier required")
	}
	if req.GetObservedAt() == nil || req.GetObservedAt().CheckValid() != nil {
		return nil, status.Error(codes.InvalidArgument, "valid observed_at required")
	}
	observedAt := req.GetObservedAt().AsTime().UTC()
	if observedAt.After(time.Now().UTC().Add(5 * time.Minute)) {
		return nil, status.Error(codes.InvalidArgument, "observed_at is too far in the future")
	}

	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		queries := quartermasterdb.New(tx)
		previous, err := queries.LockTenantBillingEntitlements(ctx, tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "tenant not found")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "lock tenant billing entitlements: %v", err)
		}
		if observedAt.Before(previous.BillingEntitlementsObservedAt) {
			return errStaleBillingEntitlementObservation
		}

		changed := !previous.DeploymentTier.Valid || previous.DeploymentTier.String != tier ||
			previous.CustomSubdomainEnabled != req.GetCustomSubdomainEnabled() ||
			previous.CustomDomainEnabled != req.GetCustomDomainEnabled()
		rows, err := queries.ApplyTenantBillingEntitlements(ctx, quartermasterdb.ApplyTenantBillingEntitlementsParams{
			TenantID:               tenantID,
			DeploymentTier:         validString(tier),
			CustomSubdomainEnabled: req.GetCustomSubdomainEnabled(),
			CustomDomainEnabled:    req.GetCustomDomainEnabled(),
			ObservedAt:             observedAt,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "apply tenant billing entitlements: %v", err)
		}
		if rows == 0 {
			return status.Error(codes.Internal, "apply tenant billing entitlements: locked tenant row was not updated")
		}
		if changed {
			if req.GetCustomSubdomainEnabled() {
				if err := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true); err != nil {
					return txStatusErrorf(err, codes.Internal, "enqueue entitled tenant alias: %v", err)
				}
			} else if err := s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, ""); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue tenant alias removal: %v", err)
			}
			if err := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue custom-domain desired state: %v", err)
			}
			fields := []string{"deployment_tier", "custom_subdomain_enabled", "custom_domain_enabled"}
			if err := s.emitTenantEventTx(ctx, tx, eventTenantUpdated, tenantID, middleware.GetUserID(ctx), fields, nil); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue billing entitlement update: %v", err)
			}
		}
		return nil
	})
	if errors.Is(err, errStaleBillingEntitlementObservation) {
		if s.metrics != nil && s.metrics.BillingEntitlementStale != nil {
			s.metrics.BillingEntitlementStale.WithLabelValues().Inc()
		}
		return &quartermasterpb.ApplyTenantBillingEntitlementsResponse{Applied: false}, nil
	}
	if err != nil {
		return nil, retryableTxStatus(err, "commit billing entitlements")
	}
	return &quartermasterpb.ApplyTenantBillingEntitlementsResponse{Applied: true}, nil
}

// errStaleBillingEntitlementObservation rolls back an apply whose observed_at
// predates the stored observation; the caller reports Applied=false.
var errStaleBillingEntitlementObservation = errors.New("stale billing entitlement observation")

// CompleteTenantDNSEntitlementHandoff records an immutable receipt after
// Purser completes an error-free full subscription sweep. The v0.3.0
// compatibility migration refuses to close legacy DNS grants without it.
func (s *QuartermasterServer) CompleteTenantDNSEntitlementHandoff(ctx context.Context, req *quartermasterpb.CompleteTenantDNSEntitlementHandoffRequest) (*quartermasterpb.CompleteTenantDNSEntitlementHandoffResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "CompleteTenantDNSEntitlementHandoff requires service token auth")
	}
	if req.GetSubscriptionCount() < 0 {
		return nil, status.Error(codes.InvalidArgument, "subscription_count cannot be negative")
	}
	recorded, err := quartermasterdb.New(s.db).HasBillingEntitlementHandoff(ctx, tenantDNSEntitlementHandoffKey)
	if err != nil {
		return nil, tenantDNSEntitlementHandoffDatabaseError("read DNS entitlement handoff", err)
	}
	if recorded {
		return &quartermasterpb.CompleteTenantDNSEntitlementHandoffResponse{Recorded: true}, nil
	}
	// A serializable snapshot proves there are no legacy unobserved tenants. The
	// caller's paged count is deliberately not an equality fence: a tenant created
	// above its descending cursor is already observed and fail-closed, and must not
	// prevent the immutable handoff from completing.
	txErr := database.WithRetryablePostgresTx(ctx, s.db, &sql.TxOptions{Isolation: sql.LevelSerializable}, func(tx *sql.Tx) error {
		queries := quartermasterdb.New(tx)
		census, err := queries.GetTenantBillingEntitlementCensus(ctx)
		if err != nil {
			return &handoffDatabaseError{operation: "read tenant entitlement census", err: err}
		}
		if census.UnobservedCount != 0 {
			return status.Errorf(codes.FailedPrecondition,
				"DNS entitlement handoff census incomplete: observed_by_sweep=%d tenants=%d unobserved=%d",
				req.GetSubscriptionCount(), census.TenantCount, census.UnobservedCount)
		}
		rows, err := queries.CompleteBillingEntitlementHandoff(ctx, quartermasterdb.CompleteBillingEntitlementHandoffParams{
			HandoffKey: tenantDNSEntitlementHandoffKey, SubscriptionCount: census.TenantCount,
		})
		if err != nil {
			return &handoffDatabaseError{operation: "record DNS entitlement handoff", err: err}
		}
		if rows < 0 || rows > 1 {
			return status.Errorf(codes.Internal, "record DNS entitlement handoff: unexpected rows=%d", rows)
		}
		return nil
	})
	if txErr != nil {
		if opErr, ok := errors.AsType[*handoffDatabaseError](txErr); ok {
			return nil, tenantDNSEntitlementHandoffDatabaseError(opErr.operation, opErr.err)
		}
		if _, ok := status.FromError(txErr); ok {
			return nil, txErr
		}
		return nil, tenantDNSEntitlementHandoffDatabaseError("commit DNS entitlement handoff", txErr)
	}
	// A zero row count means this immutable receipt already exists. Successful
	// commit confirms both first-write and idempotent replay.
	return &quartermasterpb.CompleteTenantDNSEntitlementHandoffResponse{Recorded: true}, nil
}

// handoffDatabaseError keeps the raw driver error visible to the retry helper
// (so SQLSTATE 40001 replays the serializable transaction) while carrying the
// operation name used for the final gRPC status.
type handoffDatabaseError struct {
	operation string
	err       error
}

func (e *handoffDatabaseError) Error() string { return e.operation + ": " + e.err.Error() }

func (e *handoffDatabaseError) Unwrap() error { return e.err }

func tenantDNSEntitlementHandoffDatabaseError(operation string, err error) error {
	if database.IsRetryablePostgresError(err) {
		return status.Errorf(codes.Aborted, "%s: retry transaction", operation)
	}
	return status.Errorf(codes.Internal, "%s: %v", operation, err)
}

// retryableTxStatus maps an error returned by database.WithRetryablePostgresTx
// to a gRPC status. Callback failures already carry a status and pass through.
// Cancellation, including while backing off between attempts, keeps its context
// code. Begin and commit failures arrive as raw driver errors and are reported as
// Internal, naming the transaction without claiming which of the two failed.
func retryableTxStatus(err error, operation string) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	label := strings.TrimPrefix(strings.TrimPrefix(operation, "failed to "), "commit")
	label = strings.TrimSpace(label)
	if label == "" {
		return status.Errorf(codes.Internal, "transaction failed: %v", err)
	}
	return status.Errorf(codes.Internal, "%s transaction failed: %v", label, err)
}

// txStatusError is a gRPC status whose database cause stays reachable through
// Unwrap, so database.IsRetryablePostgresError can classify a statement-level
// 40001/40P01 inside a retryable transaction callback while status.FromError
// still reports the original code and message.
type txStatusError struct {
	st    *status.Status
	cause error
}

func (e *txStatusError) Error() string              { return e.st.Err().Error() }
func (e *txStatusError) GRPCStatus() *status.Status { return e.st }
func (e *txStatusError) Unwrap() error              { return e.cause }

func txStatusErrorf(cause error, code codes.Code, format string, args ...any) error {
	return &txStatusError{st: status.Newf(code, format, args...), cause: cause}
}

// enqueueCustomDomainTransition writes the desired Navigator action(s) into
// quartermaster.navigator_custom_domain_outbox inside the caller's
// transaction. Tear-down of the previous domain runs whenever the value
// changes, independent of plan tier (so an expired-to-free tenant still
// gets the old Navigator state unwound). Ensure runs only when the new
// domain is non-empty and current explicit entitlement/tenant/access state
// says it should be served.
func (s *QuartermasterServer) enqueueCustomDomainTransition(ctx context.Context, tx *sql.Tx, tenantID, previousDomain, newDomain string) error {
	eligibility, err := quartermasterdb.New(tx).GetTenantCustomDomainEligibility(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("lookup custom-domain transition eligibility: %w", err)
	}
	if !billingEntitlementsObserved(eligibility.BillingEntitlementsObservedAt) {
		return nil
	}
	previousDomain = strings.TrimSpace(previousDomain)
	newDomain = strings.TrimSpace(newDomain)
	if previousDomain != "" && previousDomain != newDomain {
		if _, err := s.EnqueueNavigatorCustomDomainTx(ctx, tx, tenantID, previousDomain, "remove"); err != nil {
			return fmt.Errorf("enqueue remove: %w", err)
		}
	}
	if newDomain == "" {
		return nil
	}
	return s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID)
}

func (s *QuartermasterServer) enqueueCustomDomainDesiredStateTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	row, err := quartermasterdb.New(tx).GetTenantCustomDomainEligibility(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("lookup custom-domain eligibility: %w", err)
	}
	eligibility := customDomainEligibility(row)
	if !eligibility.EntitlementsObserved {
		return nil
	}
	domain := strings.TrimSpace(row.CustomDomain.String)
	if domain == "" {
		return nil
	}
	action := "remove"
	if eligibility.customDomain() {
		action = "ensure"
	}
	if _, err := s.EnqueueNavigatorCustomDomainTx(ctx, tx, tenantID, domain, action); err != nil {
		return fmt.Errorf("enqueue %s: %w", action, err)
	}
	return nil
}

// enqueueTenantAliasEnsureTx enqueues a durable Navigator ensure for the
// tenant's subdomain alias inside the caller's tx — but only when Purser has
// observed an enabled custom-subdomain entitlement, the tenant is active, and
// it holds at least one active cluster subscription. This is the same condition the
// backstop reconciler uses, so
// ensure never creates an alias the backstop would then reap. The resolved
// decision rides the row, so the drain worker never re-derives it. When
// eligible but missing a subdomain and generateIfMissing is set, a DNS-safe
// label is generated and persisted first. The tenant row is locked FOR UPDATE
// so concurrent generators serialize.
func (s *QuartermasterServer) enqueueTenantAliasEnsureTx(ctx context.Context, tx *sql.Tx, tenantID string, generateIfMissing bool) error {
	queries := quartermasterdb.New(tx)
	row, err := queries.LockTenantAliasEligibility(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("lookup tenant for alias ensure: %w", err)
	}
	if !row.IsActive.Valid {
		return fmt.Errorf("lookup tenant for alias ensure: eligibility fields are NULL")
	}
	eligibility := aliasEligibility(row)
	if !eligibility.EntitlementsObserved {
		return nil
	}
	if !eligibility.customSubdomain() {
		return nil // not eligible for an alias (matches the backstop's "want")
	}
	label := strings.TrimSpace(row.Subdomain.String)
	if label == "" {
		if !generateIfMissing {
			return nil
		}
		generated, genErr := s.generateAvailableTenantSubdomain(ctx, row.Name)
		if genErr != nil {
			return fmt.Errorf("generate subdomain: %w", genErr)
		}
		if err := queries.SetGeneratedTenantSubdomain(ctx, quartermasterdb.SetGeneratedTenantSubdomainParams{
			Subdomain: validString(generated), TenantID: tenantID,
		}); err != nil {
			return fmt.Errorf("persist generated subdomain: %w", err)
		}
		label = generated
	}
	if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, label, "ensure", "", ""); err != nil {
		return fmt.Errorf("enqueue ensure: %w", err)
	}
	return nil
}

// enqueueTenantAliasDesiredStateTx converts current tenant entitlement and
// active-cluster state into one durable ensure/remove decision. Cluster
// lifecycle transitions use it so losing the final active cluster removes an
// existing alias rather than merely skipping a new ensure.
func (s *QuartermasterServer) enqueueTenantAliasDesiredStateTx(ctx context.Context, tx *sql.Tx, tenantID string) error {
	row, err := quartermasterdb.New(tx).LockTenantAliasEligibility(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("lookup tenant alias desired state: %w", err)
	}
	if !row.IsActive.Valid {
		return errors.New("lookup tenant alias desired state: eligibility fields are NULL")
	}
	eligibility := aliasEligibility(row)
	if !eligibility.EntitlementsObserved {
		return nil
	}
	if !eligibility.customSubdomain() {
		return s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, strings.TrimSpace(row.Subdomain.String))
	}
	return s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true)
}

// enqueueTenantAliasClusterEnsureTx records one ordered positive cluster
// authority decision beside the access mutation that created it. Navigator
// fences it against remove_cluster using this outbox row's sequence.
func (s *QuartermasterServer) enqueueTenantAliasClusterEnsureTx(ctx context.Context, tx *sql.Tx, tenantID, clusterID string) error {
	if strings.TrimSpace(clusterID) == "" {
		return errors.New("cluster_id required for tenant alias cluster ensure")
	}
	if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, "", "ensure_cluster", clusterID, "cluster_access_active"); err != nil {
		return fmt.Errorf("enqueue cluster ensure: %w", err)
	}
	return s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID)
}

// enqueueTenantAliasRemoveTx enqueues a durable full alias teardown (current
// label + intent row). auditSubdomain is recorded for traceability only;
// Navigator tears down whatever active label it holds.
func (s *QuartermasterServer) enqueueTenantAliasRemoveTx(ctx context.Context, tx *sql.Tx, tenantID, auditSubdomain string) error {
	if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, auditSubdomain, "remove", "", ""); err != nil {
		return fmt.Errorf("enqueue remove: %w", err)
	}
	return nil
}

// enqueueTenantAliasRetireTx enqueues a durable retirement of one old label
// (the rename source). Navigator clears that label's records without touching
// the active alias.
func (s *QuartermasterServer) enqueueTenantAliasRetireTx(ctx context.Context, tx *sql.Tx, tenantID, label string) error {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil
	}
	if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, label, "retire", "", ""); err != nil {
		return fmt.Errorf("enqueue retire: %w", err)
	}
	return nil
}

// tenantHasPaidClusterAccessTx reports whether the tenant still warrants an
// alias: its billing entitlement is observed and enabled, it is active, and it
// holds at least one active cluster subscription. A downgrade/deactivation only tears the
// alias down when this is false — a tenant can keep the alias via another
// paid cluster. The tenant's own is_active is part of the gate so
// deactivating a tenant tears the alias down even while paid cluster-access
// rows linger.
func (s *QuartermasterServer) tenantHasPaidClusterAccessTx(ctx context.Context, tx *sql.Tx, tenantID string) (bool, bool, error) {
	row, err := quartermasterdb.New(tx).TenantHasPaidClusterAccess(ctx, tenantID)
	return row.HasPaidClusterAccess, row.EntitlementsObserved, err
}

func billingEntitlementsObserved(observedAt time.Time) bool {
	return !observedAt.Equal(time.Unix(0, 0).UTC())
}

// enqueueTenantAliasForSubdomainChange enqueues the durable Navigator alias
// actions for a subdomain field change. Clearing the label tears the alias
// down; a rename retires the old label (so its records are cleared) and
// ensures the new one. retire is enqueued before ensure so it gets the lower
// BIGSERIAL seq and the worker dispatches it first.
func (s *QuartermasterServer) enqueueTenantAliasForSubdomainChange(ctx context.Context, tx *sql.Tx, tenantID, prevSubdomain, newSubdomain string) error {
	prevSubdomain = strings.TrimSpace(prevSubdomain)
	newSubdomain = strings.ToLower(strings.TrimSpace(newSubdomain))
	if newSubdomain == "" {
		// Subdomain cleared → tear the alias down entirely.
		return s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, prevSubdomain)
	}
	if prevSubdomain != "" && prevSubdomain != newSubdomain {
		if err := s.enqueueTenantAliasRetireTx(ctx, tx, tenantID, prevSubdomain); err != nil {
			return err
		}
	}
	return s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, false)
}

// enqueueTenantAliasForSubdomainUpdate handles a subdomain-field update after
// the tenant row mutation has landed in the caller's tx. If that same update
// made the tenant ineligible for aliases, enqueue a full remove instead of a
// rename; otherwise Navigator would keep its active alias row.
func (s *QuartermasterServer) enqueueTenantAliasForSubdomainUpdate(ctx context.Context, tx *sql.Tx, tenantID, prevSubdomain, newSubdomain string) error {
	hasPaid, observed, err := s.tenantHasPaidClusterAccessTx(ctx, tx, tenantID)
	if err != nil {
		return fmt.Errorf("check paid cluster access: %w", err)
	}
	if !observed {
		return nil
	}
	if !hasPaid {
		return s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, prevSubdomain)
	}
	return s.enqueueTenantAliasForSubdomainChange(ctx, tx, tenantID, prevSubdomain, newSubdomain)
}

// enqueueTenantAliasForTierChange enqueues alias intent for a tier/active
// change with no subdomain change. A downgrade tears the alias down only when
// no paid cluster access remains; otherwise it (re-)ensures the current label.
func (s *QuartermasterServer) enqueueTenantAliasForTierChange(ctx context.Context, tx *sql.Tx, tenantID string, downgrade bool) error {
	if downgrade {
		hasPaid, observed, err := s.tenantHasPaidClusterAccessTx(ctx, tx, tenantID)
		if err != nil {
			return fmt.Errorf("check paid cluster access: %w", err)
		}
		if !observed {
			return nil
		}
		if !hasPaid {
			return s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, "")
		}
		return nil
	}
	return s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true)
}

// DeleteTenant soft deletes a tenant
func (s *QuartermasterServer) DeleteTenant(ctx context.Context, req *quartermasterpb.DeleteTenantRequest) (*emptypb.Empty, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageTenantSettings); err != nil {
		return nil, err
	}

	userID := middleware.GetUserID(ctx)

	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		queries := quartermasterdb.New(tx)

		var previousCustomDomain sql.NullString
		var previousSubdomain sql.NullString
		// FOR UPDATE locks the tenant row so a concurrent UpdateTenant cannot
		// commit a new custom_domain/ensure between this read and the teardown
		// enqueue below — otherwise delete would tear down the stale domain only.
		previous, scanErr := queries.LockActiveTenantDomains(ctx, tenantID)
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "tenant not found")
			}
			return txStatusErrorf(scanErr, codes.Internal, "lookup tenant domains: %v", scanErr)
		}
		previousCustomDomain, previousSubdomain = previous.CustomDomain, previous.Subdomain

		rows, err := queries.DeactivateTenant(ctx, tenantID)
		if err != nil {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to delete tenant")
			return txStatusErrorf(err, codes.Internal, "failed to delete tenant: %v", err)
		}

		if rows == 0 {
			return status.Error(codes.NotFound, "tenant not found")
		}

		if previousCustomDomain.Valid && strings.TrimSpace(previousCustomDomain.String) != "" {
			if _, enqErr := s.EnqueueNavigatorCustomDomainTx(ctx, tx, tenantID, previousCustomDomain.String, "remove"); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue navigator custom-domain removal: %v", enqErr)
			}
		}
		// Tear the platform alias down too — the tenant is gone.
		if enqErr := s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, strings.TrimSpace(previousSubdomain.String)); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue navigator tenant-alias removal: %v", enqErr)
		}
		if enqErr := s.emitTenantEventTx(ctx, tx, eventTenantDeleted, tenantID, userID, nil, nil); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_deleted: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit tenant delete")
	}

	s.logger.WithField("tenant_id", tenantID).Info("Deleted tenant successfully")
	return &emptypb.Empty{}, nil
}

// GetTenantCluster returns cluster/deployment info for a tenant
func (s *QuartermasterServer) GetTenantCluster(ctx context.Context, req *quartermasterpb.GetTenantClusterRequest) (*quartermasterpb.GetTenantResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionReadPrivateInfrastructure); err != nil {
		return nil, err
	}

	row, err := quartermasterdb.New(s.db).GetActiveTenantClusterRecord(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "tenant not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !row.PrimaryColor.Valid || !row.SecondaryColor.Valid || !row.DeploymentTier.Valid ||
		!row.DeploymentModel.Valid || !row.IsActive.Valid || !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return nil, status.Error(codes.Internal, "database error: tenant has NULL required fields")
	}
	tenant := quartermasterpb.Tenant{
		Id: row.ID, Name: row.Name, PrimaryColor: row.PrimaryColor.String,
		SecondaryColor: row.SecondaryColor.String, DeploymentTier: row.DeploymentTier.String,
		CustomSubdomainEnabled: row.CustomSubdomainEnabled, CustomDomainEnabled: row.CustomDomainEnabled,
		DeploymentModel: row.DeploymentModel.String, KafkaBrokers: row.KafkaBrokers,
		IsActive: row.IsActive.Bool, MonitoringEnabled: row.MonitoringEnabled,
		CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
	}

	if row.Subdomain.Valid {
		tenant.Subdomain = &row.Subdomain.String
	}
	if row.CustomDomain.Valid {
		tenant.CustomDomain = &row.CustomDomain.String
	}
	if row.LogoUrl.Valid {
		tenant.LogoUrl = &row.LogoUrl.String
	}
	if row.PrimaryClusterID.Valid {
		tenant.PrimaryClusterId = &row.PrimaryClusterID.String
	}
	if row.OfficialClusterID.Valid {
		tenant.OfficialClusterId = &row.OfficialClusterID.String
	}
	if row.KafkaTopicPrefix.Valid {
		tenant.KafkaTopicPrefix = &row.KafkaTopicPrefix.String
	}
	if row.DatabaseUrl.Valid {
		tenant.DatabaseUrl = &row.DatabaseUrl.String
	}

	return &quartermasterpb.GetTenantResponse{Tenant: &tenant}, nil
}

// UpdateTenantCluster updates the cluster routing info for a tenant
func (s *QuartermasterServer) UpdateTenantCluster(ctx context.Context, req *quartermasterpb.UpdateTenantClusterRequest) (*emptypb.Empty, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageTenantSettings); err != nil {
		return nil, err
	}
	if ctxkeys.GetAuthType(ctx) != "service" && req.DeploymentModel != nil {
		return nil, status.Error(codes.PermissionDenied, "deployment_model is service managed")
	}

	userID := middleware.GetUserID(ctx)
	changedFields := []string{}
	queries := quartermasterdb.New(s.db)
	var previousClusterID sql.NullString
	if req.PrimaryClusterId != nil {
		var previousErr error
		previousClusterID, previousErr = queries.GetTenantPrimaryClusterID(ctx, tenantID)
		if previousErr != nil && !errors.Is(previousErr, sql.ErrNoRows) {
			return nil, status.Errorf(codes.Internal, "failed to read current tenant cluster: %v", previousErr)
		}
	}

	if req.PrimaryClusterId != nil {
		newClusterID := strings.TrimSpace(*req.PrimaryClusterId)
		if newClusterID != "" {
			exists, err := queries.TenantHasActiveClusterAccess(ctx, quartermasterdb.TenantHasActiveClusterAccessParams{
				TenantID: tenantID, ClusterID: newClusterID,
			})
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to verify cluster subscription: %v", err)
			}
			if !exists {
				return nil, status.Error(codes.FailedPrecondition, "cluster is not an active subscription for this tenant")
			}

			clusterType, err := queries.GetInfrastructureClusterType(ctx, newClusterID)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to look up cluster type: %v", err)
			}
			if !models.ClusterTypeCanBePreferred(clusterType) {
				return nil, status.Error(codes.FailedPrecondition, "only edge clusters can be set as preferred")
			}
		}
	}

	if req.PrimaryClusterId != nil {
		changedFields = append(changedFields, "primary_cluster_id")
	}
	if req.DeploymentModel != nil {
		changedFields = append(changedFields, "deployment_model")
	}

	if len(changedFields) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no fields to update")
	}

	// Mutation + outbox emits ride in one tx so a crash between them can't
	// leave the cluster assignment durable without the corresponding event.
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		var rows int64
		var err error
		switch {
		case req.PrimaryClusterId != nil && req.DeploymentModel != nil:
			rows, err = txQueries.UpdateTenantClusterAndDeploymentModel(ctx, quartermasterdb.UpdateTenantClusterAndDeploymentModelParams{
				PrimaryClusterID: validString(*req.PrimaryClusterId), DeploymentModel: validString(*req.DeploymentModel), TenantID: tenantID,
			})
		case req.PrimaryClusterId != nil:
			rows, err = txQueries.UpdateTenantPrimaryCluster(ctx, quartermasterdb.UpdateTenantPrimaryClusterParams{
				PrimaryClusterID: validString(*req.PrimaryClusterId), TenantID: tenantID,
			})
		default:
			rows, err = txQueries.UpdateTenantDeploymentModel(ctx, quartermasterdb.UpdateTenantDeploymentModelParams{
				DeploymentModel: validString(*req.DeploymentModel), TenantID: tenantID,
			})
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to update tenant cluster: %v", err)
		}

		if rows == 0 {
			return status.Error(codes.NotFound, "tenant not found")
		}

		if len(changedFields) > 0 {
			if enqErr := s.emitTenantEventTx(ctx, tx, eventTenantUpdated, tenantID, userID, changedFields, nil); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_updated: %v", enqErr)
			}
		}
		if req.PrimaryClusterId != nil {
			newCluster := strings.TrimSpace(*req.PrimaryClusterId)
			if newCluster != "" && (!previousClusterID.Valid || previousClusterID.String != newCluster) {
				if enqErr := s.emitClusterEventTx(ctx, tx, eventTenantClusterAssigned, tenantID, userID, newCluster, "cluster", newCluster, "", "", ""); enqErr != nil {
					return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_cluster_assigned: %v", enqErr)
				}
			} else if newCluster == "" && previousClusterID.Valid {
				if enqErr := s.emitClusterEventTx(ctx, tx, eventTenantClusterUnassigned, tenantID, userID, previousClusterID.String, "cluster", previousClusterID.String, "", "", ""); enqErr != nil {
					return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_cluster_unassigned: %v", enqErr)
				}
			}
		}
		if req.PrimaryClusterId != nil {
			if err := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, false); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue tenant alias after routing change: %v", err)
			}
			if err := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue custom domain after routing change: %v", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit tenant cluster update")
	}

	s.logger.WithField("tenant_id", tenantID).Info("Updated tenant cluster successfully")
	return &emptypb.Empty{}, nil
}

// GetTenantsBatch retrieves multiple tenants by IDs
func (s *QuartermasterServer) GetTenantsBatch(ctx context.Context, req *quartermasterpb.GetTenantsBatchRequest) (*quartermasterpb.ListTenantsResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "GetTenantsBatch"); err != nil {
		return nil, err
	}
	tenantIDs := req.GetTenantIds()
	if len(tenantIDs) == 0 {
		return nil, status.Error(codes.InvalidArgument, "tenant_ids required")
	}

	rows, err := quartermasterdb.New(s.db).ListActiveTenantsByIDs(ctx, tenantIDs)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var tenants []*quartermasterpb.Tenant
	for _, row := range rows {
		if !row.PrimaryColor.Valid || !row.SecondaryColor.Valid || !row.DeploymentTier.Valid || !row.DeploymentModel.Valid ||
			!row.IsActive.Valid || !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
			return nil, status.Error(codes.Internal, "scan error: tenant has NULL required fields")
		}
		tenant := quartermasterpb.Tenant{
			Id: row.ID, Name: row.Name, PrimaryColor: row.PrimaryColor.String, SecondaryColor: row.SecondaryColor.String,
			DeploymentTier: row.DeploymentTier.String, DeploymentModel: row.DeploymentModel.String,
			CustomSubdomainEnabled: row.CustomSubdomainEnabled, CustomDomainEnabled: row.CustomDomainEnabled,
			KafkaBrokers: row.KafkaBrokers, IsActive: row.IsActive.Bool, MonitoringEnabled: row.MonitoringEnabled,
			CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		}
		if row.Subdomain.Valid {
			tenant.Subdomain = &row.Subdomain.String
		}
		if row.CustomDomain.Valid {
			tenant.CustomDomain = &row.CustomDomain.String
		}
		if row.LogoUrl.Valid {
			tenant.LogoUrl = &row.LogoUrl.String
		}
		if row.PrimaryClusterID.Valid {
			tenant.PrimaryClusterId = &row.PrimaryClusterID.String
		}
		if row.OfficialClusterID.Valid {
			tenant.OfficialClusterId = &row.OfficialClusterID.String
		}
		if row.KafkaTopicPrefix.Valid {
			tenant.KafkaTopicPrefix = &row.KafkaTopicPrefix.String
		}
		if row.DatabaseUrl.Valid {
			tenant.DatabaseUrl = &row.DatabaseUrl.String
		}
		tenants = append(tenants, &tenant)
	}

	return &quartermasterpb.ListTenantsResponse{Tenants: tenants}, nil
}

// GetTenantsByCluster retrieves all tenants assigned to a specific cluster
func (s *QuartermasterServer) GetTenantsByCluster(ctx context.Context, req *quartermasterpb.GetTenantsByClusterRequest) (*quartermasterpb.GetTenantsByClusterResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "GetTenantsByCluster"); err != nil {
		return nil, err
	}
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	// Limit-only pagination: cursor params are rejected loudly rather than
	// silently returning the first page forever, and the limit clamps to the
	// same ceiling the keyset-paginated list endpoints use.
	limit := int32(100)
	if p := req.GetPagination(); p != nil {
		if p.GetAfter() != "" || p.GetBefore() != "" || p.GetLast() > 0 {
			return nil, status.Error(codes.InvalidArgument, "GetTenantsByCluster supports first-page limits only (after/before/last are not implemented)")
		}
		if p.GetFirst() > 0 {
			limit = min(p.GetFirst(), int32(pagination.MaxLimit))
		}
	}
	// DISTINCT runs in the inner query so a tenant with multiple assignment
	// rows neither duplicates nor inflates the windowed total_count.
	rows, err := quartermasterdb.New(s.db).ListActiveTenantsByCluster(ctx, quartermasterdb.ListActiveTenantsByClusterParams{
		ClusterID: validString(clusterID), ResultLimit: limit,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var tenants []*quartermasterpb.Tenant
	var totalCount int32
	for _, row := range rows {
		if !row.PrimaryColor.Valid || !row.SecondaryColor.Valid || !row.DeploymentTier.Valid || !row.DeploymentModel.Valid ||
			!row.IsActive.Valid || !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
			return nil, status.Error(codes.Internal, "scan error: tenant has NULL required fields")
		}
		totalCount = int32(row.TotalCount)
		tenant := quartermasterpb.Tenant{
			Id: row.ID, Name: row.Name, PrimaryColor: row.PrimaryColor.String, SecondaryColor: row.SecondaryColor.String,
			DeploymentTier: row.DeploymentTier.String, DeploymentModel: row.DeploymentModel.String,
			CustomSubdomainEnabled: row.CustomSubdomainEnabled, CustomDomainEnabled: row.CustomDomainEnabled,
			KafkaBrokers: row.KafkaBrokers, IsActive: row.IsActive.Bool, MonitoringEnabled: row.MonitoringEnabled,
			CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		}
		if row.OfficialClusterID.Valid {
			tenant.OfficialClusterId = &row.OfficialClusterID.String
		}
		if row.Subdomain.Valid {
			tenant.Subdomain = &row.Subdomain.String
		}
		if row.CustomDomain.Valid {
			tenant.CustomDomain = &row.CustomDomain.String
		}
		if row.LogoUrl.Valid {
			tenant.LogoUrl = &row.LogoUrl.String
		}
		if row.PrimaryClusterID.Valid {
			tenant.PrimaryClusterId = &row.PrimaryClusterID.String
		}
		if row.KafkaTopicPrefix.Valid {
			tenant.KafkaTopicPrefix = &row.KafkaTopicPrefix.String
		}
		if row.DatabaseUrl.Valid {
			tenant.DatabaseUrl = &row.DatabaseUrl.String
		}
		tenants = append(tenants, &tenant)
	}

	return &quartermasterpb.GetTenantsByClusterResponse{
		ClusterId: clusterID,
		Tenants:   tenants,
		Pagination: &commonpb.CursorPaginationResponse{
			TotalCount:  totalCount,
			HasNextPage: totalCount > int32(len(tenants)),
		},
	}, nil
}

// activeClusterSlugs returns the slug values of all active clusters so
// they can be excluded from the tenant subdomain namespace. Errors are
// swallowed: on failure we return an empty list rather than blocking
// tenant signups. Static reserved labels still apply via
// dns.IsReservedTenantSlug.
func (s *QuartermasterServer) activeClusterSlugs(ctx context.Context) []string {
	rows, err := quartermasterdb.New(s.db).ListActiveClusterSlugs(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, id := range rows {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

const tenantSubdomainLabelMaxLen = 63

func (s *QuartermasterServer) generateAvailableTenantSubdomain(ctx context.Context, name string) (string, error) {
	extraReserved := s.activeClusterSlugs(ctx)
	base := dns.SanitizeLabel(name)
	if base == "default" || dns.IsReservedTenantSlug(base, extraReserved) {
		base = "tenant"
	}

	for i := 0; i < 100; i++ {
		suffix := "-" + uuid.NewString()[:8]
		candidate := tenantSubdomainCandidate(base, suffix)
		if dns.IsReservedTenantSlug(candidate, extraReserved) {
			continue
		}
		available, err := s.tenantSubdomainAvailable(ctx, candidate)
		if err != nil {
			return "", err
		}
		if available {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no available tenant subdomain for %q", name)
}

func tenantSubdomainCandidate(base, suffix string) string {
	maxBaseLen := tenantSubdomainLabelMaxLen - len(suffix)
	if maxBaseLen < 1 {
		maxBaseLen = 1
	}
	if len(base) > maxBaseLen {
		base = base[:maxBaseLen]
	}
	base = strings.Trim(base, "-")
	if base == "" {
		base = "tenant"
	}
	return base + suffix
}

func (s *QuartermasterServer) tenantSubdomainAvailable(ctx context.Context, candidate string) (bool, error) {
	exists, err := quartermasterdb.New(s.db).TenantSubdomainExists(ctx, validString(candidate))
	if err != nil {
		return false, err
	}
	return !exists, nil
}

// ListAliasedTenantsForCluster returns explicitly entitled tenants with active
// access to the cluster. Used by Foghorn cert refresh to
// know which per-tenant TLS bundles to include in ConfigSeed for edges in
// this cluster. Filters:
//   - tenant_cluster_access.is_active = TRUE
//   - tenants.custom_subdomain_enabled = TRUE
//   - tenants.is_active = TRUE
//   - tenants.subdomain IS NOT NULL and is not the empty string
//
// Cert readiness happens at the caller via Navigator; this method
// returns candidates without crossing service boundaries.
func (s *QuartermasterServer) ListAliasedTenantsForCluster(ctx context.Context, req *quartermasterpb.ListAliasedTenantsForClusterRequest) (*quartermasterpb.ListAliasedTenantsForClusterResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ListAliasedTenantsForCluster requires service token auth")
	}
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	rows, err := quartermasterdb.New(s.db).ListAliasedTenantsForCluster(ctx, clusterID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var out []*quartermasterpb.AliasedTenantRef
	for _, row := range rows {
		if !row.Subdomain.Valid || row.Subdomain.String == "" {
			continue
		}
		out = append(out, &quartermasterpb.AliasedTenantRef{
			TenantId:  row.TenantID,
			Subdomain: row.Subdomain.String,
		})
	}
	return &quartermasterpb.ListAliasedTenantsForClusterResponse{
		ClusterId: clusterID,
		Tenants:   out,
	}, nil
}

// ============================================================================
// CLUSTER SERVICE
// ============================================================================

// GetCluster returns a specific cluster
func (s *QuartermasterServer) GetCluster(ctx context.Context, req *quartermasterpb.GetClusterRequest) (*quartermasterpb.ClusterResponse, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	owner, err := quartermasterdb.New(s.db).GetClusterOwnerAndName(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) {
			return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		return nil, status.Error(codes.NotFound, "cluster not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if authErr := requireOwnedResourceActor(ctx, owner.OwnerTenantID, authz.ActionReadPrivateInfrastructure); authErr != nil {
		return nil, authErr
	}

	cluster, err := s.queryCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.ClusterResponse{Cluster: cluster}, nil
}

// ListClusters returns all clusters with pagination
func (s *QuartermasterServer) ListClusters(ctx context.Context, req *quartermasterpb.ListClustersRequest) (*quartermasterpb.ListClustersResponse, error) {
	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	tenantID := middleware.GetTenantID(ctx)
	ownerTenantID := strings.TrimSpace(req.GetOwnerTenantId())
	publicPlatformOfficialScope := ownerTenantID == "" && req.IsPlatformOfficial != nil && req.GetIsPlatformOfficial()
	publicTopologyScope := ownerTenantID == "" && req.PublicTopology != nil && req.GetPublicTopology()
	if ctxkeys.GetAuthType(ctx) != "service" && tenantID == "" && ownerTenantID == "" && !publicPlatformOfficialScope && !publicTopologyScope {
		return nil, status.Error(codes.Unauthenticated, "tenant identity required")
	}
	if ownerTenantID != "" && ctxkeys.GetAuthType(ctx) != "service" {
		if err := requireTenantResourceActor(ctx, ownerTenantID, authz.ActionReadPrivateInfrastructure); err != nil {
			return nil, err
		}
	}
	if tenantID != "" && ownerTenantID == "" && !publicPlatformOfficialScope && !publicTopologyScope && ctxkeys.GetAuthType(ctx) != "service" {
		if err := requireTenantResourceActor(ctx, tenantID, authz.ActionReadPrivateInfrastructure); err != nil {
			return nil, err
		}
	}
	scope, scopeID := quartermasterdb.ClusterScopeDefault, ""
	switch {
	case ownerTenantID != "":
		scope, scopeID = quartermasterdb.ClusterScopeOwner, ownerTenantID
	case publicPlatformOfficialScope:
		scope = quartermasterdb.ClusterScopePlatform
	case publicTopologyScope:
		scope = quartermasterdb.ClusterScopePublicTopology
	case tenantID != "":
		scope, scopeID = quartermasterdb.ClusterScopeTenant, tenantID
	case ctxkeys.GetAuthType(ctx) == "service":
		scope = quartermasterdb.ClusterScopeService
	}
	filter := quartermasterdb.ClusterListFilter{Scope: scope, ScopeID: scopeID, ClusterID: req.GetClusterId(), ClusterName: req.GetClusterName(),
		ClusterType: req.GetClusterType(), DeploymentModel: req.GetDeploymentModel(), Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if req.IsPlatformOfficial != nil && !publicPlatformOfficialScope {
		filter.IsPlatformOfficial = req.IsPlatformOfficial
	}
	if req.PublicTopology != nil && !publicTopologyScope {
		filter.PublicTopology = req.PublicTopology
	}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}

	var rows []quartermasterdb.ClusterListRow
	var total int32
	if countErr := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		rows, total, queryErr = quartermasterdb.New(s.db).ListClustersPage(ctx, filter)
		return queryErr
	}); countErr != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", countErr)
	}

	var clusters []*quartermasterpb.InfrastructureCluster
	for _, row := range rows {
		cluster := clusterFromListRow(row)
		cluster.DatabaseUrl = nil
		cluster.PeriscopeUrl = nil
		cluster.KafkaBrokers = nil
		clusters = append(clusters, cluster)
	}

	// Detect hasMore and trim results
	hasMore := len(clusters) > params.Limit
	if hasMore {
		clusters = clusters[:params.Limit]
	}

	// Reverse results if backward pagination
	if params.Direction == pagination.Backward && len(clusters) > 0 {
		for i, j := 0, len(clusters)-1; i < j; i, j = i+1, j-1 {
			clusters[i], clusters[j] = clusters[j], clusters[i]
		}
	}

	// Build cursors from results
	var startCursor, endCursor string
	if len(clusters) > 0 {
		first := clusters[0]
		last := clusters[len(clusters)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	// Build response with proper hasNextPage/hasPreviousPage
	resp := &quartermasterpb.ListClustersResponse{
		Clusters: clusters,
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

// CreateCluster creates a new cluster
func (s *QuartermasterServer) CreateCluster(ctx context.Context, req *quartermasterpb.CreateClusterRequest) (*quartermasterpb.ClusterResponse, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	if err := requireServiceOrPlatformOperator(ctx, "CreateCluster"); err != nil {
		return nil, err
	}
	clusterType := strings.TrimSpace(req.GetClusterType())
	if clusterType == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_type required")
	}
	if !models.IsValidClusterType(clusterType) {
		return nil, status.Errorf(codes.InvalidArgument, "cluster_type must be one of [%s], got %q", strings.Join(models.ClusterTypeValues(), ", "), clusterType)
	}

	userID := middleware.GetUserID(ctx)
	// Determine deployment model (default to 'managed')
	deploymentModel := req.GetDeploymentModel()
	if deploymentModel == "" {
		deploymentModel = "managed"
	}

	// Validate owner_tenant_id if provided
	ownerTenantID := ""
	if req.OwnerTenantId != nil && *req.OwnerTenantId != "" {
		ownerTenantID = strings.TrimSpace(*req.OwnerTenantId)
	}

	queries := quartermasterdb.New(s.db)
	if ownerTenantID != "" {
		exists, err := queries.TenantExists(ctx, *req.OwnerTenantId)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to validate owner_tenant_id: %v", err)
		}
		if !exists {
			return nil, status.Error(codes.InvalidArgument, "owner_tenant_id does not exist")
		}
	}

	id := uuid.New().String()
	now := time.Now()

	isPlatformOfficial := false
	if req.IsPlatformOfficial != nil {
		isPlatformOfficial = *req.IsPlatformOfficial
	}

	isDefaultCluster := false
	if req.IsDefaultCluster != nil {
		isDefaultCluster = *req.IsDefaultCluster
	}

	allowPrivatePullSources := false
	if req.AllowPrivatePullSources != nil {
		allowPrivatePullSources = *req.AllowPrivatePullSources
	}
	publicTopology := false
	if req.PublicTopology != nil {
		publicTopology = *req.PublicTopology
	}

	baseURL := dns.NormalizeDomainScope(req.GetBaseUrl())
	foghornCount := req.GetFoghornCount()
	var claimed int64
	// The cluster row, its idle-Foghorn claim, and cluster_created commit
	// together. A cluster without an owner emits a platform-scoped event.
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if ownerTenantID != "" {
			if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, nil, ownerTenantID); suspendedErr != nil {
				return suspendedErr
			}
		}
		if pausedErr := s.refuseDuringEnrollmentPause(ctx, txQueries, "", ownerTenantID); pausedErr != nil {
			return pausedErr
		}
		// At most one cluster can be the default — clear existing before setting.
		if isDefaultCluster {
			if clearErr := txQueries.ClearDefaultCluster(ctx); clearErr != nil {
				return fmt.Errorf("clear existing default cluster: %w", clearErr)
			}
		}
		if createErr := txQueries.CreateInfrastructureCluster(ctx, quartermasterdb.CreateInfrastructureClusterParams{
			ID: id, ClusterID: clusterID, ClusterName: req.GetClusterName(), ClusterType: clusterType,
			DeploymentModel: validString(deploymentModel), OwnerTenantID: ownerTenantID, BaseUrl: baseURL,
			DatabaseUrl: optionalString(req.DatabaseUrl), PeriscopeUrl: optionalString(req.PeriscopeUrl),
			KafkaBrokers: req.GetKafkaBrokers(), MaxConcurrentStreams: validInt32(req.GetMaxConcurrentStreams()),
			MaxConcurrentViewers: validInt32(req.GetMaxConcurrentViewers()),
			IsPlatformOfficial:   validBool(isPlatformOfficial), IsDefaultCluster: validBool(isDefaultCluster),
			PublicTopology: publicTopology, AllowPrivatePullSources: allowPrivatePullSources, CreatedAt: now,
		}); createErr != nil {
			return fmt.Errorf("create cluster: %w", createErr)
		}
		claimed = 0
		// Assign idle Foghorn instances ("idle" = zero active assignments). A
		// short claim leaves the cluster provisioning until the pool grows.
		if foghornCount > 0 {
			var claimErr error
			claimed, claimErr = txQueries.ClaimIdleFoghornsForCluster(ctx, quartermasterdb.ClaimIdleFoghornsForClusterParams{
				ClusterID: clusterID, FoghornCount: foghornCount,
			})
			if claimErr != nil {
				return fmt.Errorf("assign Foghorn instances: %w", claimErr)
			}
			if claimed < int64(foghornCount) {
				if hsErr := txQueries.MarkClusterProvisioning(ctx, clusterID); hsErr != nil {
					return fmt.Errorf("mark cluster provisioning: %w", hsErr)
				}
			}
		}
		return s.emitClusterEventTx(ctx, tx, eventClusterCreated, ownerTenantID, userID, clusterID, "cluster", clusterID, "", "", "")
	})
	if errors.Is(err, errTenantSuspended) || errors.Is(err, errEnrollmentPaused) {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create cluster: %v", err)
	}

	if foghornCount > 0 {
		fields := logging.Fields{"cluster_id": clusterID, "requested": foghornCount, "claimed": claimed}
		if claimed < int64(foghornCount) {
			s.logger.WithFields(fields).Warn("Assigned fewer Foghorn instances than requested")
		} else {
			s.logger.WithFields(fields).Info("Assigned Foghorn instances to cluster")
		}
		// New cluster gained pooled foghorn members; wake foghorn.<cluster> now.
		s.fireNavigatorSyncForPoolClusters("foghorn", []string{clusterID})
	}

	cluster, err := s.queryCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.ClusterResponse{Cluster: cluster}, nil
}

// UpdateCluster updates a cluster's properties
func (s *QuartermasterServer) UpdateCluster(ctx context.Context, req *quartermasterpb.UpdateClusterRequest) (*quartermasterpb.ClusterResponse, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	userID := middleware.GetUserID(ctx)
	queries := quartermasterdb.New(s.db)
	ownerTenantID, authErr := s.requireClusterLifecycleActor(ctx, clusterID, authz.ActionManageEdgeCluster)
	if authErr != nil {
		return nil, authErr
	}
	if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) &&
		(req.OwnerTenantId != nil || req.DeploymentModel != nil || req.IsPlatformOfficial != nil ||
			req.IsDefaultCluster != nil || req.PublicTopology != nil || req.HealthStatus != nil ||
			req.DatabaseUrl != nil || req.PeriscopeUrl != nil || len(req.KafkaBrokers) > 0) {
		return nil, status.Error(codes.PermissionDenied, "cluster ownership and platform fields are control-plane managed")
	}
	// An owner may disable its cluster. Enabling one is control-plane managed,
	// because is_active does not record who disabled it.
	if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) && req.GetIsActive() {
		return nil, status.Error(codes.PermissionDenied, "enabling a cluster is control-plane managed")
	}
	var clusterUpdate quartermasterdb.ClusterUpdate
	hasUpdates := false

	if req.ClusterName != nil {
		clusterUpdate.ClusterName = req.ClusterName
		hasUpdates = true
	}
	if req.BaseUrl != nil {
		baseURL := dns.NormalizeDomainScope(*req.BaseUrl)
		clusterUpdate.BaseURL = &baseURL
		hasUpdates = true
	}
	if req.DatabaseUrl != nil && *req.DatabaseUrl != "" {
		clusterUpdate.DatabaseURL = req.DatabaseUrl
		hasUpdates = true
	}
	if req.PeriscopeUrl != nil && *req.PeriscopeUrl != "" {
		clusterUpdate.PeriscopeURL = req.PeriscopeUrl
		hasUpdates = true
	}
	if len(req.KafkaBrokers) > 0 {
		clusterUpdate.KafkaBrokers = req.KafkaBrokers
		hasUpdates = true
	}
	for _, limit := range []struct {
		name   string
		value  *int32
		target **int32
	}{
		{"max_concurrent_streams", req.MaxConcurrentStreams, &clusterUpdate.MaxConcurrentStreams},
		{"max_concurrent_viewers", req.MaxConcurrentViewers, &clusterUpdate.MaxConcurrentViewers},
	} {
		if limit.value != nil {
			if *limit.value < 0 {
				return nil, status.Errorf(codes.InvalidArgument, "%s must be non-negative", limit.name)
			}
			*limit.target = limit.value
			hasUpdates = true
		}
	}
	if req.HealthStatus != nil {
		clusterUpdate.HealthStatus = req.HealthStatus
		hasUpdates = true
	}
	if req.IsActive != nil {
		clusterUpdate.IsActive = req.IsActive
		hasUpdates = true
	}
	// Handle owner_tenant_id (empty string clears ownership)
	if req.OwnerTenantId != nil {
		if *req.OwnerTenantId != "" {
			// Validate the tenant exists
			exists, err := queries.TenantExists(ctx, *req.OwnerTenantId)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to validate owner_tenant_id: %v", err)
			}
			if !exists {
				return nil, status.Error(codes.InvalidArgument, "owner_tenant_id does not exist")
			}
		}
		clusterUpdate.OwnerTenantIDSet = true
		clusterUpdate.OwnerTenantID = req.OwnerTenantId
		hasUpdates = true
	}
	if req.DeploymentModel != nil {
		clusterUpdate.DeploymentModel = req.DeploymentModel
		hasUpdates = true
	}
	if req.IsPlatformOfficial != nil {
		clusterUpdate.IsPlatformOfficial = req.IsPlatformOfficial
		hasUpdates = true
	}
	if req.IsDefaultCluster != nil {
		clusterUpdate.IsDefaultCluster = req.IsDefaultCluster
		hasUpdates = true
	}
	if req.AllowPrivatePullSources != nil {
		clusterUpdate.AllowPrivatePullSources = req.AllowPrivatePullSources
		// An owner may always turn the flag off. To turn it on, the class alone
		// does not show who runs the nodes: an owner can change it through the
		// marketplace settings, but not the deployment model.
		clusterUpdate.OnlySelfHostedCustomer = req.GetAllowPrivatePullSources() &&
			ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx)
		hasUpdates = true
	}
	if req.PublicTopology != nil {
		clusterUpdate.PublicTopology = req.PublicTopology
		hasUpdates = true
	}

	if !hasUpdates {
		return nil, status.Error(codes.InvalidArgument, "no fields to update")
	}
	// The cluster may be transferred after the owner check above.
	if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) {
		clusterUpdate.OnlyOwnedBy = ownerTenantID.String
	}

	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if req.IsDefaultCluster != nil && *req.IsDefaultCluster {
			if clearErr := txQueries.ClearDefaultCluster(ctx); clearErr != nil {
				return txStatusErrorf(clearErr, codes.Internal, "failed to clear existing default cluster: %v", clearErr)
			}
		}
		rows, err := txQueries.UpdateClusterFields(ctx, clusterID, clusterUpdate)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to update cluster: %v", err)
		}

		if rows == 0 {
			if clusterUpdate.OnlyOwnedBy != "" {
				current, ownerErr := txQueries.GetClusterOwnerTenantID(ctx, clusterID)
				if errors.Is(ownerErr, sql.ErrNoRows) {
					return status.Error(codes.NotFound, "cluster not found")
				}
				if ownerErr != nil {
					return txStatusErrorf(ownerErr, codes.Internal, "check cluster owner: %v", ownerErr)
				}
				if current.String != clusterUpdate.OnlyOwnedBy {
					return errClusterOwnershipChanged
				}
			}
			if clusterUpdate.OnlySelfHostedCustomer {
				return status.Error(codes.PermissionDenied, "owners can turn on allow_private_pull_sources only for a self-hosted private or marketplace cluster")
			}
			return status.Error(codes.NotFound, "cluster not found")
		}
		if newOwner := req.GetOwnerTenantId(); newOwner != "" {
			if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, nil, newOwner); suspendedErr != nil {
				return suspendedErr
			}
		}
		// cluster_updated names the owner after this update. Clearing the owner
		// keeps the previous owner on the event; a cluster that never had one
		// emits a platform-scoped event.
		eventTenantID := ownerTenantID.String
		if req.OwnerTenantId != nil && *req.OwnerTenantId != "" {
			eventTenantID = *req.OwnerTenantId
		}
		return s.recordClusterUpdateTx(ctx, tx, clusterID, eventTenantID, userID, req.IsActive != nil)
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit cluster update")
	}

	cluster, err := s.queryCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.ClusterResponse{Cluster: cluster}, nil
}

// recordClusterUpdateTx enqueues what follows from a cluster update: the DNS
// state of every tenant on the cluster when is_active was written, and the
// cluster_updated event.
func (s *QuartermasterServer) recordClusterUpdateTx(ctx context.Context, tx *sql.Tx, clusterID, eventTenantID, userID string, activeWritten bool) error {
	if activeWritten {
		tenantIDs, listErr := quartermasterdb.New(tx).ListTenantIDsForCluster(ctx, clusterID)
		if listErr != nil {
			return txStatusErrorf(listErr, codes.Internal, "list cluster tenants for DNS convergence: %v", listErr)
		}
		for _, tenantID := range tenantIDs {
			if enqErr := s.enqueueTenantAliasDesiredStateTx(ctx, tx, tenantID); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant alias desired state: %v", enqErr)
			}
			if enqErr := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue custom-domain desired state: %v", enqErr)
			}
		}
	}
	if enqErr := s.emitClusterEventTx(ctx, tx, eventClusterUpdated, eventTenantID, userID, clusterID, "cluster", clusterID, "", "", ""); enqErr != nil {
		return txStatusErrorf(enqErr, codes.Internal, "enqueue cluster_updated: %v", enqErr)
	}
	return nil
}

// UpdateClusterMeshConfig stores the WireGuard mesh parameters for a cluster
// so BootstrapInfrastructureNode can allocate mesh IPs for enrolling nodes.
// Sourced from the manifest's wireguard.* block during cluster provision.
func (s *QuartermasterServer) UpdateClusterMeshConfig(ctx context.Context, req *quartermasterpb.UpdateClusterMeshConfigRequest) (*quartermasterpb.UpdateClusterMeshConfigResponse, error) {
	// The mesh settings decide which nodes a cluster can take in.
	if err := requireServiceOrPlatformOperator(ctx, "UpdateClusterMeshConfig"); err != nil {
		return nil, err
	}
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	meshCIDR := strings.TrimSpace(req.GetMeshCidr())
	port := req.GetWgListenPort()
	if meshCIDR == "" {
		return nil, status.Error(codes.InvalidArgument, "mesh_cidr required")
	}
	if _, _, err := net.ParseCIDR(meshCIDR); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid mesh_cidr: %v", err)
	}
	if port <= 0 || port > 65535 {
		return nil, status.Error(codes.InvalidArgument, "wg_listen_port must be 1-65535")
	}

	rows, err := quartermasterdb.New(s.db).UpdateClusterMeshConfig(ctx, quartermasterdb.UpdateClusterMeshConfigParams{
		MeshCidr: meshCIDR, WgListenPort: validInt32(port), ClusterID: clusterID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to update mesh config: %v", err)
	}
	if rows == 0 {
		return nil, status.Error(codes.NotFound, "cluster not found")
	}

	return &quartermasterpb.UpdateClusterMeshConfigResponse{
		ClusterId:    clusterID,
		MeshCidr:     meshCIDR,
		WgListenPort: port,
	}, nil
}

// ListClustersForTenant returns clusters accessible to a tenant
func (s *QuartermasterServer) ListClustersForTenant(ctx context.Context, req *quartermasterpb.ListClustersForTenantRequest) (*quartermasterpb.ClustersAccessResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) {
		if err := requireTenantSubscriptionActor(ctx, tenantID); err != nil {
			return nil, err
		}
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.SimplePageFilter{ScopeID: tenantID, Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListTenantClusterAccessPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var clusters []*quartermasterpb.ClusterAccessEntry
	type entryWithCursor struct {
		entry     *quartermasterpb.ClusterAccessEntry
		createdAt time.Time
		id        string
	}
	var entries []entryWithCursor
	for _, row := range rows {
		entry := &quartermasterpb.ClusterAccessEntry{ClusterId: row.ClusterID, ClusterName: row.ClusterName, AccessLevel: row.AccessLevel,
			AllowPrivatePullSources: row.AccessCurrent && pullsource.Cluster{
				ID: row.ClusterID, OwnerTenantID: row.OwnerTenantID, Class: row.ClusterClass,
				PlatformOfficial: row.IsPlatformOfficial, AllowPrivatePullSources: row.AllowPrivatePullSources,
			}.AllowsPrivateSources(tenantID)}
		entries = append(entries, entryWithCursor{entry: entry, createdAt: row.CreatedAt, id: row.ID})
	}

	// Determine pagination info
	resultsLen := len(entries)
	if resultsLen > params.Limit {
		entries = entries[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(entries)
	}

	// Build cursors and extract entries
	var startCursor, endCursor string
	for _, e := range entries {
		clusters = append(clusters, e.entry)
	}
	if len(entries) > 0 {
		first := entries[0]
		last := entries[len(entries)-1]
		startCursor = pagination.EncodeCursor(first.createdAt, first.id)
		endCursor = pagination.EncodeCursor(last.createdAt, last.id)
	}

	return &quartermasterpb.ClustersAccessResponse{
		Clusters:   clusters,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

// ListClustersAvailable returns clusters available for tenant onboarding
func (s *QuartermasterServer) ListClustersAvailable(ctx context.Context, req *quartermasterpb.ListClustersAvailableRequest) (*quartermasterpb.ClustersAvailableResponse, error) {
	// Parse bidirectional pagination
	params, err := pagination.Parse(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.SimplePageFilter{Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListAvailableClustersPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	type entryWithCursor struct {
		entry     *quartermasterpb.AvailableClusterEntry
		createdAt time.Time
		clusterID string
	}
	var entries []entryWithCursor
	for _, row := range rows {
		entry := &quartermasterpb.AvailableClusterEntry{ClusterId: row.ClusterID, ClusterName: row.ClusterName, AutoEnroll: row.AutoEnroll, Tiers: []string{row.ClusterType}}
		entries = append(entries, entryWithCursor{entry: entry, createdAt: row.CreatedAt, clusterID: row.ClusterID})
	}

	// Determine pagination info
	resultsLen := len(entries)
	if resultsLen > params.Limit {
		entries = entries[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(entries)
	}

	// Build cursors and extract entries
	var clusters []*quartermasterpb.AvailableClusterEntry
	var startCursor, endCursor string
	for _, e := range entries {
		clusters = append(clusters, e.entry)
	}
	if len(entries) > 0 {
		first := entries[0]
		last := entries[len(entries)-1]
		startCursor = pagination.EncodeCursor(first.createdAt, first.clusterID)
		endCursor = pagination.EncodeCursor(last.createdAt, last.clusterID)
	}

	return &quartermasterpb.ClustersAvailableResponse{
		Clusters:   clusters,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

// GrantClusterAccess grants a tenant access to a cluster
func (s *QuartermasterServer) GrantClusterAccess(ctx context.Context, req *quartermasterpb.GrantClusterAccessRequest) (*emptypb.Empty, error) {
	if ctxkeys.GetAuthType(ctx) != "jwt" || !ctxkeys.IsPlatformOperator(ctx) {
		return nil, status.Error(codes.PermissionDenied, "GrantClusterAccess requires platform operator authorization")
	}
	tenantID := req.GetTenantId()
	clusterID := req.GetClusterId()

	if tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and cluster_id required")
	}

	accessLevel := req.GetAccessLevel()
	if accessLevel == "" {
		accessLevel = "read"
	}
	if !slices.Contains([]string{"read", "shared", "subscriber", "owner", "dedicated", "priority"}, accessLevel) {
		return nil, status.Errorf(codes.InvalidArgument, "unsupported access_level %q", accessLevel)
	}

	expiresAt := sql.NullTime{}
	if req.ExpiresAt != nil {
		if err := req.ExpiresAt.CheckValid(); err != nil {
			return nil, status.Error(codes.InvalidArgument, "expires_at is invalid")
		}
		expiresAt = sql.NullTime{Time: req.ExpiresAt.AsTime(), Valid: true}
		if !expiresAt.Time.After(time.Now()) {
			return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future")
		}
	}
	resourceLimits, err := normalizeGrantedResourceLimits(req.GetResourceLimits())
	if err != nil {
		return nil, err
	}

	queries := quartermasterdb.New(s.db)
	tenantExists, err := queries.TenantExists(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe tenant: %v", err)
	}
	if !tenantExists {
		return nil, status.Error(codes.NotFound, "tenant not found")
	}
	clusterState, err := queries.GetClusterOfficialState(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "cluster not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe cluster: %v", err)
	}
	if !clusterState.IsActive.Valid || !clusterState.IsActive.Bool {
		return nil, status.Error(codes.FailedPrecondition, "cluster is not active")
	}

	// Grant + durable alias ensure in one tx (ensure is gated, so it no-ops
	// unless the tenant now warrants an alias).
	txErr := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		var oldState *structpb.Struct
		if state, stateErr := txQueries.GetTenantClusterAccessState(ctx, quartermasterdb.GetTenantClusterAccessStateParams{TenantID: tenantID, ClusterID: clusterID}); stateErr == nil {
			var decodeErr error
			oldState, decodeErr = clusterAccessAuditState(state)
			if decodeErr != nil {
				return status.Errorf(codes.Internal, "decode prior access state: %v", decodeErr)
			}
		} else if !errors.Is(stateErr, sql.ErrNoRows) {
			return txStatusErrorf(stateErr, codes.Internal, "load prior access state: %v", stateErr)
		}
		if err := txQueries.GrantTenantClusterAccess(ctx, quartermasterdb.GrantTenantClusterAccessParams{
			TenantID: tenantID, ClusterID: clusterID, AccessLevel: validString(accessLevel),
			ResourceLimits: resourceLimits, ExpiresAt: expiresAt,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to grant access: %v", err)
		}

		if enqErr := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias ensure: %v", enqErr)
		}
		if enqErr := s.enqueueTenantAliasClusterEnsureTx(ctx, tx, tenantID, clusterID); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias cluster authority: %v", enqErr)
		}
		state, stateErr := txQueries.GetTenantClusterAccessState(ctx, quartermasterdb.GetTenantClusterAccessStateParams{TenantID: tenantID, ClusterID: clusterID})
		if stateErr != nil {
			return txStatusErrorf(stateErr, codes.Internal, "load granted access state: %v", stateErr)
		}
		newState, stateErr := clusterAccessAuditState(state)
		if stateErr != nil {
			return status.Errorf(codes.Internal, "decode granted access state: %v", stateErr)
		}
		auditEvent := s.buildClusterEvent(eventClusterAccessGranted, tenantID, middleware.GetUserID(ctx), clusterID, "cluster_access", tenantID+":"+clusterID, "", "", "")
		auditEvent.GetClusterEvent().BeforeState = oldState
		auditEvent.GetClusterEvent().AfterState = newState
		if _, enqErr := s.EnqueueServiceEventTx(ctx, tx, auditEvent); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue access audit: %v", enqErr)
		}
		return nil
	})
	if txErr != nil {
		return nil, retryableTxStatus(txErr, "commit grant access")
	}

	return &emptypb.Empty{}, nil
}

func clusterAccessAuditState(raw string) (*structpb.Struct, error) {
	state := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, err
	}
	return structpb.NewStruct(state)
}

func normalizeGrantedResourceLimits(limits *structpb.Struct) (sql.NullString, error) {
	if limits == nil || len(limits.GetFields()) == 0 {
		return validString("{}"), nil
	}
	allowed := map[string]struct{}{"max_streams": {}, "max_viewers": {}}
	for key, value := range limits.GetFields() {
		if _, ok := allowed[key]; !ok {
			return sql.NullString{}, status.Errorf(codes.InvalidArgument, "unsupported resource_limits key %q", key)
		}
		number, ok := value.GetKind().(*structpb.Value_NumberValue)
		if !ok || math.IsNaN(number.NumberValue) || math.IsInf(number.NumberValue, 0) || number.NumberValue < 0 || math.Trunc(number.NumberValue) != number.NumberValue || number.NumberValue > math.MaxInt32 {
			return sql.NullString{}, status.Errorf(codes.InvalidArgument, "resource_limits.%s must be a non-negative integer", key)
		}
	}
	encoded, err := json.Marshal(limits.AsMap())
	if err != nil {
		return sql.NullString{}, status.Errorf(codes.InvalidArgument, "resource_limits must be a JSON object: %v", err)
	}
	return validString(string(encoded)), nil
}

// BootstrapClusterAccess is the service-token bootstrap entitlement entry
// point. Unlike SubscribeToCluster, it does not require a user/tenant session —
// the calling service (Purser bootstrap, today) supplies tenant_id directly.
// The server still enforces the is_platform_official boundary so a private
// customer cluster's pricing rows can never be turned into entitlements via
// this path.
func (s *QuartermasterServer) BootstrapClusterAccess(ctx context.Context, req *quartermasterpb.BootstrapClusterAccessRequest) (*emptypb.Empty, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "BootstrapClusterAccess requires service token auth")
	}
	tenantID := req.GetTenantId()
	clusterID := req.GetClusterId()
	if tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and cluster_id required")
	}

	// Validate tenant exists. tenant_cluster_access has no FK on tenant_id
	// (its UUID type is unconstrained at the schema level), so without this
	// check a typo'd UUID would silently produce an orphan access row.
	queries := quartermasterdb.New(s.db)
	tenantExists, err := queries.TenantExists(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe tenant: %v", err)
	}
	if !tenantExists {
		return nil, status.Errorf(codes.NotFound, "tenant %q not found", tenantID)
	}

	clusterState, err := queries.GetClusterOfficialState(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "cluster %q not found", clusterID)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe cluster: %v", err)
	}
	if !clusterState.IsPlatformOfficial.Valid || !clusterState.IsActive.Valid {
		return nil, status.Error(codes.Internal, "probe cluster: state fields are NULL")
	}
	if !clusterState.IsPlatformOfficial.Bool {
		return nil, status.Errorf(codes.FailedPrecondition, "cluster %q is not platform-official", clusterID)
	}
	if !clusterState.IsActive.Bool {
		return nil, status.Errorf(codes.FailedPrecondition, "cluster %q is not active", clusterID)
	}

	// resource_limits is only for tenant/cluster-specific overrides. Plan
	// defaults are resolved by Purser tier entitlements during admission.
	// COALESCE preserves any prior override on re-bootstrap.
	var resourceLimitsJSON []byte
	if lim := req.GetResourceLimits(); lim != nil {
		// Only encode when at least one cap is set; an all-zero struct means
		// "no caps configured" — leave the column at its default.
		if lim.GetMaxStreams() > 0 || lim.GetMaxViewers() > 0 {
			payload := map[string]int32{}
			if v := lim.GetMaxStreams(); v > 0 {
				payload["max_streams"] = v
			}
			if v := lim.GetMaxViewers(); v > 0 {
				payload["max_viewers"] = v
			}
			b, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				return nil, status.Errorf(codes.Internal, "marshal resource_limits: %v", marshalErr)
			}
			resourceLimitsJSON = b
		}
	}

	// Wrap the access upsert and the durable alias ensure in one tx so a
	// crash can't leave the tenant subscribed without an alias hand-off.
	resourceLimits := sql.NullString{}
	if len(resourceLimitsJSON) > 0 {
		resourceLimits = validString(string(resourceLimitsJSON))
	}
	txErr := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		wasActive, err := lockClusterAccessBeforeGrantTx(ctx, txQueries, tenantID, clusterID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "read tenant_cluster_access: %v", err)
		}
		if err := txQueries.BootstrapTenantClusterAccess(ctx, quartermasterdb.BootstrapTenantClusterAccessParams{
			TenantID: tenantID, ClusterID: clusterID, ResourceLimits: resourceLimits,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "upsert tenant_cluster_access: %v", err)
		}

		// Trigger Navigator alias provisioning durably. A Navigator outage MUST
		// NOT block billing/tier mutations — the outbox replays until it lands.
		if enqErr := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias ensure: %v", enqErr)
		}
		if enqErr := s.enqueueTenantAliasClusterEnsureTx(ctx, tx, tenantID, clusterID); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias cluster authority: %v", enqErr)
		}
		if err := s.recordClusterAccessActivatedTx(ctx, tx, txQueries, wasActive, tenantID, clusterID, req.GetActor()); err != nil {
			return err
		}
		return nil
	})
	if txErr != nil {
		return nil, retryableTxStatus(txErr, "commit bootstrap cluster access")
	}

	return &emptypb.Empty{}, nil
}

// MaterializeClusterAccess is the narrow service-authenticated writer used
// after Purser or the owner workflow has made an access decision. It cannot
// create operator overrides, private invitations, or platform-tier grants, and
// marketplace materialization cannot replace an active owner/invite/override.
func (s *QuartermasterServer) MaterializeClusterAccess(ctx context.Context, req *quartermasterpb.MaterializeClusterAccessRequest) (*emptypb.Empty, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "MaterializeClusterAccess requires service token auth")
	}
	tenantID := strings.TrimSpace(req.GetTenantId())
	clusterID := strings.TrimSpace(req.GetClusterId())
	reference := strings.TrimSpace(req.GetAuthorizationReference())
	subscriptionStatus := strings.TrimSpace(req.GetSubscriptionStatus())
	if subscriptionStatus == "" {
		subscriptionStatus = "active"
	}
	if tenantID == "" || clusterID == "" || reference == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id, cluster_id, and authorization_reference required")
	}
	if subscriptionStatus != "active" && subscriptionStatus != "pending_approval" {
		return nil, status.Error(codes.InvalidArgument, "subscription_status must be active or pending_approval")
	}

	accessSource := ""
	switch req.GetAccessSource() {
	case clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OWNER:
		accessSource = "owner"
	case clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION:
		accessSource = "marketplace_subscription"
	default:
		return nil, status.Error(codes.InvalidArgument, "unsupported materialized access source")
	}
	if req.GetAuthorizedAt() == nil {
		return nil, status.Error(codes.PermissionDenied, "materialization authorization proof required")
	}
	if err := req.GetAuthorizedAt().CheckValid(); err != nil {
		return nil, status.Error(codes.PermissionDenied, "materialization authorization proof invalid")
	}
	if err := auth.VerifyClusterAccessMaterializationProof(
		s.clusterAccessMaterializationSecret, req.GetAuthorizationProof(), tenantID, clusterID,
		int32(req.GetAccessSource()), reference, subscriptionStatus, req.GetAuthorizedAt().AsTime(), time.Now(),
	); err != nil {
		return nil, status.Error(codes.PermissionDenied, "materialization authorization proof invalid")
	}

	queries := quartermasterdb.New(s.db)
	tenantExists, err := queries.TenantExists(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe tenant: %v", err)
	}
	if !tenantExists {
		return nil, status.Error(codes.NotFound, "tenant not found")
	}
	policy, err := queries.GetClusterAccessMaterializationPolicy(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "cluster not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe cluster materialization policy: %v", err)
	}
	if !policy.IsActive.Valid || !policy.IsActive.Bool {
		return nil, status.Error(codes.FailedPrecondition, "cluster is not active")
	}
	switch accessSource {
	case "owner":
		if subscriptionStatus != "active" {
			return nil, status.Error(codes.InvalidArgument, "owner access cannot be pending approval")
		}
		if policy.OwnerTenantID != tenantID {
			return nil, status.Error(codes.PermissionDenied, "tenant does not own cluster")
		}
	case "marketplace_subscription":
		if policy.IsPlatformOfficial.Valid && policy.IsPlatformOfficial.Bool {
			return nil, status.Error(codes.FailedPrecondition, "platform-official access must use BootstrapClusterAccess")
		}
		if policy.ClusterClass != "third_party_marketplace" || policy.OwnerTenantID == "" || policy.OwnerTenantID == tenantID {
			return nil, status.Error(codes.FailedPrecondition, "cluster is not third-party marketplace capacity")
		}
	}

	txErr := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		wasActive, err := lockClusterAccessBeforeGrantTx(ctx, txQueries, tenantID, clusterID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "read tenant cluster access: %v", err)
		}
		accessIDs, err := txQueries.MaterializeTenantClusterAccess(ctx, quartermasterdb.MaterializeTenantClusterAccessParams{
			TenantID: tenantID, ClusterID: clusterID, AccessSource: accessSource, SubscriptionStatus: subscriptionStatus,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "materialize tenant cluster access: %v", err)
		}
		changed := len(accessIDs)
		if changed > 0 && subscriptionStatus == "active" {
			if enqErr := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias ensure: %v", enqErr)
			}
			if enqErr := s.enqueueTenantAliasClusterEnsureTx(ctx, tx, tenantID, clusterID); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias cluster authority: %v", enqErr)
			}
			if enqErr := s.emitClusterEventTx(ctx, tx, eventClusterAccessMaterialized, tenantID, middleware.GetUserID(ctx), clusterID, "cluster_access", tenantID+":"+clusterID, "", reference, accessSource); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue access materialization audit: %v", enqErr)
			}
			if err := s.recordClusterAccessActivatedTx(ctx, tx, txQueries, wasActive, tenantID, clusterID, req.GetActor()); err != nil {
				return err
			}
		}
		if changed > 0 && subscriptionStatus == "pending_approval" {
			subscriptionID := accessIDs[0]
			actor, actorErr := s.requestActor(ctx, req.GetActor())
			if actorErr != nil {
				return txStatusErrorf(actorErr, codes.Internal, "attribute marketplace access request: %v", actorErr)
			}
			if enqErr := s.emitClusterEventAsTx(ctx, tx, actor,
				s.buildClusterEvent(eventClusterSubscriptionRequested, tenantID, actor.UserID, clusterID, "cluster_subscription", tenantID+":"+clusterID, "", reference, accessSource),
				&serviceeventoutbox.Domain{TenantID: tenantID, AggregateID: subscriptionID, Message: &internalv1.ClusterSubscriptionRequested{
					SubscriptionId: subscriptionID, ClusterId: clusterID,
				}}); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue marketplace access request audit: %v", enqErr)
			}
		}
		return nil
	})
	if txErr != nil {
		return nil, retryableTxStatus(txErr, "commit materialized cluster access")
	}
	return &emptypb.Empty{}, nil
}

// lockClusterAccessBeforeGrantTx takes the (tenant, cluster) grant lock and
// reports whether access is active before this grant writes. Every grant that
// records tenant.cluster_assigned calls it first, so two concurrent first
// grants cannot both read "no access": the second reads after the first
// commits and records nothing.
func lockClusterAccessBeforeGrantTx(ctx context.Context, queries *quartermasterdb.Queries, tenantID, clusterID string) (bool, error) {
	if err := queries.LockTenantClusterAccessKey(ctx, quartermasterdb.LockTenantClusterAccessKeyParams{
		TenantID: tenantID, ClusterID: clusterID,
	}); err != nil {
		return false, err
	}
	return tenantClusterAccessActiveTx(ctx, queries, tenantID, clusterID)
}

// tenantClusterAccessActiveTx locks tenantID's access row for clusterID and
// reports whether it grants access; no row grants none.
func tenantClusterAccessActiveTx(ctx context.Context, queries *quartermasterdb.Queries, tenantID, clusterID string) (bool, error) {
	active, err := queries.LockTenantClusterAccessActive(ctx, quartermasterdb.LockTenantClusterAccessActiveParams{
		TenantID: tenantID, ClusterID: clusterID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return active, err
}

// recordClusterAccessActivatedTx records tenant.cluster_assigned in tx when
// the access row, which granted no access before the write (wasActive), grants
// access now. A write that leaves access as it was records nothing, so a
// replayed grant is silent. The event is attributed to the principal the
// calling service named, or to the calling service.
func (s *QuartermasterServer) recordClusterAccessActivatedTx(ctx context.Context, tx *sql.Tx, queries *quartermasterdb.Queries, wasActive bool, tenantID, clusterID string, named *commonpb.RequestActor) error {
	if wasActive {
		return nil
	}
	active, err := tenantClusterAccessActiveTx(ctx, queries, tenantID, clusterID)
	if err != nil {
		return status.Errorf(codes.Internal, "read tenant cluster access: %v", err)
	}
	if !active {
		return nil
	}
	actor, err := s.requestActor(ctx, named)
	if err != nil {
		return status.Errorf(codes.Internal, "attribute tenant_cluster_assigned: %v", err)
	}
	if err := s.emitClusterEventAsTx(ctx, tx, actor,
		s.buildClusterEvent(eventTenantClusterAssigned, tenantID, actor.UserID, clusterID, "cluster", clusterID, "", "", ""), nil); err != nil {
		return status.Errorf(codes.Internal, "enqueue tenant_cluster_assigned: %v", err)
	}
	return nil
}

// RevokeMaterializedClusterAccess is the source-bound inverse of commercial
// materialization. It cannot revoke an owner, invite, tier, or operator grant
// that happens to share the same tenant/cluster key.
func (s *QuartermasterServer) RevokeMaterializedClusterAccess(ctx context.Context, req *quartermasterpb.RevokeMaterializedClusterAccessRequest) (*emptypb.Empty, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "RevokeMaterializedClusterAccess requires service token auth")
	}
	tenantID := strings.TrimSpace(req.GetTenantId())
	clusterID := strings.TrimSpace(req.GetClusterId())
	reference := strings.TrimSpace(req.GetAuthorizationReference())
	if tenantID == "" || clusterID == "" || reference == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id, cluster_id, and authorization_reference required")
	}
	if req.GetAccessSource() != clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION {
		return nil, status.Error(codes.InvalidArgument, "only marketplace subscription access can be commercially revoked")
	}
	if req.GetAuthorizedAt() == nil || req.GetAuthorizedAt().CheckValid() != nil {
		return nil, status.Error(codes.PermissionDenied, "revocation authorization proof required")
	}
	if err := auth.VerifyClusterAccessRevocationProof(
		s.clusterAccessMaterializationSecret, req.GetAuthorizationProof(), tenantID, clusterID,
		int32(req.GetAccessSource()), reference, req.GetAuthorizedAt().AsTime(), time.Now(),
	); err != nil {
		return nil, status.Error(codes.PermissionDenied, "revocation authorization proof invalid")
	}

	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		changed, err := txQueries.RevokeMaterializedTenantClusterAccess(ctx, quartermasterdb.RevokeMaterializedTenantClusterAccessParams{
			TenantID: tenantID, ClusterID: clusterID, AccessSource: "marketplace_subscription",
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "revoke materialized cluster access: %v", err)
		}
		if changed > 0 {
			if err := s.repointTenantPrimaryAfterAccessLoss(ctx, txQueries, tenantID, clusterID); err != nil {
				return txStatusErrorf(err, codes.Internal, "repoint tenant primary cluster: %v", err)
			}
			hasPaid, observed, accessErr := s.tenantHasPaidClusterAccessTx(ctx, tx, tenantID)
			if accessErr != nil {
				return txStatusErrorf(accessErr, codes.Internal, "check paid cluster access: %v", accessErr)
			}
			if observed {
				if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, "", "remove_cluster", clusterID, "marketplace_subscription_revoked"); err != nil {
					return txStatusErrorf(err, codes.Internal, "enqueue tenant-alias remove_cluster: %v", err)
				}
			}
			if observed && !hasPaid {
				if err := s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, ""); err != nil {
					return txStatusErrorf(err, codes.Internal, "enqueue tenant-alias remove: %v", err)
				}
			}
			if err := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue custom-domain desired state: %v", err)
			}
			if err := s.emitClusterEventTx(ctx, tx, eventClusterAccessRevoked, tenantID, middleware.GetUserID(ctx), clusterID, "cluster_access", tenantID+":"+clusterID, "", reference, "marketplace_subscription"); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue access revocation audit: %v", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit materialized access revocation")
	}
	return &emptypb.Empty{}, nil
}

// DeactivateClusterAccess soft-suspends a tenant_cluster_access row.
// Service-token only. Idempotent: a no-op if the row is already inactive or
// absent. Purser calls this from tier downgrade reconciliation; the row is
// retained so a future upgrade can re-activate it without losing any
// resource_limits override or audit history.
func (s *QuartermasterServer) DeactivateClusterAccess(ctx context.Context, req *quartermasterpb.DeactivateClusterAccessRequest) (*emptypb.Empty, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "DeactivateClusterAccess requires service token auth")
	}
	tenantID := req.GetTenantId()
	clusterID := req.GetClusterId()
	if tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and cluster_id required")
	}
	// All Navigator hand-offs are durable and ride one tx with the access flip.
	// Legacy epoch tenants are not destructively changed until Purser's billing
	// observation crosses the handoff fence; the DNS backstop removes stale
	// cluster membership after that observation lands.
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		changed, err := txQueries.DeactivateTenantClusterAccess(ctx, quartermasterdb.DeactivateTenantClusterAccessParams{
			TenantID: tenantID, ClusterID: clusterID,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "deactivate tenant_cluster_access: %v", err)
		}
		if changed > 0 {
			if err := s.repointTenantPrimaryAfterAccessLoss(ctx, txQueries, tenantID, clusterID); err != nil {
				return txStatusErrorf(err, codes.Internal, "repoint tenant primary cluster: %v", err)
			}
		}

		// If the tenant now has zero active paid cluster access rows, tear the
		// full alias down too (enqueued after remove_cluster, so higher seq).
		hasPaid, observed, accErr := s.tenantHasPaidClusterAccessTx(ctx, tx, tenantID)
		if accErr != nil {
			return txStatusErrorf(accErr, codes.Internal, "check paid cluster access: %v", accErr)
		}
		if changed > 0 && observed {
			if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, "", "remove_cluster", clusterID, "cluster_access_deactivated"); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue tenant-alias remove_cluster: %v", err)
			}
		}
		if observed && !hasPaid {
			if enqErr := s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, ""); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias remove: %v", enqErr)
			}
		}
		if enqErr := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue custom-domain desired state: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit deactivate cluster access")
	}

	return &emptypb.Empty{}, nil
}

// ListTenantClusterAccess returns every tenant_cluster_access row joined with
// infrastructure_clusters.is_platform_official. Service-token only. Distinct
// from ListClustersForTenant, which is a user-facing RPC with a minimal entry
// shape and does not surface the is_active / subscription_status fields needed
// for tier reconciliation diffs.
func (s *QuartermasterServer) ListTenantClusterAccess(ctx context.Context, req *quartermasterpb.ListTenantClusterAccessRequest) (*quartermasterpb.ListTenantClusterAccessResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ListTenantClusterAccess requires service token auth")
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	rows, err := quartermasterdb.New(s.db).ListTenantClusterAccessRows(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list tenant_cluster_access: %v", err)
	}
	out := &quartermasterpb.ListTenantClusterAccessResponse{}
	for _, row := range rows {
		if !row.IsActive.Valid || !row.SubscriptionStatus.Valid {
			return nil, status.Error(codes.Internal, "scan tenant_cluster_access: required fields are NULL")
		}
		r := quartermasterpb.TenantClusterAccessRow{ClusterId: row.ClusterID, IsActive: row.IsActive.Bool,
			SubscriptionStatus: row.SubscriptionStatus.String, IsPlatformOfficial: row.IsPlatformOfficial}
		out.Rows = append(out.Rows, &r)
	}
	return out, nil
}

// GetTenantEntitlement returns active, subscribed, unexpired cluster access and
// its authority provenance. Service-token only. Quartermaster owns the effective
// access predicates so consumers do not reconstruct security policy locally.
func (s *QuartermasterServer) GetTenantEntitlement(ctx context.Context, req *quartermasterpb.GetTenantEntitlementRequest) (*quartermasterpb.GetTenantEntitlementResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "GetTenantEntitlement requires service token auth")
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	queries := quartermasterdb.New(s.db)
	accessRows, err := queries.ListTenantEffectiveAccess(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "tenant cluster access lookup: %v", err)
	}
	out := &quartermasterpb.GetTenantEntitlementResponse{}
	for _, row := range accessRows {
		if row.MediaConsentRevision < 0 {
			return nil, status.Error(codes.Internal, "invalid capacity-owner consent revision")
		}
		peer := &clusterpeerpb.TenantClusterPeer{
			ClusterId: row.ClusterID, ClusterSlug: dns.SanitizeLabel(row.ClusterID),
			BaseUrl: row.BaseUrl, ClusterName: row.ClusterName, ClusterType: row.ClusterType,
			ClusterClass: row.ClusterClass, HealthStatus: row.HealthStatus,
			RegionId:               row.RegionID,
			ControlCellId:          row.ControlCellID,
			EligibleServingCellIds: append([]string(nil), row.EligibleServingCellIds...),
			DeploymentModel:        row.DeploymentModel, OwnerTenantId: row.OwnerTenantID,
			AccessLevel: row.AccessLevel, AccessActive: row.AccessActive.Valid && row.AccessActive.Bool,
			SubscriptionStatus:      row.SubscriptionStatus.String,
			AccessSource:            clusterAccessSourceProto(row.AccessSource),
			AllowPrivatePullSources: row.AllowPrivatePullSources,
			MediaConsent: &placementpb.CapacityConsent{
				Revision: uint64(row.MediaConsentRevision), AllowIngest: row.MediaAllowIngest,
				AllowServe: row.MediaAllowServe, AllowExternalSource: row.MediaAllowExternalSource,
			},
		}
		if row.AccessExpiresAt.Valid {
			peer.AccessExpiresAt = timestamppb.New(row.AccessExpiresAt.Time)
		}
		if strings.TrimSpace(row.ResourceLimits) != "" && strings.TrimSpace(row.ResourceLimits) != "{}" {
			var values map[string]int32
			if err := json.Unmarshal([]byte(row.ResourceLimits), &values); err != nil {
				return nil, status.Errorf(codes.Internal, "decode tenant cluster resource limits: %v", err)
			}
			peer.ResourceLimits = &tenantlimitspb.TenantResourceLimits{MaxStreams: values["max_streams"], MaxViewers: values["max_viewers"]}
		}
		out.AllowedClusterIds = append(out.AllowedClusterIds, row.ClusterID)
		out.EffectiveAccess = append(out.EffectiveAccess, peer)
	}
	return out, nil
}

func clusterAccessSourceProto(source string) clusterpeerpb.TenantClusterAccessSource {
	switch source {
	case "platform_tier":
		return clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PLATFORM_TIER
	case "owner":
		return clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OWNER
	case "private_invite":
		return clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_PRIVATE_INVITE
	case "marketplace_subscription":
		return clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION
	case "operator_override":
		return clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OPERATOR_OVERRIDE
	default:
		return clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_UNSPECIFIED
	}
}

// ListServiceClusterAssignments returns the distinct cluster IDs a specific
// running service instance is actively assigned to serve. Service-token only.
// This owns the service_cluster_assignments join on Quartermaster's side so
// pool members (Foghorn) can load their served-cluster set without reading
// quartermaster.* directly.
func (s *QuartermasterServer) ListServiceClusterAssignments(ctx context.Context, req *quartermasterpb.ListServiceClusterAssignmentsRequest) (*quartermasterpb.ListServiceClusterAssignmentsResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ListServiceClusterAssignments requires service token auth")
	}
	instanceID := req.GetInstanceId()
	if instanceID == "" {
		return nil, status.Error(codes.InvalidArgument, "instance_id required")
	}
	serviceType := req.GetServiceType()
	if serviceType == "" {
		return nil, status.Error(codes.InvalidArgument, "service_type required")
	}

	clusterIDs, err := quartermasterdb.New(s.db).ListRunningServiceClusterAssignments(ctx, quartermasterdb.ListRunningServiceClusterAssignmentsParams{
		InstanceID: instanceID, ServiceType: validString(serviceType),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list service cluster assignments: %v", err)
	}
	resp := &quartermasterpb.ListServiceClusterAssignmentsResponse{ClusterIds: clusterIDs}
	if serviceType == "foghorn" {
		released, releasedErr := quartermasterdb.New(s.db).ListReleasedControlCellClusters(ctx, instanceID)
		if releasedErr != nil {
			return nil, status.Errorf(codes.Internal, "list released control-cell clusters: %v", releasedErr)
		}
		resp.ReleasedClusterIds = released
	}
	return resp, nil
}

// SubscribeToCluster subscribes a tenant to a public/shared cluster
func (s *QuartermasterServer) SubscribeToCluster(ctx context.Context, req *quartermasterpb.SubscribeToClusterRequest) (*emptypb.Empty, error) {
	return nil, status.Error(codes.FailedPrecondition, "direct cluster subscription is disabled; use Purser CreateClusterSubscription")
}

func (s *QuartermasterServer) repointTenantPrimaryAfterAccessLoss(ctx context.Context, queries *quartermasterdb.Queries, tenantID, lostClusterID string) error {
	changed, err := queries.RepointTenantPrimaryToOfficialIfCluster(ctx, quartermasterdb.RepointTenantPrimaryToOfficialIfClusterParams{
		TenantID: tenantID, LostClusterID: lostClusterID,
	})
	if err != nil {
		return err
	}
	if changed > 0 {
		s.logger.WithFields(logging.Fields{
			"tenant_id":       tenantID,
			"lost_cluster_id": lostClusterID,
		}).Info("Repointed tenant primary cluster to its platform-official cluster")
	}
	return nil
}

// UnsubscribeFromCluster unsubscribes a tenant from a cluster
func (s *QuartermasterServer) UnsubscribeFromCluster(ctx context.Context, req *quartermasterpb.UnsubscribeFromClusterRequest) (*emptypb.Empty, error) {
	tenantID := strings.TrimSpace(req.GetTenantId())
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.Unauthenticated, "tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, tenantID); err != nil {
		return nil, err
	}

	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	// Deactivation + durable alias hand-off in one tx. Destructive work is
	// emitted only after the access row proves an active subscription was
	// actually observed and changed.
	var changed int64
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		var err error
		changed, err = txQueries.UnsubscribeTenantFromCluster(ctx, quartermasterdb.UnsubscribeTenantFromClusterParams{
			TenantID: tenantID, ClusterID: clusterID,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to unsubscribe: %v", err)
		}
		if changed == 0 {
			return nil
		}
		if err := s.repointTenantPrimaryAfterAccessLoss(ctx, txQueries, tenantID, clusterID); err != nil {
			return txStatusErrorf(err, codes.Internal, "repoint tenant primary cluster: %v", err)
		}

		hasPaid, observed, accErr := s.tenantHasPaidClusterAccessTx(ctx, tx, tenantID)
		if accErr != nil {
			return txStatusErrorf(accErr, codes.Internal, "check paid cluster access: %v", accErr)
		}
		if observed {
			if _, err := s.EnqueueNavigatorTenantAliasTx(ctx, tx, tenantID, "", "remove_cluster", clusterID, "cluster_unsubscribed"); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue tenant-alias remove_cluster: %v", err)
			}
		}
		if observed && !hasPaid {
			if enqErr := s.enqueueTenantAliasRemoveTx(ctx, tx, tenantID, ""); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias remove: %v", enqErr)
			}
		}
		if enqErr := s.enqueueCustomDomainDesiredStateTx(ctx, tx, tenantID); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue custom-domain desired state: %v", enqErr)
		}
		if enqErr := s.emitClusterEventTx(ctx, tx, eventTenantClusterUnassigned, tenantID, middleware.GetUserID(ctx), clusterID, "cluster", clusterID, "", "", ""); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant_cluster_unassigned: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		if changed == 0 {
			return nil, retryableTxStatus(err, "commit unchanged unsubscribe")
		}
		return nil, retryableTxStatus(err, "commit unsubscribe")
	}

	return &emptypb.Empty{}, nil
}

// ListMySubscriptions lists clusters the tenant is subscribed to
func (s *QuartermasterServer) ListMySubscriptions(ctx context.Context, req *quartermasterpb.ListMySubscriptionsRequest) (*quartermasterpb.ListClustersResponse, error) {
	tenantID := middleware.GetTenantID(ctx)
	s.logger.WithField("tenant_id", tenantID).Info("ListMySubscriptions: called")
	if tenantID == "" {
		s.logger.Warn("ListMySubscriptions: tenant_id is empty - rejecting")
		return nil, status.Error(codes.Unauthenticated, "tenant_id required")
	}
	if _, err := authorizeTenantReadActor(ctx, tenantID); err != nil {
		return nil, err
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.SimplePageFilter{ScopeID: tenantID, Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListSubscribedClustersPage(ctx, filter)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("ListMySubscriptions: query failed")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	s.logger.WithFields(map[string]any{
		"tenant_id":   tenantID,
		"total_count": total,
	}).Info("ListMySubscriptions: found subscribed clusters")

	var clusters []*quartermasterpb.InfrastructureCluster
	for _, row := range rows {
		cluster := clusterFromListRow(row)
		cluster.DatabaseUrl = nil
		cluster.PeriscopeUrl = nil
		cluster.KafkaBrokers = nil
		clusters = append(clusters, cluster)
	}

	// Determine pagination info
	resultsLen := len(clusters)
	if resultsLen > params.Limit {
		clusters = clusters[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(clusters)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(clusters) > 0 {
		first := clusters[0]
		last := clusters[len(clusters)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	return &quartermasterpb.ListClustersResponse{
		Clusters:   clusters,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(clusters)), startCursor, endCursor),
	}, nil
}

// GetNode returns a specific node
func (s *QuartermasterServer) GetNode(ctx context.Context, req *quartermasterpb.GetNodeRequest) (*quartermasterpb.NodeResponse, error) {
	nodeID := req.GetNodeId()
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id required")
	}
	if err := s.requireOwnedNodeActor(ctx, nodeID); err != nil {
		return nil, err
	}

	node, err := s.queryNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.NodeResponse{Node: node}, nil
}

// GetNodeByLogicalName resolves a node by its logical name (node_id string like "edge-node-1")
// Used by Foghorn to get the database UUID for subscription enrichment
func (s *QuartermasterServer) GetNodeByLogicalName(ctx context.Context, req *quartermasterpb.GetNodeByLogicalNameRequest) (*quartermasterpb.NodeResponse, error) {
	nodeID := req.GetNodeId()
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id required")
	}
	if err := s.requireOwnedNodeActor(ctx, nodeID); err != nil {
		return nil, err
	}

	node, err := s.queryNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.NodeResponse{Node: node}, nil
}

// UpdateNodeStatus changes routing-visible node state for lifecycle actions.
func (s *QuartermasterServer) UpdateNodeStatus(ctx context.Context, req *quartermasterpb.UpdateNodeStatusRequest) (*quartermasterpb.NodeResponse, error) {
	nodeID := strings.TrimSpace(req.GetNodeId())
	nextStatus := strings.TrimSpace(req.GetStatus())
	if nodeID == "" || nextStatus == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id and status required")
	}
	switch nextStatus {
	case quartermasterpb.NodeStatusActive, quartermasterpb.NodeStatusOffline, quartermasterpb.NodeStatusMaintenance, quartermasterpb.NodeStatusRetired, quartermasterpb.NodeStatusEvicted:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported node status %q", nextStatus)
	}

	tenantID := middleware.GetTenantID(ctx)
	authType := ctxkeys.GetAuthType(ctx)
	if tenantID == "" && authType != "service" {
		return nil, status.Error(codes.Unauthenticated, "authentication required")
	}
	if err := requireDelegatedAPITokenPermission(ctx, authz.ActionManageEdgeCluster); err != nil {
		return nil, err
	}

	statusScope := quartermasterdb.NodeStatusScopeActiveClusters
	if tenantID != "" {
		providerActor, err := s.hasProviderLifecycleAuthority(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		if !providerActor {
			if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageEdgeCluster); err != nil {
				return nil, err
			}
			statusScope = quartermasterdb.NodeStatusScopeTenantOwner
		}
	}
	queries := quartermasterdb.New(s.db)
	// Owners and provider tenants may not move a terminal node to any other
	// status: a later mesh sync activates an offline node, and fingerprint
	// lookup accepts a node in maintenance. The other terminal status would hide
	// who took the node out of service. An operator can evict from a cluster
	// that is already disabled.
	update := quartermasterdb.UpdateNodeStatusParams{
		NodeID: nodeID, Status: nextStatus, ExpectedClusterID: strings.TrimSpace(req.GetExpectedClusterId()),
		Scope: statusScope, TenantID: tenantID,
		KeepTerminal:    authType != "service" && !ctxkeys.IsPlatformOperator(ctx),
		AnyClusterState: nodeStatusIsTerminal(nextStatus),
	}
	var updated quartermasterdb.UpdateNodeStatusRow
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if statusScope == quartermasterdb.NodeStatusScopeTenantOwner {
			// The lock orders this before or after a transfer of the cluster; the
			// update after it checks the owner.
			if lockErr := txQueries.LockOwnedNodeCluster(ctx, nodeID, tenantID); lockErr != nil {
				return lockErr
			}
		}
		var updateErr error
		if updated, updateErr = txQueries.UpdateNodeStatus(ctx, update); updateErr != nil {
			return updateErr
		}
		return takeNodeInstancesOffline(ctx, txQueries, updated.NodeID, nextStatus)
	})
	if errors.Is(err, sql.ErrNoRows) {
		if update.KeepTerminal {
			terminal, lookupErr := queries.NodeStatusIsTerminal(ctx, update)
			if lookupErr != nil {
				return nil, status.Errorf(codes.Internal, "failed to check node status: %v", lookupErr)
			}
			if terminal {
				return nil, status.Error(codes.PermissionDenied, "the status of an evicted or retired node is control-plane managed")
			}
		}
		return nil, status.Error(codes.NotFound, "node not found")
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to update node status: %v", err)
	}
	canonicalNodeID, canonicalClusterID := updated.NodeID, updated.ClusterID

	if nextStatus != quartermasterpb.NodeStatusActive && canonicalClusterID != "" {
		pairs := map[dnsPairKey]struct{}{}
		for _, mapping := range edgeServiceTypeDerivations {
			pairs[dnsPairKey{canonicalClusterID, mapping.serviceType}] = struct{}{}
		}
		s.fireNavigatorSyncForPairs(pairs)
	}

	// A node status transition changes DNS eligibility for every pool-assigned service
	// it hosts (foghorn, chandler, livepeer-gateway, vmauth/telemetry), gated on
	// n.status='active': the pooled record of each media cluster those instances serve
	// AND, for physical types, the node-keyed infra record. Wake by served cluster so
	// both prune on leaving active and republish on returning, not at the reconcile
	// tick.
	for _, poolType := range dns.PoolAssignedServiceTypes() {
		s.fireNavigatorSyncForPoolClusters(poolType, s.servedClustersForNodeType(ctx, canonicalNodeID, poolType))
	}

	node, err := s.queryNode(ctx, canonicalNodeID)
	if err != nil {
		return nil, err
	}
	return &quartermasterpb.NodeResponse{Node: node}, nil
}

// takeNodeInstancesOffline follows a node's status change in the same
// transaction. DNS reads service_instances as well as the node, so a node that
// leaves active takes its edge instances with it. An evicted or retired node
// runs nothing, so every instance on it goes offline.
func takeNodeInstancesOffline(ctx context.Context, queries *quartermasterdb.Queries, nodeID, nextStatus string) error {
	var err error
	switch {
	case nextStatus == quartermasterpb.NodeStatusActive:
		return nil
	case nodeStatusIsTerminal(nextStatus):
		err = queries.MarkNodeInstancesOffline(ctx, validString(nodeID))
	default:
		err = queries.MarkNodeEdgeInstancesOffline(ctx, validString(nodeID))
	}
	if err != nil {
		return fmt.Errorf("take node service instances offline: %w", err)
	}
	return nil
}

// ListTerminalNodes returns which of the given nodes are evicted or retired and
// since when, and which no cell ever reported. Foghorn asks it to end what it
// still holds for such a node, and to know which nodes can have a file.
func (s *QuartermasterServer) ListTerminalNodes(ctx context.Context, req *quartermasterpb.ListTerminalNodesRequest) (*quartermasterpb.ListTerminalNodesResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListTerminalNodes"); err != nil {
		return nil, err
	}
	if len(req.GetNodeIds()) == 0 {
		return &quartermasterpb.ListTerminalNodesResponse{}, nil
	}
	nodes, err := quartermasterdb.New(s.db).ListNodeDepartures(ctx, req.GetNodeIds())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list terminal nodes: %v", err)
	}
	resp := &quartermasterpb.ListTerminalNodesResponse{TerminalAt: map[string]*timestamppb.Timestamp{}}
	for _, node := range nodes {
		if node.Terminal {
			resp.NodeIds = append(resp.NodeIds, node.NodeID)
			if node.TerminalAt.Valid {
				resp.TerminalAt[node.NodeID] = timestamppb.New(node.TerminalAt.Time)
			}
		}
		if node.Unreported {
			resp.UnreportedNodeIds = append(resp.UnreportedNodeIds, node.NodeID)
		}
	}
	return resp, nil
}

func (s *QuartermasterServer) hasProviderLifecycleAuthority(ctx context.Context, tenantID string) (bool, error) {
	if ctxkeys.GetAuthType(ctx) == "service" {
		return true, nil
	}
	if ctxkeys.IsPlatformOperator(ctx) {
		return true, nil
	}
	if ctxkeys.GetRole(ctx) != "provider" || strings.TrimSpace(tenantID) == "" {
		return false, nil
	}
	parsedTenantID := uuid.Nil
	if value, parseErr := uuid.Parse(tenantID); parseErr == nil {
		parsedTenantID = value
	}
	if parsedTenantID == uuid.Nil {
		return false, nil
	}

	isProvider, err := quartermasterdb.New(s.db).TenantIsProvider(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, status.Errorf(codes.Internal, "provider authority check failed: %v", err)
	}
	return isProvider, nil
}

func (s *QuartermasterServer) ListEdgeReleases(ctx context.Context, req *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error) {
	filter := quartermasterdb.EdgeReleaseFilter{}
	if strings.TrimSpace(req.GetChannel()) != "" {
		channel, err := normalizeReleaseTargetChannel(req.GetChannel())
		if err != nil {
			return nil, err
		}
		filter.Channel = &channel
	}
	if version := strings.TrimSpace(req.GetVersion()); version != "" {
		filter.Version = &version
	}
	var releases []*quartermasterpb.EdgeRelease
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		rows, err := s.listEdgeReleasesNoRetry(ctx, filter)
		if err == nil {
			releases = rows
		}
		return err
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &quartermasterpb.ListEdgeReleasesResponse{Releases: releases}, nil
}

func (s *QuartermasterServer) listEdgeReleasesNoRetry(ctx context.Context, filter quartermasterdb.EdgeReleaseFilter) ([]*quartermasterpb.EdgeRelease, error) {
	rows, err := quartermasterdb.New(s.db).ListEdgeReleases(ctx, filter)
	if err != nil {
		return nil, err
	}
	releases := make([]*quartermasterpb.EdgeRelease, 0, len(rows))
	for _, row := range rows {
		releases = append(releases, &quartermasterpb.EdgeRelease{
			Channel: row.Channel, Version: row.Version, ComponentsJson: row.ComponentsJSON,
			PublishedAt: timestamppb.New(row.PublishedAt),
		})
	}
	return releases, nil
}

func (s *QuartermasterServer) UpsertEdgeRelease(ctx context.Context, req *quartermasterpb.UpsertEdgeReleaseRequest) (*quartermasterpb.EdgeReleaseResponse, error) {
	if err := requireDelegatedAPITokenPermission(ctx, authz.ActionManageEdgeCluster); err != nil {
		return nil, err
	}
	tenantID := middleware.GetTenantID(ctx)
	ok, err := s.hasProviderLifecycleAuthority(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "provider authority required")
	}
	release := req.GetRelease()
	if release == nil || strings.TrimSpace(release.GetChannel()) == "" || strings.TrimSpace(release.GetVersion()) == "" {
		return nil, status.Error(codes.InvalidArgument, "release channel and version required")
	}
	channel, err := normalizeReleaseTargetChannel(release.GetChannel())
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(release.GetVersion())
	components, err := normalizeJSONObject(release.GetComponentsJson(), "components_json")
	if err != nil {
		return nil, err
	}
	if validateErr := validateEdgeReleaseComponents(components); validateErr != nil {
		return nil, validateErr
	}
	publishedAt := time.Now()
	if release.GetPublishedAt() != nil {
		publishedAt = release.GetPublishedAt().AsTime()
	}
	var saved *quartermasterpb.EdgeRelease
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		row, queryErr := quartermasterdb.New(s.db).UpsertEdgeRelease(ctx, quartermasterdb.UpsertEdgeReleaseParams{
			Channel: channel, Version: version, ComponentsJSON: components, PublishedAt: publishedAt,
		})
		if queryErr == nil {
			saved = &quartermasterpb.EdgeRelease{Channel: row.Channel, Version: row.Version,
				ComponentsJson: row.ComponentsJSON, PublishedAt: timestamppb.New(row.PublishedAt)}
		}
		return queryErr
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "upsert release: %v", err)
	}
	return &quartermasterpb.EdgeReleaseResponse{Release: saved}, nil
}

func validateEdgeReleaseComponents(raw string) error {
	type releaseArtifact struct {
		ArtifactURL string `json:"artifact_url"`
		Checksum    string `json:"checksum"`
	}
	var components map[string]struct {
		Version   string                     `json:"version"`
		Artifacts map[string]releaseArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal([]byte(raw), &components); err != nil {
		return status.Errorf(codes.InvalidArgument, "components_json must be an object: %v", err)
	}
	hasUpdateableComponent := false
	for component, values := range components {
		if !validEdgeReleaseComponent(component) {
			return status.Errorf(codes.InvalidArgument, "unsupported release component %q", component)
		}
		version := strings.TrimSpace(values.Version)
		if version == "" {
			return status.Errorf(codes.InvalidArgument, "%s version required", component)
		}
		if !envLineValueSafe(version) {
			return status.Errorf(codes.InvalidArgument, "%s version contains unsupported control characters", component)
		}
		if component == "config_schema" {
			continue
		}
		hasUpdateableComponent = true
		if len(values.Artifacts) == 0 {
			return status.Errorf(codes.InvalidArgument, "%s artifacts required", component)
		}
		for platform, artifact := range values.Artifacts {
			if !validReleasePlatformKey(platform) {
				return status.Errorf(codes.InvalidArgument, "%s artifact platform %q invalid", component, platform)
			}
			if strings.TrimSpace(artifact.ArtifactURL) == "" {
				return status.Errorf(codes.InvalidArgument, "%s artifact_url required for %s", component, platform)
			}
			if strings.TrimSpace(artifact.Checksum) == "" {
				return status.Errorf(codes.InvalidArgument, "%s checksum required for %s", component, platform)
			}
			if err := validateReleaseChecksum(artifact.Checksum); err != nil {
				return status.Errorf(codes.InvalidArgument, "%s checksum invalid for %s: %v", component, platform, err)
			}
		}
	}
	if !hasUpdateableComponent {
		return status.Error(codes.InvalidArgument, "components_json must include at least one updateable edge component")
	}
	return nil
}

func validReleasePlatformKey(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return false
	}
	if strings.Contains(value, "/") {
		parts := strings.Split(value, "/")
		return len(parts) == 2 && parts[0] != "" && parts[1] != ""
	}
	parts := strings.SplitN(value, "-", 2)
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

func validateReleaseChecksum(value string) error {
	value = strings.TrimSpace(value)
	algo, digest, ok := strings.Cut(value, ":")
	if !ok {
		algo, digest = "sha256", value
	}
	var hexLen int
	switch strings.ToLower(strings.TrimSpace(algo)) {
	case "sha256":
		hexLen = sha256.Size * 2
	case "sha512":
		hexLen = sha512.Size * 2
	default:
		return fmt.Errorf("unsupported checksum algorithm %q", algo)
	}
	digest = strings.TrimSpace(digest)
	if len(digest) != hexLen {
		return fmt.Errorf("digest must be %d hex characters", hexLen)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return fmt.Errorf("digest must be hex: %w", err)
	}
	return nil
}

func validEdgeReleaseComponent(component string) bool {
	switch component {
	case "helmsman", "mist", "caddy", "config_schema":
		return true
	default:
		return false
	}
}

func envLineValueSafe(value string) bool {
	return !strings.ContainsAny(value, "\r\n\x00")
}

func (s *QuartermasterServer) GetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.GetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error) {
	clusterID := strings.TrimSpace(req.GetClusterId())
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	if _, err := s.authorizeClusterReleaseTarget(ctx, clusterID, authz.ActionReadPrivateInfrastructure); err != nil {
		return nil, err
	}
	target, err := s.queryClusterReleaseTarget(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	return &quartermasterpb.ClusterReleaseTargetResponse{Target: target}, nil
}

func (s *QuartermasterServer) ListClusterReleaseTargets(ctx context.Context, req *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error) {
	filter := quartermasterdb.ClusterReleaseTargetFilter{}
	if clusterID := strings.TrimSpace(req.GetClusterId()); clusterID != "" {
		if _, err := s.authorizeClusterReleaseTarget(ctx, clusterID, authz.ActionReadPrivateInfrastructure); err != nil {
			return nil, err
		}
		filter.ClusterID = &clusterID
	} else {
		if err := requireDelegatedAPITokenPermission(ctx, authz.ActionReadPrivateInfrastructure); err != nil {
			return nil, err
		}
		tenantID := middleware.GetTenantID(ctx)
		ok, err := s.hasProviderLifecycleAuthority(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "cluster_id required")
		}
	}
	var targets []*quartermasterpb.ClusterReleaseTarget
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		rows, err := s.listClusterReleaseTargetsNoRetry(ctx, filter)
		if err == nil {
			targets = rows
		}
		return err
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &quartermasterpb.ListClusterReleaseTargetsResponse{Targets: targets}, nil
}

func (s *QuartermasterServer) listClusterReleaseTargetsNoRetry(ctx context.Context, filter quartermasterdb.ClusterReleaseTargetFilter) ([]*quartermasterpb.ClusterReleaseTarget, error) {
	rows, err := quartermasterdb.New(s.db).ListClusterReleaseTargets(ctx, filter)
	if err != nil {
		return nil, err
	}
	targets := make([]*quartermasterpb.ClusterReleaseTarget, 0, len(rows))
	for _, row := range rows {
		targets = append(targets, releaseTargetProto(row))
	}
	return targets, nil
}

func (s *QuartermasterServer) SetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.SetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error) {
	target, conditional := req.GetTarget(), req.GetConditional()
	if unpause := req.GetUnpause(); unpause != nil {
		if target != nil || conditional != nil {
			return nil, status.Error(codes.InvalidArgument, "set only one of target, conditional and unpause")
		}
		return s.unpauseClusterReleaseTarget(ctx, unpause)
	}
	if conditional != nil {
		if target != nil {
			return nil, status.Error(codes.InvalidArgument, "set either target or conditional, not both")
		}
		if target = conditional.GetTarget(); target == nil {
			return nil, status.Error(codes.InvalidArgument, "conditional target required")
		}
	}
	if target == nil || strings.TrimSpace(target.GetClusterId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster target required")
	}
	clusterID := strings.TrimSpace(target.GetClusterId())
	expected, err := expectedReleaseTarget(clusterID, conditional.GetExpected())
	if err != nil {
		return nil, err
	}
	ownerTenantID, err := s.authorizeClusterReleaseTarget(ctx, clusterID, authz.ActionManageEdgeCluster)
	if err != nil {
		return nil, err
	}
	rolloutPlan, err := normalizeJSONObject(firstNonEmptyString(target.GetRolloutPlanJson(), "{}"), "rollout_plan_json")
	if err != nil {
		return nil, err
	}
	if validateErr := validateRolloutPlanJSON(rolloutPlan); validateErr != nil {
		return nil, validateErr
	}
	channel, err := normalizeReleaseTargetChannel(target.GetChannel())
	if err != nil {
		return nil, err
	}
	targetVersion := strings.TrimSpace(target.GetTargetVersion())
	var saved *quartermasterpb.ClusterReleaseTarget
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		if existsErr := s.ensureEdgeReleaseTargetExists(ctx, channel, targetVersion); existsErr != nil {
			return existsErr
		}
		write := func(queries *quartermasterdb.Queries) error {
			params := quartermasterdb.UpsertClusterReleaseTargetParams{
				ClusterID: clusterID, Channel: channel, TargetVersion: targetVersion,
				RolloutPlanJSON: rolloutPlan, Paused: target.GetPaused(),
			}
			save := queries.UpsertClusterReleaseTarget
			if conditional != nil {
				save = func(ctx context.Context, arg quartermasterdb.UpsertClusterReleaseTargetParams) (quartermasterdb.ClusterReleaseTargetRow, error) {
					return saveReleaseTargetIfUnchanged(ctx, queries, arg, expected)
				}
			}
			row, queryErr := save(ctx, params)
			if queryErr == nil {
				saved = releaseTargetProto(row)
			}
			return queryErr
		}
		if ownerTenantID == "" {
			return write(quartermasterdb.New(s.db))
		}
		return database.WithPostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			if ownerErr := requireClusterOwnerTx(ctx, tx, clusterID, ownerTenantID); ownerErr != nil {
				return ownerErr
			}
			return write(quartermasterdb.New(tx))
		})
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "set release target: %v", err)
	}
	return &quartermasterpb.ClusterReleaseTargetResponse{Target: saved}, nil
}

// errReleaseTargetChanged is not Aborted, because clients retry that code.
var errReleaseTargetChanged = status.Error(codes.FailedPrecondition, "cluster release target changed; read it again")

// expectedReleaseTarget returns the stored row that a conditional save
// expects, or nil when there must be none. Decoding the plan could change its
// numbers, so it stays as it was read.
func expectedReleaseTarget(clusterID string, expected *quartermasterpb.ClusterReleaseTarget) (*quartermasterdb.ClusterReleaseTargetRow, error) {
	if expected == nil {
		return nil, nil
	}
	if expected.GetClusterId() != clusterID {
		return nil, status.Error(codes.InvalidArgument, "expected target must be of the same cluster")
	}
	if expected.GetUpdatedAt().CheckValid() != nil {
		return nil, status.Error(codes.InvalidArgument, "expected target needs the updated_at that was read")
	}
	if !json.Valid([]byte(expected.GetRolloutPlanJson())) {
		return nil, status.Error(codes.InvalidArgument, "expected target needs the rollout plan that was read")
	}
	return &quartermasterdb.ClusterReleaseTargetRow{
		ClusterID: clusterID, Channel: expected.GetChannel(), TargetVersion: expected.GetTargetVersion(),
		RolloutPlanJSON: expected.GetRolloutPlanJson(), Paused: expected.GetPaused(), UpdatedAt: expected.GetUpdatedAt().AsTime(),
	}, nil
}

// saveReleaseTargetIfUnchanged saves arg only while the stored target is
// expected. If nothing was saved, it succeeds when the stored target already
// has arg's values: an earlier attempt can commit although its reply was lost.
func saveReleaseTargetIfUnchanged(ctx context.Context, queries *quartermasterdb.Queries, arg quartermasterdb.UpsertClusterReleaseTargetParams, expected *quartermasterdb.ClusterReleaseTargetRow) (quartermasterdb.ClusterReleaseTargetRow, error) {
	saved, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, arg, expected)
	if !errors.Is(err, sql.ErrNoRows) {
		return saved, err
	}
	stored, err := queries.GetClusterReleaseTarget(ctx, arg.ClusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return stored, errReleaseTargetChanged
	}
	if err != nil {
		return stored, err
	}
	// arg's plan is normalized, and the stored one is in the database's format.
	storedPlan, err := normalizeJSONObject(stored.RolloutPlanJSON, "rollout_plan_json")
	if err != nil {
		return stored, err
	}
	if stored.Channel != arg.Channel || stored.TargetVersion != arg.TargetVersion || storedPlan != arg.RolloutPlanJSON || stored.Paused != arg.Paused {
		return stored, errReleaseTargetChanged
	}
	return stored, nil
}

// unpauseClusterReleaseTarget unpauses one target in the transaction that locks
// every expected target. A second request from the same read waits for the
// first and then finds a changed target. Unlike a conditional save, it never
// succeeds for a target that another attempt unpaused, because a caller whose
// reply was lost must read the targets again and check the clusters again.
func (s *QuartermasterServer) unpauseClusterReleaseTarget(ctx context.Context, req *quartermasterpb.UnpauseClusterReleaseTarget) (*quartermasterpb.ClusterReleaseTargetResponse, error) {
	clusterID := req.GetClusterId()
	expected := make(map[string]*quartermasterdb.ClusterReleaseTargetRow, len(req.GetExpected()))
	for _, target := range req.GetExpected() {
		id := target.GetClusterId()
		if id == "" || expected[id] != nil {
			return nil, status.Error(codes.InvalidArgument, "expected targets must each have their own cluster_id")
		}
		row, err := expectedReleaseTarget(id, target)
		if err != nil {
			return nil, err
		}
		expected[id] = row
	}
	unpaused := expected[clusterID]
	if unpaused == nil {
		return nil, status.Error(codes.InvalidArgument, "expected targets must include the one to unpause")
	}
	// Publishing moves a target that follows its channel, so which clusters are
	// on its release could change right after the check.
	if !unpaused.Paused || unpaused.TargetVersion == "" {
		return nil, status.Error(codes.FailedPrecondition, "the target to unpause must be paused and pinned to a version")
	}
	// Channels can publish the same version, and an unpaused target that follows
	// any channel can run this release, so both count as being on it.
	clusterIDs := slices.Sorted(maps.Keys(expected))
	var mustBeChecked []string
	for _, id := range clusterIDs {
		other := expected[id]
		if id != clusterID && !other.Paused &&
			(other.TargetVersion == "" || other.TargetVersion == unpaused.TargetVersion) {
			mustBeChecked = append(mustBeChecked, id)
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(req.GetCheckedClusterIds())), mustBeChecked) {
		return nil, status.Error(codes.FailedPrecondition, "checked_cluster_ids must name exactly the other clusters that are unpaused and may be on this release")
	}

	owners := make(map[string]string, len(clusterIDs))
	for _, id := range clusterIDs {
		ownerTenantID, err := s.authorizeClusterReleaseTarget(ctx, id, authz.ActionManageEdgeCluster)
		if err != nil {
			return nil, err
		}
		owners[id] = ownerTenantID
	}
	var saved *quartermasterpb.ClusterReleaseTarget
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		// Other saves lock the cluster before its target. This locks every
		// cluster first, and both kinds of lock in the same order.
		for _, id := range clusterIDs {
			if owners[id] != "" {
				if err := requireClusterOwnerTx(ctx, tx, id, owners[id]); err != nil {
					return err
				}
			}
		}
		queries := quartermasterdb.New(tx)
		for _, id := range clusterIDs {
			err := queries.LockClusterReleaseTargetIfUnchanged(ctx, *expected[id])
			if errors.Is(err, sql.ErrNoRows) {
				return errReleaseTargetChanged
			}
			if err != nil {
				return err
			}
		}
		row, err := queries.UnpauseLockedClusterReleaseTarget(ctx, clusterID)
		if err != nil {
			return err
		}
		saved = releaseTargetProto(row)
		return nil
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "unpause release target: %v", err)
	}
	return &quartermasterpb.ClusterReleaseTargetResponse{Target: saved}, nil
}

func (s *QuartermasterServer) ensureEdgeReleaseTargetExists(ctx context.Context, channel, version string) error {
	var exists bool
	queries := quartermasterdb.New(s.db)
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		exists, queryErr = queries.EdgeReleaseTargetExists(ctx, channel, version)
		return queryErr
	})
	if err != nil {
		return status.Errorf(codes.Internal, "check edge release target: %v", err)
	}
	if exists {
		return nil
	}
	if strings.TrimSpace(version) == "" {
		return status.Errorf(codes.InvalidArgument, "edge release channel %s has no published releases", channel)
	}
	return status.Errorf(codes.InvalidArgument, "edge release %s:%s is not published", channel, version)
}

// authorizeClusterReleaseTarget returns the tenant whose ownership allowed the
// action. It is empty for a service, platform operator or provider.
func (s *QuartermasterServer) authorizeClusterReleaseTarget(ctx context.Context, clusterID string, action authz.Action) (string, error) {
	if err := requireDelegatedAPITokenPermission(ctx, action); err != nil {
		return "", err
	}
	tenantID := middleware.GetTenantID(ctx)
	ok, err := s.hasProviderLifecycleAuthority(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if ok {
		return "", nil
	}
	if tenantID == "" {
		return "", status.Error(codes.Unauthenticated, "authentication required")
	}
	if actorErr := requireTenantResourceActor(ctx, tenantID, action); actorErr != nil {
		return "", actorErr
	}
	authorized, err := quartermasterdb.New(s.db).TenantOwnsActiveCluster(ctx, clusterID, tenantID)
	if err != nil {
		return "", status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !authorized {
		return "", status.Error(codes.PermissionDenied, "cluster owner access required")
	}
	return tenantID, nil
}

func (s *QuartermasterServer) queryClusterReleaseTarget(ctx context.Context, clusterID string) (*quartermasterpb.ClusterReleaseTarget, error) {
	var target *quartermasterpb.ClusterReleaseTarget
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		rowTarget, err := s.queryClusterReleaseTargetNoRetry(ctx, clusterID)
		if err == nil {
			target = rowTarget
		}
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "cluster release target not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get release target: %v", err)
	}
	return target, nil
}

func (s *QuartermasterServer) queryClusterReleaseTargetNoRetry(ctx context.Context, clusterID string) (*quartermasterpb.ClusterReleaseTarget, error) {
	row, err := quartermasterdb.New(s.db).GetClusterReleaseTarget(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	return releaseTargetProto(row), nil
}

func releaseTargetProto(row quartermasterdb.ClusterReleaseTargetRow) *quartermasterpb.ClusterReleaseTarget {
	return &quartermasterpb.ClusterReleaseTarget{
		ClusterId: row.ClusterID, Channel: row.Channel, TargetVersion: row.TargetVersion,
		RolloutPlanJson: row.RolloutPlanJSON, Paused: row.Paused, UpdatedAt: timestamppb.New(row.UpdatedAt),
		ControlCellSwitching: row.ControlCellSwitching,
	}
}

func normalizeJSONObject(raw, field string) (string, error) {
	if raw == "" {
		raw = "{}"
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return "", status.Errorf(codes.InvalidArgument, "%s must be a JSON object", field)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "%s must be a JSON object", field)
	}
	return string(encoded), nil
}

type rolloutPlanConfig struct {
	Canary               bool   `json:"canary"`
	CanaryCount          int    `json:"canary_count"`
	BatchSize            int    `json:"batch_size"`
	CapacityFloor        int    `json:"capacity_floor"`
	CapacityFloorPercent int    `json:"capacity_floor_percent"`
	MaxFailed            int    `json:"max_failed"`
	ErrorAbort           bool   `json:"error_abort"`
	DrainDeadline        string `json:"drain_deadline"`
	Force                bool   `json:"force"`
}

func validateRolloutPlanJSON(raw string) error {
	var plan rolloutPlanConfig
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		return status.Errorf(codes.InvalidArgument, "rollout_plan_json invalid: %v", err)
	}
	if plan.CapacityFloor != 0 || plan.CapacityFloorPercent != 0 {
		return status.Error(codes.InvalidArgument, "rollout_plan_json capacity_floor fields are not supported for edge release targets")
	}
	if strings.TrimSpace(plan.DrainDeadline) != "" {
		if _, err := time.ParseDuration(plan.DrainDeadline); err != nil {
			return status.Errorf(codes.InvalidArgument, "rollout_plan_json drain_deadline must be a Go duration")
		}
	}
	return nil
}

func normalizeReleaseTargetChannel(channel string) (string, error) {
	channel = strings.ToLower(strings.TrimSpace(channel))
	switch channel {
	case "stable", "candidate", "rc":
		return channel, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "unsupported release channel %q", channel)
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// UpdateNodeHardware updates the hardware specs for a node (detected at startup by Helmsman)
// Called by Foghorn when processing Register message with hardware info
func (s *QuartermasterServer) UpdateNodeHardware(ctx context.Context, req *quartermasterpb.UpdateNodeHardwareRequest) (*emptypb.Empty, error) {
	if err := requireServiceOrPlatformOperator(ctx, "UpdateNodeHardware"); err != nil {
		return nil, err
	}
	nodeID := req.GetNodeId()
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id required")
	}

	// Update hardware specs and last_heartbeat timestamp
	rows, err := quartermasterdb.New(s.db).UpdateNodeHardwareRecord(ctx, quartermasterdb.UpdateNodeHardwareRecordParams{
		NodeID: nodeID, CpuCores: req.CpuCores, MemoryGB: req.MemoryGb, DiskGB: req.DiskGb,
	})
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"node_id": nodeID,
			"error":   err,
		}).Error("Failed to update node hardware specs")
		return nil, status.Errorf(codes.Internal, "failed to update hardware specs: %v", err)
	}

	if rows == 0 {
		// Node not found - this is OK, it might not be enrolled yet
		s.logger.WithField("node_id", nodeID).Debug("Node not found for hardware update (may not be enrolled yet)")
		return &emptypb.Empty{}, nil
	}

	s.logger.WithFields(logging.Fields{
		"node_id":   nodeID,
		"cpu_cores": req.GetCpuCores(),
		"memory_gb": req.GetMemoryGb(),
		"disk_gb":   req.GetDiskGb(),
	}).Debug("Updated node hardware specs")

	return &emptypb.Empty{}, nil
}

// edgeServiceTypeDerivations maps each edge services.type to the predicate that
// decides whether a reporting node advertises it. The four capability subtypes
// gate on their NodeAliveness flag; aggregate `edge` is unconditional: any
// healthy edge node is an `edge` member regardless of capability. The list is
// closed; new edge service types must land here and in pkg/dns/public_services.go
// in the same change.
var edgeServiceTypeDerivations = []struct {
	serviceType string
	cap         func(c *quartermasterpb.EdgeCapabilities) bool
}{
	{"edge", func(c *quartermasterpb.EdgeCapabilities) bool { return true }},
	{"edge-ingest", func(c *quartermasterpb.EdgeCapabilities) bool { return c.GetIngest() }},
	{"edge-egress", func(c *quartermasterpb.EdgeCapabilities) bool { return c.GetEgress() }},
	{"edge-storage", func(c *quartermasterpb.EdgeCapabilities) bool { return c.GetStorage() }},
	{"edge-processing", func(c *quartermasterpb.EdgeCapabilities) bool { return c.GetProcessing() }},
}

// dnsPairKey identifies the (cluster, service_type) tuple that scopes a
// Navigator.SyncDNS wakeup — for edge, pool-assigned, and physical services alike
// (cluster may be empty for a physical-only refresh).
type dnsPairKey struct {
	clusterID   string
	serviceType string
}

// nodeBefore captures the persisted node fields ReportAliveNodes diffs against
// the incoming payload.
type nodeBefore struct {
	clusterID, externalIP string
}

// instBefore captures the persisted service_instance state ReportAliveNodes
// diffs against per (node, edge-service_type).
type instBefore struct {
	clusterID, health string
	exists            bool
}

// latestNodeReports returns one entry per named node in node_id order: the
// last one of a node named twice. The fixed order makes overlapping reports
// lock node rows in the same sequence.
func latestNodeReports(nodes []*quartermasterpb.NodeAliveness) []*quartermasterpb.NodeAliveness {
	latest := make(map[string]*quartermasterpb.NodeAliveness, len(nodes))
	for _, n := range nodes {
		if id := strings.TrimSpace(n.GetNodeId()); id != "" {
			latest[id] = n
		}
	}
	out := make([]*quartermasterpb.NodeAliveness, 0, len(latest))
	for _, id := range slices.Sorted(maps.Keys(latest)) {
		out = append(out, latest[id])
	}
	return out
}

func (s *QuartermasterServer) ReportAliveNodes(ctx context.Context, req *quartermasterpb.ReportAliveNodesRequest) (*emptypb.Empty, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ReportAliveNodes"); err != nil {
		return nil, err
	}
	nodes := latestNodeReports(req.GetNodes())
	if len(nodes) == 0 {
		return &emptypb.Empty{}, nil
	}

	type capState struct {
		nodeID, clusterID, serviceType string
		healthy                        bool
	}
	type nodeUpdate struct {
		nodeID, clusterID, externalIP string
		isHealthy                     bool
		hasExternalIP                 bool
	}

	updates := make([]nodeUpdate, 0, len(nodes))
	caps := make([]capState, 0, len(nodes)*len(edgeServiceTypeDerivations))

	for _, n := range nodes {
		id := strings.TrimSpace(n.GetNodeId())
		u := nodeUpdate{
			nodeID:    id,
			clusterID: strings.TrimSpace(n.GetClusterId()),
			isHealthy: n.GetIsHealthy(),
		}
		if raw := strings.TrimSpace(n.GetExternalIp()); raw != "" {
			if parsed := net.ParseIP(raw); parsed != nil {
				u.externalIP = parsed.String()
				u.hasExternalIP = true
			} else {
				s.logger.WithFields(logging.Fields{
					"node_id":     id,
					"external_ip": raw,
				}).Warn("Rejecting non-IP external_ip from Foghorn ReportAliveNodes payload")
			}
		}
		updates = append(updates, u)

		for _, mapping := range edgeServiceTypeDerivations {
			caps = append(caps, capState{
				nodeID:      id,
				clusterID:   u.clusterID,
				serviceType: mapping.serviceType,
				healthy:     u.isHealthy && mapping.cap(n.GetCapabilities()),
			})
		}
	}

	// Ensure edge service rows exist BEFORE the main tx: ensureServiceExists
	// uses its own transaction with an advisory lock. Catalog rows are never
	// deleted, so each type is ensured once per process rather than per report.
	for _, mapping := range edgeServiceTypeDerivations {
		if _, ensured := s.ensuredEdgeServices.Load(mapping.serviceType); ensured {
			continue
		}
		if _, err := s.ensureServiceExists(ctx, mapping.serviceType, "http"); err != nil {
			return nil, err
		}
		s.ensuredEdgeServices.Store(mapping.serviceType, struct{}{})
	}
	refreshAfter := quartermasterdb.HealthRefreshAfterSeconds(s.physicalEndpointStaleSeconds, foghornEdgeReportGap)

	var priorNodes map[string]nodeBefore
	var priorInst map[string]instBefore
	err := database.WithRetryablePostgresTx(ctx, s.db, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(tx *sql.Tx) error {
		// Pre-read prior node state (external_ip, cluster_id) so we can detect
		// IP/cluster deltas that need Navigator wakeups even when health doesn't flip.
		nodeIDs := make([]string, 0, len(updates))
		for _, u := range updates {
			nodeIDs = append(nodeIDs, u.nodeID)
		}
		txQueries := quartermasterdb.New(tx)
		nodeRows, err := txQueries.ListPriorNodeStates(ctx, nodeIDs)
		if err != nil {
			return fmt.Errorf("read prior node state: %w", err)
		}
		priorNodes = make(map[string]nodeBefore, len(nodeRows))
		for _, row := range nodeRows {
			priorNodes[row.NodeID] = nodeBefore{clusterID: row.ClusterID, externalIP: row.ExternalIP}
		}

		// Warn, but don't mutate, when Foghorn's view of cluster_id disagrees
		// with the persisted value. Cluster moves require FK-deferred row moves
		// of dependent service_instances (see api_tenants/internal/bootstrap/nodes.go).
		// ReportAliveNodes is the wrong authority for that; only operator paths
		// move clusters.
		for _, u := range updates {
			if u.clusterID == "" {
				continue
			}
			if prior, ok := priorNodes[u.nodeID]; ok && prior.clusterID != "" && prior.clusterID != u.clusterID {
				s.logger.WithFields(logging.Fields{
					"node_id":           u.nodeID,
					"reported_cluster":  u.clusterID,
					"persisted_cluster": prior.clusterID,
				}).Warn("Foghorn reported cluster_id differs from persisted; cluster moves must go through operator path, not heartbeat")
			}
		}

		// Pre-read prior service_instances state before writes. Yugabyte can
		// only query-layer-retry read restarts when no earlier statement in the
		// transaction has changed the snapshot; keeping both prior reads first
		// avoids turning a harmless retryable read into a failed transaction.
		siRows, err := txQueries.ListPriorEdgeInstanceStates(ctx, nodeIDs)
		if err != nil {
			return fmt.Errorf("failed to read prior edge service health: %w", err)
		}
		priorInst = make(map[string]instBefore, len(siRows))
		for _, row := range siRows {
			priorInst[row.NodeID+"|"+row.ServiceType] = instBefore{clusterID: row.ClusterID, health: row.HealthStatus, exists: true}
		}

		// Per-node heartbeat + external_ip. Heartbeat is refreshed only for
		// healthy nodes, and only once it is edgeHeartbeatRefreshAfterSeconds
		// old; a changed external_ip is written at once. Edge DNS membership
		// reads service_instances.health_status set below, so last_heartbeat
		// stays a liveness signal for display and Privateer-node checks.
		upNodeIDs := make([]string, 0, len(updates))
		upExternalIPs := make([]string, 0, len(updates))
		upRefreshHB := make([]bool, 0, len(updates))
		for _, u := range updates {
			upNodeIDs = append(upNodeIDs, u.nodeID)
			ip := ""
			if u.hasExternalIP {
				ip = u.externalIP
			}
			upExternalIPs = append(upExternalIPs, ip)
			upRefreshHB = append(upRefreshHB, u.isHealthy)
		}
		if execErr := txQueries.UpdateReportedNodes(ctx, quartermasterdb.UpdateReportedNodesParams{
			NodeIDs: upNodeIDs, ExternalIPs: upExternalIPs, RefreshHeartbeat: upRefreshHB,
			HeartbeatRefreshAfterSeconds: edgeHeartbeatRefreshAfterSeconds,
		}); execErr != nil {
			return fmt.Errorf("failed to update node state: %w", execErr)
		}

		// The reporting cell becomes a node's control cell when this is the
		// node's newest observation; control-cell reassignment completes on it.
		// The same cell's observation is refreshed only where the
		// reassignment window reads it.
		if reporterCellID := strings.TrimSpace(req.GetReporterCellId()); reporterCellID != "" {
			observedNodeIDs := make([]string, 0, len(nodes))
			observedAts := make([]time.Time, 0, len(nodes))
			for _, n := range nodes {
				id := strings.TrimSpace(n.GetNodeId())
				if n.GetObservedAt() == nil {
					continue
				}
				observedNodeIDs = append(observedNodeIDs, id)
				observedAts = append(observedAts, n.GetObservedAt().AsTime())
			}
			if len(observedNodeIDs) > 0 {
				if execErr := txQueries.RecordNodeControlCellObservations(ctx, reporterCellID, observedNodeIDs, observedAts, controlCellObservationRefreshAfterSeconds); execErr != nil {
					return fmt.Errorf("failed to record node control cell: %w", execErr)
				}
			}
		}

		// Derived edge service rows. A row is inserted only when the derivation
		// is true: a capability the node never advertised gets no row. A
		// capability that turned false on an existing row becomes 'unhealthy'.
		var healthyCaps quartermasterdb.UpsertHealthyEdgeInstancesParams
		var droppedCaps quartermasterdb.MarkEdgeInstancesUnhealthyParams
		healthyCaps.RefreshAfterSeconds = refreshAfter
		for _, c := range caps {
			_, hadRow := priorInst[c.nodeID+"|"+c.serviceType]
			switch {
			case c.healthy:
				healthyCaps.NodeIDs = append(healthyCaps.NodeIDs, c.nodeID)
				healthyCaps.ServiceTypes = append(healthyCaps.ServiceTypes, c.serviceType)
			case hadRow:
				droppedCaps.NodeIDs = append(droppedCaps.NodeIDs, c.nodeID)
				droppedCaps.ServiceTypes = append(droppedCaps.ServiceTypes, c.serviceType)
			}
		}
		if execErr := txQueries.MarkEdgeInstancesUnhealthy(ctx, droppedCaps); execErr != nil {
			return fmt.Errorf("mark edge instances unhealthy: %w", execErr)
		}
		if activateErr := s.activateReportedPrivateClusters(ctx, tx, nodes); activateErr != nil {
			return activateErr
		}
		// Operator status is authoritative over capability flags: a node in
		// maintenance/offline/retired/evicted must not be re-enabled by a stale
		// Foghorn heartbeat, so the statement writes only rows of active nodes.
		// It runs last because a new row takes the mesh topology lock, which
		// node enrollment waits for.
		if execErr := txQueries.UpsertHealthyEdgeInstances(ctx, healthyCaps); execErr != nil {
			return fmt.Errorf("upsert healthy edge instances: %w", execErr)
		}
		return nil
	})
	if err != nil {
		// A foreign key failure may be a missing catalog row; ensure the types
		// again on the next report rather than trusting this process's memory.
		// Any other failure keeps them: ensuring all five again would spend the
		// next report's deadline on work that was already done.
		if database.SQLState(err) == "23503" {
			for _, mapping := range edgeServiceTypeDerivations {
				s.ensuredEdgeServices.Delete(mapping.serviceType)
			}
		}
		return nil, status.Errorf(codes.Internal, "report alive nodes: %v", err)
	}

	// Compute dirty (cluster, type) pairs across two change axes:
	//   - health_status flip on an edge service instance
	//   - external_ip change on the underlying node (A record value changes)
	//
	// Cluster moves are not mutated here, so the dirty cluster is always the
	// persisted cluster from prior row state or the node row.
	dirty := map[dnsPairKey]struct{}{}
	for _, c := range caps {
		prior, hadRow := priorInst[c.nodeID+"|"+c.serviceType]
		newHealth := "unhealthy"
		if c.healthy {
			newHealth = "healthy"
		}
		clusterForDirty := ""
		if hadRow {
			clusterForDirty = prior.clusterID
		} else if pn, ok := priorNodes[c.nodeID]; ok {
			clusterForDirty = pn.clusterID
		}
		if clusterForDirty == "" {
			continue
		}
		switch {
		case !hadRow && c.healthy:
			dirty[dnsPairKey{clusterForDirty, c.serviceType}] = struct{}{}
		case hadRow && prior.health != newHealth:
			dirty[dnsPairKey{clusterForDirty, c.serviceType}] = struct{}{}
		}
	}
	// IP deltas at the node level: wake every edge service pair for the persisted cluster.
	for _, u := range updates {
		prior, ok := priorNodes[u.nodeID]
		if !ok || prior.clusterID == "" {
			continue
		}
		if !u.hasExternalIP || prior.externalIP == u.externalIP {
			continue
		}
		for _, mapping := range edgeServiceTypeDerivations {
			dirty[dnsPairKey{prior.clusterID, mapping.serviceType}] = struct{}{}
		}
		// A node IP change moves the A record value of every pool-assigned service it
		// hosts: the node-keyed physical record (<service>.<node>.infra.<root>) and the
		// pooled record of each SERVED media cluster (livepeer.<cluster>, …). These are
		// node-keyed/SCA-keyed, not edge caps, so the loops above never wake them — wake
		// by served cluster (physical-only fallback) per pool type.
		for _, poolType := range dns.PoolAssignedServiceTypes() {
			s.fireNavigatorSyncForPoolClusters(poolType, s.servedClustersForNodeType(ctx, u.nodeID, poolType))
		}
	}
	if len(dirty) > 0 {
		s.fireNavigatorSyncForPairs(dirty)
	}

	return &emptypb.Empty{}, nil
}

// fireNavigatorSyncForPairs dispatches Navigator.SyncDNS for each dirty
// (cluster, service_type) pair. Each pair gets an independent context so a slow
// Bunny/Cloudflare write cannot cancel the rest of the batch.
func (s *QuartermasterServer) fireNavigatorSyncForPairs(pairs map[dnsPairKey]struct{}) {
	if s.navigatorClient == nil || len(pairs) == 0 {
		return
	}
	ordered := make([]dnsPairKey, 0, len(pairs))
	for p := range pairs {
		ordered = append(ordered, p)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].clusterID == ordered[j].clusterID {
			return ordered[i].serviceType < ordered[j].serviceType
		}
		return ordered[i].clusterID < ordered[j].clusterID
	})

	go func(pairs []dnsPairKey) {
		sem := make(chan struct{}, navigatorDNSSyncConcurrency)
		var wg sync.WaitGroup
		for _, p := range pairs {
			p := p
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()

				ctx, cancel := context.WithTimeout(context.Background(), navigatorDNSSyncTimeout)
				defer cancel()

				clusterID := p.clusterID
				req := &dnspb.SyncDNSRequest{
					ServiceType: p.serviceType,
					ClusterId:   &clusterID,
				}
				started := time.Now()
				resp, err := s.navigatorClient.SyncDNS(ctx, req)
				if err != nil {
					s.logger.WithError(err).WithFields(logging.Fields{
						"cluster_id":   p.clusterID,
						"service_type": p.serviceType,
					}).Warn("Navigator SyncDNS notify failed; 60s repair loop will converge")
					return
				}
				if !resp.GetSuccess() {
					s.logger.WithFields(logging.Fields{
						"cluster_id":   p.clusterID,
						"service_type": p.serviceType,
						"message":      resp.GetMessage(),
						"errors":       resp.GetErrors(),
					}).Warn("Navigator SyncDNS notify completed with errors; 60s repair loop will converge")
					return
				}
				s.logger.WithFields(logging.Fields{
					"cluster_id":   p.clusterID,
					"service_type": p.serviceType,
					"duration_ms":  time.Since(started).Milliseconds(),
				}).Debug("Navigator SyncDNS notify completed")
			}()
		}
		wg.Wait()
	}(ordered)
}

// fireNavigatorSyncForPoolClusters wakes Navigator for a pool-assigned/physical
// service across the SERVED media clusters — pooled DNS (livepeer.<media-cluster>,
// …) is keyed by service_cluster_assignments.cluster_id, not the instance's physical
// host cluster, so waking by served cluster is what keeps pooled DNS event-driven.
// Each cluster-scoped SyncDNS also refreshes the node-keyed physical records; with
// no served clusters (e.g. an unassigned gateway) it falls back to a physical-only
// refresh so the infra records still update. No-op for non-pool/physical types.
func (s *QuartermasterServer) fireNavigatorSyncForPoolClusters(serviceType string, clusters []string) {
	if !dns.IsPoolAssignedServiceType(serviceType) && !dns.IsPhysicalEndpointServiceType(serviceType) {
		return
	}
	// serviceType is the INSTANCE type (svc.type); Navigator.SyncDNS keys its pooled
	// record by the DNS-facing name (vmauth -> telemetry, others identity).
	wakeType := dns.PoolDNSWakeServiceType(serviceType)
	pairs := map[dnsPairKey]struct{}{}
	for _, c := range clusters {
		if strings.TrimSpace(c) != "" {
			pairs[dnsPairKey{c, wakeType}] = struct{}{}
		}
	}
	if len(pairs) == 0 {
		if !dns.IsPhysicalEndpointServiceType(serviceType) {
			return
		}
		pairs[dnsPairKey{"", wakeType}] = struct{}{} // physical-only
	}
	s.fireNavigatorSyncForPairs(pairs)
}

// servedClusters runs a SCA-resolution query for a read-side wake (node status,
// register, health poll). It is best-effort — the reconcile loop is the backstop —
// but it must not SILENTLY drop a partial read: any query/scan/iteration error is
// logged at Warn so a recurring resolution failure is visible, not invisible. The
// mutation paths that change membership (AddToServicePool, DrainServiceInstance) do
// NOT use this; they capture the affected clusters atomically via DELETE ...
// RETURNING so a failed read can never commit a mutation without a wake.
func (s *QuartermasterServer) servedClusters(ctx context.Context, query func(context.Context) ([]string, error)) []string {
	rows, err := query(ctx)
	if err != nil {
		s.logger.WithError(err).Warn("Failed to resolve served clusters for DNS wake; reconcile loop will converge")
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, clusterID := range rows {
		if strings.TrimSpace(clusterID) != "" {
			out = append(out, clusterID)
		}
	}
	return out
}

// scanDeletedClusters drains a DELETE ... RETURNING cluster_id result into the
// distinct non-empty clusters plus the total deleted row count.
func (s *QuartermasterServer) servedClustersForInstanceName(ctx context.Context, instanceName, serviceType string) []string {
	queries := quartermasterdb.New(s.db)
	return s.servedClusters(ctx, func(ctx context.Context) ([]string, error) {
		return queries.ListServedClustersForInstance(ctx, quartermasterdb.ListServedClustersForInstanceParams{InstanceID: instanceName, ServiceType: serviceType})
	})
}

func (s *QuartermasterServer) servedClustersForNodeType(ctx context.Context, nodeID, serviceType string) []string {
	queries := quartermasterdb.New(s.db)
	return s.servedClusters(ctx, func(ctx context.Context) ([]string, error) {
		return queries.ListServedClustersForNode(ctx, quartermasterdb.ServedClustersForNodeParams{Identity: nodeID, ServiceType: serviceType})
	})
}

func resourceSnapshotComplete(snap *quartermasterpb.NodeResourceSnapshot) bool {
	return snap != nil && snap.GetRamTotalBytes() > 0 && snap.GetDiskTotalBytes() > 0 && snap.GetUptimeSeconds() > 0
}

func nodeSnapshotProto(cpu sql.NullFloat64, ramUsed, ramTotal, diskUsed, diskTotal, uptime sql.NullInt64, at sql.NullTime) *quartermasterpb.NodeResourceSnapshot {
	if !at.Valid {
		return nil
	}
	snapshot := &quartermasterpb.NodeResourceSnapshot{CollectedAt: timestamppb.New(at.Time)}
	if cpu.Valid {
		snapshot.CpuPercent = float32(cpu.Float64)
	}
	if ramUsed.Valid {
		snapshot.RamUsedBytes = uint64(ramUsed.Int64)
	}
	if ramTotal.Valid {
		snapshot.RamTotalBytes = uint64(ramTotal.Int64)
	}
	if diskUsed.Valid {
		snapshot.DiskUsedBytes = uint64(diskUsed.Int64)
	}
	if diskTotal.Valid {
		snapshot.DiskTotalBytes = uint64(diskTotal.Int64)
	}
	if uptime.Valid {
		snapshot.UptimeSeconds = uint64(uptime.Int64)
	}
	return snapshot
}

func (s *QuartermasterServer) queryNode(ctx context.Context, nodeID string) (*quartermasterpb.InfrastructureNode, error) {
	row, err := quartermasterdb.New(s.db).GetInfrastructureNode(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "node not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return nodeFromRecord(row), nil
}

func nodeFromRecord(row quartermasterdb.GetInfrastructureNodeRow) *quartermasterpb.InfrastructureNode {
	node := &quartermasterpb.InfrastructureNode{
		Id: row.ID, NodeId: row.NodeID, ClusterId: row.ClusterID, NodeName: row.NodeName, NodeType: row.NodeType,
		EnrollmentOrigin: row.EnrollmentOrigin,
		PlatformServices: row.PlatformServices,
		Capacity: nodeCapacityFromRecord(quartermasterdb.GetNodeCapacityRow{
			EgressBudgetBytesPerSec: row.EgressBudgetBytesPerSec, IngressBudgetBytesPerSec: row.IngressBudgetBytesPerSec,
			Revision: row.CapacityRevision, UpdatedBy: row.CapacityUpdatedBy, UpdatedAt: row.CapacityUpdatedAt,
		}),
		ResourceSnapshot: nodeSnapshotProto(row.SnapshotCpuPercent, row.SnapshotRamUsedBytes, row.SnapshotRamTotalBytes,
			row.SnapshotDiskUsedBytes, row.SnapshotDiskTotalBytes, row.SnapshotUptimeSeconds, row.SnapshotAt),
	}
	if row.InternalIp.Valid {
		node.InternalIp = &row.InternalIp.String
	}
	if row.ExternalIp.Valid {
		node.ExternalIp = &row.ExternalIp.String
	}
	if row.WireguardIp.Valid {
		node.WireguardIp = &row.WireguardIp.String
	}
	if row.WireguardPublicKey.Valid {
		node.WireguardPublicKey = &row.WireguardPublicKey.String
	}
	if row.WireguardListenPort.Valid {
		node.WireguardPort = &row.WireguardListenPort.Int32
	}
	if row.Region.Valid {
		node.Region = &row.Region.String
	}
	if row.AvailabilityZone.Valid {
		node.AvailabilityZone = &row.AvailabilityZone.String
	}
	if row.Latitude.Valid {
		node.Latitude = &row.Latitude.Float64
	}
	if row.Longitude.Valid {
		node.Longitude = &row.Longitude.Float64
	}
	if row.CpuCores.Valid {
		node.CpuCores = &row.CpuCores.Int32
	}
	if row.MemoryGb.Valid {
		node.MemoryGb = &row.MemoryGb.Int32
	}
	if row.DiskGb.Valid {
		node.DiskGb = &row.DiskGb.Int32
	}
	if row.LastHeartbeat.Valid {
		node.LastHeartbeat = timestamppb.New(row.LastHeartbeat.Time)
	}
	if row.AppliedMeshRevision.Valid {
		node.AppliedMeshRevision = &row.AppliedMeshRevision.String
	}
	if row.Status.Valid {
		node.Status = row.Status.String
	}
	if row.CreatedAt.Valid {
		node.CreatedAt = timestamppb.New(row.CreatedAt.Time)
	}
	if row.UpdatedAt.Valid {
		node.UpdatedAt = timestamppb.New(row.UpdatedAt.Time)
	}
	if row.OwnerTenantID != "" {
		node.OwnerTenantId = &row.OwnerTenantID
	}
	return node
}

func clusterFromListRow(row quartermasterdb.ClusterListRow) *quartermasterpb.InfrastructureCluster {
	cluster := &quartermasterpb.InfrastructureCluster{
		Id: row.ID, ClusterId: row.ClusterID, ClusterName: row.ClusterName, ClusterType: row.ClusterType,
		DeploymentModel: row.DeploymentModel, BaseUrl: row.BaseURL, KafkaBrokers: row.KafkaBrokers,
		MaxConcurrentStreams: row.MaxConcurrentStreams, MaxConcurrentViewers: row.MaxConcurrentViewers,
		HealthStatus: row.HealthStatus, IsActive: row.IsActive,
		IsDefaultCluster: row.IsDefaultCluster, IsPlatformOfficial: row.IsPlatformOfficial, PublicTopology: row.PublicTopology,
		AllowPrivatePullSources: row.AllowPrivatePullSources, ClusterClass: row.ClusterClass,
		CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt),
	}
	if row.OwnerTenantID.Valid {
		cluster.OwnerTenantId = &row.OwnerTenantID.String
	}
	if row.DatabaseURL.Valid {
		cluster.DatabaseUrl = &row.DatabaseURL.String
	}
	if row.PeriscopeURL.Valid {
		cluster.PeriscopeUrl = &row.PeriscopeURL.String
	}
	return cluster
}

// ListNodes returns nodes with optional filters
func (s *QuartermasterServer) ListNodes(ctx context.Context, req *quartermasterpb.ListNodesRequest) (*quartermasterpb.ListNodesResponse, error) {
	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	tenantID := middleware.GetTenantID(ctx)
	if ctxkeys.GetAuthType(ctx) != "service" {
		if err := requireTenantResourceActor(ctx, tenantID, authz.ActionReadPrivateInfrastructure); err != nil {
			return nil, err
		}
	}

	scope := quartermasterdb.NodeScopePublic
	if tenantID != "" {
		scope = quartermasterdb.NodeScopeTenant
	} else if ctxkeys.GetAuthType(ctx) == "service" {
		scope = quartermasterdb.NodeScopeService
	}
	filter := quartermasterdb.NodeListFilter{Scope: scope, TenantID: tenantID, ClusterID: req.GetClusterId(), NodeType: req.GetNodeType(), Region: req.GetRegion(), Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	var rows []quartermasterdb.GetInfrastructureNodeRow
	var total int32
	if queryErr := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var err error
		rows, total, err = quartermasterdb.New(s.db).ListInfrastructureNodesPage(ctx, filter)
		return err
	}); queryErr != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", queryErr)
	}
	nodes := make([]*quartermasterpb.InfrastructureNode, 0, len(rows))
	for _, row := range rows {
		nodes = append(nodes, nodeFromRecord(row))
	}
	resultsLen := len(nodes)
	hasMore := resultsLen > params.Limit
	if hasMore {
		nodes = nodes[:params.Limit]
	}
	if params.Direction == pagination.Backward {
		slices.Reverse(nodes)
	}

	// Build cursors from results
	var startCursor, endCursor string
	if len(nodes) > 0 {
		first := nodes[0]
		last := nodes[len(nodes)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	// Build response with proper hasNextPage/hasPreviousPage
	resp := &quartermasterpb.ListNodesResponse{
		Nodes:     nodes,
		ClusterId: req.GetClusterId(),
		NodeType:  req.GetNodeType(),
		Region:    req.GetRegion(),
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

// ListHealthyNodesForDNS returns infrastructure nodes eligible for DNS records.
//
// Most service types resolve through service_instances: a node is healthy when
// it has a matching row with health_status='healthy' and a recent
// last_health_check. Edge services use the same path; Foghorn's ReportAliveNodes
// owns those rows. Pool-assigned media services resolve their logical cluster
// through service_cluster_assignments.
//
// All paths require: accessible cluster, non-empty external_ip.
func (s *QuartermasterServer) ListHealthyNodesForDNS(ctx context.Context, req *quartermasterpb.ListHealthyNodesForDNSRequest) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListHealthyNodesForDNS"); err != nil {
		return nil, err
	}
	tenantID := middleware.GetTenantID(ctx)
	scope := quartermasterdb.NodeScopePublic
	if tenantID != "" {
		scope = quartermasterdb.NodeScopeTenant
	} else if ctxkeys.GetAuthType(ctx) == "service" {
		scope = quartermasterdb.NodeScopeService
	}

	staleThreshold := req.GetStaleThresholdSeconds()
	if staleThreshold <= 0 {
		staleThreshold = 300
	}

	serviceTypeFilter := req.GetServiceType()
	serviceLookupType := serviceTypeFilter
	if serviceTypeFilter == "telemetry" {
		// telemetry.<cluster> is the public remote-write ingress name; the
		// backing service registered in Quartermaster is vmauth.
		serviceLookupType = "vmauth"
	}

	// Aggregate `edge` and the edge-* capability subtypes both resolve through
	// the standard service_instances path: Foghorn's ReportAliveNodes writes a
	// durable health row per (node, edge service type), so DNS membership and
	// targeted Navigator wakeups react in seconds. The edge node is the media
	// cluster physically, so si.cluster_id == the logical media cluster.
	// Pool-style media services (foghorn, chandler, livepeer-gateway) resolve
	// their logical media-cluster identity via service_cluster_assignments.
	// Public telemetry DNS is backed by vmauth instances, but it has the same
	// logical-cluster shape: vmauth runs on observability hosts and receives one
	// assignment per media cluster it serves.
	// The physical service_instances row stays bound to the host cluster, so
	// reads must follow the assignment table to surface the right cluster_id.
	if dns.IsPoolAssignedServiceType(serviceLookupType) || serviceTypeFilter == "telemetry" {
		return s.listHealthyNodes(ctx, scope, tenantID, strings.TrimSpace(req.GetClusterId()), serviceLookupType, staleThreshold, true)
	}
	return s.listHealthyNodes(ctx, scope, tenantID, strings.TrimSpace(req.GetClusterId()), serviceLookupType, staleThreshold, false)
}

// provisionedPhysicalEndpointFQDNs returns the set of physical-endpoint FQDNs that
// have a desired physical ingress site (kind='physical') on an ACTIVE node.
// DiscoverServices gates public_instance_host advertisement on this so a consumer
// (Foghorn) is not handed a per-instance hostname before the node is provisioned
// for it, nor for a node the operator has taken non-active (whose infra A record
// Navigator prunes — the node-active predicate mirrors ListServiceInstancesByType).
// It is a DESIRED-state signal: it does not prove DNS is published or that the real
// TLS bundle has been synced (Navigator's reconcile and Privateer's cert sync still
// lag). Match is by exact FQDN, so it stays correct if other services gain physical
// endpoints.
func (s *QuartermasterServer) provisionedPhysicalEndpointFQDNs(ctx context.Context) (map[string]struct{}, error) {
	// Require the node be active, matching Navigator's physical inventory contract
	// (ListServiceInstancesByType gates on n.status='active'). Without this an
	// operator-offlined node would still hand Foghorn a public_instance_host whose
	// infra A record Navigator has already pruned — a non-routable broadcaster.
	// Health/freshness stays the consumer's filter; node status is the operator-
	// controlled, stable gate.
	var rows [][]byte
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		rows, queryErr = quartermasterdb.New(s.db).ListProvisionedPhysicalIngressDomains(ctx)
		return queryErr
	})
	if err != nil {
		return nil, err
	}
	out := map[string]struct{}{}
	for _, domainsJSON := range rows {
		domains, err := decodeIngressDomainsStrict(domainsJSON)
		if err != nil {
			return nil, fmt.Errorf("decode physical ingress domains: %w", err)
		}
		for _, d := range domains {
			out[strings.ToLower(strings.TrimSpace(d))] = struct{}{}
		}
	}
	return out, nil
}

// synthesizePublicHost builds the per-assignment FQDN for a pool-assigned
// service from DB cluster metadata. The same physical instance assigned to
// multiple media clusters returns a different public_host per requested
// cluster — so this is computed at lookup time rather than stored as static
// service_instances metadata.
func synthesizePublicHost(serviceType, clusterID, clusterName, baseURL string) string {
	root := dns.NormalizeDomainScope(baseURL)
	if root == "" {
		return ""
	}
	slug := dns.ClusterSlug(clusterID, clusterName)
	if slug == "" {
		return ""
	}
	scope := slug + "." + root
	fqdn, ok := dns.ServiceFQDN(serviceType, scope)
	if !ok {
		return ""
	}
	return fqdn
}

func (s *QuartermasterServer) listHealthyNodes(ctx context.Context, scope quartermasterdb.NodeListScope, tenantID, clusterID, serviceType string, staleThreshold int32, assigned bool) (*quartermasterpb.ListHealthyNodesForDNSResponse, error) {
	var healthy, unhealthy []quartermasterdb.GetInfrastructureNodeRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		healthy, unhealthy, queryErr = quartermasterdb.New(s.db).ListHealthyServiceNodes(ctx, quartermasterdb.HealthyNodeFilter{
			Scope: scope, TenantID: tenantID, ClusterID: clusterID, ServiceType: serviceType, StaleThreshold: staleThreshold, Assigned: assigned,
		})
		return queryErr
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	resp := &quartermasterpb.ListHealthyNodesForDNSResponse{
		Nodes:        make([]*quartermasterpb.InfrastructureNode, 0, len(healthy)),
		TotalNodes:   int32(len(healthy) + len(unhealthy)),
		HealthyNodes: int32(len(healthy)),
	}
	for _, row := range healthy {
		resp.Nodes = append(resp.Nodes, nodeFromRecord(row))
	}
	for _, row := range unhealthy {
		resp.UnhealthyNodes = append(resp.UnhealthyNodes, nodeFromRecord(row))
	}
	return resp, nil
}

// CreateNode creates a new node
func (s *QuartermasterServer) CreateNode(ctx context.Context, req *quartermasterpb.CreateNodeRequest) (*quartermasterpb.NodeResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "CreateNode"); err != nil {
		return nil, err
	}
	nodeID := req.GetNodeId()
	clusterID := req.GetClusterId()
	if nodeID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id and cluster_id required")
	}

	// Verify cluster exists
	clusterExists, err := quartermasterdb.New(s.db).InfrastructureClusterExists(ctx, clusterID)
	if err != nil {
		s.logger.WithError(err).Error("Failed to check cluster existence")
		return nil, status.Errorf(codes.Internal, "failed to validate cluster: %v", err)
	}
	if !clusterExists {
		return nil, status.Error(codes.InvalidArgument, "cluster not found")
	}

	now := time.Now()

	var wgPort any
	if req.WireguardPort != nil && *req.WireguardPort > 0 {
		wgPort = *req.WireguardPort
	}

	lat, lng := s.geoForExternalIP(req.ExternalIp)
	var recorded, written bool
	register := func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, []string{clusterID}); suspendedErr != nil {
			return suspendedErr
		}
		paused, pausedErr := s.enrollmentPaused(ctx, txQueries, clusterID)
		if pausedErr != nil {
			return pausedErr
		}
		// The mesh agent registers its node again at every start, so only a
		// node without a row is new.
		node, lookupErr := txQueries.LockNodeMachineIdentity(ctx, nodeID)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("look up node: %w", lookupErr)
		}
		recorded = lookupErr == nil
		if paused && !recorded {
			return s.enrollmentPauseRefusal(clusterID, nil)
		}
		if identityErr := s.refuseForeignNodeIdentity(ctx, node, recorded, req); identityErr != nil {
			return identityErr
		}
		var upsertErr error
		written, upsertErr = txQueries.UpsertInfrastructureNode(ctx, quartermasterdb.UpsertInfrastructureNodeParams{
			NodeID: nodeID, ClusterID: clusterID, NodeName: req.GetNodeName(), NodeType: req.GetNodeType(),
			InternalIP: req.InternalIp, ExternalIP: req.ExternalIp, WireguardIP: req.WireguardIp,
			WireguardPublicKey: req.WireguardPublicKey, WireguardListenPort: wgPort,
			Region: req.Region, AvailabilityZone: req.AvailabilityZone, Latitude: lat, Longitude: lng,
			CPUCores: req.CpuCores, MemoryGB: req.MemoryGb, DiskGB: req.DiskGb, Now: now, Recorded: recorded,
		})
		return upsertErr
	}
	// A registration that loses a race to another transaction is retried, so
	// the caller gets the refusal below instead of a serialization failure.
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, register)
	if err == nil && !written && !recorded {
		// Another transaction created the row after this one found none.
		err = database.WithRetryablePostgresTx(ctx, s.db, nil, register)
	}

	if errors.Is(err, errTenantSuspended) || errors.Is(err, errEnrollmentPaused) || errors.Is(err, errNotFromMachine) {
		return nil, err
	}
	if err != nil {
		s.logger.WithError(err).WithField("node_id", nodeID).Error("Failed to upsert node")
		return nil, status.Errorf(codes.Internal, "failed to upsert node: %v", err)
	}
	if !written {
		existing, lookupErr := quartermasterdb.New(s.db).LockEdgeEnrollmentNode(ctx, nodeID)
		switch {
		case lookupErr != nil:
			return nil, status.Errorf(codes.Internal, "read refused node: %v", lookupErr)
		case nodeStatusIsTerminal(existing.Status):
			// Error sanitizing keeps FailedPrecondition messages, not PermissionDenied ones.
			return nil, status.Errorf(codes.FailedPrecondition, "node %s in cluster %s is evicted or retired", nodeID, existing.ClusterID)
		case existing.ClusterID != clusterID:
			return nil, status.Errorf(codes.FailedPrecondition,
				"node %s already exists in cluster %s; registering a node does not move it", nodeID, existing.ClusterID)
		default:
			return nil, status.Errorf(codes.Aborted, "node %s changed while it was registered; retry", nodeID)
		}
	}

	node, err := s.queryNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}

	// DNS sync is handled by Navigator's periodic reconciler. Triggering here
	// would be premature: no services are deployed on a freshly-created node,
	// and node_type (e.g. "core") is not a valid service type for DNS lookup.

	return &quartermasterpb.NodeResponse{Node: node}, nil
}

func (s *QuartermasterServer) geoForExternalIP(externalIP *string) (any, any) {
	if externalIP == nil || *externalIP == "" || s.geoipReader == nil {
		return nil, nil
	}

	geo := s.geoipReader.Lookup(*externalIP)
	if geo == nil {
		return nil, nil
	}
	geobucket.BucketGeoData(geo)
	return geo.Latitude, geo.Longitude
}

type foghornControlCellCandidate struct {
	instanceID    string
	controlCellID string
	regionID      string
	baseURL       string
	load          int
	latitude      sql.NullFloat64
	longitude     sql.NullFloat64
	startedAt     sql.NullTime
}

func (s *QuartermasterServer) geoCoordinatesForIP(ip string) (float64, float64, bool) {
	if strings.TrimSpace(ip) == "" || s.geoipReader == nil {
		return 0, 0, false
	}
	geo := s.geoipReader.Lookup(ip)
	if geo == nil || !geoip.IsValidLatLon(geo.Latitude, geo.Longitude) {
		return 0, 0, false
	}
	geobucket.BucketGeoData(geo)
	return geo.Latitude, geo.Longitude, true
}

func (s *QuartermasterServer) selectFoghornControlCell(ctx context.Context, explicitControlClusterID, requestedRegion, clientIP string) (foghornControlCellCandidate, error) {
	explicitControlClusterID = strings.TrimSpace(explicitControlClusterID)
	requestedRegion = strings.TrimSpace(requestedRegion)
	clientLat, clientLon, hasClientGeo := s.geoCoordinatesForIP(clientIP)

	rows, err := quartermasterdb.New(s.db).ListFoghornControlCells(ctx, explicitControlClusterID, requestedRegion, !hasClientGeo)
	if err != nil {
		return foghornControlCellCandidate{}, status.Errorf(codes.Internal, "failed to find Foghorn control cell: %v", err)
	}
	var candidates []foghornControlCellCandidate
	for _, row := range rows {
		candidates = append(candidates, foghornControlCellCandidate{instanceID: row.InstanceID, controlCellID: row.ControlCellID,
			regionID: row.RegionID, baseURL: row.BaseURL, load: row.Load, latitude: row.Latitude, longitude: row.Longitude, startedAt: row.StartedAt})
	}
	if len(candidates) == 0 {
		if explicitControlClusterID != "" {
			return foghornControlCellCandidate{}, status.Errorf(codes.Unavailable, "no healthy Foghorn in control cluster %q", explicitControlClusterID)
		}
		if requestedRegion != "" && !hasClientGeo {
			return foghornControlCellCandidate{}, status.Errorf(codes.Unavailable, "no healthy Foghorn in region %q", requestedRegion)
		}
		return foghornControlCellCandidate{}, status.Error(codes.Unavailable, "no healthy platform-official Foghorn control cells available")
	}

	return pickFoghornControlCellCandidate(candidates, clientLat, clientLon, hasClientGeo), nil
}

func pickFoghornControlCellCandidate(candidates []foghornControlCellCandidate, clientLat, clientLon float64, hasClientGeo bool) foghornControlCellCandidate {
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if hasClientGeo {
			ad := geoDistanceKm(clientLat, clientLon, a.latitude, a.longitude)
			bd := geoDistanceKm(clientLat, clientLon, b.latitude, b.longitude)
			if ad != bd {
				return ad < bd
			}
		}
		if a.load != b.load {
			return a.load < b.load
		}
		if a.startedAt.Valid != b.startedAt.Valid {
			return a.startedAt.Valid
		}
		if a.startedAt.Valid && !a.startedAt.Time.Equal(b.startedAt.Time) {
			return a.startedAt.Time.Before(b.startedAt.Time)
		}
		if a.controlCellID != b.controlCellID {
			return a.controlCellID < b.controlCellID
		}
		return a.instanceID < b.instanceID
	})
	return candidates[0]
}

func geoDistanceKm(lat, lon float64, candidateLat, candidateLon sql.NullFloat64) float64 {
	if !candidateLat.Valid || !candidateLon.Valid || !geoip.IsValidLatLon(candidateLat.Float64, candidateLon.Float64) {
		return math.Inf(1)
	}
	const earthRadiusKm = 6371.0
	lat1 := lat * math.Pi / 180
	lat2 := candidateLat.Float64 * math.Pi / 180
	dLat := (candidateLat.Float64 - lat) * math.Pi / 180
	dLon := (candidateLon.Float64 - lon) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1)*math.Cos(lat2)*math.Sin(dLon/2)*math.Sin(dLon/2)
	if a > 1 {
		a = 1
	}
	return 2 * earthRadiusKm * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// ResolveNodeFingerprint resolves a node identity from fingerprint data.
// Lookup priority:
// 1. Exact match by machine_id_sha256
// 2. Match by macs_sha256
// 3. Match by peer_ip in seen_ips array
// On match, last_seen gets the current time and peer_ip becomes the last entry of seen_ips.
// Returns NotFound if no match - does not create new mappings to avoid bypassing enrollment.
func (s *QuartermasterServer) ResolveNodeFingerprint(ctx context.Context, req *quartermasterpb.ResolveNodeFingerprintRequest) (*quartermasterpb.ResolveNodeFingerprintResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ResolveNodeFingerprint"); err != nil {
		return nil, err
	}
	// The address is checked before any lookup. One that the database cannot
	// read would end the lookup with an error that callers take for an outage.
	peerAddr, parseErr := netip.ParseAddr(req.GetPeerIp())
	if parseErr != nil {
		return nil, status.Error(codes.InvalidArgument, "peer_ip must be an IP address")
	}
	peerIP := peerAddr.Unmap().WithZone("").String()

	queries := quartermasterdb.New(s.db)
	var resolved quartermasterdb.NodeFingerprintRow

	// 1) Try exact match by machine_id_sha256
	machineIDSHA := req.GetMachineIdSha256()
	if machineIDSHA != "" {
		var err error
		resolved, err = queries.ResolveNodeFingerprint(ctx, quartermasterdb.NodeFingerprintByMachineID, machineIDSHA)
		if err == nil {
			resolved, err = s.bindResolvedNodeIdentityKey(ctx, queries, resolved, req.GetNodeIdentityPublicKeyEd25519())
			if err != nil {
				return nil, err
			}
			if upsertErr := s.upsertSeenIP(ctx, resolved.NodeID, peerIP); upsertErr != nil {
				s.logger.WithError(upsertErr).WithField("node_id", resolved.NodeID).Warn("Failed to update fingerprint seen IP")
			}
			return &quartermasterpb.ResolveNodeFingerprintResponse{
				TenantId:                     resolved.TenantID,
				CanonicalNodeId:              resolved.NodeID,
				MatchSource:                  quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_MACHINE_ID,
				NodeIdentityPublicKeyEd25519: resolved.PublicKeyEd25519,
			}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, nodeFingerprintLookupError(err)
		}
	}

	// 2) Match by macs_sha256
	macsSHA := req.GetMacsSha256()
	if macsSHA != "" {
		var err error
		resolved, err = queries.ResolveNodeFingerprint(ctx, quartermasterdb.NodeFingerprintByMACs, macsSHA)
		if err == nil {
			resolved, err = s.bindResolvedNodeIdentityKey(ctx, queries, resolved, req.GetNodeIdentityPublicKeyEd25519())
			if err != nil {
				return nil, err
			}
			if upsertErr := s.upsertSeenIP(ctx, resolved.NodeID, peerIP); upsertErr != nil {
				s.logger.WithError(upsertErr).WithField("node_id", resolved.NodeID).Warn("Failed to update fingerprint seen IP")
			}
			return &quartermasterpb.ResolveNodeFingerprintResponse{
				TenantId:                     resolved.TenantID,
				CanonicalNodeId:              resolved.NodeID,
				MatchSource:                  quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_MACS,
				NodeIdentityPublicKeyEd25519: resolved.PublicKeyEd25519,
			}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, nodeFingerprintLookupError(err)
		}
	}

	// 3) Match by peer_ip in seen_ips array
	resolved, err := queries.ResolveNodeFingerprint(ctx, quartermasterdb.NodeFingerprintBySeenIP, peerIP)
	if err == nil {
		resolved, err = s.bindResolvedNodeIdentityKey(ctx, queries, resolved, req.GetNodeIdentityPublicKeyEd25519())
		if err != nil {
			return nil, err
		}
		if upsertErr := s.upsertSeenIP(ctx, resolved.NodeID, peerIP); upsertErr != nil {
			s.logger.WithError(upsertErr).WithField("node_id", resolved.NodeID).Warn("Failed to update fingerprint seen IP")
		}
		return &quartermasterpb.ResolveNodeFingerprintResponse{
			TenantId:                     resolved.TenantID,
			CanonicalNodeId:              resolved.NodeID,
			MatchSource:                  quartermasterpb.NodeFingerprintMatchSource_NODE_FINGERPRINT_MATCH_SOURCE_PEER_IP,
			NodeIdentityPublicKeyEd25519: resolved.PublicKeyEd25519,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, nodeFingerprintLookupError(err)
	}

	// No match: do not create mappings here to avoid bypassing enrollment.
	// Fingerprint mappings must be provisioned/admin-created.
	return nil, status.Error(codes.NotFound, "fingerprint not recognized")
}

func nodeFingerprintLookupError(err error) error {
	if errors.Is(err, quartermasterdb.ErrAmbiguousNodeFingerprint) {
		return status.Error(codes.Aborted, "fingerprint matches multiple enrolled nodes")
	}
	return status.Errorf(codes.Internal, "resolve node fingerprint: %v", err)
}

// nodeStatusIsTerminal reports whether only a platform operator or a service
// may return a node with this status to service.
func nodeStatusIsTerminal(nodeStatus string) bool {
	return quartermasterpb.NodeStatusIsTerminal(nodeStatus)
}

// bindResolvedNodeIdentityKey checks a matched node. It refuses an evicted or
// retired node, a node in a disabled cluster and a node of a suspended tenant
// or cluster owner before comparing keys; the refusal ends the lookup, so no weaker identifier is tried.
func (s *QuartermasterServer) bindResolvedNodeIdentityKey(_ context.Context, _ *quartermasterdb.Queries, resolved quartermasterdb.NodeFingerprintRow, presented []byte) (quartermasterdb.NodeFingerprintRow, error) {
	if nodeStatusIsTerminal(resolved.Status) {
		return resolved, status.Error(codes.PermissionDenied, "node is evicted or retired")
	}
	if !resolved.ClusterActive {
		return resolved, status.Error(codes.PermissionDenied, "node cluster is not active")
	}
	if resolved.Suspended {
		return resolved, status.Error(codes.PermissionDenied, "node tenant or cluster owner is suspended")
	}
	if len(resolved.PublicKeyEd25519) == 0 {
		if s.metrics != nil && s.metrics.NodeIdentityRejections != nil {
			s.metrics.NodeIdentityRejections.WithLabelValues("keyless").Inc()
		}
		return resolved, status.Error(codes.FailedPrecondition, "enrollment_token_required: enrolled fingerprint has no node identity key")
	}
	if len(resolved.PublicKeyEd25519) != ed25519.PublicKeySize {
		if s.metrics != nil && s.metrics.NodeIdentityRejections != nil {
			s.metrics.NodeIdentityRejections.WithLabelValues("invalid_stored_key").Inc()
		}
		return resolved, status.Error(codes.FailedPrecondition, "enrolled fingerprint has an invalid node identity key")
	}
	if len(presented) == 0 {
		return resolved, nil
	}
	if len(presented) != ed25519.PublicKeySize {
		return resolved, status.Error(codes.InvalidArgument, "node identity Ed25519 public key has invalid length")
	}
	if !bytes.Equal(resolved.PublicKeyEd25519, presented) {
		if s.metrics != nil && s.metrics.NodeIdentityRejections != nil {
			s.metrics.NodeIdentityRejections.WithLabelValues("key_mismatch").Inc()
		}
		return resolved, grpcutil.NodeIdentityKeyMismatchError()
	}
	return resolved, nil
}

// upsertSeenIP records the time and address of a node's registration. Foghorn
// resolves a fingerprint once per registration, not per heartbeat.
func (s *QuartermasterServer) upsertSeenIP(ctx context.Context, nodeID, peerIP string) error {
	if peerIP == "" {
		return nil
	}
	return quartermasterdb.New(s.db).UpsertFingerprintSeenIP(ctx, nodeID, peerIP)
}

func extractClientIP(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(p.Addr.String())
	if err != nil {
		return p.Addr.String()
	}
	return host
}

// enrollingMachineIP returns the address an enrolling machine connects from.
// Machines enroll through Foghorn or Bridge, which report the address they saw;
// the enrollment methods are open to anyone, so only a caller that presents the
// service token is believed. Any other caller is taken to be the machine.
func (s *QuartermasterServer) enrollingMachineIP(ctx context.Context, reportedIP string) string {
	if reportedIP != "" {
		for _, value := range metadata.ValueFromIncomingContext(ctx, "authorization") {
			if token, ok := strings.CutPrefix(value, "Bearer "); ok && s.serviceTokens.Matches(token) {
				return reportedIP
			}
		}
	}
	return extractClientIP(ctx)
}

func validateExpectedIP(expectedIP sql.NullString, clientIP string) bool {
	if !expectedIP.Valid || expectedIP.String == "" {
		return true
	}
	clientAddr := net.ParseIP(clientIP)
	if clientAddr == nil {
		return false
	}
	if strings.Contains(expectedIP.String, "/") {
		_, network, err := net.ParseCIDR(expectedIP.String)
		if err != nil {
			return false
		}
		return network.Contains(clientAddr)
	}
	expectedAddr := net.ParseIP(expectedIP.String)
	return expectedAddr != nil && expectedAddr.Equal(clientAddr)
}

var edgeNodeIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

func deriveEdgeNodeID(hostname string) string {
	hostname = strings.ToLower(strings.TrimSpace(hostname))
	if hostname == "" {
		return ""
	}
	if idx := strings.Index(hostname, "."); idx > 0 {
		hostname = hostname[:idx]
	}
	if !edgeNodeIDPattern.MatchString(hostname) {
		return ""
	}
	return hostname
}

// ============================================================================
// BOOTSTRAP SERVICE - Additional Methods
// ============================================================================

// BootstrapEdgeNode registers an edge node using a bootstrap token
func (s *QuartermasterServer) BootstrapEdgeNode(ctx context.Context, req *quartermasterpb.BootstrapEdgeNodeRequest) (*quartermasterpb.BootstrapEdgeNodeResponse, error) {
	token := req.GetToken()
	if token == "" {
		return nil, status.Error(codes.InvalidArgument, "token required")
	}

	var (
		tokenRow          quartermasterdb.LockedEnrollmentTokenRow
		resolvedClusterID string
		nodeID            string
		rotatedIdentity   bool
	)
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		rotatedIdentity = false

		// Validate token - check for single-use (used_at IS NULL) OR multi-use (usage_count < usage_limit)
		txQueries := quartermasterdb.New(tx)
		var err error
		tokenRow, err = txQueries.LockEdgeEnrollmentToken(ctx, hashBootstrapToken(token))

		if errors.Is(err, sql.ErrNoRows) {
			return s.refuseEnrollmentToken(ctx, txQueries, token)
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}

		// Check expiration
		if time.Now().After(tokenRow.ExpiresAt) {
			return s.refuseEnrollmentToken(ctx, txQueries, token)
		}

		clientIP := s.enrollingMachineIP(ctx, req.GetClientIp())
		if !validateExpectedIP(tokenRow.ExpectedIP, clientIP) {
			return status.Error(codes.PermissionDenied, "client IP does not match token expected_ip")
		}

		// Validate tenant ID is present for edge_node tokens
		if !tokenRow.TenantID.Valid || tokenRow.TenantID.String == "" {
			return status.Error(codes.InvalidArgument, "token missing tenant_id")
		}

		// The token's binding alone selects the cluster; the request's target
		// cluster does not.
		resolvedClusterID = tokenRow.ClusterID.String
		if strings.TrimSpace(resolvedClusterID) == "" {
			return status.Error(codes.InvalidArgument, "token missing cluster_id")
		}
		servedClusters := req.GetServedClusterIds()
		if len(servedClusters) > 0 && !slices.Contains(servedClusters, resolvedClusterID) {
			return status.Errorf(codes.PermissionDenied,
				"token is bound to cluster %s, not served by this instance", resolvedClusterID)
		}

		clusterActive, err := txQueries.LockClusterActive(ctx, resolvedClusterID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "lock enrollment cluster: %v", err)
		}
		if !clusterActive {
			return status.Errorf(codes.PermissionDenied, "cluster %s is not active", resolvedClusterID)
		}
		tenantActive, err := txQueries.LockTenantActive(ctx, tokenRow.TenantID.String)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "lock enrollment tenant: %v", err)
		}
		if !tenantActive {
			return status.Error(codes.PermissionDenied, "token tenant is not active")
		}
		// The cluster lock above orders this before or after an owner change.
		lostOwner, err := txQueries.TenantEdgeTokenLostOwner(ctx, hashBootstrapToken(token))
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "check token cluster owner: %v", err)
		}
		if lostOwner {
			return status.Errorf(codes.PermissionDenied, "token tenant does not own cluster %s", resolvedClusterID)
		}
		if err = s.refuseSuspended(ctx, txQueries, codes.PermissionDenied, []string{resolvedClusterID}, tokenRow.TenantID.String); err != nil {
			return err
		}

		hostname := strings.TrimSpace(req.GetHostname())
		nodeID = deriveEdgeNodeID(hostname)
		if nodeID == "" {
			nodeID = "edge-" + uuid.New().String()[:12]
		}
		if hostname == "" {
			hostname = nodeID
		}

		// Idempotent: if node already exists with same cluster, return it
		existing, err := txQueries.LockEdgeEnrollmentNode(ctx, nodeID)
		if err == nil {
			if nodeStatusIsTerminal(existing.Status) {
				return status.Errorf(codes.PermissionDenied, "node %s is evicted or retired", nodeID)
			}
			if existing.ClusterID != resolvedClusterID {
				s.logEnrollmentConflict(ctx, nodeID, existing.ClusterID, resolvedClusterID)
				return status.Errorf(codes.FailedPrecondition, "node %s already exists in another cluster", nodeID)
			}
			binding, bindingErr := txQueries.GetEdgeNodeFingerprintBindingForUpdate(ctx, nodeID)
			if bindingErr != nil {
				if errors.Is(bindingErr, sql.ErrNoRows) {
					return status.Errorf(codes.FailedPrecondition, "node %s exists without an enrolled identity binding", nodeID)
				}
				return txStatusErrorf(bindingErr, codes.Internal, "load existing node identity binding: %v", bindingErr)
			}
			machineMatches := req.GetMachineIdSha256() != "" && binding.MachineIDSHA == req.GetMachineIdSha256()
			macsMatch := req.GetMacsSha256() != "" && binding.MACsSHA == req.GetMacsSha256()
			stableMismatch := (req.GetMachineIdSha256() != "" && !machineMatches) || (req.GetMacsSha256() != "" && !macsMatch)
			if binding.TenantID != tokenRow.TenantID.String || stableMismatch || (!machineMatches && !macsMatch) {
				return status.Errorf(codes.PermissionDenied, "node %s identity binding does not match enrollment", nodeID)
			}
			if len(req.GetNodeIdentityPublicKeyEd25519()) != ed25519.PublicKeySize {
				return status.Error(codes.InvalidArgument, "node identity Ed25519 public key has invalid length")
			}
			keyMatches := bytes.Equal(binding.PublicKeyEd25519, req.GetNodeIdentityPublicKeyEd25519())
			if !keyMatches && !req.GetRotateNodeIdentity() {
				return grpcutil.NodeIdentityRotationRequiredError()
			}
			if keyMatches {
				if upsertErr := upsertEdgeNodeFingerprint(ctx, tx, tokenRow.TenantID.String, nodeID, req); upsertErr != nil {
					return upsertErr
				}
			} else {
				if rotateErr := txQueries.RotateEdgeNodeIdentityKey(ctx, tokenRow.TenantID.String, nodeID, req.GetMachineIdSha256(), req.GetMacsSha256(), req.GetNodeIdentityPublicKeyEd25519()); rotateErr != nil {
					if errors.Is(rotateErr, quartermasterdb.ErrNodeIdentityRotationFenced) {
						return status.Errorf(codes.FailedPrecondition, "rotate node identity: %v", rotateErr)
					}
					return txStatusErrorf(rotateErr, codes.Internal, "rotate node identity: %v", rotateErr)
				}
				if usageErr := txQueries.IncrementBootstrapTokenUsage(ctx, tokenRow.ID); usageErr != nil {
					return txStatusErrorf(usageErr, codes.Internal, "record node identity rotation token use: %v", usageErr)
				}
				rotatedIdentity = true
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}
		if len(req.GetNodeIdentityPublicKeyEd25519()) != ed25519.PublicKeySize {
			return status.Error(codes.InvalidArgument, "node identity Ed25519 public key has invalid length")
		}
		// The node ID comes from the hostname, so a new ID can still present the
		// identity of an evicted or retired node.
		terminalIdentity, err := txQueries.TerminalNodeHasIdentity(ctx, req.GetMachineIdSha256(), req.GetMacsSha256(), req.GetNodeIdentityPublicKeyEd25519())
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "check terminal node identity: %v", err)
		}
		if terminalIdentity {
			return status.Error(codes.PermissionDenied, "identity belongs to an evicted or retired node")
		}
		if err = s.refuseDuringEnrollmentPause(ctx, txQueries, resolvedClusterID, tokenRow.TenantID.String); err != nil {
			return err
		}

		// Create node
		var extIP any = nil
		if ips := req.GetIps(); len(ips) > 0 {
			extIP = ips[0]
		}

		var lat, lng any
		if ipStr, ok := extIP.(string); ok && s.geoipReader != nil {
			if geo := s.geoipReader.Lookup(ipStr); geo != nil {
				geobucket.BucketGeoData(geo)
				lat = geo.Latitude
				lng = geo.Longitude
			}
		}

		err = txQueries.CreateEdgeNode(ctx, quartermasterdb.CreateEdgeNodeParams{
			ID: uuid.New().String(), NodeID: nodeID, ClusterID: resolvedClusterID, Hostname: hostname,
			ExternalIP: extIP, Latitude: lat, Longitude: lng,
		})

		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to create node: %v", err)
		}

		if upsertErr := upsertEdgeNodeFingerprint(ctx, tx, tokenRow.TenantID.String, nodeID, req); upsertErr != nil {
			return upsertErr
		}

		// Update token usage
		err = txQueries.IncrementBootstrapTokenUsage(ctx, tokenRow.ID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to update token usage: %v", err)
		}
		return s.emitClusterEventTx(ctx, tx, eventNodeEnrolled, tokenRow.TenantID.String, "", resolvedClusterID, "node", nodeID, "", "", "")
	})
	if err != nil {
		return nil, retryableTxStatus(err, "failed to commit bootstrap")
	}
	if rotatedIdentity {
		s.logger.WithFields(logging.Fields{
			"node_id": nodeID, "tenant_id": tokenRow.TenantID.String, "cluster_id": resolvedClusterID,
		}).Warn("Rotated edge node identity after token-authorized recovery")
	}

	// DNS sync is handled by Navigator's periodic reconciler. Edge health
	// is determined by mesh heartbeats (SyncMesh), not by service_instance
	// status, so there's nothing to resolve until the mesh agent checks in.

	return &quartermasterpb.BootstrapEdgeNodeResponse{
		NodeId:    nodeID,
		TenantId:  tokenRow.TenantID.String,
		ClusterId: resolvedClusterID,
	}, nil
}

// BootstrapInfrastructureNode registers a general infrastructure node using a bootstrap token
func (s *QuartermasterServer) BootstrapInfrastructureNode(ctx context.Context, req *quartermasterpb.BootstrapInfrastructureNodeRequest) (*quartermasterpb.BootstrapInfrastructureNodeResponse, error) {
	token := req.GetToken()
	if token == "" {
		return nil, status.Error(codes.InvalidArgument, "token required")
	}
	nodeType := req.GetNodeType()
	if nodeType == "" {
		return nil, status.Error(codes.InvalidArgument, "node_type required")
	}
	if !models.IsValidNodeType(nodeType) {
		return nil, status.Errorf(codes.InvalidArgument, "node_type must be one of [%s], got %q", strings.Join(models.NodeTypeValues(), ", "), nodeType)
	}

	var (
		replayResp        *quartermasterpb.BootstrapInfrastructureNodeResponse
		tokenRow          quartermasterdb.LockedEnrollmentTokenRow
		resolvedClusterID string
		nodeID            string
		existingNode      quartermasterdb.ExistingInfrastructureNodeRow
		existingFound     bool
		clusterMeshCIDR   sql.NullString
		assignedIP        string
		assignedPort      int32
	)
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		replayResp, existingFound = nil, false

		// Replay short-circuit: if the caller supplies node_id + public_key and
		// a matching row already exists for this token, this is a retry after a
		// previous RPC committed server-side but the client failed to persist
		// the response. Return the same assignment without re-checking the
		// token's usage budget. Possession of the original token (by hash
		// match, even if spent), the client-chosen node_id, and the locally-
		// generated public_key together prove identity — none of which an
		// attacker can forge without access to the original node.
		if idRaw := strings.TrimSpace(req.GetNodeId()); idRaw != "" && req.WireguardPublicKey != nil {
			pubRaw := strings.TrimSpace(*req.WireguardPublicKey)
			if pubRaw != "" {
				resp, replayErr := s.bootstrapReplay(ctx, tx, token, idRaw, pubRaw, req.GetClientIp())
				if replayErr != nil {
					return replayErr
				}
				if resp != nil {
					replayResp = resp
					return errBootstrapInfrastructureReplay
				}
			}
		}

		// Validate token - check for single-use (used_at IS NULL) OR multi-use (usage_count < usage_limit)
		txQueries := quartermasterdb.New(tx)
		var err error
		tokenRow, err = txQueries.LockInfrastructureEnrollmentToken(ctx, hashBootstrapToken(token))
		if errors.Is(err, sql.ErrNoRows) {
			return s.refuseEnrollmentToken(ctx, txQueries, token)
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}

		if time.Now().After(tokenRow.ExpiresAt) {
			return s.refuseEnrollmentToken(ctx, txQueries, token)
		}
		// A purpose-bound token, such as Privateer's cert_sync issuance token, is
		// validated by its consumer without being spent, so it stays unused on
		// every mesh host for its lifetime. It never enrolls a node.
		if tokenHasPurpose(tokenRow.Metadata) {
			return status.Error(codes.PermissionDenied, "token is bound to a purpose and cannot enroll a node")
		}

		clientIP := s.enrollingMachineIP(ctx, req.GetClientIp())
		if !validateExpectedIP(tokenRow.ExpectedIP, clientIP) {
			return status.Error(codes.PermissionDenied, "client IP does not match token expected_ip")
		}

		// Cluster enforcement: if token has a cluster_id binding, validate against target
		targetClusterID := strings.TrimSpace(req.GetTargetClusterId())
		tokenClusterID := strings.TrimSpace(tokenRow.ClusterID.String)
		if tokenClusterID != "" && targetClusterID != "" && tokenClusterID != targetClusterID {
			return status.Errorf(codes.PermissionDenied,
				"token is bound to cluster %s, cannot use for cluster %s", tokenClusterID, targetClusterID)
		}

		// The token's binding or else the request names the cluster. Cluster
		// names and order are tenant-controlled, so neither ever selects one.
		resolvedClusterID = tokenClusterID
		if resolvedClusterID == "" {
			resolvedClusterID = targetClusterID
		}
		if resolvedClusterID == "" {
			return status.Error(codes.InvalidArgument, "cluster required: bind the token to a cluster or set target_cluster_id")
		}
		if err = s.refuseSuspended(ctx, txQueries, codes.PermissionDenied, []string{resolvedClusterID}, tokenRow.TenantID.String); err != nil {
			return err
		}

		nodeID = req.GetNodeId()
		if nodeID == "" {
			nodeID = "node-" + uuid.New().String()[:12]
		}
		hostname := req.GetHostname()
		if hostname == "" {
			hostname = nodeID
		}

		// Idempotent: if the node already exists we return its full assigned
		// identity — not just the IDs — so a client recovering from a mid-flight
		// failure can resume without needing to delete anything server-side.
		existingNode, err = txQueries.GetExistingInfrastructureNode(ctx, nodeID)
		if err == nil {
			if nodeStatusIsTerminal(existingNode.Status) {
				return status.Errorf(codes.PermissionDenied, "node %s is evicted or retired", nodeID)
			}
			if existingNode.ClusterID != resolvedClusterID {
				s.logEnrollmentConflict(ctx, nodeID, existingNode.ClusterID, resolvedClusterID)
				return status.Errorf(codes.FailedPrecondition, "node %s already exists in another cluster", nodeID)
			}
			if strings.TrimSpace(tokenRow.Metadata) != "" && tokenRow.Metadata != "{}" {
				if updateErr := txQueries.MergeInfrastructureNodeMetadata(ctx, nodeID, tokenRow.Metadata); updateErr != nil {
					return txStatusErrorf(updateErr, codes.Internal, "update node metadata: %v", updateErr)
				}
			}
			existingFound = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}

		// Server never generates private keys. A new mesh enrollment must carry
		// its own public key; the private half stays on the node.
		wgPubStr := ""
		if req.WireguardPublicKey != nil {
			wgPubStr = strings.TrimSpace(*req.WireguardPublicKey)
		}
		if wgPubStr == "" {
			return status.Error(codes.InvalidArgument, "wireguard_public_key required: the node must generate its keypair locally and send only the public half")
		}
		// The caller chooses the node ID, so a new ID can still present the mesh
		// key of an evicted or retired node.
		terminalKey, keyErr := txQueries.TerminalNodeHasMeshKey(ctx, wgPubStr)
		if keyErr != nil {
			return txStatusErrorf(keyErr, codes.Internal, "check terminal node mesh key: %v", keyErr)
		}
		if terminalKey {
			return status.Error(codes.PermissionDenied, "mesh key belongs to an evicted or retired node")
		}
		if err = s.refuseDuringEnrollmentPause(ctx, txQueries, resolvedClusterID, tokenRow.TenantID.String); err != nil {
			return err
		}

		// Resolve cluster mesh config so we can assign an IP/port when the
		// request omits them.
		meshConfig, cfgErr := txQueries.GetClusterMeshConfig(ctx, resolvedClusterID)
		if cfgErr != nil {
			return txStatusErrorf(cfgErr, codes.Internal, "load cluster mesh config: %v", cfgErr)
		}
		var clusterWGPort sql.NullInt32
		clusterMeshCIDR, clusterWGPort = meshConfig.CIDR, meshConfig.Port

		// Determine the node's mesh IP. A client-supplied value is trusted (the
		// GitOps-rendered seed path). Empty means allocate from the cluster CIDR.
		assignedIP = ""
		if req.WireguardIp != nil {
			assignedIP = strings.TrimSpace(*req.WireguardIp)
		}
		if assignedIP == "" {
			if !clusterMeshCIDR.Valid || clusterMeshCIDR.String == "" {
				return status.Errorf(codes.FailedPrecondition, "cluster %q has no wg_mesh_cidr configured; run `frameworks cluster provision` to sync it from the manifest", resolvedClusterID)
			}
			_, cidr, parseErr := net.ParseCIDR(clusterMeshCIDR.String)
			if parseErr != nil {
				return status.Errorf(codes.Internal, "cluster has invalid wg_mesh_cidr %q: %v", clusterMeshCIDR.String, parseErr)
			}
			taken, takenErr := loadTakenMeshIPs(ctx, tx, resolvedClusterID)
			if takenErr != nil {
				return txStatusErrorf(takenErr, codes.Internal, "load taken mesh IPs: %v", takenErr)
			}
			allocated, allocErr := pkgmesh.AllocateMeshIP(resolvedClusterID, hostname, cidr, taken)
			if allocErr != nil {
				return status.Errorf(codes.ResourceExhausted, "allocate mesh IP: %v", allocErr)
			}
			assignedIP = allocated.String()
		}

		// Listen port: client-supplied > cluster default > 51820.
		if req.WireguardPort != nil && *req.WireguardPort > 0 {
			assignedPort = *req.WireguardPort
		} else if clusterWGPort.Valid && clusterWGPort.Int32 > 0 {
			assignedPort = clusterWGPort.Int32
		} else {
			assignedPort = 51820
		}

		// Create node with 'active' status
		var extIP any = nil
		if req.ExternalIp != nil && *req.ExternalIp != "" {
			extIP = *req.ExternalIp
		}
		var intIP any = nil
		if req.InternalIp != nil && *req.InternalIp != "" {
			intIP = *req.InternalIp
		}

		var lat, lng any
		if ipStr, ok := extIP.(string); ok && s.geoipReader != nil {
			if geo := s.geoipReader.Lookup(ipStr); geo != nil {
				geobucket.BucketGeoData(geo)
				lat = geo.Latitude
				lng = geo.Longitude
			}
		}

		// New row via the token/enrollment path → enrollment_origin=runtime_enrolled.
		// The idempotent early return above preserves existing origins.
		err = txQueries.CreateInfrastructureNode(ctx, quartermasterdb.CreateInfrastructureNodeParams{
			ID: uuid.New().String(), NodeID: nodeID, ClusterID: resolvedClusterID, Hostname: hostname, NodeType: nodeType,
			ExternalIP: extIP, InternalIP: intIP, WireguardIP: assignedIP, WireguardPublicKey: wgPubStr,
			WireguardPort: assignedPort, Latitude: lat, Longitude: lng, Metadata: tokenRow.Metadata,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to create node: %v", err)
		}

		// Update token usage
		err = txQueries.IncrementBootstrapTokenUsage(ctx, tokenRow.ID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to update token usage: %v", err)
		}
		return nil
	})
	if errors.Is(err, errBootstrapInfrastructureReplay) {
		return replayResp, nil
	}
	if err != nil {
		return nil, retryableTxStatus(err, "failed to commit bootstrap")
	}

	if existingFound {
		existingMeshCIDR, existingMeshPort := loadClusterMeshConfig(ctx, s.db, resolvedClusterID)
		if existingNode.WireguardPort.Valid && existingNode.WireguardPort.Int32 > 0 {
			existingMeshPort = existingNode.WireguardPort.Int32
		}
		seedPeers, seedSvc := s.collectBootstrapSeed(ctx, resolvedClusterID, nodeID)
		wgIP := ""
		if existingNode.WireguardIP.Valid {
			wgIP = existingNode.WireguardIP.String
		}

		resp := &quartermasterpb.BootstrapInfrastructureNodeResponse{
			NodeId:                nodeID,
			ClusterId:             resolvedClusterID,
			WireguardIp:           wgIP,
			WireguardPort:         existingMeshPort,
			MeshCidr:              existingMeshCIDR,
			QuartermasterGrpcAddr: s.quartermasterGRPCAddr,
			SeedPeers:             seedPeers,
			SeedServiceEndpoints:  seedSvc,
		}
		if tokenRow.TenantID.Valid && tokenRow.TenantID.String != "" {
			t := tokenRow.TenantID.String
			resp.TenantId = &t
		}
		return resp, nil
	}

	var tenantResp *string
	if tokenRow.TenantID.Valid && tokenRow.TenantID.String != "" {
		tenantResp = &tokenRow.TenantID.String
	}

	// DNS sync is handled by Navigator's periodic reconciler. Triggering here
	// would be premature: no services are deployed on a freshly-created node,
	// and node_type (e.g. "core") is not a valid service type for DNS lookup.

	// Gather seed state the new node needs to bring up wg0 and start talking
	// to Quartermaster over the mesh. Errors here degrade gracefully — the
	// node can re-fetch via SyncMesh once its interface is up.
	seedPeers, seedSvc := s.collectBootstrapSeed(ctx, resolvedClusterID, nodeID)

	meshCIDR := ""
	if clusterMeshCIDR.Valid {
		meshCIDR = clusterMeshCIDR.String
	}

	return &quartermasterpb.BootstrapInfrastructureNodeResponse{
		NodeId:                nodeID,
		TenantId:              tenantResp,
		ClusterId:             resolvedClusterID,
		WireguardIp:           assignedIP,
		WireguardPort:         assignedPort,
		MeshCidr:              meshCIDR,
		QuartermasterGrpcAddr: s.quartermasterGRPCAddr,
		SeedPeers:             seedPeers,
		SeedServiceEndpoints:  seedSvc,
		// CaBundle left empty: enrolled nodes fetch the internal CA via
		// Navigator after their first successful SyncMesh, matching the
		// existing Privateer cert-sync loop. SERVICE_TOKEN is not returned
		// here — operators deliver it to enrolling nodes via `mesh join`.
	}, nil
}

// errBootstrapInfrastructureReplay rolls back the enrollment transaction when a
// previously committed enrollment is replayed; the caller returns that response.
var errBootstrapInfrastructureReplay = errors.New("bootstrap infrastructure node replay")

func upsertEdgeNodeFingerprint(ctx context.Context, tx *sql.Tx, tenantID, nodeID string, req *quartermasterpb.BootstrapEdgeNodeRequest) error {
	machineIDSHA := req.GetMachineIdSha256()
	macsSHA := req.GetMacsSha256()
	ips := req.GetIps()
	labels := req.GetLabels()

	hasLabels := labels != nil && len(labels.GetFields()) > 0
	if len(req.GetNodeIdentityPublicKeyEd25519()) != 32 {
		return status.Error(codes.InvalidArgument, "node identity Ed25519 public key is required")
	}
	if machineIDSHA == "" && macsSHA == "" {
		return status.Error(codes.InvalidArgument, "stable node fingerprint is required")
	}

	attrsJSON := "{}"
	if hasLabels {
		attrsBytes, err := json.Marshal(labels.AsMap())
		if err != nil {
			return status.Errorf(codes.Internal, "marshal node fingerprint labels: %v", err)
		}
		attrsJSON = string(attrsBytes)
	}

	err := quartermasterdb.New(tx).UpsertEdgeNodeFingerprint(ctx, quartermasterdb.UpsertEdgeNodeFingerprintParams{
		TenantID: tenantID, NodeID: nodeID, MachineIDSHA: machineIDSHA, MACsSHA: macsSHA, IPs: ips, AttrsJSON: attrsJSON,
		PublicKeyEd25519: req.GetNodeIdentityPublicKeyEd25519(),
	})
	if err != nil {
		return txStatusErrorf(err, codes.Internal, "failed to upsert node fingerprint: %v", err)
	}
	return nil
}

// SetNodeEnrollmentOrigin flips a node's enrollment_origin column. Used by
// `frameworks mesh reconcile --write-gitops` to promote runtime_enrolled
// nodes to adopted_local, and by the rotate-on-promotion flow to finalize
// adopted_local → gitops_seed.
func (s *QuartermasterServer) SetNodeEnrollmentOrigin(ctx context.Context, req *quartermasterpb.SetNodeEnrollmentOriginRequest) (*quartermasterpb.SetNodeEnrollmentOriginResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "SetNodeEnrollmentOrigin"); err != nil {
		return nil, err
	}
	nodeID := strings.TrimSpace(req.GetNodeId())
	newOrigin := strings.TrimSpace(req.GetEnrollmentOrigin())
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id required")
	}
	switch newOrigin {
	case "gitops_seed", "runtime_enrolled", "adopted_local":
		// valid
	default:
		return nil, status.Errorf(codes.InvalidArgument, "enrollment_origin must be one of gitops_seed|runtime_enrolled|adopted_local, got %q", newOrigin)
	}

	var current string
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		var err error
		current, err = txQueries.GetNodeEnrollmentOrigin(ctx, nodeID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return status.Errorf(codes.NotFound, "node %q not found", nodeID)
			}
			return txStatusErrorf(err, codes.Internal, "read current origin: %v", err)
		}

		if exp := strings.TrimSpace(req.GetExpectedCurrent()); exp != "" && exp != current {
			return status.Errorf(codes.FailedPrecondition, "node %q enrollment_origin is %q, not the expected %q", nodeID, current, exp)
		}

		if current == newOrigin {
			// Already at desired state; commit without writing.
			return nil
		}

		if err := txQueries.UpdateNodeEnrollmentOrigin(ctx, nodeID, newOrigin); err != nil {
			return txStatusErrorf(err, codes.Internal, "update origin: %v", err)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit")
	}
	if current == newOrigin {
		return &quartermasterpb.SetNodeEnrollmentOriginResponse{NodeId: nodeID, EnrollmentOrigin: current}, nil
	}

	s.logger.WithFields(logging.Fields{
		"node_id":           nodeID,
		"previous_origin":   current,
		"enrollment_origin": newOrigin,
	}).Info("Node enrollment_origin updated")

	return &quartermasterpb.SetNodeEnrollmentOriginResponse{NodeId: nodeID, EnrollmentOrigin: newOrigin}, nil
}

// bootstrapReplay resolves a retry of a previously-committed infrastructure
// enrollment. Returns (response, nil) if the (token, node_id, public_key)
// tuple matches an already-persisted row — in that case the caller returns
// immediately without consuming a fresh token. Returns (nil, nil) if no
// replay match; the caller falls through to the normal token-validation +
// create-or-update path. Non-nil error is propagated.
//
// Replay requires:
//   - token_hash exists in bootstrap_tokens (even if spent)
//   - token not expired, and client IP passes expected_ip gate
//   - infrastructure_node row with node_id exists, wireguard_public_key
//     matches the request
//   - if the token carries a cluster binding, the stored row's cluster_id
//     must match
func (s *QuartermasterServer) bootstrapReplay(ctx context.Context, tx *sql.Tx, token, nodeID, wgPub, reportedIP string) (*quartermasterpb.BootstrapInfrastructureNodeResponse, error) {
	txQueries := quartermasterdb.New(tx)
	tokenRow, err := txQueries.GetBootstrapReplayToken(ctx, hashBootstrapToken(token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, txStatusErrorf(err, codes.Internal, "replay: token lookup: %v", err)
	}
	if time.Now().After(tokenRow.ExpiresAt) {
		return nil, s.refuseEnrollmentToken(ctx, txQueries, token)
	}
	if !validateExpectedIP(tokenRow.ExpectedIP, s.enrollingMachineIP(ctx, reportedIP)) {
		return nil, status.Error(codes.PermissionDenied, "client IP does not match token expected_ip")
	}

	nodeRow, err := txQueries.GetBootstrapReplayNode(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		// No existing row — this is not a replay. Fall through to the
		// normal create path.
		return nil, nil
	}
	if err != nil {
		return nil, txStatusErrorf(err, codes.Internal, "replay: node lookup: %v", err)
	}

	if !nodeRow.PublicKey.Valid || nodeRow.PublicKey.String != wgPub {
		// Node exists but with a different public key. This is either a
		// conflict or an attacker guessing. Refuse — the non-replay path
		// would also refuse because node_id is already taken.
		return nil, status.Error(codes.FailedPrecondition, "node_id already registered with a different wireguard_public_key")
	}

	if nodeStatusIsTerminal(nodeRow.Status) {
		return nil, status.Errorf(codes.PermissionDenied, "node %s is evicted or retired", nodeID)
	}

	// Enforce the token's cluster binding against the stored row too: a
	// token scoped to cluster A must not retrieve an assignment in B.
	if tokenRow.ClusterID.Valid && tokenRow.ClusterID.String != "" && nodeRow.ClusterID.Valid && tokenRow.ClusterID.String != nodeRow.ClusterID.String {
		return nil, status.Errorf(codes.PermissionDenied, "token is bound to cluster %s, node is in %s", tokenRow.ClusterID.String, nodeRow.ClusterID.String)
	}

	clusterIDStr := ""
	if nodeRow.ClusterID.Valid {
		clusterIDStr = nodeRow.ClusterID.String
	}
	if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.PermissionDenied, []string{clusterIDStr}, tokenRow.TenantID.String); suspendedErr != nil {
		return nil, suspendedErr
	}
	wgIP := ""
	if nodeRow.WireguardIP.Valid {
		wgIP = nodeRow.WireguardIP.String
	}
	wgPort := int32(0)
	if nodeRow.WireguardPort.Valid {
		wgPort = nodeRow.WireguardPort.Int32
	}

	// Rebuild the full response the same way the first-successful call did,
	// so the client receives identical seed state.
	meshCIDR, meshPort := loadClusterMeshConfig(ctx, s.db, clusterIDStr)
	if wgPort > 0 {
		meshPort = wgPort
	}
	seedPeers, seedSvc := s.collectBootstrapSeed(ctx, clusterIDStr, nodeID)

	resp := &quartermasterpb.BootstrapInfrastructureNodeResponse{
		NodeId:                nodeID,
		ClusterId:             clusterIDStr,
		WireguardIp:           wgIP,
		WireguardPort:         meshPort,
		MeshCidr:              meshCIDR,
		QuartermasterGrpcAddr: s.quartermasterGRPCAddr,
		SeedPeers:             seedPeers,
		SeedServiceEndpoints:  seedSvc,
	}
	if nodeRow.TenantID.Valid && nodeRow.TenantID.String != "" {
		t := nodeRow.TenantID.String
		resp.TenantId = &t
	}
	return resp, nil
}

// loadClusterMeshConfig returns the cluster's wg_mesh_cidr and default
// wg_listen_port. Failures degrade to zero values so the caller surfaces a
// sensible error rather than stalling the bootstrap flow.
func loadClusterMeshConfig(ctx context.Context, db *sql.DB, clusterID string) (string, int32) {
	// Scan errors surface as empty return values, which the caller treats as
	// "cluster mesh config missing" — FailedPrecondition with a remediation
	// hint. Logging the raw error here would be noisy on cold caches.
	config, _ := quartermasterdb.New(db).GetClusterMeshConfig(ctx, clusterID) //nolint:errcheck
	cidrStr := ""
	if config.CIDR.Valid {
		cidrStr = config.CIDR.String
	}
	portVal := int32(0)
	if config.Port.Valid {
		portVal = config.Port.Int32
	}
	return cidrStr, portVal
}

// collectBootstrapSeed returns the seed peer set and service endpoints a
// freshly-enrolled node should apply before its first SyncMesh. Excludes the
// enrolling node itself. Errors are logged and produce empty results so
// bootstrap never fails on auxiliary data: the node will rediscover via
// SyncMesh once connected.
func (s *QuartermasterServer) collectBootstrapSeed(ctx context.Context, clusterID, excludeNodeID string) ([]*quartermasterpb.InfrastructurePeer, map[string]*quartermasterpb.ServiceEndpoints) {
	dnsRequired, peerRequired, globalPeerRequired, infraRequired, reqErr := s.meshServiceRequirements(ctx, excludeNodeID)
	if reqErr != nil {
		s.logger.WithError(reqErr).Warn("collectBootstrapSeed: service requirements unavailable")
		return nil, nil
	}
	endpoints, requiredPeerNodeIDs, endpointErr := s.collectMeshServiceEndpoints(ctx, clusterID, excludeNodeID, dnsRequired, peerRequired, globalPeerRequired)
	if endpointErr != nil {
		s.logger.WithError(endpointErr).Warn("collectBootstrapSeed: service endpoints unavailable")
		return nil, endpoints
	}
	if infraPeers, infraErr := s.collectInfraPeerNodeIDs(ctx, clusterID, excludeNodeID, infraRequired); infraErr != nil {
		s.logger.WithError(infraErr).Warn("collectBootstrapSeed: infra peers unavailable")
	} else {
		for nodeID := range infraPeers {
			requiredPeerNodeIDs[nodeID] = struct{}{}
		}
	}
	if reciprocalPeers, reciprocalErr := s.collectReciprocalServicePeerNodeIDs(ctx, clusterID, excludeNodeID); reciprocalErr != nil {
		s.logger.WithError(reciprocalErr).Warn("collectBootstrapSeed: reciprocal peers unavailable")
	} else {
		for nodeID := range reciprocalPeers {
			requiredPeerNodeIDs[nodeID] = struct{}{}
		}
	}

	rows, err := quartermasterdb.New(s.db).ListMeshPeerCandidates(ctx, quartermasterdb.ListMeshPeerCandidatesParams{
		NodeID: excludeNodeID, ClusterID: clusterID, RequiredNodeIDs: sortedStringKeys(requiredPeerNodeIDs),
	})
	if err != nil {
		s.logger.WithError(err).Warn("collectBootstrapSeed: peer query failed")
		return nil, endpoints
	}
	var peers []*quartermasterpb.InfrastructurePeer
	for _, row := range rows {
		if row.ScanErr != nil {
			continue
		}
		p := quartermasterpb.InfrastructurePeer{NodeName: row.NodeName, PublicKey: row.PublicKey}
		endpoint := ""
		if row.ExternalIP.Valid && row.ExternalIP.String != "" {
			endpoint = row.ExternalIP.String
		} else if row.InternalIP.Valid && row.InternalIP.String != "" {
			endpoint = row.InternalIP.String
		}
		if endpoint == "" || !row.WireguardIP.Valid {
			continue
		}
		port := int32(51820)
		if row.ListenPort.Valid && row.ListenPort.Int32 > 0 {
			port = row.ListenPort.Int32
		}
		p.Endpoint = fmt.Sprintf("%s:%d", endpoint, port)
		p.AllowedIps = []string{row.WireguardIP.String + "/32"}
		p.KeepAlive = 25
		peers = append(peers, &p)
	}
	return peers, endpoints
}

func (s *QuartermasterServer) meshServiceRequirements(ctx context.Context, nodeID string) (map[string]struct{}, map[string]struct{}, map[string]struct{}, []topology.InfraDependency, error) {
	dnsRequired := map[string]struct{}{"navigator": {}, "quartermaster": {}}
	peerRequired := map[string]struct{}{"navigator": {}, "quartermaster": {}}
	globalPeerRequired := map[string]struct{}{}
	var infraRequired []topology.InfraDependency
	var localServices []string
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		services, queryErr := quartermasterdb.New(s.db).ListLocalMeshServiceTypes(ctx, nodeID)
		if queryErr != nil {
			return fmt.Errorf("local service query: %w", queryErr)
		}
		localServices = services
		return nil
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	for _, dep := range topology.DNSDependenciesForServices(localServices) {
		dnsRequired[dep] = struct{}{}
		peerRequired[dep] = struct{}{}
	}
	for _, dep := range topology.GlobalDNSDependenciesForServices(localServices) {
		dnsRequired[dep] = struct{}{}
		peerRequired[dep] = struct{}{}
		globalPeerRequired[dep] = struct{}{}
	}
	for _, serviceType := range localServices {
		for _, dep := range topology.InfraDependencies(serviceType) {
			if dep.Kind != "" {
				infraRequired = append(infraRequired, dep)
			}
		}
		for _, peerService := range topology.FederationPeerServices(serviceType) {
			globalPeerRequired[peerService] = struct{}{}
		}
	}
	return dnsRequired, peerRequired, globalPeerRequired, infraRequired, nil
}

func (s *QuartermasterServer) collectMeshServiceEndpoints(ctx context.Context, clusterID, nodeID string, dnsRequired, peerRequired, globalPeerRequired map[string]struct{}) (map[string]*quartermasterpb.ServiceEndpoints, map[string]struct{}, error) {
	endpoints := map[string]*quartermasterpb.ServiceEndpoints{}
	requiredPeerNodeIDs := map[string]struct{}{}
	peerTypes := sortedStringKeys(peerRequired)
	globalPeerTypes := sortedStringKeys(globalPeerRequired)
	if len(peerTypes) == 0 && len(globalPeerTypes) == 0 {
		return endpoints, requiredPeerNodeIDs, nil
	}
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		svcRows, svcErr := quartermasterdb.New(s.db).ListMeshServiceEndpoints(ctx, quartermasterdb.MeshServiceEndpointParams{
			ClusterID: clusterID, NodeID: nodeID, PeerTypes: peerTypes, GlobalPeerTypes: globalPeerTypes,
		})
		if svcErr != nil {
			return fmt.Errorf("service endpoint query: %w", svcErr)
		}
		nextEndpoints := map[string]*quartermasterpb.ServiceEndpoints{}
		nextRequiredPeerNodeIDs := map[string]struct{}{}
		for _, row := range svcRows {
			if row.WireguardIP == "" {
				continue
			}
			if row.NodeID != "" {
				nextRequiredPeerNodeIDs[row.NodeID] = struct{}{}
			}
			if _, ok := dnsRequired[row.ServiceType]; !ok {
				continue
			}
			if nextEndpoints[row.ServiceType] == nil {
				nextEndpoints[row.ServiceType] = &quartermasterpb.ServiceEndpoints{Ips: []string{}}
			}
			nextEndpoints[row.ServiceType].Ips = append(nextEndpoints[row.ServiceType].Ips, row.WireguardIP)
		}
		endpoints = nextEndpoints
		requiredPeerNodeIDs = nextRequiredPeerNodeIDs
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return endpoints, requiredPeerNodeIDs, nil
}

func (s *QuartermasterServer) collectInfraPeerNodeIDs(ctx context.Context, clusterID, nodeID string, infraRequired []topology.InfraDependency) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	deps := dedupeInfraDependencies(infraRequired)
	if len(deps) == 0 {
		return out, nil
	}
	kinds := make([]string, 0, len(deps))
	providers := make([]string, 0, len(deps))
	names := make([]string, 0, len(deps))
	for _, dep := range deps {
		kinds = append(kinds, dep.Kind)
		providers = append(providers, dep.Provider)
		names = append(names, dep.Name)
	}

	var peerNodeIDs []string
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		rows, queryErr := quartermasterdb.New(s.db).ListInfraMeshPeerNodeIDs(ctx, quartermasterdb.InfraMeshPeerParams{
			ClusterID: clusterID, NodeID: nodeID, Kinds: kinds, Providers: providers, Names: names,
		})
		if queryErr != nil {
			return fmt.Errorf("infra provider query: %w", queryErr)
		}
		peerNodeIDs = rows
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, peerNodeID := range peerNodeIDs {
		out[peerNodeID] = struct{}{}
	}
	return out, nil
}

func (s *QuartermasterServer) collectReciprocalServicePeerNodeIDs(ctx context.Context, clusterID, nodeID string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	provided, err := s.meshProvidedServiceTypes(ctx, nodeID)
	if err != nil {
		return nil, fmt.Errorf("provided service query: %w", err)
	}
	inputs := reciprocalServiceDependencyInputs(provided)
	if len(inputs) == 0 {
		return out, nil
	}

	providedTypes := make([]string, 0, len(inputs))
	dependentTypes := make([]string, 0, len(inputs))
	globalFlags := make([]bool, 0, len(inputs))
	for _, input := range inputs {
		providedTypes = append(providedTypes, input.providedType)
		dependentTypes = append(dependentTypes, input.dependentType)
		globalFlags = append(globalFlags, input.global)
	}

	var peerNodeIDs []string
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		peerNodeIDs, queryErr = quartermasterdb.New(s.db).ListReciprocalMeshPeerNodeIDs(ctx, quartermasterdb.ReciprocalMeshPeerParams{
			NodeID:         nodeID,
			ClusterID:      clusterID,
			ProvidedTypes:  providedTypes,
			DependentTypes: dependentTypes,
			GlobalFlags:    globalFlags,
		})
		if queryErr != nil {
			return fmt.Errorf("dependent node query: %w", queryErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, peerNodeID := range peerNodeIDs {
		out[peerNodeID] = struct{}{}
	}
	return out, nil
}

type reciprocalServiceDependencyInput struct {
	providedType  string
	dependentType string
	global        bool
}

func reciprocalServiceDependencyInputs(provided []string) []reciprocalServiceDependencyInput {
	var out []reciprocalServiceDependencyInput
	seen := map[string]struct{}{}
	for _, providedType := range provided {
		if providedType == "" {
			continue
		}
		dependents := topology.ServiceDependents([]string{providedType})
		if len(dependents) == 0 {
			continue
		}
		globalDependents := map[string]struct{}{}
		for _, dependentType := range topology.GlobalDNSServiceDependents([]string{providedType}) {
			globalDependents[dependentType] = struct{}{}
		}
		for _, dependentType := range dependents {
			key := providedType + "\x00" + dependentType
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			_, isGlobal := globalDependents[dependentType]
			out = append(out, reciprocalServiceDependencyInput{
				providedType:  providedType,
				dependentType: dependentType,
				global:        isGlobal,
			})
		}
	}
	return out
}

func (s *QuartermasterServer) meshProvidedServiceTypes(ctx context.Context, nodeID string) ([]string, error) {
	var out []string
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		next, queryErr := quartermasterdb.New(s.db).ListLocalMeshServiceTypes(ctx, nodeID)
		if queryErr != nil {
			return queryErr
		}
		out = next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func dedupeInfraDependencies(in []topology.InfraDependency) []topology.InfraDependency {
	seen := map[string]struct{}{}
	out := make([]topology.InfraDependency, 0, len(in))
	for _, dep := range in {
		key := dep.Kind + "\x00" + dep.Provider + "\x00" + dep.Name
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, dep)
	}
	return out
}

func sortedStringKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CreateBootstrapToken creates a new bootstrap token
func (s *QuartermasterServer) CreateBootstrapToken(ctx context.Context, req *quartermasterpb.CreateBootstrapTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "CreateBootstrapToken"); err != nil {
		return nil, err
	}
	name := req.GetName()
	kind := req.GetKind()
	if name == "" || kind == "" {
		return nil, status.Error(codes.InvalidArgument, "name and kind required")
	}

	// Validate kind must be "edge_node", "service", or "infrastructure_node"
	if kind != "edge_node" && kind != "service" && kind != "infrastructure_node" {
		return nil, status.Error(codes.InvalidArgument, "kind must be 'edge_node', 'service', or 'infrastructure_node'")
	}

	// edge_node tokens MUST have tenant_id
	if kind == "edge_node" && (req.TenantId == nil || *req.TenantId == "") {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required for edge_node tokens")
	}
	if kind == "edge_node" && strings.TrimSpace(req.GetClusterId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required for edge_node tokens")
	}
	certificateNodeID, err := certificateTokenNode(ctx, req)
	if err != nil {
		return nil, err
	}

	tokenID := uuid.New().String()
	tokenValue, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate token: %v", err)
	}
	tokenValue = "bt_" + tokenValue

	// Parse TTL
	ttl := req.GetTtl()
	if ttl == "" {
		ttl = "24h"
	}
	duration, err := time.ParseDuration(ttl)
	if err != nil {
		duration = 24 * time.Hour
	}
	if certificateNodeID != "" {
		duration = min(duration, certificateTokenMaxLifetime)
	}
	expiresAt := time.Now().Add(duration)
	expectedIP := req.ExpectedIp

	var metadataJSON any = nil
	if metadata := req.GetMetadata(); metadata != nil && len(metadata.GetFields()) > 0 {
		encoded, marshalErr := json.Marshal(metadata.AsMap())
		if marshalErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid metadata: %v", marshalErr)
		}
		metadataJSON = string(encoded)
	}

	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, []string{req.GetClusterId()}, req.GetTenantId()); suspendedErr != nil {
			return suspendedErr
		}
		if certificateNodeID != "" {
			address, addressErr := s.certificateTokenAddress(ctx, txQueries, certificateNodeID)
			if addressErr != nil {
				return addressErr
			}
			if address != "" {
				expectedIP = &address
			}
		}
		if createErr := txQueries.CreateBootstrapToken(ctx, quartermasterdb.CreateBootstrapTokenParams{
			ID: tokenID, Name: name, TokenHash: hashBootstrapToken(tokenValue), TokenPrefix: tokenPrefix(tokenValue),
			Kind: kind, TenantID: req.TenantId, ClusterID: req.ClusterId, ExpectedIP: expectedIP,
			Metadata: metadataJSON, UsageLimit: req.UsageLimit, ExpiresAt: expiresAt,
		}); createErr != nil {
			return txStatusErrorf(createErr, codes.Internal, "failed to create token: %v", createErr)
		}
		// A token without a tenant enrolls the operator's own machines and has
		// no account to record it under.
		if req.GetTenantId() == "" {
			return nil
		}
		return s.emitClusterEventTx(ctx, tx, eventEnrollmentTokenCreated, req.GetTenantId(), middleware.GetUserID(ctx), req.GetClusterId(), "enrollment_token", tokenID, "", "", "")
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit bootstrap token")
	}

	return &quartermasterpb.CreateBootstrapTokenResponse{
		Token: &quartermasterpb.BootstrapToken{
			Id:         tokenID,
			Name:       name,
			Token:      tokenValue,
			Kind:       kind,
			TenantId:   req.TenantId,
			ClusterId:  req.ClusterId,
			ExpectedIp: expectedIP,
			Metadata:   req.GetMetadata(),
			UsageLimit: req.UsageLimit,
			UsageCount: 0,
			ExpiresAt:  timestamppb.New(expiresAt),
			CreatedAt:  timestamppb.Now(),
		},
	}, nil
}

// ListBootstrapTokens returns bootstrap tokens with optional filters
func (s *QuartermasterServer) ListBootstrapTokens(ctx context.Context, req *quartermasterpb.ListBootstrapTokensRequest) (*quartermasterpb.ListBootstrapTokensResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListBootstrapTokens"); err != nil {
		return nil, err
	}
	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", err)
	}

	filter := quartermasterdb.BootstrapTokenFilter{Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if req.GetKind() != "" {
		kind := req.GetKind()
		filter.Kind = &kind
	}
	if req.GetTenantId() != "" {
		tenantID := req.GetTenantId()
		filter.TenantID = &tenantID
	}
	if params.Cursor != nil {
		filter.CursorTime = &params.Cursor.Timestamp
		filter.CursorID = params.Cursor.ID
	}
	rows, err := quartermasterdb.New(s.db).ListBootstrapTokens(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var tokens []*quartermasterpb.BootstrapToken
	for _, row := range rows {
		token := quartermasterpb.BootstrapToken{Id: row.ID, Name: row.Name, Token: row.TokenPrefix, Kind: row.Kind,
			UsageCount: row.UsageCount, ExpiresAt: timestamppb.New(row.ExpiresAt), CreatedAt: timestamppb.New(row.CreatedAt)}
		if row.TenantID.Valid {
			token.TenantId = &row.TenantID.String
		}
		if row.ClusterID.Valid {
			token.ClusterId = &row.ClusterID.String
		}
		if row.ExpectedIP.Valid {
			token.ExpectedIp = &row.ExpectedIP.String
		}
		if row.UsageLimit.Valid {
			token.UsageLimit = &row.UsageLimit.Int32
		}
		if row.UsedAt.Valid {
			token.UsedAt = timestamppb.New(row.UsedAt.Time)
		}
		if row.CreatedBy.Valid {
			token.CreatedBy = &row.CreatedBy.String
		}
		tokens = append(tokens, &token)
	}

	// Determine pagination info
	resultsLen := len(tokens)
	if resultsLen > params.Limit {
		tokens = tokens[:params.Limit]
	}

	// Reverse results for backward pagination to maintain consistent order
	if params.Direction == pagination.Backward {
		slices.Reverse(tokens)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(tokens) > 0 {
		first := tokens[0]
		last := tokens[len(tokens)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	return &quartermasterpb.ListBootstrapTokensResponse{
		Tokens:     tokens,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(tokens)), startCursor, endCursor),
	}, nil
}

// RevokeBootstrapToken revokes a bootstrap token
func (s *QuartermasterServer) RevokeBootstrapToken(ctx context.Context, req *quartermasterpb.RevokeBootstrapTokenRequest) (*emptypb.Empty, error) {
	if err := requireServiceOrPlatformOperator(ctx, "RevokeBootstrapToken"); err != nil {
		return nil, err
	}
	tokenID := req.GetTokenId()
	if tokenID == "" {
		return nil, status.Error(codes.InvalidArgument, "token_id required")
	}
	if !globalid.IsUUID(tokenID) {
		return nil, status.Error(codes.NotFound, "token not found")
	}

	rows, err := quartermasterdb.New(s.db).RevokeBootstrapToken(ctx, tokenID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to revoke token: %v", err)
	}

	if rows == 0 {
		return nil, status.Error(codes.NotFound, "token not found")
	}

	return &emptypb.Empty{}, nil
}

// ValidateBootstrapToken checks a bootstrap token's validity.
// When client_ip is set, validates against the token's expected_ip.
// When consume is true, increments usage_count (used by PreRegisterEdge).
func (s *QuartermasterServer) ValidateBootstrapToken(ctx context.Context, req *quartermasterpb.ValidateBootstrapTokenRequest) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ValidateBootstrapToken"); err != nil {
		return nil, err
	}
	resp, err := s.validateBootstrapToken(ctx, req)
	if err == nil && !resp.GetValid() {
		// The services that ask answer the token's holder without the reason.
		s.logger.WithFields(logging.Fields{
			"reason": resp.GetReason(), "kind": resp.GetKind(), "request_id": ctxkeys.GetRequestID(ctx),
		}).Warn("Refused an enrollment token")
	}
	return resp, err
}

func (s *QuartermasterServer) validateBootstrapToken(ctx context.Context, req *quartermasterpb.ValidateBootstrapTokenRequest) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
	token := strings.TrimSpace(req.GetToken())
	if token == "" {
		return nil, status.Error(codes.InvalidArgument, "token required")
	}

	var tokenRow quartermasterdb.ValidatedBootstrapTokenRow
	queries := quartermasterdb.New(s.db)
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		tokenRow, queryErr = queries.GetBootstrapTokenForValidation(ctx, hashBootstrapToken(token))
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Reason: "not_found"}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	if spent := spentTokenReason(tokenRow); spent != "" {
		return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: spent}, nil
	}

	// IP binding: if client_ip is provided and token has expected_ip, validate match
	if clientIP := req.GetClientIp(); clientIP != "" {
		if !validateExpectedIP(tokenRow.ExpectedIP, clientIP) {
			return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: "ip_mismatch"}, nil
		}
	}

	// PreRegisterEdge, the edge bootstrap mutation, and internal certificate
	// issuance act on this answer, so it applies BootstrapEdgeNode's scope rules.
	if tokenRow.Kind == "edge_node" {
		if strings.TrimSpace(tokenRow.ClusterID.String) == "" {
			return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: "cluster_missing"}, nil
		}
		var scope quartermasterdb.EdgeEnrollmentScopeRow
		scopeErr := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var queryErr error
			scope, queryErr = queries.GetEdgeEnrollmentScope(ctx, tokenRow.ClusterID.String, tokenRow.TenantID.String)
			return queryErr
		})
		if scopeErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", scopeErr)
		}
		if !scope.ClusterActive {
			return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: "cluster_inactive"}, nil
		}
		if !scope.TenantActive {
			return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: "tenant_inactive"}, nil
		}
		var lostOwner bool
		ownerErr := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var queryErr error
			lostOwner, queryErr = queries.TenantEdgeTokenLostOwner(ctx, hashBootstrapToken(token))
			return queryErr
		})
		if ownerErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", ownerErr)
		}
		if lostOwner {
			return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: "cluster_owner_changed"}, nil
		}
	}

	reason, err := s.checkBootstrapTokenTenant(ctx, hashBootstrapToken(token), tokenRow, req.GetConsume())
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: false, Kind: tokenRow.Kind, Reason: reason}, nil
	}

	if tokenRow.Kind == "edge_node" {
		// A waiting machine presents its token again until the certificate is
		// there, so a failed declaration is retried by the next call.
		if tlsErr := s.declarePrivateClusterTLS(ctx, queries, tokenRow.ClusterID.String); tlsErr != nil {
			s.logger.WithError(tlsErr).WithField("cluster_id", tokenRow.ClusterID.String).Warn("Could not declare the cluster's certificate for an enrolling machine")
		}
	}

	resp := &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:        true,
		Kind:         tokenRow.Kind,
		AddressBound: tokenRow.ExpectedIP.Valid && tokenRow.ExpectedIP.String != "",
	}
	if tokenRow.TenantID.Valid {
		resp.TenantId = tokenRow.TenantID.String
	}
	if tokenRow.ClusterID.Valid {
		resp.ClusterId = tokenRow.ClusterID.String
		// Bootstrap tokens are consumed before an edge joins the mesh, so expose
		// the public Foghorn edge listener rather than the internal control
		// assignment used by service-to-service clients.
		if addr, lookupErr := s.lookupClusterPublicFoghornGRPC(ctx, tokenRow.ClusterID.String); lookupErr == nil {
			resp.FoghornGrpcAddr = addr
		}
		if tokenRow.Kind == "edge_node" {
			if addr, cellID, lookupErr := s.lookupBootstrapFoghornGRPC(ctx, tokenRow.ClusterID.String, resp.TenantId); lookupErr == nil {
				resp.BootstrapFoghornGrpcAddr = addr
				resp.BootstrapControlCellId = cellID
			}
		}
	}
	if len(tokenRow.Metadata) > 0 {
		var metadataMap map[string]any
		if json.Unmarshal(tokenRow.Metadata, &metadataMap) == nil && len(metadataMap) > 0 {
			resp.Metadata = mapToStruct(metadataMap)
		}
	}
	return resp, nil
}

func (s *QuartermasterServer) lookupBootstrapFoghornGRPC(ctx context.Context, clusterID, tenantID string) (string, string, error) {
	var controlCellID, rootDomain string
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		controlCellID, rootDomain, queryErr = quartermasterdb.New(s.db).GetBootstrapControlCell(ctx, clusterID, tenantID)
		return queryErr
	})
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(rootDomain) == "" {
		return "", "", fmt.Errorf("control cell %q has no public root domain", controlCellID)
	}
	port, err := s.clusterFoghornExternalGRPCPort(ctx, controlCellID)
	if err != nil {
		return "", "", err
	}
	return publicFoghornGRPCAddr(controlCellID, rootDomain, port), controlCellID, nil
}

func (s *QuartermasterServer) lookupClusterPublicFoghornGRPC(ctx context.Context, clusterID string) (string, error) {
	var rootDomain string
	queries := quartermasterdb.New(s.db)
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		rootDomain, queryErr = queries.GetClusterPublicRootDomain(ctx, clusterID)
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	port, err := s.clusterFoghornExternalGRPCPort(ctx, clusterID)
	if err != nil {
		return "", err
	}
	return publicFoghornGRPCAddr(clusterID, rootDomain, port), nil
}

// clusterFoghornExternalGRPCPort returns the port of the external listener
// the cluster's Foghorn registered with its control listener.
func (s *QuartermasterServer) clusterFoghornExternalGRPCPort(ctx context.Context, clusterID string) (int, error) {
	var registered sql.NullString
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		registered, queryErr = quartermasterdb.New(s.db).GetClusterFoghornExternalGRPCPort(ctx, clusterID)
		return queryErr
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	// A Foghorn that registered before it carried its external port listens
	// on the default.
	if parsed, convErr := strconv.Atoi(registered.String); convErr == nil && parsed > 0 && parsed <= 65535 {
		return parsed, nil
	}
	return servicedefs.FoghornExternalGRPCPort, nil
}

func publicFoghornGRPCAddr(clusterID, baseURL string, port int) string {
	rootDomain := dns.NormalizeDomainScope(baseURL)
	clusterSlug := dns.SanitizeLabel(clusterID)
	if rootDomain == "" || clusterSlug == "" {
		return ""
	}
	host, ok := dns.ServiceFQDN("foghorn", clusterSlug+"."+rootDomain)
	if !ok || host == "" {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// lookupClusterFoghornGRPC returns the internal gRPC advertise addr of the
// Foghorn instance currently assigned to the given cluster. Returns an empty
// string with nil error when no active assignment exists yet.
func (s *QuartermasterServer) lookupClusterFoghornGRPC(ctx context.Context, clusterID string) (string, error) {
	var addr string
	queries := quartermasterdb.New(s.db)
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		addr, queryErr = queries.GetClusterInternalFoghornGRPC(ctx, clusterID)
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return addr, nil
}

// ============================================================================
// MESH SERVICE
// ============================================================================

// SyncMesh handles WireGuard mesh synchronization
func (s *QuartermasterServer) SyncMesh(ctx context.Context, req *quartermasterpb.InfrastructureSyncRequest) (*quartermasterpb.InfrastructureSyncResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "SyncMesh"); err != nil {
		return nil, err
	}
	nodeID := req.GetNodeId()
	publicKey := req.GetPublicKey()
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id required")
	}
	var clusterID string
	var peerCount, requiredPeerCount, serviceEndpointTypeCount int
	cacheResult := "not_checked"
	started := time.Now()
	phaseDurations := logging.Fields{}
	recordPhase := func(phase string, phaseStarted time.Time) {
		elapsed := time.Since(phaseStarted)
		phaseDurations[phase+"_duration_ms"] = elapsed.Milliseconds()
		if s.metrics != nil && s.metrics.SyncMeshPhaseDuration != nil {
			s.metrics.SyncMeshPhaseDuration.WithLabelValues(phase).Observe(elapsed.Seconds())
		}
	}
	defer func() {
		total := time.Since(started)
		if total < syncMeshSlowLogThreshold {
			return
		}
		fields := logging.Fields{
			"node_id":                nodeID,
			"cluster_id":             clusterID,
			"duration_ms":            total.Milliseconds(),
			"required_peer_count":    requiredPeerCount,
			"peer_count":             peerCount,
			"service_endpoint_types": serviceEndpointTypeCount,
			"cache_result":           cacheResult,
		}
		for key, val := range phaseDurations {
			fields[key] = val
		}
		s.logger.WithFields(fields).Warn("Slow SyncMesh")
	}()

	// 1. Check if node exists and get current GitOps WireGuard identity.
	phaseStarted := time.Now()
	queries := quartermasterdb.New(s.db)
	identity, err := queries.GetMeshNodeIdentity(ctx, nodeID)
	clusterID = identity.ClusterID
	recordPhase("identity_lookup", phaseStarted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "node not found - please register the node first")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get node info: %v", err)
	}

	if !identity.WireguardIP.Valid || strings.TrimSpace(identity.WireguardIP.String) == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "node %q has no recorded wireguard_ip; gitops_seed nodes need `frameworks mesh wg generate` + provision, runtime_enrolled nodes need `frameworks mesh join`", nodeID)
	}
	wireguardIP := identity.WireguardIP.String
	if !callerMaySpeakFor(ctx, wireguardIP) {
		s.recordMachineCallerRefusal(ctx, "sync_mesh", "wrong_address", logging.Fields{"node_id": nodeID, "cluster_id": clusterID})
		return nil, status.Errorf(codes.FailedPrecondition, "node %q can sync only from its recorded private network address", nodeID)
	}
	if !identity.PublicKey.Valid || strings.TrimSpace(identity.PublicKey.String) == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "node %q has no recorded wireguard_public_key; gitops_seed nodes need `frameworks mesh wg generate` + provision, runtime_enrolled nodes need `frameworks mesh join`", nodeID)
	}
	if publicKey == "" {
		return nil, status.Error(codes.InvalidArgument, "public_key required")
	}
	if identity.PublicKey.String != publicKey {
		return nil, status.Errorf(codes.FailedPrecondition, "node %q public key does not match the recorded value", nodeID)
	}
	if !identity.ListenPort.Valid || identity.ListenPort.Int32 <= 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "node %q has no recorded wireguard_listen_port", nodeID)
	}
	if req.GetListenPort() > 0 && req.GetListenPort() != identity.ListenPort.Int32 {
		return nil, status.Errorf(codes.FailedPrecondition, "node %q listen port %d does not match the recorded value %d", nodeID, req.GetListenPort(), identity.ListenPort.Int32)
	}
	wireguardPort := identity.ListenPort.Int32

	// 2. Record the sync. A status or applied-revision change is written at
	// once; the heartbeat and snapshot are refreshed once they are
	// meshHeartbeatRefreshAfterSeconds old, which keeps them inside the 90 s
	// windows their readers apply after one lost sync. WireGuard identity is
	// set by either CreateNode (gitops_seed) or BootstrapInfrastructureNode
	// (runtime_enrolled); SyncMesh only reads it. The applied revision is
	// persisted as the agent reports it — empty string is stored as NULL
	// so 'mesh wg audit' can distinguish "never reported" from "reported
	// nothing yet".
	var appliedRev sql.NullString
	if rev := strings.TrimSpace(req.GetAppliedMeshRevision()); rev != "" {
		appliedRev = sql.NullString{String: rev, Valid: true}
	}
	// Snapshot is conditionally written so a failed collection does not blank
	// a previously-good row. Freshness is based on Quartermaster receipt time
	// so node clock skew cannot make a stale node look healthy.
	snap := req.GetResourceSnapshot()
	var (
		snapCPU                                 sql.NullFloat64
		snapRamUsed, snapRamTotal               sql.NullInt64
		snapDiskUsed, snapDiskTotal, snapUptime sql.NullInt64
		snapAt                                  sql.NullTime
		snapPresent                             bool
	)
	if resourceSnapshotComplete(snap) {
		snapPresent = true
		snapCPU = sql.NullFloat64{Float64: float64(snap.GetCpuPercent()), Valid: true}
		snapRamUsed = sql.NullInt64{Int64: int64(snap.GetRamUsedBytes()), Valid: true}
		snapRamTotal = sql.NullInt64{Int64: int64(snap.GetRamTotalBytes()), Valid: true}
		snapDiskUsed = sql.NullInt64{Int64: int64(snap.GetDiskUsedBytes()), Valid: true}
		snapDiskTotal = sql.NullInt64{Int64: int64(snap.GetDiskTotalBytes()), Valid: true}
		snapUptime = sql.NullInt64{Int64: int64(snap.GetUptimeSeconds()), Valid: true}
		snapAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	}
	phaseStarted = time.Now()
	if snapPresent {
		err = queries.UpdateMeshHeartbeatWithSnapshot(ctx, quartermasterdb.UpdateMeshHeartbeatParams{
			NodeID: nodeID, AppliedRevision: appliedRev, SnapshotCPU: snapCPU,
			SnapshotRamUsed: snapRamUsed, SnapshotRamTotal: snapRamTotal,
			SnapshotDiskUsed: snapDiskUsed, SnapshotDiskTotal: snapDiskTotal,
			SnapshotUptime: snapUptime, SnapshotAt: snapAt,
			RefreshAfterSeconds: meshHeartbeatRefreshAfterSeconds,
		})
	} else {
		err = queries.UpdateMeshHeartbeat(ctx, nodeID, appliedRev, meshHeartbeatRefreshAfterSeconds)
	}
	recordPhase("heartbeat_update", phaseStarted)
	if err != nil {
		s.logger.WithError(err).Warn("Failed to update node heartbeat")
	}

	phaseStarted = time.Now()
	cfg, currentTopologySourceHash, cacheOK, cacheErr := s.loadMeshNodeConfig(ctx, nodeID)
	recordPhase("mesh_config_cache", phaseStarted)
	if cacheErr != nil {
		cacheResult = "unavailable"
		s.logger.WithError(cacheErr).WithField("node_id", nodeID).Warn("Mesh config cache unavailable; recomputing")
		cacheOK = false
	}
	if cacheOK && cfg.TopologySourceHash == currentTopologySourceHash {
		cacheResult = "hit"
	} else if cacheOK {
		cacheResult = "stale_served"
	} else {
		if cacheResult != "unavailable" {
			cacheResult = "miss"
		}
		currentHash, hashErr := s.currentMeshTopologySourceHash(ctx)
		if hashErr != nil {
			return nil, status.Errorf(codes.Internal, "mesh topology revision unavailable: %v", hashErr)
		}
		currentTopologySourceHash = currentHash

		phaseStarted = time.Now()
		var buildErr error
		cfg, requiredPeerCount, buildErr = s.buildMeshNodeConfig(ctx, nodeID, clusterID, wireguardIP, wireguardPort, currentTopologySourceHash, recordPhase)
		recordPhase("mesh_config_recompute", phaseStarted)
		if buildErr != nil {
			return nil, status.Errorf(codes.Internal, "mesh config rebuild failed: %v", buildErr)
		}
		phaseStarted = time.Now()
		if storeErr := s.storeMeshNodeConfig(ctx, cfg); storeErr != nil {
			recordPhase("mesh_config_store", phaseStarted)
			cacheResult += "_store_failed"
			s.logger.WithError(storeErr).WithField("node_id", nodeID).Warn("Mesh config cache write failed")
		} else {
			recordPhase("mesh_config_store", phaseStarted)
		}
	}
	if requiredPeerCount == 0 {
		requiredPeerCount = len(cfg.Peers)
	}
	peerCount = len(cfg.Peers)
	serviceEndpointTypeCount = len(cfg.ServiceEndpoints)

	return &quartermasterpb.InfrastructureSyncResponse{
		WireguardIp:      wireguardIP,
		WireguardPort:    wireguardPort,
		Peers:            cfg.Peers,
		ServiceEndpoints: cfg.ServiceEndpoints,
		MeshRevision:     cfg.MeshRevision,
	}, nil
}

type meshPhaseRecorder func(phase string, started time.Time)

type meshNodeConfig struct {
	NodeID             string
	ClusterID          string
	MeshRevision       string
	TopologySourceHash string
	WireguardIP        string
	WireguardPort      int32
	Peers              []*quartermasterpb.InfrastructurePeer
	ServiceEndpoints   map[string]*quartermasterpb.ServiceEndpoints
}

type storedMeshPeer struct {
	NodeName   string   `json:"node_name"`
	PublicKey  string   `json:"public_key"`
	Endpoint   string   `json:"endpoint"`
	AllowedIPs []string `json:"allowed_ips"`
	KeepAlive  int32    `json:"keep_alive"`
}

type storedMeshServiceEndpoints struct {
	IPs []string `json:"ips"`
}

func recordMeshPhase(record meshPhaseRecorder, phase string, started time.Time) {
	if record != nil {
		record(phase, started)
	}
}

func meshTopologySourceHash(revision int64) string {
	return fmt.Sprintf("%s:%d", meshTopologyPlannerVersion, revision)
}

func (s *QuartermasterServer) currentMeshTopologySourceHash(ctx context.Context) (string, error) {
	revision, err := quartermasterdb.New(s.db).CurrentMeshTopologyRevision(ctx)
	if err != nil {
		return "", err
	}
	return meshTopologySourceHash(revision), nil
}

func (s *QuartermasterServer) loadMeshNodeConfig(ctx context.Context, nodeID string) (meshNodeConfig, string, bool, error) {
	row, err := quartermasterdb.New(s.db).GetMeshNodeConfig(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return meshNodeConfig{}, "", false, nil
	}
	if err != nil {
		return meshNodeConfig{}, "", false, err
	}
	peers, err := decodeStoredMeshPeers(row.Peers)
	if err != nil {
		return meshNodeConfig{}, "", false, fmt.Errorf("decode mesh peers: %w", err)
	}
	endpoints, err := decodeStoredMeshServiceEndpoints(row.ServiceEndpoints)
	if err != nil {
		return meshNodeConfig{}, "", false, fmt.Errorf("decode mesh service endpoints: %w", err)
	}
	cfg := meshNodeConfig{NodeID: nodeID, ClusterID: row.ClusterID, MeshRevision: row.MeshRevision,
		TopologySourceHash: row.TopologySourceHash, WireguardIP: row.WireguardIP,
		WireguardPort: row.WireguardPort, Peers: peers, ServiceEndpoints: endpoints}
	return cfg, meshTopologySourceHash(row.CurrentTopologyRevision), true, nil
}

func (s *QuartermasterServer) storeMeshNodeConfig(ctx context.Context, cfg meshNodeConfig) error {
	peersJSON, err := encodeStoredMeshPeers(cfg.Peers)
	if err != nil {
		return fmt.Errorf("encode mesh peers: %w", err)
	}
	endpointsJSON, err := encodeStoredMeshServiceEndpoints(cfg.ServiceEndpoints)
	if err != nil {
		return fmt.Errorf("encode mesh service endpoints: %w", err)
	}
	return quartermasterdb.New(s.db).StoreMeshNodeConfig(ctx, quartermasterdb.StoreMeshNodeConfigParams{
		NodeID: cfg.NodeID, ClusterID: cfg.ClusterID, MeshRevision: cfg.MeshRevision,
		TopologySourceHash: cfg.TopologySourceHash, WireguardIP: cfg.WireguardIP,
		WireguardPort: cfg.WireguardPort, PeersJSON: string(peersJSON), ServiceEndpointsJSON: string(endpointsJSON),
	})
}

func (s *QuartermasterServer) runMeshTopologyConfigWarmer(ctx context.Context) {
	s.warmMeshTopologyConfigs(ctx)
	ticker := time.NewTicker(meshTopologyWarmInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.warmMeshTopologyConfigs(ctx)
		}
	}
}

func (s *QuartermasterServer) warmMeshTopologyConfigs(ctx context.Context) {
	revision, claimed, err := s.claimMeshTopologyWarm(ctx)
	if err != nil {
		s.logger.WithError(err).Warn("Failed to claim mesh topology warm")
		return
	}
	if !claimed {
		return
	}
	topologySourceHash := meshTopologySourceHash(revision)
	count, warmErr := s.refreshActiveMeshNodeConfigs(ctx, topologySourceHash)
	if warmErr != nil {
		if finishErr := s.finishMeshTopologyWarm(ctx, revision, false); finishErr != nil {
			s.logger.WithError(finishErr).WithField("topology_source_hash", topologySourceHash).Warn("Failed to release mesh topology warm claim")
		}
		s.logger.WithError(warmErr).WithFields(logging.Fields{
			"topology_source_hash": topologySourceHash,
			"refreshed_nodes":      count,
		}).Warn("Mesh topology warm failed")
		return
	}
	if err := s.finishMeshTopologyWarm(ctx, revision, true); err != nil {
		s.logger.WithError(err).WithField("topology_source_hash", topologySourceHash).Warn("Failed to mark mesh topology warm complete")
		return
	}
	s.logger.WithFields(logging.Fields{
		"topology_source_hash": topologySourceHash,
		"refreshed_nodes":      count,
	}).Debug("Mesh topology warm complete")
}

func (s *QuartermasterServer) claimMeshTopologyWarm(ctx context.Context) (int64, bool, error) {
	revision, err := quartermasterdb.New(s.db).ClaimMeshTopologyWarm(ctx, meshTopologyPlannerVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return revision, true, nil
}

func (s *QuartermasterServer) finishMeshTopologyWarm(ctx context.Context, revision int64, success bool) error {
	if success {
		return quartermasterdb.New(s.db).CompleteMeshTopologyWarm(ctx, revision, meshTopologyPlannerVersion)
	}
	return quartermasterdb.New(s.db).ReleaseMeshTopologyWarm(ctx)
}

func (s *QuartermasterServer) refreshActiveMeshNodeConfigs(ctx context.Context, topologySourceHash string) (int, error) {
	rows, err := quartermasterdb.New(s.db).ListActiveMeshNodes(ctx)
	if err != nil {
		return 0, err
	}

	var failures []string
	refreshed := 0
	for _, node := range rows {
		cfg, _, buildErr := s.buildMeshNodeConfig(ctx, node.NodeID, node.ClusterID, node.WireguardIP, node.WireguardPort, topologySourceHash, nil)
		if buildErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", node.NodeID, buildErr))
			continue
		}
		if storeErr := s.storeMeshNodeConfig(ctx, cfg); storeErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", node.NodeID, storeErr))
			continue
		}
		refreshed++
	}
	if len(failures) > 0 {
		return refreshed, fmt.Errorf("refresh mesh configs: %s", strings.Join(failures, "; "))
	}
	return refreshed, nil
}

func (s *QuartermasterServer) buildMeshNodeConfig(ctx context.Context, nodeID, clusterID, wireguardIP string, wireguardPort int32, topologySourceHash string, record meshPhaseRecorder) (meshNodeConfig, int, error) {
	phaseStarted := time.Now()
	dnsRequired, peerRequired, globalPeerRequired, infraRequired, reqErr := s.meshServiceRequirements(ctx, nodeID)
	recordMeshPhase(record, "service_requirements", phaseStarted)
	if reqErr != nil {
		return meshNodeConfig{}, 0, fmt.Errorf("mesh service requirements unavailable: %w", reqErr)
	}
	phaseStarted = time.Now()
	serviceEndpoints, requiredPeerNodeIDs, endpointErr := s.collectMeshServiceEndpoints(ctx, clusterID, nodeID, dnsRequired, peerRequired, globalPeerRequired)
	recordMeshPhase(record, "service_endpoints", phaseStarted)
	if endpointErr != nil {
		return meshNodeConfig{}, 0, fmt.Errorf("mesh service endpoints unavailable: %w", endpointErr)
	}
	phaseStarted = time.Now()
	infraPeers, infraErr := s.collectInfraPeerNodeIDs(ctx, clusterID, nodeID, infraRequired)
	recordMeshPhase(record, "infra_peers", phaseStarted)
	if infraErr != nil {
		return meshNodeConfig{}, 0, fmt.Errorf("mesh infra peers unavailable: %w", infraErr)
	}
	for peerNodeID := range infraPeers {
		requiredPeerNodeIDs[peerNodeID] = struct{}{}
	}
	phaseStarted = time.Now()
	reciprocalPeers, reciprocalErr := s.collectReciprocalServicePeerNodeIDs(ctx, clusterID, nodeID)
	recordMeshPhase(record, "reciprocal_peers", phaseStarted)
	if reciprocalErr != nil {
		return meshNodeConfig{}, 0, fmt.Errorf("mesh reciprocal peers unavailable: %w", reciprocalErr)
	}
	for peerNodeID := range reciprocalPeers {
		requiredPeerNodeIDs[peerNodeID] = struct{}{}
	}
	requiredPeerCount := len(requiredPeerNodeIDs)

	phaseStarted = time.Now()
	rows, err := quartermasterdb.New(s.db).ListMeshPeerCandidates(ctx, quartermasterdb.ListMeshPeerCandidatesParams{
		NodeID: nodeID, ClusterID: clusterID, RequiredNodeIDs: sortedStringKeys(requiredPeerNodeIDs),
	})
	if err != nil {
		recordMeshPhase(record, "peer_query", phaseStarted)
		return meshNodeConfig{}, 0, fmt.Errorf("database error: %w", err)
	}
	excludePeer := func(peerName, reason string, cause error) {
		entry := s.logger.WithFields(logging.Fields{
			"requesting_node_id": nodeID,
			"cluster_id":         clusterID,
			"node_name":          peerName,
			"reason":             reason,
		})
		if cause != nil {
			entry = entry.WithError(cause)
		}
		entry.Warn("Excluding peer from mesh sync")
	}

	var peers []*quartermasterpb.InfrastructurePeer
	for _, row := range rows {
		peer := quartermasterpb.InfrastructurePeer{NodeName: row.NodeName, PublicKey: row.PublicKey}
		if row.ScanErr != nil {
			excludePeer(peer.NodeName, "scan_error", row.ScanErr)
			continue
		}
		endpoint := ""
		if row.ExternalIP.Valid && row.ExternalIP.String != "" {
			endpoint = row.ExternalIP.String
		} else if row.InternalIP.Valid && row.InternalIP.String != "" {
			endpoint = row.InternalIP.String
		}
		if endpoint == "" {
			excludePeer(peer.NodeName, "missing_endpoint", nil)
			continue
		}
		if !row.WireguardIP.Valid {
			excludePeer(peer.NodeName, "missing_wireguard_ip", nil)
			continue
		}
		port := int32(51820)
		if row.ListenPort.Valid && row.ListenPort.Int32 > 0 {
			port = row.ListenPort.Int32
		}
		peer.Endpoint = fmt.Sprintf("%s:%d", endpoint, port)
		peer.AllowedIps = []string{row.WireguardIP.String + "/32"}
		peer.KeepAlive = 25
		peers = append(peers, &peer)
	}
	recordMeshPhase(record, "peer_query", phaseStarted)

	cfg := meshNodeConfig{
		NodeID:             nodeID,
		ClusterID:          clusterID,
		TopologySourceHash: topologySourceHash,
		WireguardIP:        wireguardIP,
		WireguardPort:      wireguardPort,
		Peers:              peers,
		ServiceEndpoints:   serviceEndpoints,
	}
	cfg.MeshRevision = computeMeshRevision(cfg.Peers, cfg.ServiceEndpoints, cfg.WireguardIP, cfg.WireguardPort)
	return cfg, requiredPeerCount, nil
}

func encodeStoredMeshPeers(peers []*quartermasterpb.InfrastructurePeer) ([]byte, error) {
	stored := make([]storedMeshPeer, 0, len(peers))
	for _, peer := range peers {
		if peer == nil {
			continue
		}
		stored = append(stored, storedMeshPeer{
			NodeName:   peer.GetNodeName(),
			PublicKey:  peer.GetPublicKey(),
			Endpoint:   peer.GetEndpoint(),
			AllowedIPs: append([]string(nil), peer.GetAllowedIps()...),
			KeepAlive:  peer.GetKeepAlive(),
		})
	}
	return json.Marshal(stored)
}

func decodeStoredMeshPeers(raw []byte) ([]*quartermasterpb.InfrastructurePeer, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var stored []storedMeshPeer
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	peers := make([]*quartermasterpb.InfrastructurePeer, 0, len(stored))
	for _, peer := range stored {
		peers = append(peers, &quartermasterpb.InfrastructurePeer{
			NodeName:   peer.NodeName,
			PublicKey:  peer.PublicKey,
			Endpoint:   peer.Endpoint,
			AllowedIps: append([]string(nil), peer.AllowedIPs...),
			KeepAlive:  peer.KeepAlive,
		})
	}
	return peers, nil
}

func encodeStoredMeshServiceEndpoints(endpoints map[string]*quartermasterpb.ServiceEndpoints) ([]byte, error) {
	stored := make(map[string]storedMeshServiceEndpoints, len(endpoints))
	for serviceType, endpoint := range endpoints {
		if endpoint == nil {
			continue
		}
		stored[serviceType] = storedMeshServiceEndpoints{IPs: append([]string(nil), endpoint.GetIps()...)}
	}
	return json.Marshal(stored)
}

func decodeStoredMeshServiceEndpoints(raw []byte) (map[string]*quartermasterpb.ServiceEndpoints, error) {
	if len(raw) == 0 {
		return map[string]*quartermasterpb.ServiceEndpoints{}, nil
	}
	var stored map[string]storedMeshServiceEndpoints
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	endpoints := make(map[string]*quartermasterpb.ServiceEndpoints, len(stored))
	for serviceType, endpoint := range stored {
		endpoints[serviceType] = &quartermasterpb.ServiceEndpoints{Ips: append([]string(nil), endpoint.IPs...)}
	}
	return endpoints, nil
}

// computeMeshRevision is a stable hex-sha256 fingerprint of the peer set plus
// this node's own mesh identity. Agents persist it into last_known_mesh.json
// so a reboot can tell whether the managed overlay matches what QM would
// return now.
func computeMeshRevision(peers []*quartermasterpb.InfrastructurePeer, serviceEndpoints map[string]*quartermasterpb.ServiceEndpoints, selfIP string, selfPort int32) string {
	sorted := make([]*quartermasterpb.InfrastructurePeer, len(peers))
	copy(sorted, peers)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GetPublicKey() < sorted[j].GetPublicKey() })
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\n", selfIP, selfPort)
	for _, p := range sorted {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\n",
			p.GetPublicKey(), p.GetEndpoint(), strings.Join(p.GetAllowedIps(), ","), p.GetKeepAlive())
	}
	endpointNames := make([]string, 0, len(serviceEndpoints))
	for name := range serviceEndpoints {
		endpointNames = append(endpointNames, name)
	}
	sort.Strings(endpointNames)
	for _, name := range endpointNames {
		ips := append([]string(nil), serviceEndpoints[name].GetIps()...)
		sort.Strings(ips)
		fmt.Fprintf(h, "svc\x00%s\x00%s\n", name, strings.Join(ips, ","))
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// ============================================================================
// SERVICE REGISTRY SERVICE
// ============================================================================

// EnqueueServiceEvent persists a service event from a stateless emitter
// (e.g. Deckhand) into quartermaster.service_event_outbox so the drain
// worker can dispatch it to Decklog with exponential backoff. event.source
// stays as the originating service's name; the dispatcher routes by
// payload, not by which service wrote the row. The event arrives as a
// binary-marshaled helmsmancontrol.ServiceEvent. Returns InvalidArgument when
// those bytes are empty, fail to decode, or carry an empty tenant_id.
func (s *QuartermasterServer) EnqueueServiceEvent(ctx context.Context, req *quartermasterpb.EnqueueServiceEventRequest) (*quartermasterpb.EnqueueServiceEventResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "EnqueueServiceEvent"); err != nil {
		return nil, err
	}
	raw := req.GetEvent()
	if len(raw) == 0 {
		return nil, status.Error(codes.InvalidArgument, "event is required")
	}
	// The request carries a marshaled helmsmancontrol.ServiceEvent as bytes so
	// quartermasterpb doesn't depend on ipcpb; decode it here.
	event := &ipcpb.ServiceEvent{}
	if err := proto.Unmarshal(raw, event); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "decode service event: %v", err)
	}
	if event.GetTenantId() == "" {
		return nil, status.Error(codes.InvalidArgument, "event.tenant_id is required")
	}
	// A forwarded event belongs to its originating service, so Quartermaster
	// never publishes a domain event for it; the row keeps the caller's
	// event_id when one is set.
	id, err := serviceeventoutbox.EnqueueWithDomain(ctx, s.db, event, nil, events.Actor{})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "enqueue service event: %v", err)
	}
	return &quartermasterpb.EnqueueServiceEventResponse{OutboxId: id}, nil
}

// ListServices returns all services in the catalog
func (s *QuartermasterServer) ListServices(ctx context.Context, req *quartermasterpb.ListServicesRequest) (*quartermasterpb.ListServicesResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListServices"); err != nil {
		return nil, err
	}
	rows, err := quartermasterdb.New(s.db).ListServiceCatalog(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	var services []*quartermasterpb.Service
	for _, row := range rows {
		svc := quartermasterpb.Service{Id: row.ID, Name: row.Name, IsActive: row.IsActive}
		if row.ServiceID.Valid {
			svc.ServiceId = row.ServiceID.String
		}
		if row.Plane.Valid {
			svc.Plane = row.Plane.String
		}
		if row.Description.Valid {
			svc.Description = &row.Description.String
		}
		if row.DefaultPort.Valid {
			port := row.DefaultPort.Int32
			svc.DefaultPort = &port
		}
		if row.HealthCheckPath.Valid {
			svc.HealthCheckPath = &row.HealthCheckPath.String
		}
		if row.DockerImage.Valid {
			svc.DockerImage = &row.DockerImage.String
		}
		if row.Version.Valid {
			svc.Version = &row.Version.String
		}
		if len(row.Dependencies) > 0 {
			svc.Dependencies = row.Dependencies
		}
		if len(row.Tags) > 0 {
			// Parse tags as JSON into Struct
			var tagsMap map[string]any
			if err := json.Unmarshal(row.Tags, &tagsMap); err == nil {
				svc.Tags = mapToStruct(tagsMap)
			}
		}
		if row.Type.Valid {
			svc.Type = row.Type.String
		}
		if row.Protocol.Valid {
			svc.Protocol = row.Protocol.String
		}

		svc.CreatedAt = timestamppb.New(row.CreatedAt)
		svc.UpdatedAt = timestamppb.New(row.UpdatedAt)
		services = append(services, &svc)
	}

	return &quartermasterpb.ListServicesResponse{Services: services}, nil
}

// ListClusterServices returns services assigned to a cluster
func (s *QuartermasterServer) ListClusterServices(ctx context.Context, req *quartermasterpb.ListClusterServicesRequest) (*quartermasterpb.ListClusterServicesResponse, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	if _, err := s.requireClusterLifecycleActor(ctx, clusterID, authz.ActionReadPrivateInfrastructure); err != nil {
		return nil, err
	}

	rows, err := quartermasterdb.New(s.db).ListClusterServiceAssignments(ctx, clusterID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var services []*quartermasterpb.ClusterServiceAssignment
	for _, row := range rows {
		svc := quartermasterpb.ClusterServiceAssignment{Id: row.ID, ClusterId: row.ClusterID, ServiceId: row.ServiceID,
			DesiredState: row.DesiredState, DesiredReplicas: row.DesiredReplicas, CurrentReplicas: row.CurrentReplicas}
		if row.ConfigBlob.Valid && row.ConfigBlob.String != "" {
			var configMap map[string]any
			if err := json.Unmarshal([]byte(row.ConfigBlob.String), &configMap); err == nil {
				svc.ConfigBlob = mapToStruct(configMap)
			}
		}
		if row.EnvironmentVars.Valid && row.EnvironmentVars.String != "" {
			var envMap map[string]any
			if err := json.Unmarshal([]byte(row.EnvironmentVars.String), &envMap); err == nil {
				svc.EnvironmentVars = mapToStruct(envMap)
			}
		}
		if row.CPULimit.Valid {
			cpu := row.CPULimit.Float64
			svc.CpuLimit = &cpu
		}
		if row.MemoryLimitMB.Valid {
			mem := row.MemoryLimitMB.Int32
			svc.MemoryLimitMb = &mem
		}
		if row.HealthStatus.Valid {
			svc.HealthStatus = row.HealthStatus.String
		}
		if row.LastDeployed.Valid {
			svc.LastDeployed = timestamppb.New(row.LastDeployed.Time)
		}
		if row.ServiceName.Valid {
			svc.ServiceName = row.ServiceName.String
		}
		if row.ServicePlane.Valid {
			svc.ServicePlane = row.ServicePlane.String
		}

		svc.CreatedAt = timestamppb.New(row.CreatedAt)
		svc.UpdatedAt = timestamppb.New(row.UpdatedAt)
		services = append(services, &svc)
	}

	return &quartermasterpb.ListClusterServicesResponse{
		ClusterId: clusterID,
		Services:  services,
	}, nil
}

// ListServiceInstances returns running service instances
func (s *QuartermasterServer) ListServiceInstances(ctx context.Context, req *quartermasterpb.ListServiceInstancesRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
	if err := s.authorizeServiceInstanceRead(ctx, req.GetClusterId(), req.GetNodeId()); err != nil {
		return nil, err
	}
	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.ServiceInstancePageFilter{ClusterID: req.GetClusterId(), ServiceID: req.GetServiceId(), NodeID: req.GetNodeId(), Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListServiceInstancesPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var instances []*quartermasterpb.ServiceInstance
	for _, row := range rows {
		inst := quartermasterpb.ServiceInstance{Id: row.ID, InstanceId: row.InstanceID, ServiceId: row.ServiceID, ClusterId: row.ClusterID,
			Protocol: row.Protocol, Status: row.Status, HealthStatus: row.HealthStatus,
			Metadata: unmarshalStringMapJSON(row.Metadata), CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt)}
		if row.NodeID.Valid {
			inst.NodeId = &row.NodeID.String
		}
		if row.Port.Valid {
			inst.Port = &row.Port.Int32
		}
		if row.AdvertiseHost.Valid {
			inst.Host = &row.AdvertiseHost.String
		}
		if row.HealthEndpoint.Valid {
			inst.HealthEndpoint = &row.HealthEndpoint.String
		}
		if row.Version.Valid {
			inst.Version = &row.Version.String
		}
		if row.ProcessID.Valid {
			inst.ProcessId = &row.ProcessID.Int32
		}
		if row.ContainerID.Valid {
			inst.ContainerId = &row.ContainerID.String
		}
		if row.StartedAt.Valid {
			inst.StartedAt = timestamppb.New(row.StartedAt.Time)
		}
		if row.StoppedAt.Valid {
			inst.StoppedAt = timestamppb.New(row.StoppedAt.Time)
		}
		if row.LastHealthCheck.Valid {
			inst.LastHealthCheck = timestamppb.New(row.LastHealthCheck.Time)
		}

		instances = append(instances, &inst)
	}

	// Detect hasMore and trim results
	hasMore := len(instances) > params.Limit
	if hasMore {
		instances = instances[:params.Limit]
	}

	// Reverse results if backward pagination
	if params.Direction == pagination.Backward && len(instances) > 0 {
		for i, j := 0, len(instances)-1; i < j; i, j = i+1, j-1 {
			instances[i], instances[j] = instances[j], instances[i]
		}
	}

	// Build cursors from results
	var startCursor, endCursor string
	if len(instances) > 0 {
		first := instances[0]
		last := instances[len(instances)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	// Build response with proper hasNextPage/hasPreviousPage
	resp := &quartermasterpb.ListServiceInstancesResponse{
		Instances: instances,
		ClusterId: req.GetClusterId(),
		ServiceId: req.GetServiceId(),
		NodeId:    req.GetNodeId(),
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

// GetClusterGatewayPresence reports whether a cluster runs a Livepeer gateway
// and which tenant owns it. Tenant callers may ask only about clusters they
// own or hold active access to, so a subscriber of a private cluster can scope
// orchestrator analytics without the owner-only service-instance read.
func (s *QuartermasterServer) GetClusterGatewayPresence(ctx context.Context, req *quartermasterpb.GetClusterGatewayPresenceRequest) (*quartermasterpb.GetClusterGatewayPresenceResponse, error) {
	clusterID := strings.TrimSpace(req.GetClusterId())
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	params := quartermasterdb.GetVisibleClusterGatewayPresenceParams{ClusterID: clusterID}
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		params.AnyTenant = true
	} else {
		tenantID := strings.TrimSpace(middleware.GetTenantID(ctx))
		if _, err := authorizeTenantReadActor(ctx, tenantID); err != nil {
			return nil, err
		}
		params.TenantID = sql.NullString{String: tenantID, Valid: true}
	}
	row, err := quartermasterdb.New(s.db).GetVisibleClusterGatewayPresence(ctx, params)
	if errors.Is(err, sql.ErrNoRows) {
		if params.AnyTenant {
			return nil, status.Error(codes.NotFound, "cluster not found")
		}
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	return &quartermasterpb.GetClusterGatewayPresenceResponse{
		ClusterId:          clusterID,
		OwnerTenantId:      row.OwnerTenantID.String,
		HasLivepeerGateway: row.HasLivepeerGateway,
	}, nil
}

// ListServiceInstancesByType returns the concrete physical instances of a
// service type, each joined to its node for the external IP and stamped with
// the physical endpoint <service>.<node>.infra.<root>. It deliberately does NOT
// route through service_cluster_assignments: cluster_id stays the physical host
// cluster so Navigator can publish one infra A record per running instance/node.
// Physical records describe provisioned node identity, not load-balancer
// eligibility, and therefore remain published while service health is degraded.
func (s *QuartermasterServer) ListServiceInstancesByType(ctx context.Context, req *quartermasterpb.ListServiceInstancesByTypeRequest) (*quartermasterpb.ListServiceInstancesByTypeResponse, error) {
	// Physical inventory (node IDs + external IPs) is infrastructure-internal:
	// only SERVICE_TOKEN callers (Navigator) may read it, never tenant/user JWTs.
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "ListServiceInstancesByType requires service token auth")
	}
	serviceType := strings.TrimSpace(req.GetServiceType())
	if serviceType == "" {
		return nil, status.Error(codes.InvalidArgument, "service_type required")
	}
	// This RPC exists solely to publish per-instance infra endpoints; reject
	// service types that have no physical-endpoint contract.
	if !dns.IsPhysicalEndpointServiceType(serviceType) {
		return nil, status.Errorf(codes.InvalidArgument, "service_type %q has no physical endpoints", serviceType)
	}

	// Publish running instances on active nodes independently of health. The
	// physical name is also the HTTPS health endpoint, so health-gating this
	// inventory would create a DNS/health bootstrap deadlock. Healthy/fresh gates
	// still apply to pooled discovery and traffic selection.
	var rows []quartermasterdb.PhysicalServiceInstanceRow
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		rows, queryErr = quartermasterdb.New(s.db).ListPhysicalServiceInstances(ctx, quartermasterdb.PhysicalServiceInstanceFilter{
			ServiceType: serviceType, ClusterID: strings.TrimSpace(req.GetClusterId()),
		})
		return queryErr
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var instances []*quartermasterpb.PhysicalServiceInstance
	for _, row := range rows {
		inst := quartermasterpb.PhysicalServiceInstance{InstanceId: row.InstanceID, ServiceId: row.ServiceID, ClusterId: row.ClusterID,
			NodeId: row.NodeID, ExternalIp: row.ExternalIP.String, Status: row.Status, HealthStatus: row.HealthStatus, Port: row.Port, Protocol: row.Protocol}
		if host, ok := dns.InfraInstanceFQDN(serviceType, inst.NodeId, s.platformRootDomain); ok {
			inst.PublicInstanceHost = host
		}
		instances = append(instances, &inst)
	}
	return &quartermasterpb.ListServiceInstancesByTypeResponse{
		Instances:   instances,
		ServiceType: serviceType,
	}, nil
}

// ListServicesHealth returns health of all service instances
func (s *QuartermasterServer) ListServicesHealth(ctx context.Context, req *quartermasterpb.ListServicesHealthRequest) (*quartermasterpb.ListServicesHealthResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListServicesHealth"); err != nil {
		return nil, err
	}
	return s.getServicesHealth(ctx, "")
}

// GetServiceHealth returns health of specific service instances
func (s *QuartermasterServer) GetServiceHealth(ctx context.Context, req *quartermasterpb.GetServiceHealthRequest) (*quartermasterpb.ListServicesHealthResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "GetServiceHealth"); err != nil {
		return nil, err
	}
	return s.getServicesHealth(ctx, req.GetServiceId())
}

func (s *QuartermasterServer) UpsertTLSBundle(ctx context.Context, req *quartermasterpb.UpsertTLSBundleRequest) (*quartermasterpb.TLSBundleResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "UpsertTLSBundle"); err != nil {
		return nil, err
	}
	if req.GetBundle() == nil {
		return nil, status.Error(codes.InvalidArgument, "bundle is required")
	}

	bundle := req.GetBundle()
	domains := normalizeStringSlice(bundle.GetDomains())
	if strings.TrimSpace(bundle.GetBundleId()) == "" || strings.TrimSpace(bundle.GetClusterId()) == "" || len(domains) == 0 || strings.TrimSpace(bundle.GetEmail()) == "" {
		return nil, status.Error(codes.InvalidArgument, "bundle_id, cluster_id, domains, and email are required")
	}

	domainsJSON, err := marshalStringSliceJSON(domains)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode domains: %v", err)
	}

	var metadataJSON *string
	if bundle.GetMetadata() != nil {
		encoded, marshalErr := json.Marshal(bundle.GetMetadata().AsMap())
		if marshalErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "encode metadata: %v", marshalErr)
		}
		value := string(encoded)
		metadataJSON = &value
	}

	row, err := quartermasterdb.New(s.db).UpsertTLSBundle(ctx, quartermasterdb.UpsertTLSBundleParams{
		BundleID: bundle.GetBundleId(), ClusterID: bundle.GetClusterId(), DomainsJSON: domainsJSON,
		Issuer: bundle.GetIssuer(), Email: bundle.GetEmail(), MetadataJSON: metadataJSON,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &quartermasterpb.TLSBundleResponse{
		Bundle: &quartermasterpb.TLSBundle{
			Id:        row.ID,
			BundleId:  bundle.GetBundleId(),
			ClusterId: bundle.GetClusterId(),
			Domains:   domains,
			Issuer:    bundle.GetIssuer(),
			Email:     bundle.GetEmail(),
			Metadata:  bundle.GetMetadata(),
			CreatedAt: timestamppb.New(row.CreatedAt),
			UpdatedAt: timestamppb.New(row.UpdatedAt),
		},
	}, nil
}

func (s *QuartermasterServer) ListTLSBundles(ctx context.Context, req *quartermasterpb.ListTLSBundlesRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListTLSBundles"); err != nil {
		return nil, err
	}
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.ResourcePageFilter{ClusterID: req.GetClusterId(), Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	var rows []quartermasterdb.TLSBundleListRow
	var total int32
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		rows, total, queryErr = quartermasterdb.New(s.db).ListTLSBundlesPage(ctx, filter)
		return queryErr
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var bundles []*quartermasterpb.TLSBundle
	for _, row := range rows {
		bundle := quartermasterpb.TLSBundle{Id: row.ID, BundleId: row.BundleID, ClusterId: row.ClusterID,
			Issuer: row.Issuer, Email: row.Email, Domains: unmarshalStringSliceJSON(row.Domains),
			CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt)}
		if len(row.Metadata) > 0 {
			var metadataMap map[string]any
			if json.Unmarshal(row.Metadata, &metadataMap) == nil {
				bundle.Metadata = mapToStruct(metadataMap)
			}
		}
		bundles = append(bundles, &bundle)
	}

	hasMore := len(bundles) > params.Limit
	if hasMore {
		bundles = bundles[:params.Limit]
	}
	if params.Direction == pagination.Backward && len(bundles) > 0 {
		for i, j := 0, len(bundles)-1; i < j; i, j = i+1, j-1 {
			bundles[i], bundles[j] = bundles[j], bundles[i]
		}
	}

	var startCursor, endCursor string
	if len(bundles) > 0 {
		startCursor = pagination.EncodeCursor(bundles[0].CreatedAt.AsTime(), bundles[0].Id)
		endCursor = pagination.EncodeCursor(bundles[len(bundles)-1].CreatedAt.AsTime(), bundles[len(bundles)-1].Id)
	}

	resp := &quartermasterpb.ListTLSBundlesResponse{
		Bundles:    bundles,
		ClusterId:  req.GetClusterId(),
		Pagination: &commonpb.CursorPaginationResponse{TotalCount: total},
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

func (s *QuartermasterServer) UpsertIngressSite(ctx context.Context, req *quartermasterpb.UpsertIngressSiteRequest) (*quartermasterpb.IngressSiteResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "UpsertIngressSite"); err != nil {
		return nil, err
	}
	if req.GetSite() == nil {
		return nil, status.Error(codes.InvalidArgument, "site is required")
	}

	site := req.GetSite()
	domains := normalizeStringSlice(site.GetDomains())
	if strings.TrimSpace(site.GetSiteId()) == "" || strings.TrimSpace(site.GetClusterId()) == "" || strings.TrimSpace(site.GetNodeId()) == "" || len(domains) == 0 || strings.TrimSpace(site.GetTlsBundleId()) == "" || strings.TrimSpace(site.GetKind()) == "" || strings.TrimSpace(site.GetUpstream()) == "" {
		return nil, status.Error(codes.InvalidArgument, "site_id, cluster_id, node_id, domains, tls_bundle_id, kind, and upstream are required")
	}

	domainsJSON, err := marshalStringSliceJSON(domains)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode domains: %v", err)
	}

	var metadataJSON *string
	if site.GetMetadata() != nil {
		encoded, marshalErr := json.Marshal(site.GetMetadata().AsMap())
		if marshalErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "encode metadata: %v", marshalErr)
		}
		value := string(encoded)
		metadataJSON = &value
	}

	row, err := quartermasterdb.New(s.db).UpsertIngressSite(ctx, quartermasterdb.UpsertIngressSiteParams{
		SiteID: site.GetSiteId(), ClusterID: site.GetClusterId(), NodeID: site.GetNodeId(), DomainsJSON: domainsJSON,
		TLSBundleID: site.GetTlsBundleId(), Kind: site.GetKind(), Upstream: site.GetUpstream(), MetadataJSON: metadataJSON,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	return &quartermasterpb.IngressSiteResponse{
		Site: &quartermasterpb.IngressSite{
			Id:          row.ID,
			SiteId:      site.GetSiteId(),
			ClusterId:   site.GetClusterId(),
			NodeId:      site.GetNodeId(),
			Domains:     domains,
			TlsBundleId: site.GetTlsBundleId(),
			Kind:        site.GetKind(),
			Upstream:    site.GetUpstream(),
			Metadata:    site.GetMetadata(),
			CreatedAt:   timestamppb.New(row.CreatedAt),
			UpdatedAt:   timestamppb.New(row.UpdatedAt),
		},
	}, nil
}

func (s *QuartermasterServer) ListIngressSites(ctx context.Context, req *quartermasterpb.ListIngressSitesRequest) (*quartermasterpb.ListIngressSitesResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListIngressSites"); err != nil {
		return nil, err
	}
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.ResourcePageFilter{ClusterID: req.GetClusterId(), NodeID: req.GetNodeId(), Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	var rows []quartermasterdb.IngressSiteListRow
	var total int32
	err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		rows, total, queryErr = quartermasterdb.New(s.db).ListIngressSitesPage(ctx, filter)
		return queryErr
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var sites []*quartermasterpb.IngressSite
	for _, row := range rows {
		site := quartermasterpb.IngressSite{Id: row.ID, SiteId: row.SiteID, ClusterId: row.ClusterID, NodeId: row.NodeID,
			TlsBundleId: row.TLSBundleID, Kind: row.Kind, Upstream: row.Upstream,
			CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt)}
		// Fail closed on a malformed domains row: silently nil-ing it would make
		// Navigator's physical-endpoint gate read a provisioned site as having no
		// matching domain, and prune a valid infra A record.
		if len(row.Domains) > 0 {
			domains, err := decodeIngressDomainsStrict(row.Domains)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "decode ingress site domains: %v", err)
			}
			site.Domains = domains
		}
		if len(row.Metadata) > 0 {
			var metadataMap map[string]any
			if json.Unmarshal(row.Metadata, &metadataMap) == nil {
				site.Metadata = mapToStruct(metadataMap)
			}
		}
		sites = append(sites, &site)
	}

	hasMore := len(sites) > params.Limit
	if hasMore {
		sites = sites[:params.Limit]
	}
	if params.Direction == pagination.Backward && len(sites) > 0 {
		for i, j := 0, len(sites)-1; i < j; i, j = i+1, j-1 {
			sites[i], sites[j] = sites[j], sites[i]
		}
	}

	var startCursor, endCursor string
	if len(sites) > 0 {
		startCursor = pagination.EncodeCursor(sites[0].CreatedAt.AsTime(), sites[0].Id)
		endCursor = pagination.EncodeCursor(sites[len(sites)-1].CreatedAt.AsTime(), sites[len(sites)-1].Id)
	}

	resp := &quartermasterpb.ListIngressSitesResponse{
		Sites:      sites,
		ClusterId:  req.GetClusterId(),
		NodeId:     req.GetNodeId(),
		Pagination: &commonpb.CursorPaginationResponse{TotalCount: total},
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

func (s *QuartermasterServer) getServicesHealth(ctx context.Context, serviceID string) (*quartermasterpb.ListServicesHealthResponse, error) {
	rows, err := quartermasterdb.New(s.db).ListServiceHealth(ctx, serviceID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var instances []*quartermasterpb.ServiceInstanceHealth
	for _, row := range rows {
		inst := quartermasterpb.ServiceInstanceHealth{InstanceId: row.InstanceID, ServiceId: row.ServiceID,
			ClusterId: row.ClusterID, Protocol: row.Protocol, Port: row.Port, Status: row.Status}
		if row.Host.Valid {
			inst.Host = &row.Host.String
		}
		if row.HealthEndpoint.Valid {
			inst.HealthEndpoint = &row.HealthEndpoint.String
		}
		if row.LastHealthCheck.Valid {
			inst.LastHealthCheck = timestamppb.New(row.LastHealthCheck.Time)
		}

		instances = append(instances, &inst)
	}

	return &quartermasterpb.ListServicesHealthResponse{Instances: instances}, nil
}

// ============================================================================
// HELPER FUNCTIONS
// ============================================================================

const (
	eventTenantCreated                = "tenant_created"
	eventTenantUpdated                = "tenant_updated"
	eventTenantDeleted                = "tenant_deleted"
	eventTenantClusterAssigned        = "tenant_cluster_assigned"
	eventTenantClusterUnassigned      = "tenant_cluster_unassigned"
	eventClusterCreated               = "cluster_created"
	eventClusterUpdated               = "cluster_updated"
	eventClusterInviteCreated         = "cluster_invite_created"
	eventClusterInviteRevoked         = "cluster_invite_revoked"
	eventClusterSubscriptionRequested = "cluster_subscription_requested"
	eventClusterSubscriptionApproved  = "cluster_subscription_approved"
	eventClusterSubscriptionRejected  = "cluster_subscription_rejected"
	eventClusterAccessGranted         = "cluster_access_granted"
	eventClusterAccessMaterialized    = "cluster_access_materialized"
	eventClusterAccessRevoked         = "cluster_access_revoked"
	eventEnrollmentTokenCreated       = "enrollment_token_created"
	eventNodeEnrolled                 = "node_enrolled"
)

func (s *QuartermasterServer) buildTenantEvent(eventType, tenantID, userID string, changedFields []string, attribution *commonpb.SignupAttribution) *ipcpb.ServiceEvent {
	payload := &ipcpb.TenantEvent{
		TenantId:      tenantID,
		ChangedFields: changedFields,
		Attribution:   attribution,
	}
	return &ipcpb.ServiceEvent{
		EventType:    eventType,
		Timestamp:    timestamppb.Now(),
		Source:       "quartermaster",
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: "tenant",
		ResourceId:   tenantID,
		Payload:      &ipcpb.ServiceEvent_TenantEvent{TenantEvent: payload},
	}
}

// emitTenantEventTx writes the tenant-event outbox row inside the caller's
// transaction, so the mutation and its event become durable together.
func (s *QuartermasterServer) emitTenantEventTx(ctx context.Context, tx *sql.Tx, eventType, tenantID, userID string, changedFields []string, attribution *commonpb.SignupAttribution) error {
	if ctxkeys.IsDemoMode(ctx) {
		return nil
	}
	if tx == nil {
		return errors.New("tenant event requires the mutation's transaction")
	}
	_, err := s.EnqueueServiceEventTx(ctx, tx, s.buildTenantEvent(eventType, tenantID, userID, changedFields, attribution))
	return err
}

func (s *QuartermasterServer) buildClusterEvent(eventType, tenantID, userID, clusterID, resourceType, resourceID, inviteID, subscriptionID, reason string) *ipcpb.ServiceEvent {
	payload := &ipcpb.ClusterEvent{
		ClusterId:      clusterID,
		TenantId:       tenantID,
		InviteId:       inviteID,
		SubscriptionId: subscriptionID,
		Reason:         reason,
	}
	return &ipcpb.ServiceEvent{
		EventType:    eventType,
		Timestamp:    timestamppb.Now(),
		Source:       "quartermaster",
		TenantId:     tenantID,
		UserId:       userID,
		ResourceType: resourceType,
		ResourceId:   resourceID,
		Payload:      &ipcpb.ServiceEvent_ClusterEvent{ClusterEvent: payload},
	}
}

// emitClusterEventTx writes the cluster-event outbox row inside the caller's
// transaction. An empty tenantID is valid only for platform-scoped events of an
// ownerless cluster; any other tenantless event fails the transaction.
func (s *QuartermasterServer) emitClusterEventTx(ctx context.Context, tx *sql.Tx, eventType, tenantID, userID, clusterID, resourceType, resourceID, inviteID, subscriptionID, reason string) error {
	if ctxkeys.IsDemoMode(ctx) {
		return nil
	}
	if tx == nil {
		return errors.New("cluster event requires the mutation's transaction")
	}
	_, err := s.EnqueueServiceEventTx(ctx, tx, s.buildClusterEvent(eventType, tenantID, userID, clusterID, resourceType, resourceID, inviteID, subscriptionID, reason))
	return err
}

// emitClusterEventWithDomainTx writes a cluster service event together with a
// domain event the caller built, for sites whose service event does not carry
// every field of the domain event.
func (s *QuartermasterServer) emitClusterEventWithDomainTx(ctx context.Context, tx *sql.Tx, event *ipcpb.ServiceEvent, domain *serviceeventoutbox.Domain) error {
	if ctxkeys.IsDemoMode(ctx) {
		return nil
	}
	if tx == nil {
		return errors.New("cluster event requires the mutation's transaction")
	}
	_, err := s.enqueueServiceEventWithDomainTx(ctx, tx, event, domain)
	return err
}

func (s *QuartermasterServer) queryCluster(ctx context.Context, clusterID string) (*quartermasterpb.InfrastructureCluster, error) {
	row, err := quartermasterdb.New(s.db).GetInfrastructureCluster(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "cluster not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !row.DeploymentModel.Valid || !row.MaxConcurrentStreams.Valid || !row.MaxConcurrentViewers.Valid ||
		!row.HealthStatus.Valid || !row.IsActive.Valid ||
		!row.IsDefaultCluster.Valid || !row.IsPlatformOfficial.Valid || !row.CreatedAt.Valid ||
		!row.UpdatedAt.Valid || !row.Visibility.Valid || !row.RequiresApproval.Valid {
		return nil, status.Error(codes.Internal, "database error: required cluster field is NULL")
	}
	cluster := &quartermasterpb.InfrastructureCluster{
		Id: row.ID, ClusterId: row.ClusterID, ClusterName: row.ClusterName, ClusterType: row.ClusterType,
		DeploymentModel: row.DeploymentModel.String, BaseUrl: row.BaseUrl, KafkaBrokers: row.KafkaBrokers,
		MaxConcurrentStreams: row.MaxConcurrentStreams.Int32, MaxConcurrentViewers: row.MaxConcurrentViewers.Int32,
		HealthStatus: row.HealthStatus.String,
		IsActive:     row.IsActive.Bool, IsDefaultCluster: row.IsDefaultCluster.Bool,
		IsPlatformOfficial: row.IsPlatformOfficial.Bool, PublicTopology: row.PublicTopology,
		AllowPrivatePullSources: row.AllowPrivatePullSources,
		CreatedAt:               timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		Visibility: visibilityStringToProto(row.Visibility.String), RequiresApproval: row.RequiresApproval.Bool,
		S3Bucket: row.S3Bucket, S3Endpoint: row.S3Endpoint, S3Region: row.S3Region, S3Prefix: row.S3Prefix,
		S3PrefixPresent: row.S3PrefixPresent, RegionId: row.RegionID, CellId: row.CellID,
		ClusterClass: row.ClusterClass, ControlCellId: row.ControlCellID,
		EligibleServingCellIds: row.EligibleServingCellIds,
	}
	if row.OwnerTenantID.Valid {
		cluster.OwnerTenantId = &row.OwnerTenantID.String
	}
	if row.DatabaseUrl.Valid {
		cluster.DatabaseUrl = &row.DatabaseUrl.String
	}
	if row.PeriscopeUrl.Valid {
		cluster.PeriscopeUrl = &row.PeriscopeUrl.String
	}
	if row.ShortDescription.Valid {
		cluster.ShortDescription = &row.ShortDescription.String
	}
	return cluster, nil
}

// visibilityStringToProto converts DB string to proto enum
func visibilityStringToProto(s string) quartermasterpb.ClusterVisibility {
	switch s {
	case "public":
		return quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC
	case "unlisted":
		return quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_UNLISTED
	case "private":
		return quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE
	default:
		return quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE
	}
}

// visibilityProtoToString converts proto enum to DB string
func visibilityProtoToString(v quartermasterpb.ClusterVisibility) string {
	switch v {
	case quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC:
		return "public"
	case quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_UNLISTED:
		return "unlisted"
	case quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE:
		return "private"
	default:
		return "private"
	}
}

// Note: Pricing model helpers moved to Purser service

// subscriptionStatusStringToProto converts DB string to proto enum
func subscriptionStatusStringToProto(s string) quartermasterpb.ClusterSubscriptionStatus {
	switch s {
	case "pending_approval":
		return quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_PENDING_APPROVAL
	case "active":
		return quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_ACTIVE
	case "suspended":
		return quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_SUSPENDED
	case "rejected":
		return quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_REJECTED
	default:
		return quartermasterpb.ClusterSubscriptionStatus_SUBSCRIPTION_STATUS_UNSPECIFIED
	}
}

// loadTakenMeshIPs returns the set of wireguard_ip values currently allocated
// within a cluster, keyed by dotted-quad string. Used by BootstrapInfrastructureNode
// to avoid colliding with already-assigned mesh addresses when allocating
// a new one for an enrolling node.
func loadTakenMeshIPs(ctx context.Context, tx *sql.Tx, clusterID string) (map[string]struct{}, error) {
	ips, err := quartermasterdb.New(tx).ListTakenMeshIPs(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	taken := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		taken[ip] = struct{}{}
	}
	return taken, nil
}

func generateSecureToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// tokenHasPurpose reports whether a bootstrap token's metadata names a purpose.
// Unreadable metadata counts as bound, so it cannot enroll a node either.
func tokenHasPurpose(metadata string) bool {
	metadata = strings.TrimSpace(metadata)
	if metadata == "" || metadata == "{}" {
		return false
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(metadata), &fields); err != nil {
		return true
	}
	purpose, ok := fields["purpose"].(string)
	return !ok && fields["purpose"] != nil || strings.TrimSpace(purpose) != ""
}

func hashBootstrapToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func tokenPrefix(token string) string {
	if len(token) <= 12 {
		return token
	}
	return token[:12] + "..."
}

// ============================================================================
// CLUSTER MARKETPLACE RPCs
// ============================================================================

// ListMarketplaceClusters returns clusters visible to the requesting tenant
func (s *QuartermasterServer) ListMarketplaceClusters(ctx context.Context, req *quartermasterpb.ListMarketplaceClustersRequest) (*quartermasterpb.ListMarketplaceClustersResponse, error) {
	tenantID, err := authorizeMarketplaceReadActor(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	// Parse bidirectional pagination
	params, err := pagination.Parse(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.MarketplacePageFilter{TenantID: tenantID, Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListMarketplaceClustersPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	type entryWithCursor struct {
		entry     *quartermasterpb.MarketplaceClusterEntry
		createdAt time.Time
		clusterID string
	}
	var entries []entryWithCursor
	for _, row := range rows {
		entry := quartermasterpb.MarketplaceClusterEntry{ClusterId: row.ClusterID, ClusterName: row.ClusterName,
			Visibility: visibilityStringToProto(row.Visibility), RequiresApproval: row.RequiresApproval,
			MaxConcurrentStreams: row.MaxConcurrentStreams, MaxConcurrentViewers: row.MaxConcurrentViewers,
			IsSubscribed: row.IsSubscribed, CreatedAt: timestamppb.New(row.CreatedAt)}
		if row.ShortDescription.Valid {
			entry.ShortDescription = &row.ShortDescription.String
		}
		if row.OwnerName.Valid {
			entry.OwnerName = &row.OwnerName.String
		}
		if row.SubscriptionStatus.Valid && row.SubscriptionStatus.String != "" {
			entry.SubscriptionStatus = subscriptionStatusStringToProto(row.SubscriptionStatus.String)
		}
		entries = append(entries, entryWithCursor{entry: &entry, createdAt: row.CreatedAt, clusterID: row.ClusterID})
	}

	// Determine pagination info
	resultsLen := len(entries)
	if resultsLen > params.Limit {
		entries = entries[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(entries)
	}

	// Build cursors and extract entries
	var clusters []*quartermasterpb.MarketplaceClusterEntry
	var startCursor, endCursor string
	for _, e := range entries {
		clusters = append(clusters, e.entry)
	}
	if len(entries) > 0 {
		first := entries[0]
		last := entries[len(entries)-1]
		startCursor = pagination.EncodeCursor(first.createdAt, first.clusterID)
		endCursor = pagination.EncodeCursor(last.createdAt, last.clusterID)
	}

	return &quartermasterpb.ListMarketplaceClustersResponse{
		Clusters:   clusters,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

// GetMarketplaceCluster returns a single marketplace cluster entry
func (s *QuartermasterServer) GetMarketplaceCluster(ctx context.Context, req *quartermasterpb.GetMarketplaceClusterRequest) (*quartermasterpb.MarketplaceClusterEntry, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	tenantID, err := authorizeMarketplaceReadActor(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	row, err := quartermasterdb.New(s.db).GetMarketplaceCluster(ctx, clusterID, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "cluster not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	entry := quartermasterpb.MarketplaceClusterEntry{ClusterId: row.ClusterID, ClusterName: row.ClusterName,
		Visibility: visibilityStringToProto(row.Visibility), RequiresApproval: row.RequiresApproval,
		MaxConcurrentStreams: row.MaxConcurrentStreams, MaxConcurrentViewers: row.MaxConcurrentViewers,
		IsSubscribed: row.IsSubscribed, CreatedAt: timestamppb.New(row.CreatedAt)}
	if row.ShortDescription.Valid {
		entry.ShortDescription = &row.ShortDescription.String
	}
	if row.OwnerName.Valid {
		entry.OwnerName = &row.OwnerName.String
	}
	if row.SubscriptionStatus.Valid && row.SubscriptionStatus.String != "" {
		entry.SubscriptionStatus = subscriptionStatusStringToProto(row.SubscriptionStatus.String)
	}

	return &entry, nil
}

// UpdateClusterMarketplace updates marketplace settings for a cluster (owner only)
func (s *QuartermasterServer) UpdateClusterMarketplace(ctx context.Context, req *quartermasterpb.UpdateClusterMarketplaceRequest) (*quartermasterpb.ClusterResponse, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageEdgeCluster); err != nil {
		return nil, err
	}
	userID := middleware.GetUserID(ctx)

	// Verify ownership
	owner, err := quartermasterdb.New(s.db).GetMarketplaceOwner(ctx, clusterID, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Only owner can update marketplace settings (unless admin/provider with platform cluster)
	if !owner.OwnerTenantID.Valid || owner.OwnerTenantID.String != tenantID {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	// Build update query
	update := quartermasterdb.UpdateMarketplaceParams{ClusterID: clusterID, OwnerTenantID: tenantID}

	if req.Visibility != nil {
		// Non-providers can only set private visibility
		if !owner.IsProvider && *req.Visibility != quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE {
			return nil, status.Error(codes.PermissionDenied, "only providers can set public/unlisted visibility")
		}
		newVisibility := visibilityProtoToString(*req.Visibility)
		update.Visibility = &newVisibility
		// Keep cluster_class aligned with the new visibility. Platform-
		// official capacity never changes class through this surface. For
		// owner-owned clusters: private → tenant_private; public/unlisted →
		// third_party_marketplace. Plan-tier admission keys off cluster_class
		// (free→platform_official, premium→+marketplace, enterprise→+private)
		// so a class that drifts from visibility silently mis-routes a paid
		// cluster onto the wrong plan bucket. Per the three-cluster-kinds
		// invariant in pkg/database/sql/schema/quartermaster.sql.
		var newClass string
		switch newVisibility {
		case "private":
			newClass = "tenant_private"
		case "public", "unlisted":
			newClass = "third_party_marketplace"
		}
		if newClass != "" {
			update.ClusterClass = &newClass
		}
	}
	// Note: Pricing fields are managed via Purser, not Quartermaster
	if req.RequiresApproval != nil {
		update.RequiresApproval = req.RequiresApproval
	}
	if req.ShortDescription != nil {
		update.ShortDescription = req.ShortDescription
	}

	if update.Visibility == nil && update.RequiresApproval == nil && update.ShortDescription == nil {
		return nil, status.Error(codes.InvalidArgument, "no fields to update")
	}

	// Marketplace UPDATE + cluster_updated outbox emit ride one tx so the
	// dashboard view and downstream consumers can't see a divergent state
	// after a crash between mutation and emit.
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		rows, updateErr := quartermasterdb.New(tx).UpdateMarketplace(ctx, update)
		if updateErr != nil {
			return txStatusErrorf(updateErr, codes.Internal, "failed to update cluster: %v", updateErr)
		}
		if rows == 0 {
			return errClusterOwnershipChanged
		}

		if enqErr := s.emitClusterEventTx(ctx, tx, eventClusterUpdated, tenantID, userID, clusterID, "cluster", clusterID, "", "", ""); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue cluster_updated: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit cluster update")
	}

	cluster, err := s.queryCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.ClusterResponse{Cluster: cluster}, nil
}

// GetClusterMetadataBatch returns metadata for multiple clusters (for Gateway enrichment).
// Used by Gateway to enrich Purser's marketplace pricing data with cluster operational info.
func (s *QuartermasterServer) GetClusterMetadataBatch(ctx context.Context, req *quartermasterpb.GetClusterMetadataBatchRequest) (*quartermasterpb.GetClusterMetadataBatchResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "GetClusterMetadataBatch"); err != nil {
		return nil, err
	}
	clusterIDs := req.GetClusterIds()
	if len(clusterIDs) == 0 {
		return &quartermasterpb.GetClusterMetadataBatchResponse{Clusters: map[string]*quartermasterpb.ClusterMetadata{}}, nil
	}

	requestingTenantID := req.GetRequestingTenantId()

	rows, err := quartermasterdb.New(s.db).ListClusterMetadata(ctx, requestingTenantID, clusterIDs)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	clusters := make(map[string]*quartermasterpb.ClusterMetadata)
	for _, row := range rows {
		meta := quartermasterpb.ClusterMetadata{ClusterId: row.ClusterID, ClusterName: row.ClusterName,
			Visibility: row.Visibility, RequiresApproval: row.RequiresApproval,
			MaxConcurrentStreams: row.MaxConcurrentStreams, MaxConcurrentViewers: row.MaxConcurrentViewers,
			IsSubscribed: row.IsSubscribed, SubscriptionStatus: row.SubscriptionStatus, IsPlatformOfficial: row.IsPlatformOfficial}
		if row.ShortDescription.Valid {
			meta.ShortDescription = &row.ShortDescription.String
		}
		if row.OwnerName.Valid {
			meta.OwnerName = &row.OwnerName.String
		}
		clusters[row.ClusterID] = &meta
	}

	return &quartermasterpb.GetClusterMetadataBatchResponse{Clusters: clusters}, nil
}

// ownedPrivateClusterCreate carries the values resolved before the write
// transaction, so a retried attempt writes the same identifiers and token.
type ownedPrivateClusterCreate struct {
	operation        string
	id               string
	clusterID        string
	clusterName      string
	tenantID         string
	userID           string
	shortDescription *string
	controlCell      foghornControlCellCandidate
	createdAt        time.Time
	tokenID          string
	token            string
	tokenExpiresAt   time.Time
}

// createOwnedPrivateCluster enforces the owner's max_owned_clusters limit and
// writes every row that makes a private cluster usable in one retryable
// transaction: the cluster row, the owner's tenant_cluster_access grant, the
// control-cell Foghorn assignments, the bootstrap token, and the service-event
// and Navigator outbox emits. Writing the tenant row is the transaction's first
// statement, so concurrent creations for one tenant serialize and every
// attempt, including a replay after 40001, counts owned clusters after the
// previous writer finished. Providers are exempt from the limit.
func (s *QuartermasterServer) createOwnedPrivateCluster(ctx context.Context, create ownedPrivateClusterCreate) error {
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		ownership, err := txQueries.LockTenantClusterOwnershipLimit(ctx, create.tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "tenant not found")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}
		if !ownership.MaxOwnedClusters.Valid || !ownership.IsProvider.Valid {
			return status.Error(codes.Internal, "database error: required tenant ownership field is NULL")
		}
		if ownership.OperatorSuspended {
			return txStatusErrorf(errTenantSuspended, codes.FailedPrecondition, "this operation is not available for this tenant")
		}
		if err = s.refuseDuringEnrollmentPause(ctx, txQueries, "", create.tenantID); err != nil {
			return err
		}
		if !ownership.IsProvider.Bool {
			owned, countErr := txQueries.CountTenantOwnedClusters(ctx, create.tenantID)
			if countErr != nil {
				return txStatusErrorf(countErr, codes.Internal, "database error: %v", countErr)
			}
			if owned >= int64(ownership.MaxOwnedClusters.Int32) {
				return status.Errorf(codes.ResourceExhausted, "tenant has reached maximum owned clusters limit (%d)", ownership.MaxOwnedClusters.Int32)
			}
		}

		if err = txQueries.CreatePrivateInfrastructureCluster(ctx, quartermasterdb.CreatePrivateInfrastructureClusterParams{
			ID: create.id, ClusterID: create.clusterID, ClusterName: create.clusterName, OwnerTenantID: create.tenantID,
			BaseURL: strings.TrimSpace(create.controlCell.baseURL), ShortDescription: create.shortDescription,
			RegionID: strings.TrimSpace(create.controlCell.regionID), ControlCellID: create.controlCell.controlCellID,
			CreatedAt: create.createdAt,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to create cluster: %v", err)
		}

		if err = txQueries.GrantPrivateClusterOwnerAccess(ctx, quartermasterdb.GrantPrivateClusterOwnerAccessParams{
			TenantID: create.tenantID, ClusterID: create.clusterID,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to auto-subscribe owner to cluster: %v", err)
		}

		// Every running Foghorn of the control cell serves the new cluster, so
		// the loss of one replica does not strand its edges; the control-cell
		// reconciler keeps the set current as replicas join or leave the cell.
		assigned, err := txQueries.AssignControlCellFoghornsToPrivateCluster(ctx, create.clusterID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to assign Foghorn to cluster: %v", err)
		}
		if assigned == 0 {
			return status.Errorf(codes.Unavailable, "no running Foghorn in control cell %q", create.controlCell.controlCellID)
		}

		if dns.NormalizeDomainScope(create.controlCell.baseURL) == "" {
			return status.Error(codes.FailedPrecondition, "control cell has no public root domain")
		}
		if err = txQueries.CreateEdgeBootstrapTokenRecord(ctx, quartermasterdb.CreateEdgeBootstrapTokenRecordParams{
			ID: create.tokenID, TokenHash: hashBootstrapToken(create.token), TokenPrefix: tokenPrefix(create.token),
			Name: fmt.Sprintf("Bootstrap token for %s", create.clusterName), TenantID: create.tenantID,
			ClusterID: validString(create.clusterID), CreatedBy: validString(create.tenantID), ExpiresAt: create.tokenExpiresAt,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to create bootstrap token: %v", err)
		}

		if err = s.emitClusterEventTx(ctx, tx, eventClusterCreated, create.tenantID, create.userID, create.clusterID, "cluster", create.clusterID, "", "", ""); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue cluster_created: %v", err)
		}
		if err = s.emitClusterEventTx(ctx, tx, eventTenantClusterAssigned, create.tenantID, create.userID, create.clusterID, "cluster", create.clusterID, "", "", ""); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue tenant_cluster_assigned: %v", err)
		}
		if err = s.enqueueTenantAliasEnsureTx(ctx, tx, create.tenantID, true); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue tenant-alias ensure: %v", err)
		}
		if err = s.enqueueTenantAliasClusterEnsureTx(ctx, tx, create.tenantID, create.clusterID); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue tenant-alias cluster authority: %v", err)
		}
		return nil
	})
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok {
		return st.Err()
	}
	return status.Errorf(codes.Internal, "commit %s: %v", create.operation, err)
}

// CreatePrivateCluster creates a private cluster for self-hosted edge
func (s *QuartermasterServer) CreatePrivateCluster(ctx context.Context, req *quartermasterpb.CreatePrivateClusterRequest) (*quartermasterpb.CreatePrivateClusterResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantResourceActor(ctx, tenantID, authz.ActionManageEdgeCluster); err != nil {
		return nil, err
	}
	if err := s.requireSelfHostingStanding(ctx, tenantID); err != nil {
		return nil, err
	}

	userID := middleware.GetUserID(ctx)
	clusterName := req.GetClusterName()
	if clusterName == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_name required")
	}

	// Generate cluster ID from name (sanitized)
	clusterID := strings.ToLower(strings.ReplaceAll(clusterName, " ", "-"))
	suffix, err := generateSecureToken(4)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate cluster ID suffix: %v", err)
	}
	clusterID = fmt.Sprintf("%s-%s", clusterID, suffix)

	id := uuid.New().String()
	now := time.Now()
	requestedRegion := strings.TrimSpace(req.GetRegion())

	controlCell, err := s.selectFoghornControlCell(ctx, "", requestedRegion, "")
	if err != nil {
		return nil, err
	}
	// Create a bootstrap token for edge node registration
	tokenID := uuid.New().String()
	token, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate token: %v", err)
	}
	expiresAt := now.Add(30 * 24 * time.Hour) // 30 days

	if err = s.createOwnedPrivateCluster(ctx, ownedPrivateClusterCreate{
		operation: "private cluster create", id: id, clusterID: clusterID, clusterName: clusterName,
		tenantID: tenantID, userID: userID, shortDescription: req.ShortDescription, controlCell: controlCell,
		createdAt: now, tokenID: tokenID, token: token, tokenExpiresAt: expiresAt,
	}); err != nil {
		return nil, err
	}

	// The private cluster now has its controlling foghorn assigned; wake
	// foghorn.<cluster> so the pooled record publishes immediately.
	s.fireNavigatorSyncForPoolClusters("foghorn", []string{clusterID})

	cluster, err := s.queryCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	return &quartermasterpb.CreatePrivateClusterResponse{
		Cluster: cluster,
		BootstrapToken: &quartermasterpb.BootstrapToken{
			Id:        tokenID,
			Token:     token,
			Kind:      "edge_node",
			Name:      fmt.Sprintf("Bootstrap token for %s", clusterName),
			TenantId:  &tenantID,
			ClusterId: &clusterID,
			ExpiresAt: timestamppb.New(expiresAt),
			CreatedAt: timestamppb.New(now),
		},
	}, nil
}

// CreateClusterInvite creates an invite for a tenant to join a cluster
func (s *QuartermasterServer) CreateClusterInvite(ctx context.Context, req *quartermasterpb.CreateClusterInviteRequest) (*quartermasterpb.ClusterInvite, error) {
	clusterID := req.GetClusterId()
	ownerTenantID := req.GetOwnerTenantId()
	invitedTenantID := req.GetInvitedTenantId()

	if clusterID == "" || ownerTenantID == "" || invitedTenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id, owner_tenant_id, and invited_tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, ownerTenantID); err != nil {
		return nil, err
	}
	if grantsOwnerLevel(req.GetAccessLevel()) {
		return nil, status.Error(codes.InvalidArgument, "an invite cannot grant the owner access level")
	}

	resourceLimits, err := normalizeGrantedResourceLimits(req.GetResourceLimits())
	if err != nil {
		return nil, err
	}

	userID := middleware.GetUserID(ctx)
	// Verify ownership and get cluster name
	queries := quartermasterdb.New(s.db)
	clusterRow, err := queries.GetClusterOwnerAndName(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !clusterRow.OwnerTenantID.Valid || clusterRow.OwnerTenantID.String != ownerTenantID {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if !clusterRow.IsPlatformOfficial.Valid {
		return nil, status.Error(codes.Internal, "database error: cluster official state is NULL")
	}
	if !clusterRow.Visibility.Valid {
		return nil, status.Error(codes.Internal, "database error: cluster visibility is NULL")
	}
	if inviteErr := validatePrivateInviteCluster(clusterRow.IsPlatformOfficial.Bool, clusterRow.OwnerTenantID, clusterRow.ClusterClass, clusterRow.Visibility.String, "created"); inviteErr != nil {
		return nil, inviteErr
	}

	// Verify invited tenant exists
	invitedTenantName, err := queries.GetTenantName(ctx, invitedTenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Check for existing invite
	_, err = queries.FindPendingClusterInviteID(ctx, quartermasterdb.FindPendingClusterInviteIDParams{
		ClusterID: clusterID, InvitedTenantID: invitedTenantID,
	})
	if err == nil {
		return nil, status.Error(codes.AlreadyExists, "pending invite already exists for this tenant")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	id := uuid.New().String()
	token, err := generateSecureToken(32)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate token: %v", err)
	}
	now := time.Now()

	accessLevel := req.GetAccessLevel()
	if accessLevel == "" {
		accessLevel = "subscriber"
	}

	expiresInDays := req.GetExpiresInDays()
	if expiresInDays <= 0 {
		expiresInDays = 30
	}
	expiresAt := now.Add(time.Duration(expiresInDays) * 24 * time.Hour)

	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if ownerErr := requireClusterOwnerTx(ctx, tx, clusterID, ownerTenantID); ownerErr != nil {
			return ownerErr
		}
		txQueries := quartermasterdb.New(tx)
		if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, nil, ownerTenantID, invitedTenantID); suspendedErr != nil {
			return suspendedErr
		}
		created, createErr := txQueries.CreateClusterInviteRecord(ctx, quartermasterdb.CreateClusterInviteRecordParams{
			ID: id, ClusterID: clusterID, InvitedTenantID: invitedTenantID, InviteToken: token,
			AccessLevel: validString(accessLevel), ResourceLimits: resourceLimits, CreatedBy: ownerTenantID,
			CreatedAt: sql.NullTime{Time: now, Valid: true}, ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
		})
		if createErr != nil {
			return fmt.Errorf("create invite: %w", createErr)
		}
		if created == 0 {
			return errClusterInviteExists
		}
		return s.emitClusterEventWithDomainTx(ctx, tx,
			s.buildClusterEvent(eventClusterInviteCreated, ownerTenantID, userID, clusterID, "cluster_invite", id, id, "", ""),
			&serviceeventoutbox.Domain{TenantID: ownerTenantID, AggregateID: id, Message: &internalv1.ClusterInviteCreated{
				InviteId: id, ClusterId: clusterID, InvitedTenantId: invitedTenantID,
			}})
	})
	if errors.Is(err, errClusterOwnershipChanged) || errors.Is(err, errTenantSuspended) || errors.Is(err, errClusterInviteExists) {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create invite: %v", err)
	}

	return &quartermasterpb.ClusterInvite{
		Id:                id,
		ClusterId:         clusterID,
		InvitedTenantId:   invitedTenantID,
		InviteToken:       token,
		AccessLevel:       accessLevel,
		ResourceLimits:    req.GetResourceLimits(),
		Status:            "pending",
		CreatedBy:         ownerTenantID,
		CreatedAt:         timestamppb.New(now),
		ExpiresAt:         timestamppb.New(expiresAt),
		InvitedTenantName: &invitedTenantName,
		ClusterName:       &clusterRow.ClusterName,
	}, nil
}

// RevokeClusterInvite revokes a pending cluster invite
func (s *QuartermasterServer) RevokeClusterInvite(ctx context.Context, req *quartermasterpb.RevokeClusterInviteRequest) (*emptypb.Empty, error) {
	inviteID := req.GetInviteId()
	ownerTenantID := req.GetOwnerTenantId()

	if inviteID == "" || ownerTenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "invite_id and owner_tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, ownerTenantID); err != nil {
		return nil, err
	}
	if !globalid.IsUUID(inviteID) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	userID := middleware.GetUserID(ctx)
	// Verify invite exists and owner is correct
	queries := quartermasterdb.New(s.db)
	inviteOwner, err := queries.GetClusterInviteOwner(ctx, inviteID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !inviteOwner.OwnerTenantID.Valid || inviteOwner.OwnerTenantID.String != ownerTenantID {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if ownerErr := requireClusterOwnerTx(ctx, tx, inviteOwner.ClusterID, ownerTenantID); ownerErr != nil {
			return ownerErr
		}
		return s.revokeClusterInviteTx(ctx, tx, inviteID, inviteOwner.ClusterID, ownerTenantID, userID)
	})
	if errors.Is(err, errClusterOwnershipChanged) {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to revoke invite: %v", err)
	}

	return &emptypb.Empty{}, nil
}

// revokeClusterInviteTx revokes an invite and records the event for the
// tenant that owns the cluster.
func (s *QuartermasterServer) revokeClusterInviteTx(ctx context.Context, tx *sql.Tx, inviteID, clusterID, ownerTenantID, userID string) error {
	if err := quartermasterdb.New(tx).RevokeClusterInviteRecord(ctx, inviteID); err != nil {
		return fmt.Errorf("revoke invite: %w", err)
	}
	return s.emitClusterEventTx(ctx, tx, eventClusterInviteRevoked, ownerTenantID, userID, clusterID, "cluster_invite", inviteID, inviteID, "", "")
}

// ListClusterInvites lists invites for a cluster (owner only)
func (s *QuartermasterServer) ListClusterInvites(ctx context.Context, req *quartermasterpb.ListClusterInvitesRequest) (*quartermasterpb.ListClusterInvitesResponse, error) {
	clusterID := req.GetClusterId()
	ownerTenantID := req.GetOwnerTenantId()

	if clusterID == "" || ownerTenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id and owner_tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, ownerTenantID); err != nil {
		return nil, err
	}

	// Verify ownership
	dbOwnerID, err := quartermasterdb.New(s.db).GetClusterOwner(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !dbOwnerID.Valid || dbOwnerID.String != ownerTenantID {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.MembershipPageFilter{ScopeID: clusterID, Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListClusterInvitesPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var invites []*quartermasterpb.ClusterInvite
	for _, row := range rows {
		invites = append(invites, clusterInviteFromListRow(row))
	}

	// Determine pagination info
	resultsLen := len(invites)
	if resultsLen > params.Limit {
		invites = invites[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(invites)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(invites) > 0 {
		first := invites[0]
		last := invites[len(invites)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	return &quartermasterpb.ListClusterInvitesResponse{
		Invites:    invites,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

// ListMyClusterInvites lists invites received by a tenant
func (s *QuartermasterServer) ListMyClusterInvites(ctx context.Context, req *quartermasterpb.ListMyClusterInvitesRequest) (*quartermasterpb.ListClusterInvitesResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, tenantID); err != nil {
		return nil, err
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.MembershipPageFilter{ScopeID: tenantID, Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListReceivedClusterInvitesPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var invites []*quartermasterpb.ClusterInvite
	for _, row := range rows {
		invites = append(invites, clusterInviteFromListRow(row))
	}

	// Determine pagination info
	resultsLen := len(invites)
	if resultsLen > params.Limit {
		invites = invites[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(invites)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(invites) > 0 {
		first := invites[0]
		last := invites[len(invites)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	return &quartermasterpb.ListClusterInvitesResponse{
		Invites:    invites,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

func rejectDirectCommercialClusterAccess(tenantID string, isPlatformOfficial bool, ownerTenantID sql.NullString, pricingModel, action string) error {
	if pricingModel == "monthly" {
		return status.Errorf(codes.FailedPrecondition, "monthly clusters require paid checkout before access can be %s", action)
	}
	if isPlatformOfficial {
		return status.Errorf(codes.FailedPrecondition, "platform-official access must be materialized from the tenant billing tier before it can be %s", action)
	}
	if !ownerTenantID.Valid || ownerTenantID.String == "" {
		return status.Error(codes.FailedPrecondition, "cluster ownership is ambiguous")
	}
	if ownerTenantID.String == tenantID {
		return nil
	}
	return status.Error(codes.FailedPrecondition, "third-party cluster access must be started through billing")
}

// grantsOwnerLevel reports whether an access level is owner, however it is
// written. Only the cluster's owner holds it, so an invite never grants it.
func grantsOwnerLevel(accessLevel string) bool {
	return strings.EqualFold(strings.TrimSpace(accessLevel), "owner")
}

func validatePrivateInviteCluster(isPlatformOfficial bool, ownerTenantID sql.NullString, clusterClass, visibility, action string) error {
	if isPlatformOfficial {
		return status.Errorf(codes.FailedPrecondition, "platform-official access cannot be %s by invite", action)
	}
	if !ownerTenantID.Valid || strings.TrimSpace(ownerTenantID.String) == "" {
		return status.Error(codes.FailedPrecondition, "cluster ownership is ambiguous")
	}
	class := strings.TrimSpace(clusterClass)
	visibility = strings.TrimSpace(visibility)
	if class == "" && visibility != "private" {
		return status.Error(codes.FailedPrecondition, "cluster classification is unresolved; marketplace access cannot be authorized by invite")
	}
	if class != "tenant_private" && (class != "" || visibility != "private") {
		return status.Errorf(codes.FailedPrecondition, "marketplace cluster access must be started through billing before it can be %s", action)
	}
	return nil
}

// requireTenantResourceActor is Quartermaster's independent authorization
// boundary for tenant-owned settings and private infrastructure. Gateway
// performs the user-facing scope check, but direct gRPC callers must still
// prove an owner/admin relationship to the request tenant. Service identity is
// allowed because internal reconcilers do not carry an end-user role.
const privateInfrastructureDenied = "private infrastructure access denied"

func requireDelegatedAPITokenPermission(ctx context.Context, action authz.Action) error {
	if ctxkeys.GetAuthType(ctx) == "api_token" && !hasTenantActionPermission(ctxkeys.GetPermissions(ctx), action) {
		return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	return nil
}

func requireTenantResourceActor(ctx context.Context, tenantID string, action authz.Action) error {
	if ctxkeys.GetAuthType(ctx) == "service" {
		return nil
	}
	if ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	authType := ctxkeys.GetAuthType(ctx)
	if authType != "jwt" && authType != "api_token" {
		return status.Error(codes.Unauthenticated, "tenant JWT required")
	}
	if err := requireDelegatedAPITokenPermission(ctx, action); err != nil {
		return err
	}
	authenticatedTenantID := strings.TrimSpace(middleware.GetTenantID(ctx))
	if authenticatedTenantID == "" {
		return status.Error(codes.Unauthenticated, "tenant identity required")
	}
	decision := authz.Default.Can(ctx, authz.Identity{
		UserID:           middleware.GetUserID(ctx),
		TenantID:         authenticatedTenantID,
		Role:             ctxkeys.GetRole(ctx),
		PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}, action, authz.Resource{OwnerTenantID: strings.TrimSpace(tenantID)})
	if !decision.Allow {
		return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	return nil
}

func hasTenantActionPermission(permissions []string, action authz.Action) bool {
	required := ""
	switch action {
	case authz.ActionManageEdgeCluster:
		required = "infrastructure:write"
	case authz.ActionManageTenantSettings:
		required = "settings:write"
	case authz.ActionReadPrivateInfrastructure:
		required = "infrastructure:read"
	default:
		return false
	}
	return auth.PermissionGranted(permissions, required)
}

// authorizeTenantReadActor allows every same-tenant session to read the
// redacted tenant/routing contract. API tokens additionally need the read
// scope; private fields remain owner/admin, platform-operator, or service-only.
func authorizeTenantReadActor(ctx context.Context, tenantID string) (bool, error) {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return true, nil
	}
	authType := ctxkeys.GetAuthType(ctx)
	if authType != "jwt" && authType != "api_token" {
		return false, status.Error(codes.Unauthenticated, "tenant JWT required")
	}
	apiTokenCanReadPrivate := true
	if authType == "api_token" {
		apiTokenCanReadPrivate = hasTenantActionPermission(ctxkeys.GetPermissions(ctx), authz.ActionReadPrivateInfrastructure)
		if !apiTokenCanReadPrivate && !hasAPITokenPermission(ctxkeys.GetPermissions(ctx), "streams:read") {
			return false, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
	}
	authenticatedTenantID := strings.TrimSpace(middleware.GetTenantID(ctx))
	if authenticatedTenantID == "" {
		return false, status.Error(codes.Unauthenticated, "tenant identity required")
	}
	if authenticatedTenantID != strings.TrimSpace(tenantID) {
		return false, status.Error(codes.PermissionDenied, "tenant access denied")
	}
	decision := authz.Default.Can(ctx, authz.Identity{
		UserID:           middleware.GetUserID(ctx),
		TenantID:         authenticatedTenantID,
		Role:             ctxkeys.GetRole(ctx),
		PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}, authz.ActionReadPrivateInfrastructure, authz.Resource{OwnerTenantID: authenticatedTenantID})
	return decision.Allow && apiTokenCanReadPrivate, nil
}

func hasAPITokenPermission(permissions []string, required string) bool {
	return auth.PermissionGranted(permissions, required)
}

func requireOwnedResourceActor(ctx context.Context, ownerTenantID sql.NullString, action authz.Action) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	if !ownerTenantID.Valid || strings.TrimSpace(ownerTenantID.String) == "" {
		return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	return requireTenantResourceActor(ctx, ownerTenantID.String, action)
}

func (s *QuartermasterServer) requireClusterLifecycleActor(ctx context.Context, clusterID string, action authz.Action) (sql.NullString, error) {
	ownerTenantID, err := quartermasterdb.New(s.db).GetClusterOwnerTenantID(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		if ctxkeys.GetAuthType(ctx) != "service" && !ctxkeys.IsPlatformOperator(ctx) {
			return sql.NullString{}, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		return sql.NullString{}, status.Error(codes.NotFound, "cluster not found")
	}
	if err != nil {
		return sql.NullString{}, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if err := requireOwnedResourceActor(ctx, ownerTenantID, action); err != nil {
		return sql.NullString{}, err
	}
	return ownerTenantID, nil
}

// errClusterOwnershipChanged does not name the new owner. Error sanitizing
// keeps FailedPrecondition messages.
var errClusterOwnershipChanged = status.Error(codes.FailedPrecondition, "cluster ownership changed; nothing was updated")

var errClusterInviteExists = status.Error(codes.AlreadyExists, "an invite already exists for this tenant")

// requireClusterOwnerTx refuses unless the tenant still owns the cluster, and
// keeps its owner unchanged until tx ends.
func requireClusterOwnerTx(ctx context.Context, tx *sql.Tx, clusterID, tenantID string) error {
	owned, err := quartermasterdb.New(tx).LockClusterOwnedBy(ctx, clusterID, tenantID)
	if err != nil {
		return fmt.Errorf("lock cluster owner: %w", err)
	}
	if !owned {
		return errClusterOwnershipChanged
	}
	return nil
}

func (s *QuartermasterServer) requireOwnedNodeActor(ctx context.Context, nodeID string) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	row, err := s.nodeOwnerRecord(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return status.Errorf(codes.Internal, "database error: %v", err)
	}
	return requireOwnedResourceActor(ctx, row.OwnerTenantID, authz.ActionReadPrivateInfrastructure)
}

func (s *QuartermasterServer) authorizeServiceInstanceRead(ctx context.Context, clusterID, nodeID string) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	clusterID = strings.TrimSpace(clusterID)
	if clusterID != "" {
		_, err := s.requireClusterLifecycleActor(ctx, clusterID, authz.ActionReadPrivateInfrastructure)
		return err
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID != "" {
		return s.requireOwnedNodeActor(ctx, nodeID)
	}
	return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
}

func requireServiceOrPlatformOperator(ctx context.Context, operation string) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	return status.Errorf(codes.PermissionDenied, "%s requires control-plane authorization", operation)
}

func requireTenantSubscriptionActor(ctx context.Context, tenantID string) error {
	return requireTenantResourceActor(ctx, tenantID, authz.ActionManageEdgeCluster)
}

func authorizeMarketplaceReadActor(ctx context.Context, requestedTenantID string) (string, error) {
	requestedTenantID = strings.TrimSpace(requestedTenantID)
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return requestedTenantID, nil
	}
	authType := ctxkeys.GetAuthType(ctx)
	if authType != "jwt" && authType != "api_token" {
		return "", status.Error(codes.Unauthenticated, "tenant authentication required")
	}
	if err := requireDelegatedAPITokenPermission(ctx, authz.ActionReadPrivateInfrastructure); err != nil {
		return "", err
	}
	authenticatedTenantID := strings.TrimSpace(middleware.GetTenantID(ctx))
	if authenticatedTenantID == "" {
		return "", status.Error(codes.Unauthenticated, "tenant identity required")
	}
	if requestedTenantID != "" && requestedTenantID != authenticatedTenantID {
		return "", status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	return authenticatedTenantID, nil
}

// RequestClusterSubscription requests access to a cluster
func (s *QuartermasterServer) RequestClusterSubscription(ctx context.Context, req *quartermasterpb.RequestClusterSubscriptionRequest) (*quartermasterpb.ClusterSubscription, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, tenantID); err != nil {
		return nil, err
	}

	userID := middleware.GetUserID(ctx)
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	// Get cluster info
	queries := quartermasterdb.New(s.db)
	policy, err := queries.GetActiveClusterSubscriptionPolicy(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !policy.Visibility.Valid || !policy.PricingModel.Valid || !policy.RequiresApproval.Valid || !policy.IsPlatformOfficial.Valid {
		return nil, status.Error(codes.Internal, "database error: required cluster policy field is NULL")
	}
	// Check visibility rules
	inviteToken := req.InviteToken

	switch policy.Visibility.String {
	case "private":
		// Private clusters require an invite. The refusal matches an unknown
		// cluster's, so cluster IDs cannot be probed.
		if inviteToken == nil || *inviteToken == "" {
			return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
	case "public", "unlisted":
		// Marketplace visibility is a discovery property, not an authority
		// source. Commercial access is always materialized by Purser.
		return nil, status.Error(codes.FailedPrecondition, "marketplace access must be started through billing")
	}

	// Validate invite token if provided
	var inviteID string
	var inviteAccessLevel string
	var inviteResourceLimits sql.NullString
	if inviteToken != nil && *inviteToken != "" {
		inviteRow, inviteErr := queries.GetPendingInviteByToken(ctx, *inviteToken)
		if errors.Is(inviteErr, sql.ErrNoRows) {
			return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if inviteErr != nil {
			return nil, status.Errorf(codes.Internal, "database error: %v", inviteErr)
		}
		inviteID = inviteRow.ID
		inviteAccessLevel = inviteRow.AccessLevel.String
		if len(inviteRow.ResourceLimits) > 0 {
			inviteResourceLimits = validString(string(inviteRow.ResourceLimits))
		}
		if inviteRow.ClusterID != clusterID {
			return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if inviteRow.InvitedTenantID != tenantID {
			return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if grantsOwnerLevel(inviteAccessLevel) {
			return nil, status.Error(codes.FailedPrecondition, "this invite grants the owner access level; ask the cluster owner for a new one")
		}
	}
	// A private invite is an authority source only for tenant-private capacity.
	// Marketplace capacity still requires Purser-owned eligibility and payment;
	// an owner-issued token cannot reclassify it as private capacity.
	if inviteID != "" {
		if inviteErr := validatePrivateInviteCluster(policy.IsPlatformOfficial.Bool, policy.OwnerTenantID, policy.ClusterClass, policy.Visibility.String, "requested"); inviteErr != nil {
			return nil, inviteErr
		}
	} else {
		if commercialErr := rejectDirectCommercialClusterAccess(tenantID, policy.IsPlatformOfficial.Bool, policy.OwnerTenantID, policy.PricingModel.String, "requested"); commercialErr != nil {
			return nil, commercialErr
		}
	}

	// Determine subscription status
	subscriptionStatus := "active"
	if policy.RequiresApproval.Bool && (inviteToken == nil || *inviteToken == "") {
		subscriptionStatus = "pending_approval"
	}

	// Set access level
	accessLevel := "subscriber"
	if inviteAccessLevel != "" {
		accessLevel = inviteAccessLevel
	}

	now := time.Now()
	id := uuid.New().String()
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, []string{clusterID}, tenantID); suspendedErr != nil {
			return suspendedErr
		}
		if inviteID != "" {
			if acceptErr := acceptPendingInvite(ctx, txQueries, inviteID); acceptErr != nil {
				return acceptErr
			}
		}
		accessSource, sourceErr := clusterSubscriptionAccessSource(tenantID, inviteID, policy.IsPlatformOfficial.Bool, policy.OwnerTenantID)
		if sourceErr != nil {
			return sourceErr
		}

		subscriptionID, upsertErr := txQueries.UpsertRequestedClusterSubscription(ctx, quartermasterdb.UpsertRequestedClusterSubscriptionParams{
			ID: id, TenantID: tenantID, ClusterID: clusterID, AccessLevel: validString(accessLevel),
			AccessSource:       accessSource,
			SubscriptionStatus: validString(subscriptionStatus), ResourceLimits: inviteResourceLimits,
			RequestedAt: sql.NullTime{Time: now, Valid: true},
		})
		if upsertErr != nil {
			return txStatusErrorf(upsertErr, codes.Internal, "failed to create subscription: %v", upsertErr)
		}

		eventType := eventClusterSubscriptionRequested
		if subscriptionStatus == "active" {
			eventType = eventClusterSubscriptionApproved
		}
		if enqErr := s.emitClusterEventTx(ctx, tx, eventType, tenantID, userID, clusterID, "cluster_subscription", subscriptionID, inviteID, subscriptionID, ""); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue cluster subscription event: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit subscription")
	}

	// Fetch the created subscription
	sub, err := s.getClusterSubscription(ctx, tenantID, clusterID)
	if err != nil {
		return nil, err
	}

	return sub, nil
}

func clusterSubscriptionAccessSource(tenantID, inviteID string, isPlatformOfficial bool, ownerTenantID sql.NullString) (string, error) {
	switch {
	case inviteID != "":
		return "private_invite", nil
	case ownerTenantID.Valid && ownerTenantID.String == tenantID:
		return "owner", nil
	case isPlatformOfficial:
		return "platform_tier", nil
	default:
		return "", status.Error(codes.FailedPrecondition, "cluster access source is not authoritative")
	}
}

// acceptPendingInvite spends an invite. One that was revoked or spent after the
// caller looked it up is refused like an unknown one.
func acceptPendingInvite(ctx context.Context, queries *quartermasterdb.Queries, inviteID string) error {
	accepted, err := queries.AcceptClusterInviteRecord(ctx, inviteID)
	if err != nil {
		return txStatusErrorf(err, codes.Internal, "failed to accept invite: %v", err)
	}
	if accepted == 0 {
		return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	return nil
}

// AcceptClusterInvite accepts a cluster invite using the token
func (s *QuartermasterServer) AcceptClusterInvite(ctx context.Context, req *quartermasterpb.AcceptClusterInviteRequest) (*quartermasterpb.ClusterSubscription, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		tenantID = middleware.GetTenantID(ctx)
	}
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, tenantID); err != nil {
		return nil, err
	}

	userID := middleware.GetUserID(ctx)
	inviteToken := req.GetInviteToken()
	if inviteToken == "" {
		return nil, status.Error(codes.InvalidArgument, "invite_token required")
	}

	// Look up the invite
	inviteRow, err := quartermasterdb.New(s.db).GetPendingInviteWithClusterPolicy(ctx, inviteToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !inviteRow.AccessLevel.Valid || !inviteRow.PricingModel.Valid || !inviteRow.IsPlatformOfficial.Valid || !inviteRow.Visibility.Valid {
		return nil, status.Error(codes.Internal, "database error: required invite field is NULL")
	}
	if inviteRow.InvitedTenantID != tenantID {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if grantsOwnerLevel(inviteRow.AccessLevel.String) {
		return nil, status.Error(codes.FailedPrecondition, "this invite grants the owner access level; ask the cluster owner for a new one")
	}
	if inviteErr := validatePrivateInviteCluster(inviteRow.IsPlatformOfficial.Bool, inviteRow.OwnerTenantID, inviteRow.ClusterClass, inviteRow.Visibility.String, "accepted"); inviteErr != nil {
		return nil, inviteErr
	}

	now := time.Now()
	id := uuid.New().String()
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		txQueries := quartermasterdb.New(tx)
		if suspendedErr := s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, []string{inviteRow.ClusterID}, tenantID); suspendedErr != nil {
			return suspendedErr
		}
		if acceptErr := acceptPendingInvite(ctx, txQueries, inviteRow.ID); acceptErr != nil {
			return acceptErr
		}

		resourceLimits := sql.NullString{}
		if len(inviteRow.ResourceLimits) > 0 {
			resourceLimits = validString(string(inviteRow.ResourceLimits))
		}
		subscriptionID, upsertErr := txQueries.UpsertAcceptedClusterSubscription(ctx, quartermasterdb.UpsertAcceptedClusterSubscriptionParams{
			ID: id, TenantID: tenantID, ClusterID: inviteRow.ClusterID, AccessLevel: inviteRow.AccessLevel,
			ResourceLimits: resourceLimits, ApprovedAt: sql.NullTime{Time: now, Valid: true},
		})
		if upsertErr != nil {
			return txStatusErrorf(upsertErr, codes.Internal, "failed to create subscription: %v", upsertErr)
		}

		if enqErr := s.emitClusterEventTx(ctx, tx, eventClusterSubscriptionApproved, tenantID, userID, inviteRow.ClusterID, "cluster_subscription", subscriptionID, inviteRow.ID, subscriptionID, ""); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue cluster subscription event: %v", enqErr)
		}
		if enqErr := s.enqueueTenantAliasEnsureTx(ctx, tx, tenantID, true); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias ensure: %v", enqErr)
		}
		if enqErr := s.enqueueTenantAliasClusterEnsureTx(ctx, tx, tenantID, inviteRow.ClusterID); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias cluster authority: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit invite acceptance")
	}

	sub, err := s.getClusterSubscription(ctx, tenantID, inviteRow.ClusterID)
	if err != nil {
		return nil, err
	}

	return sub, nil
}

// ListPendingSubscriptions lists pending subscription requests for a cluster
func (s *QuartermasterServer) ListPendingSubscriptions(ctx context.Context, req *quartermasterpb.ListPendingSubscriptionsRequest) (*quartermasterpb.ListPendingSubscriptionsResponse, error) {
	clusterID := req.GetClusterId()
	ownerTenantID := req.GetOwnerTenantId()

	if clusterID == "" || ownerTenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id and owner_tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, ownerTenantID); err != nil {
		return nil, err
	}

	// Verify ownership
	dbOwnerID, err := quartermasterdb.New(s.db).GetClusterOwner(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !dbOwnerID.Valid || dbOwnerID.String != ownerTenantID {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	filter := quartermasterdb.MembershipPageFilter{ScopeID: clusterID, Backward: params.Direction == pagination.Backward, Limit: params.Limit + 1}
	if params.Cursor != nil {
		filter.CursorTime, filter.CursorID = &params.Cursor.Timestamp, params.Cursor.ID
	}
	rows, total, err := quartermasterdb.New(s.db).ListPendingSubscriptionsPage(ctx, filter)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	var subscriptions []*quartermasterpb.ClusterSubscription
	for _, row := range rows {
		subscriptions = append(subscriptions, clusterSubscriptionFromListRow(row))
	}

	// Determine pagination info
	resultsLen := len(subscriptions)
	if resultsLen > params.Limit {
		subscriptions = subscriptions[:params.Limit]
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(subscriptions)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(subscriptions) > 0 {
		first := subscriptions[0]
		last := subscriptions[len(subscriptions)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}

	return &quartermasterpb.ListPendingSubscriptionsResponse{
		Subscriptions: subscriptions,
		Pagination:    pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

// ApproveClusterSubscription approves a pending subscription
func (s *QuartermasterServer) ApproveClusterSubscription(ctx context.Context, req *quartermasterpb.ApproveClusterSubscriptionRequest) (*quartermasterpb.ClusterSubscription, error) {
	subscriptionID := req.GetSubscriptionId()
	ownerTenantID := req.GetOwnerTenantId()

	if subscriptionID == "" || ownerTenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "subscription_id and owner_tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, ownerTenantID); err != nil {
		return nil, err
	}
	if !globalid.IsUUID(subscriptionID) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	userID := middleware.GetUserID(ctx)
	var subscriptionRow quartermasterdb.GetSubscriptionOwnerPolicyRow
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		// Get subscription and verify ownership
		txQueries := quartermasterdb.New(tx)
		var err error
		subscriptionRow, err = txQueries.GetSubscriptionOwnerPolicy(ctx, subscriptionID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}
		if !subscriptionRow.OwnerTenantID.Valid || subscriptionRow.OwnerTenantID.String != ownerTenantID {
			return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if !subscriptionRow.SubscriptionStatus.Valid || !subscriptionRow.PricingModel.Valid || !subscriptionRow.IsPlatformOfficial.Valid {
			return status.Error(codes.Internal, "database error: required subscription policy field is NULL")
		}
		if subscriptionRow.SubscriptionStatus.String != "pending_approval" {
			return status.Error(codes.FailedPrecondition, "subscription is not pending approval")
		}
		if err = s.refuseSuspended(ctx, txQueries, codes.FailedPrecondition, []string{subscriptionRow.ClusterID}, subscriptionRow.TenantID); err != nil {
			return err
		}
		if subscriptionRow.AccessSource == "marketplace_subscription" {
			if subscriptionRow.IsPlatformOfficial.Bool || subscriptionRow.OwnerTenantID.String == subscriptionRow.TenantID || !marketplacePricingSupportsApproval(subscriptionRow.PricingModel.String) {
				return status.Error(codes.FailedPrecondition, "invalid marketplace approval request")
			}
		} else if commercialErr := rejectDirectCommercialClusterAccess(subscriptionRow.TenantID, subscriptionRow.IsPlatformOfficial.Bool, subscriptionRow.OwnerTenantID, subscriptionRow.PricingModel.String, "approved"); commercialErr != nil {
			return commercialErr
		}

		err = txQueries.ApproveClusterSubscriptionRecord(ctx, quartermasterdb.ApproveClusterSubscriptionRecordParams{
			ApprovedBy: ownerTenantID, SubscriptionID: subscriptionID,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to approve subscription: %v", err)
		}

		if enqErr := s.emitClusterEventTx(ctx, tx, eventClusterSubscriptionApproved, subscriptionRow.TenantID, userID, subscriptionRow.ClusterID, "cluster_subscription", subscriptionID, "", subscriptionID, ""); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue cluster subscription event: %v", enqErr)
		}
		if enqErr := s.enqueueTenantAliasEnsureTx(ctx, tx, subscriptionRow.TenantID, true); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias ensure: %v", enqErr)
		}
		if enqErr := s.enqueueTenantAliasClusterEnsureTx(ctx, tx, subscriptionRow.TenantID, subscriptionRow.ClusterID); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue tenant-alias cluster authority: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit subscription approval")
	}

	sub, err := s.getClusterSubscription(ctx, subscriptionRow.TenantID, subscriptionRow.ClusterID)
	if err != nil {
		return nil, err
	}

	return sub, nil
}

func marketplacePricingSupportsApproval(pricingModel string) bool {
	switch strings.TrimSpace(pricingModel) {
	case "custom", "free_unmetered", "tier_inherit", "metered":
		return true
	default:
		return false
	}
}

// RejectClusterSubscription rejects a pending subscription
func (s *QuartermasterServer) RejectClusterSubscription(ctx context.Context, req *quartermasterpb.RejectClusterSubscriptionRequest) (*quartermasterpb.ClusterSubscription, error) {
	subscriptionID := req.GetSubscriptionId()
	ownerTenantID := req.GetOwnerTenantId()

	if subscriptionID == "" || ownerTenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "subscription_id and owner_tenant_id required")
	}
	if err := requireTenantSubscriptionActor(ctx, ownerTenantID); err != nil {
		return nil, err
	}
	if !globalid.IsUUID(subscriptionID) {
		return nil, status.Error(codes.PermissionDenied, privateInfrastructureDenied)
	}

	userID := middleware.GetUserID(ctx)
	var subscriptionRow quartermasterdb.GetSubscriptionOwnerPolicyRow
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		// Get subscription and verify ownership
		txQueries := quartermasterdb.New(tx)
		var err error
		subscriptionRow, err = txQueries.GetSubscriptionOwnerPolicy(ctx, subscriptionID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "database error: %v", err)
		}
		if !subscriptionRow.OwnerTenantID.Valid || subscriptionRow.OwnerTenantID.String != ownerTenantID {
			return status.Error(codes.PermissionDenied, privateInfrastructureDenied)
		}
		if !subscriptionRow.SubscriptionStatus.Valid || subscriptionRow.SubscriptionStatus.String != "pending_approval" {
			return status.Error(codes.FailedPrecondition, "subscription is not pending approval")
		}

		reason := ""
		if req.Reason != nil {
			reason = *req.Reason
		}
		err = txQueries.RejectClusterSubscriptionRecord(ctx, quartermasterdb.RejectClusterSubscriptionRecordParams{
			RejectionReason: validString(reason), SubscriptionID: subscriptionID,
		})
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to reject subscription: %v", err)
		}

		if enqErr := s.emitClusterEventTx(ctx, tx, eventClusterSubscriptionRejected, subscriptionRow.TenantID, userID, subscriptionRow.ClusterID, "cluster_subscription", subscriptionID, "", subscriptionID, reason); enqErr != nil {
			return txStatusErrorf(enqErr, codes.Internal, "enqueue cluster subscription event: %v", enqErr)
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit subscription rejection")
	}

	sub, err := s.getClusterSubscription(ctx, subscriptionRow.TenantID, subscriptionRow.ClusterID)
	if err != nil {
		return nil, err
	}

	return sub, nil
}

// ListPeers returns clusters that share at least one tenant with the requesting cluster.
// Used only by provider-operated Foghorns authenticated with the internal service credential. The request's
// cluster ID is routing attribution within that trust boundary; third-party callers require cluster-bound
// identity from the service-identity RFC.
func (s *QuartermasterServer) ListPeers(ctx context.Context, req *quartermasterpb.ListPeersRequest) (*quartermasterpb.ListPeersResponse, error) {
	if err := requireServiceOrPlatformOperator(ctx, "ListPeers"); err != nil {
		return nil, err
	}
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}

	// Find all clusters that share at least one active tenant with the requesting cluster.
	// For each peer, aggregate the shared tenant IDs and resolve the Foghorn gRPC address
	// from service_instances.
	rows, err := quartermasterdb.New(s.db).ListPeerClusters(ctx, clusterID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "query peers: %v", err)
	}
	peers := make([]*quartermasterpb.PeerCluster, 0, len(rows))
	for _, row := range rows {
		peers = append(peers, &quartermasterpb.PeerCluster{
			ClusterId: row.ClusterID, SharedTenantIds: row.SharedTenantIds,
			ClusterName: row.ClusterName, ClusterType: row.ClusterType, FoghornAddr: row.FoghornAddr,
			ControlCellId: row.ControlCellID, FoghornAddrs: row.FoghornAddrs,
		})
	}

	return &quartermasterpb.ListPeersResponse{Peers: peers}, nil
}

// getClusterSubscription is a helper to fetch a subscription by tenant and cluster
func (s *QuartermasterServer) getClusterSubscription(ctx context.Context, tenantID, clusterID string) (*quartermasterpb.ClusterSubscription, error) {
	row, err := quartermasterdb.New(s.db).GetClusterSubscriptionRecord(ctx, quartermasterdb.GetClusterSubscriptionRecordParams{
		TenantID: tenantID, ClusterID: clusterID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "subscription not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	if !row.AccessLevel.Valid || !row.SubscriptionStatus.Valid || !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		return nil, status.Error(codes.Internal, "database error: required subscription field is NULL")
	}
	sub := &quartermasterpb.ClusterSubscription{
		Id: row.ID, TenantId: row.TenantID, ClusterId: row.ClusterID, AccessLevel: row.AccessLevel.String,
		SubscriptionStatus: subscriptionStatusStringToProto(row.SubscriptionStatus.String),
		CreatedAt:          timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		ClusterName: &row.ClusterName, TenantName: &row.TenantName,
	}
	if row.RequestedAt.Valid {
		sub.RequestedAt = timestamppb.New(row.RequestedAt.Time)
	}
	if row.ApprovedAt.Valid {
		sub.ApprovedAt = timestamppb.New(row.ApprovedAt.Time)
	}
	if row.ApprovedBy.Valid {
		sub.ApprovedBy = &row.ApprovedBy.String
	}
	if row.RejectionReason.Valid {
		sub.RejectionReason = &row.RejectionReason.String
	}
	if row.ExpiresAt.Valid {
		sub.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
	}
	if len(row.ResourceLimits) > 0 {
		var limitsMap map[string]any
		if json.Unmarshal(row.ResourceLimits, &limitsMap) == nil {
			sub.ResourceLimits = mapToStruct(limitsMap)
		}
	}
	return sub, nil
}

// scanClusterSubscription scans a ClusterSubscription from rows
func clusterInviteFromListRow(row quartermasterdb.ClusterInviteListRow) *quartermasterpb.ClusterInvite {
	invite := &quartermasterpb.ClusterInvite{Id: row.ID, ClusterId: row.ClusterID, InvitedTenantId: row.InvitedTenantID,
		InviteToken: row.InviteToken, AccessLevel: row.AccessLevel, Status: row.Status, CreatedBy: row.CreatedBy,
		CreatedAt: timestamppb.New(row.CreatedAt)}
	if row.ExpiresAt.Valid {
		invite.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
	}
	if row.AcceptedAt.Valid {
		invite.AcceptedAt = timestamppb.New(row.AcceptedAt.Time)
	}
	if row.InvitedTenantName.Valid {
		invite.InvitedTenantName = &row.InvitedTenantName.String
	}
	if row.ClusterName.Valid {
		invite.ClusterName = &row.ClusterName.String
	}
	if row.ResourceLimits.Valid {
		var limits map[string]any
		if json.Unmarshal([]byte(row.ResourceLimits.String), &limits) == nil {
			invite.ResourceLimits = mapToStruct(limits)
		}
	}
	return invite
}

func clusterSubscriptionFromListRow(row quartermasterdb.ClusterSubscriptionListRow) *quartermasterpb.ClusterSubscription {
	sub := &quartermasterpb.ClusterSubscription{Id: row.ID, TenantId: row.TenantID, ClusterId: row.ClusterID,
		AccessLevel: row.AccessLevel, SubscriptionStatus: subscriptionStatusStringToProto(row.SubscriptionStatus),
		CreatedAt: timestamppb.New(row.CreatedAt), UpdatedAt: timestamppb.New(row.UpdatedAt)}
	if row.RequestedAt.Valid {
		sub.RequestedAt = timestamppb.New(row.RequestedAt.Time)
	}
	if row.ApprovedAt.Valid {
		sub.ApprovedAt = timestamppb.New(row.ApprovedAt.Time)
	}
	if row.ApprovedBy.Valid {
		sub.ApprovedBy = &row.ApprovedBy.String
	}
	if row.RejectionReason.Valid {
		sub.RejectionReason = &row.RejectionReason.String
	}
	if row.ExpiresAt.Valid {
		sub.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
	}
	if row.ClusterName.Valid {
		sub.ClusterName = &row.ClusterName.String
	}
	if row.TenantName.Valid {
		sub.TenantName = &row.TenantName.String
	}
	if row.ResourceLimits.Valid {
		var limits map[string]any
		if json.Unmarshal([]byte(row.ResourceLimits.String), &limits) == nil {
			sub.ResourceLimits = mapToStruct(limits)
		}
	}
	return sub
}

type GRPCServerConfig struct {
	// PeerWatchContext ends permanent peer and placement-membership
	// subscriptions at drain, without cancelling ordinary RPCs that are still
	// completing.
	PeerWatchContext        context.Context
	ConsentReviewKeyID      string
	ConsentReviewPrivateKey ed25519.PrivateKey
	DB                      *sql.DB
	// BackgroundDB is the pool of the workers; nil uses DB.
	BackgroundDB                *sql.DB
	ConfirmErasure              erasureserver.Confirm
	Logger                      logging.Logger
	ServiceToken                string
	ServiceTokenAccepted        string
	JWTSecret                   []byte
	ValidateSession             func(context.Context, string) error
	MetadataPolicy              middleware.ServiceTokenMetadataPolicy
	NavigatorClient             *navigator.Client
	DecklogClient               *decklogclient.BatchedClient
	PurserClient                *purserclient.GRPCClient // For billing status lookups (cross-service via gRPC)
	MediaAuthorityRefreshClient mediaAuthorityRefreshClient
	TenantMailbox               *commodoreclient.GRPCClient // Verified mailbox lookups for self-hosting
	GeoIPReader                 *geoip.Reader
	Metrics                     *ServerMetrics
	CertFile                    string
	KeyFile                     string
	AllowInsecure               bool
	// AdvertiseGRPCAddr is the "how nodes reach me" address that gets returned
	// to freshly-enrolled nodes via BootstrapInfrastructureNodeResponse. Empty
	// means enrollment will tell the node to rediscover via DNS aliases.
	AdvertiseGRPCAddr string
	// PlatformRootDomain is the physical/platform DNS root (BRAND_DOMAIN) used
	// to synthesize per-instance physical endpoints.
	PlatformRootDomain string
	// PhysicalEndpointStaleSeconds is Navigator's NAVIGATOR_DNS_HEALTH_STALE_SECONDS,
	// reused so DiscoverServices' public_instance_host freshness gate stays in
	// lockstep with Navigator's physical-DNS publish freshness.
	PhysicalEndpointStaleSeconds int
	// ClusterAccessMaterializationSecret authenticates the cluster-access
	// materialization and revocation proofs minted by Purser.
	ClusterAccessMaterializationSecret string
	// EventTokenHasher attributes domain events to the calling API token.
	EventTokenHasher *events.TokenHasher
	// InstanceHealthProber checks Livepeer gateways that discovery finds
	// running but unhealthy.
	InstanceHealthProber InstanceHealthProber
	// Workers runs the server's background workers; the process stops them before it closes DB. Nil gives the
	// server a set of its own that nothing stops.
	Workers *fwserver.Workers
}

// ServerMetrics holds Prometheus metrics for the gRPC server. Per-method
// counts + duration come from GRPCMetricsInterceptor.
type ServerMetrics struct {
	GRPCRequests            *prometheus.CounterVec
	GRPCDuration            *prometheus.HistogramVec
	SyncMeshPhaseDuration   *prometheus.HistogramVec
	NodeIdentityRejections  *prometheus.CounterVec
	BillingEntitlementStale *prometheus.CounterVec
	DNSBackstopRepairs      *prometheus.CounterVec
	NavigatorOutboxFailures *prometheus.CounterVec
	NavigatorOutboxPending  *prometheus.GaugeVec
	// ControlCellReassignments counts tenant-private clusters by reassignment
	// state (switching, failed).
	ControlCellReassignments *prometheus.GaugeVec
	// Media-authority refresh outbox: unfinished obligations, the age of the
	// oldest one, and delivery failures by stage.
	MediaAuthorityRefreshPending  *prometheus.GaugeVec
	MediaAuthorityRefreshOldest   *prometheus.GaugeVec
	MediaAuthorityRefreshFailures *prometheus.CounterVec
	// MachineCallerRefusals counts requests refused because the machine they
	// came from may not make them, by operation and reason.
	MachineCallerRefusals *prometheus.CounterVec
	// MachineServiceUnknown counts registrations from machines whose service
	// list is empty, by service.
	MachineServiceUnknown *prometheus.CounterVec
}

func quartermasterAuthConfig(cfg GRPCServerConfig) middleware.GRPCAuthConfig {
	return middleware.GRPCAuthConfig{
		ServiceToken:             cfg.ServiceToken,
		ServiceTokenAccepted:     cfg.ServiceTokenAccepted,
		JWTSecret:                cfg.JWTSecret,
		ValidateSession:          cfg.ValidateSession,
		RequireSessionValidation: true,
		Logger:                   cfg.Logger,
		MetadataPolicy:           cfg.MetadataPolicy,
		DelegatedJWTAudience:     "quartermaster",
		ServiceOnlyMethods: []string{
			quartermasterpb.TenantService_ResolveTenant_FullMethodName,
			quartermasterpb.TenantService_ResolveTenantAliases_FullMethodName,
			quartermasterpb.TenantService_ListAliasedTenantsForCluster_FullMethodName,
			quartermasterpb.TenantService_ApplyTenantBillingEntitlements_FullMethodName,
			quartermasterpb.TenantService_CompleteTenantDNSEntitlementHandoff_FullMethodName,
			quartermasterpb.ClusterService_BootstrapClusterAccess_FullMethodName,
			quartermasterpb.ClusterService_MaterializeClusterAccess_FullMethodName,
			quartermasterpb.ClusterService_RevokeMaterializedClusterAccess_FullMethodName,
			quartermasterpb.ClusterService_DeactivateClusterAccess_FullMethodName,
			quartermasterpb.ClusterService_ListTenantClusterAccess_FullMethodName,
			quartermasterpb.ClusterService_GetTenantEntitlement_FullMethodName,
			quartermasterpb.ServiceRegistryService_ListServiceInstancesByType_FullMethodName,
			quartermasterpb.ServiceRegistryService_ListServiceClusterAssignments_FullMethodName,
		},
		SkipMethods: []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
			// Bootstrap is pre-auth (uses bootstrap tokens)
			"/quartermaster.BootstrapService/BootstrapEdgeNode",
			"/quartermaster.BootstrapService/BootstrapInfrastructureNode",
		},
	}
}

// quartermasterUnaryInterceptors run in order before every unary handler.
func quartermasterUnaryInterceptors(cfg GRPCServerConfig) []grpc.UnaryServerInterceptor {
	// GRPCMetricsInterceptor sits outermost so Unauthenticated / PermissionDenied
	// rejections from the auth interceptor still show up in
	// quartermaster_grpc_requests_total.
	return []grpc.UnaryServerInterceptor{
		middleware.GRPCMetricsInterceptor(cfg.Metrics.GRPCRequests, cfg.Metrics.GRPCDuration),
		grpcutil.SanitizeLoggedUnaryServerInterceptor(cfg.Logger),
		middleware.GRPCAuthInterceptor(quartermasterAuthConfig(cfg)),
		middleware.DelegatedJWTReplayInterceptor(cfg.DB, "quartermaster"),
		middleware.TenantIDFormatInterceptor(),
	}
}

// NewGRPCServer creates a new gRPC server for Quartermaster
func NewGRPCServer(ctx context.Context, cfg GRPCServerConfig) (*grpc.Server, error) {
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(quartermasterUnaryInterceptors(cfg)...),
		grpc.ChainStreamInterceptor(
			grpcutil.SanitizeLoggedStreamServerInterceptor(cfg.Logger),
			middleware.GRPCStreamAuthInterceptor(quartermasterAuthConfig(cfg)),
			middleware.DelegatedJWTStreamReplayInterceptor(cfg.DB, "quartermaster"),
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
		return nil, fmt.Errorf("wait for Quartermaster gRPC TLS files: %w", err)
	}
	tlsOpt, err := grpcutil.ServerTLS(tlsCfg, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Quartermaster gRPC TLS: %w", err)
	}
	if tlsOpt != nil {
		opts = append(opts, tlsOpt)
	}
	// A peer subscription is silent while the census is unchanged, so a
	// connection dropped without a FIN would otherwise hold its hub slot for the
	// life of the process. The shared server keepalive pings bound how long that
	// takes to notice.
	server := grpcutil.NewServer(opts...)
	qmServer := NewQuartermasterServer(cfg.DB, cfg.Logger, cfg.NavigatorClient, cfg.DecklogClient, cfg.PurserClient, cfg.GeoIPReader, cfg.Metrics)
	if cfg.PeerWatchContext != nil {
		qmServer.peerWatch.ctx = cfg.PeerWatchContext
		qmServer.membershipWatch.ctx = cfg.PeerWatchContext
	}
	qmServer.serviceTokens = auth.ServiceTokens{Current: cfg.ServiceToken, Accepted: cfg.ServiceTokenAccepted}
	qmServer.backgroundDB = cfg.BackgroundDB
	qmServer.SetQuartermasterGRPCAddr(cfg.AdvertiseGRPCAddr)
	qmServer.SetPlatformRootDomain(cfg.PlatformRootDomain)
	qmServer.SetPhysicalEndpointStaleSeconds(cfg.PhysicalEndpointStaleSeconds)
	qmServer.SetClusterAccessMaterializationSecret(cfg.ClusterAccessMaterializationSecret)
	qmServer.SetEventTokenHasher(cfg.EventTokenHasher)
	qmServer.SetInstanceHealthProber(cfg.InstanceHealthProber)
	qmServer.confirmErasure = cfg.ConfirmErasure
	qmServer.mediaAuthorityRefreshClient = cfg.MediaAuthorityRefreshClient
	if cfg.TenantMailbox != nil {
		qmServer.tenantMailbox = cfg.TenantMailbox
	}
	qmServer.consentReviewKeyID = cfg.ConsentReviewKeyID
	qmServer.consentReviewPrivateKey = append(ed25519.PrivateKey(nil), cfg.ConsentReviewPrivateKey...)

	workers := cfg.Workers
	if workers == nil {
		workers = fwserver.NewWorkers()
	}
	qmServer.startWorkers(workers, cfg.Logger)

	// Register all services
	quartermasterpb.RegisterTenantServiceServer(server, qmServer)
	quartermasterpb.RegisterBootstrapServiceServer(server, qmServer)
	quartermasterpb.RegisterNodeServiceServer(server, qmServer)
	quartermasterpb.RegisterClusterServiceServer(server, qmServer)
	quartermasterpb.RegisterMeshServiceServer(server, qmServer)
	quartermasterpb.RegisterServiceRegistryServiceServer(server, qmServer)
	quartermasterpb.RegisterIngressServiceServer(server, qmServer)
	erasurepb.RegisterTenantErasureServiceServer(server, qmServer.tenantErasure())

	// Register gRPC health checking service
	hs := health.NewServer()
	fwserver.RegisterHealthServer(server, hs)
	reflection.Register(server)

	return server, nil
}
