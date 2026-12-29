package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"frameworks/api_billing/internal/appconfig"
	billingpkg "frameworks/api_billing/internal/billing"
	"frameworks/api_billing/internal/billingevents"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"
	"frameworks/api_billing/internal/handlers"
	"frameworks/api_billing/internal/mollie"
	"frameworks/api_billing/internal/pricing"
	"frameworks/api_billing/internal/rating"
	"frameworks/api_billing/internal/stripe"
	"frameworks/api_billing/internal/subscriptions"
	"frameworks/api_billing/internal/tieraccess"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/countries"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	internalv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	meteringpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/metering_contract"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	tenantlimitspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/tenant_limits"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"
	sharedx402 "github.com/Livepeer-FrameWorks/monorepo/pkg/x402"
	mollielib "github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/shopspring/decimal"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/resourcelimits"
)

// loadTierPricingRules reads pricing rules for a tier and converts them into
// the protobuf shape exposed on BillingTier.
func loadTierPricingRules(ctx context.Context, db *sql.DB, tierID string) ([]*purserpb.PricingRule, error) {
	rows, err := purserdb.New(db).ListTierPricingRules(ctx, tierID)
	if err != nil {
		return nil, err
	}
	out := make([]*purserpb.PricingRule, 0, len(rows))
	for _, row := range rows {
		out = append(out, &purserpb.PricingRule{
			Meter: row.Meter, Model: row.Model, Currency: row.Currency,
			IncludedQuantity: row.IncludedQuantity, UnitPrice: row.UnitPrice, ConfigJson: row.Config,
		})
	}
	return out, nil
}

// loadTierEntitlements reads entitlements for a tier into a map of
// JSON-encoded values keyed by entitlement key.
func loadTierEntitlements(ctx context.Context, db *sql.DB, tierID string) (map[string]string, error) {
	rows, err := purserdb.New(db).ListTierEntitlements(ctx, tierID)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		out[row.Key] = row.Value
	}
	return out, nil
}

// loadSubscriptionPricingOverrides reads per-tenant pricing overrides into
// proto messages.
func loadSubscriptionPricingOverrides(ctx context.Context, db *sql.DB, subscriptionID string) ([]*purserpb.PricingRule, error) {
	rows, err := purserdb.New(db).ListSubscriptionPricingOverrides(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	out := make([]*purserpb.PricingRule, 0, len(rows))
	for _, row := range rows {
		out = append(out, &purserpb.PricingRule{
			Meter: row.Meter, Model: row.Model.String, Currency: row.Currency.String,
			IncludedQuantity: row.IncludedQuantity.String, UnitPrice: row.UnitPrice.String,
			ConfigJson: string(row.Config),
		})
	}
	return out, nil
}

// loadSubscriptionEntitlementOverrides reads per-tenant entitlement overrides.
func loadSubscriptionEntitlementOverrides(ctx context.Context, db *sql.DB, subscriptionID string) (map[string]string, error) {
	rows, err := purserdb.New(db).ListSubscriptionEntitlementOverrides(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		out[row.Key] = row.Value
	}
	return out, nil
}

func billingTierFromListRow(row purserdb.ListBillingTiersRow) (*purserpb.BillingTier, error) {
	ladders, err := scanTranscodeLadders(row.TranscodeLadders)
	if err != nil {
		return nil, fmt.Errorf("tier %q: %w", row.TierName, err)
	}
	return &purserpb.BillingTier{
		Id: row.ID.String(), TierName: row.TierName, DisplayName: row.DisplayName,
		Description: row.Description, BasePrice: row.BasePrice, Currency: row.Currency,
		BillingPeriod: row.BillingPeriod, Features: scanBillingFeatures(row.Features),
		SupportLevel: row.SupportLevel, SlaLevel: row.SlaLevel, MeteringEnabled: row.MeteringEnabled,
		IsActive: row.IsActive, TierLevel: row.TierLevel, IsEnterprise: row.IsEnterprise,
		CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		IsDefaultPrepaid: row.IsDefaultPrepaid, IsDefaultPostpaid: row.IsDefaultPostpaid,
		ProcessesLive: string(row.ProcessesLive), ProcessesDvr: string(row.ProcessesDvr),
		ProcessesClip: string(row.ProcessesClip), ProcessesDvrFinalize: string(row.ProcessesDvrFinalize),
		ProcessesVod:     string(row.ProcessesVod),
		TranscodeLadders: ladders, DefaultTranscodeLadder: row.DefaultTranscodeLadder,
	}, nil
}

func billingTierFromGetRow(row purserdb.GetBillingTierByIDRow) (*purserpb.BillingTier, error) {
	ladders, err := scanTranscodeLadders(row.TranscodeLadders)
	if err != nil {
		return nil, fmt.Errorf("tier %q: %w", row.TierName, err)
	}
	return &purserpb.BillingTier{
		Id: row.ID.String(), TierName: row.TierName, DisplayName: row.DisplayName,
		Description: row.Description, BasePrice: row.BasePrice, Currency: row.Currency,
		BillingPeriod: row.BillingPeriod, Features: scanBillingFeatures(row.Features),
		SupportLevel: row.SupportLevel, SlaLevel: row.SlaLevel, MeteringEnabled: row.MeteringEnabled,
		IsActive: row.IsActive, TierLevel: row.TierLevel, IsEnterprise: row.IsEnterprise,
		CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		IsDefaultPrepaid: row.IsDefaultPrepaid, IsDefaultPostpaid: row.IsDefaultPostpaid,
		ProcessesLive: string(row.ProcessesLive), ProcessesDvr: string(row.ProcessesDvr),
		ProcessesClip: string(row.ProcessesClip), ProcessesDvrFinalize: string(row.ProcessesDvrFinalize),
		ProcessesVod:     string(row.ProcessesVod),
		TranscodeLadders: ladders, DefaultTranscodeLadder: row.DefaultTranscodeLadder,
	}, nil
}

// scanTranscodeLadders decodes a transcode_ladders JSONB column, the
// bootstrap catalog's []CatalogTranscodeLadder. An empty column is a tier
// without presets; one that does not decode is an error, never a tier that
// silently offers none.
func scanTranscodeLadders(data []byte) ([]*purserpb.TranscodeLadder, error) {
	var ladders []struct {
		Name        string          `json:"name"`
		DisplayName string          `json:"display_name"`
		Description string          `json:"description"`
		Renditions  json.RawMessage `json:"renditions"`
	}
	if len(data) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(data, &ladders); err != nil {
		return nil, fmt.Errorf("decode transcode_ladders: %w", err)
	}
	out := make([]*purserpb.TranscodeLadder, 0, len(ladders))
	for _, ladder := range ladders {
		out = append(out, &purserpb.TranscodeLadder{
			Name: ladder.Name, DisplayName: ladder.DisplayName, Description: ladder.Description,
			RenditionsJson: string(ladder.Renditions),
		})
	}
	return out, nil
}

// scanBillingFeatures decodes a features JSONB column through
// models.BillingFeatures, the single shape Purser reads and writes.
func scanBillingFeatures(data []byte) *purserpb.BillingFeatures {
	if len(data) == 0 {
		return nil
	}
	var raw models.BillingFeatures
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	return &purserpb.BillingFeatures{
		SupportLevel:           raw.SupportLevel,
		Sla:                    raw.SLA,
		ProcessingCustomizable: raw.ProcessingCustomizable,
	}
}

// marshalBillingFeatures encodes the proto through models.BillingFeatures so
// every key scanBillingFeatures reads is also written.
func marshalBillingFeatures(bf *purserpb.BillingFeatures) ([]byte, error) {
	if bf == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(models.BillingFeatures{
		SupportLevel:           bf.GetSupportLevel(),
		SLA:                    bf.GetSla(),
		ProcessingCustomizable: bf.GetProcessingCustomizable(),
	})
}

// mapToProtoStruct converts a map[string]any to protobuf Struct
func mapToProtoStruct(m map[string]any) *structpb.Struct {
	if m == nil {
		return nil
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil
	}
	return s
}

// ServerMetrics holds Prometheus metrics for the gRPC server. Per-method
// counts + duration come from GRPCMetricsInterceptor; per-domain operation
// counters were removed because their {operation} label maps 1:1 to the
// gRPC method already exposed on {method}.
type ServerMetrics struct {
	GRPCRequests                        *prometheus.CounterVec
	GRPCDuration                        *prometheus.HistogramVec
	TierAccessReconciliationFailures    *prometheus.CounterVec
	MediaAuthorityRefreshFailures       *prometheus.CounterVec
	MediaAuthorityRefreshCompletions    *prometheus.CounterVec
	MediaAuthorityRefreshPending        *prometheus.GaugeVec
	MediaAuthorityRefreshOldest         *prometheus.GaugeVec
	MediaAuthorityRefreshWorkerReady    *prometheus.GaugeVec
	OperatorGrantExpiryFailures         *prometheus.GaugeVec
	OperatorGrantExpiryRepeatedFailures *prometheus.GaugeVec
	OperatorGrantExpiryReadFailures     *prometheus.CounterVec
	FreeFallbackFailures                *prometheus.GaugeVec
	FreeFallbackReadFailures            *prometheus.CounterVec
	OperatorGrantNoticeFailures         *prometheus.GaugeVec
	OperatorGrantNoticeReadFailures     *prometheus.CounterVec
	// ForeignTenantCompatReads counts reduced answers about another tenant that
	// a user token of the previous gateway release still gets, by method.
	ForeignTenantCompatReads *prometheus.CounterVec
}

type stripeBillingClient interface {
	PrepareCustomerTax(context.Context, string, string, stripe.TaxProfile) (string, error)
	CredentialFingerprint() string
	CreateOrGetCustomer(ctx context.Context, info stripe.CustomerInfo) (*stripelib.Customer, error)
	CreateCheckoutSession(ctx context.Context, params stripe.CheckoutSessionParams) (*stripelib.CheckoutSession, error)
	CreateSetupCheckoutSession(ctx context.Context, params stripe.SetupCheckoutParams) (*stripelib.CheckoutSession, error)
	ExpireCheckoutSession(ctx context.Context, sessionID string) error
	CreateBillingPortalSession(ctx context.Context, customerID, returnURL string) (*stripelib.BillingPortalSession, error)
	GetSubscription(ctx context.Context, subscriptionID string) (*stripelib.Subscription, error)
	CancelSubscription(ctx context.Context, subscriptionID string) (*stripelib.Subscription, error)
	ExtractSubscriptionInfo(sub *stripelib.Subscription) stripe.SubscriptionInfo
	GetPrice(ctx context.Context, priceID string) (*stripelib.Price, error)
	FindOrCreateClusterProduct(ctx context.Context, knownProductID, clusterID string) (*stripelib.Product, error)
	FindOrCreatePrice(ctx context.Context, productID, replacedPriceID string, amountCents int64, currency, interval string) (*stripelib.Price, bool, error)
}

type mollieBillingClient interface {
	CredentialFingerprint() string
	CreateOrGetCustomer(ctx context.Context, info mollie.CustomerInfo) (*mollielib.Customer, error)
	CreateFirstPayment(ctx context.Context, params mollie.FirstPaymentParams) (*mollielib.Payment, error)
	ListMandates(ctx context.Context, customerID string) ([]*mollielib.Mandate, error)
	GetMandate(ctx context.Context, customerID, mandateID string) (*mollielib.Mandate, error)
	CreateSubscription(ctx context.Context, params mollie.SubscriptionParams) (*mollielib.Subscription, error)
	CancelSubscription(ctx context.Context, customerID, subscriptionID string) error
	GetSubscription(ctx context.Context, customerID, subscriptionID string) (*mollielib.Subscription, error)
	ExtractSubscriptionInfo(sub *mollielib.Subscription, customerID string) mollie.SubscriptionInfo
	ExtractMandateInfo(mandate *mollielib.Mandate, customerID string) mollie.MandateInfo
}

// stripeCustomerEraser and mollieCustomerEraser delete an erased account's
// customer at the provider.
type stripeCustomerEraser interface {
	TenantCustomers(ctx context.Context, tenantID string) ([]string, error)
	EraseCustomer(ctx context.Context, tenantID, customerID string) (bool, error)
}

type mollieCustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) (bool, error)
}

// PurserServer implements the Purser gRPC services
type PurserServer struct {
	purserpb.UnimplementedBillingServiceServer
	purserpb.UnimplementedUsageServiceServer
	purserpb.UnimplementedSubscriptionServiceServer
	purserpb.UnimplementedInvoiceServiceServer
	purserpb.UnimplementedPaymentServiceServer
	purserpb.UnimplementedClusterPricingServiceServer
	purserpb.UnimplementedOperatorRevenueServiceServer
	purserpb.UnimplementedPrepaidServiceServer
	purserpb.UnimplementedWebhookServiceServer
	purserpb.UnimplementedStripeServiceServer
	purserpb.UnimplementedMollieServiceServer
	purserpb.UnimplementedX402ServiceServer
	purserpb.UnimplementedCryptoSweepServiceServer
	db                  *sql.DB
	logger              logging.Logger
	metrics             *ServerMetrics
	stripeClient        stripeBillingClient
	mollieClient        mollieBillingClient
	stripeCustomers     stripeCustomerEraser
	mollieCustomers     mollieCustomerEraser
	quartermasterClient commercialQuartermasterClient
	commodoreClient     handlers.CommodoreClient
	confirmErasure      erasureserver.Confirm
	hdwallet            *handlers.HDWallet
	rpcClient           *handlers.RPCClient
	priceFeed           *handlers.PriceFeed
	x402handler         *handlers.X402Handler
	decklogClient       serviceEventSender
	thresholdEnforcer   *handlers.ThresholdEnforcer
	tierReconciler      tierAccessReconciler
	billing             *handlers.Service
	walletDiagnosis     func(context.Context) (*purserpb.DiagnoseWalletsResponse, error)
	invoiceCardCheckout invoiceCardCheckoutFunc
	// freeFallbackNoticeSender replaces the billing service's mail delivery.
	freeFallbackNoticeSender func(handlers.FreeFallbackNotice) error
	// operatorGrantNoticeSender replaces the billing service's mail delivery.
	operatorGrantNoticeSender func(handlers.OperatorGrantNotice) error
	// tokenHasher attributes domain events to the calling API token with
	// Bridge's usage hash, so audit rows join API usage rows.
	tokenHasher *events.TokenHasher
	admissionDB *sql.DB
	// admissionLastGood answers GetTenantAdmissionStatus when the database
	// read fails or exceeds its budget.
	admissionLastGood tenantAdmissionLastGood
}

// domainActor is the caller of the current RPC as domain events record it.
// Without a token hasher the actor keeps its auth type and user but no token
// hash; NewGRPCServer refuses to start without one.
func (s *PurserServer) domainActor(ctx context.Context) events.Actor {
	if s.tokenHasher == nil {
		return events.Actor{AuthType: ctxkeys.GetAuthType(ctx), UserID: ctxkeys.GetUserID(ctx)}
	}
	return events.ActorFromContext(ctx, s.tokenHasher)
}

type invoiceCardCheckoutFunc func(ctx context.Context, paymentID, invoiceID, tenantID string, amount decimal.Decimal, currency, requestedReturnURL string) (paymentURL, providerID string, err error)

type commercialQuartermasterClient interface {
	GetTenantEntitlement(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantEntitlementResponse, error)
	GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
	GetClusterAsService(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
	ListClustersByOwner(ctx context.Context, ownerTenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error)
	BootstrapClusterAccess(ctx context.Context, tenantID, clusterID string, resourceLimits *tenantlimitspb.TenantResourceLimits, actor *commonpb.RequestActor) error
	MaterializeClusterAccess(ctx context.Context, req *quartermasterpb.MaterializeClusterAccessRequest) error
	RevokeMaterializedClusterAccess(ctx context.Context, req *quartermasterpb.RevokeMaterializedClusterAccessRequest) error
	ListTenantClusterAccess(ctx context.Context, tenantID string) (*quartermasterpb.ListTenantClusterAccessResponse, error)
}

type tierAccessReconciler interface {
	OfficialClusterIDs(ctx context.Context) (map[string]bool, error)
	Reconcile(ctx context.Context, tenantID string, tierLevel int32, tierName string) ([]string, string, error)
	RevokeDNSEntitlements(ctx context.Context, tenantID string) error
}

type serviceEventSender interface {
	SendServiceEvent(event *ipcpb.ServiceEvent) error
}

// NewPurserServer creates a new Purser gRPC server
func NewPurserServer(db *sql.DB, logger logging.Logger, metrics *ServerMetrics, stripeClient *stripe.Client, mollieClient *mollie.Client, qmClient *qmclient.GRPCClient, commodoreClient handlers.CommodoreClient, decklogClient *decklogclient.BatchedClient, billing *handlers.Service, geoipReader *geoip.Reader) *PurserServer {
	hdwallet := handlers.NewHDWallet(db, logger)
	if created, err := hdwallet.EnsureState(context.Background(), appconfig.Runtime().HDWalletXpub); err != nil {
		logger.WithError(err).Warn("HD wallet state not initialized; crypto deposits disabled until configured")
	} else if created {
		logger.Info("Initialized HD wallet state from HD_WALLET_XPUB")
	}
	rpcClient := handlers.NewRPCClient()
	priceFeed := handlers.NewPriceFeed(rpcClient, logger)
	var eventSender serviceEventSender
	if decklogClient != nil {
		eventSender = decklogClient
	}
	tierReconciler := tieraccess.NewReconciler(db, qmClient, logger, func() *prometheus.CounterVec {
		if metrics == nil {
			return nil
		}
		return metrics.TierAccessReconciliationFailures
	}())
	server := &PurserServer{
		db:                  db,
		logger:              logger,
		metrics:             metrics,
		stripeClient:        stripeClient,
		mollieClient:        mollieClient,
		quartermasterClient: qmClient,
		commodoreClient:     commodoreClient,
		hdwallet:            hdwallet,
		rpcClient:           rpcClient,
		priceFeed:           priceFeed,
		x402handler:         handlers.NewX402Handler(db, logger, hdwallet, rpcClient, commodoreClient, geoipReader),
		decklogClient:       eventSender,
		thresholdEnforcer:   handlers.NewThresholdEnforcer(db, logger, commodoreClient, billing, tierReconciler),
		tierReconciler:      tierReconciler,
		billing:             billing,
	}
	if stripeClient != nil {
		server.stripeCustomers = stripeClient
	}
	if mollieClient != nil {
		server.mollieCustomers = mollieClient
	}
	return server
}

// markProviderIntentFailed records a failed call. The repository releases only
// an unsubmitted reservation; a payable provider object retains its fence.
func (s *PurserServer) markProviderIntentFailed(ctx context.Context, tenantID, intentID, code string, cause error) {
	if intentID == "" {
		return
	}
	errMsg := code
	if cause != nil {
		errMsg = code + ": " + cause.Error()
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := purserdb.New(s.db).SetProviderPaymentIntentFailure(settleCtx, purserdb.SetProviderPaymentIntentFailureParams{
		TenantID:          tenantID,
		Status:            checkoutFailureStatus(code, cause),
		DefiniteRejection: definiteCheckoutRejection(code, cause),
		LastError:         sql.NullString{String: errMsg, Valid: true},
		IntentID:          intentID,
	}); err != nil {
		s.logger.WithError(err).WithField("intent_id", intentID).Warn("Failed to mark payment_provider_intents failed")
	}
}

// GetBillingTiers returns available billing tiers with cursor pagination
func (s *PurserServer) GetBillingTiers(ctx context.Context, req *purserpb.GetBillingTiersRequest) (*purserpb.GetBillingTiersResponse, error) {
	// Parse bidirectional pagination
	params, parseErr := pagination.Parse(req.GetPagination())
	if parseErr != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", parseErr)
	}

	cursorID := uuid.Nil.String()
	var cursorTierLevel int32
	if params.Cursor != nil {
		tierLevelKey := params.Cursor.GetSortKey()
		if tierLevelKey < -2147483648 || tierLevelKey > 2147483647 {
			return nil, status.Error(codes.InvalidArgument, "invalid cursor tier level")
		}
		parsedID, parseIDErr := uuid.Parse(params.Cursor.ID)
		if parseIDErr != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid cursor tier ID")
		}
		cursorTierLevel = int32(tierLevelKey)
		cursorID = parsedID.String()
	}

	rows, err := purserdb.New(s.db).ListBillingTiers(ctx, purserdb.ListBillingTiersParams{
		IncludeInactive: req.GetIncludeInactive(), HasCursor: params.Cursor != nil,
		Backward: params.Direction == pagination.Backward, CursorTierLevel: cursorTierLevel,
		CursorID: cursorID, ResultLimit: int32(params.Limit + 1),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	tiers := make([]*purserpb.BillingTier, 0, len(rows))
	for _, row := range rows {
		tier, tierErr := billingTierFromListRow(row)
		if tierErr != nil {
			return nil, status.Errorf(codes.Internal, "read billing tier: %v", tierErr)
		}
		rules, rulesErr := loadTierPricingRules(ctx, s.db, tier.Id)
		if rulesErr != nil {
			return nil, status.Errorf(codes.Internal, "load pricing rules for tier %q: %v", tier.TierName, rulesErr)
		}
		tier.PricingRules = rules
		ents, entsErr := loadTierEntitlements(ctx, s.db, tier.Id)
		if entsErr != nil {
			return nil, status.Errorf(codes.Internal, "load entitlements for tier %q: %v", tier.TierName, entsErr)
		}
		tier.Entitlements = ents
		tiers = append(tiers, tier)
	}

	// Determine pagination info
	resultsLen := len(tiers)
	if resultsLen > params.Limit {
		tiers = tiers[:params.Limit] // Remove the extra item
	}

	// Reverse results for backward pagination to maintain consistent order
	if params.Direction == pagination.Backward {
		slices.Reverse(tiers)
	}

	// Get available payment methods (dynamically from env)
	paymentMethods := s.getAvailablePaymentMethods(ctx)

	// Build cursors
	var startCursor, endCursor string
	if len(tiers) > 0 {
		first := tiers[0]
		last := tiers[len(tiers)-1]
		// Encode tier_level as sort key cursor
		startCursor = pagination.EncodeCursorWithSortKey(int64(first.TierLevel), first.Id)
		endCursor = pagination.EncodeCursorWithSortKey(int64(last.TierLevel), last.Id)
	}

	resp := &purserpb.GetBillingTiersResponse{
		Tiers:          tiers,
		PaymentMethods: paymentMethods,
		Pagination:     pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(tiers)), startCursor, endCursor),
	}

	return resp, nil
}

// ListMeterDefinitions returns the active canonical meter catalog. Pricing
// consumers use this alongside tier rules so unpriced-but-itemized meters and
// their physical units remain discoverable.
func (s *PurserServer) ListMeterDefinitions(ctx context.Context, _ *emptypb.Empty) (*purserpb.ListMeterDefinitionsResponse, error) {
	rows, err := purserdb.New(s.db).ListActiveMeterDefinitions(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list meter definitions: %v", err)
	}

	resp := &purserpb.ListMeterDefinitionsResponse{Meters: make([]*purserpb.MeterDefinition, 0, len(rows))}
	for _, row := range rows {
		resp.Meters = append(resp.Meters, &purserpb.MeterDefinition{
			Meter: row.Meter, Unit: row.Unit, Aggregation: row.Aggregation,
			DisplayName: row.DisplayName, AllowedDimensions: row.AllowedDimensions,
			DefaultPriceable: row.DefaultPriceable,
		})
	}
	return resp, nil
}

// GetBillingTier returns a specific billing tier
func (s *PurserServer) GetBillingTier(ctx context.Context, req *purserpb.GetBillingTierRequest) (*purserpb.BillingTier, error) {
	tierID := req.GetTierId()
	if tierID == "" {
		return nil, status.Error(codes.InvalidArgument, "tier_id required")
	}
	if !globalid.IsUUID(tierID) {
		return nil, status.Error(codes.NotFound, "Billing tier not found")
	}

	var row purserdb.GetBillingTierByIDRow
	err := fwdb.RetryPostgres(ctx, fwdb.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		row, queryErr = purserdb.New(s.db).GetBillingTierByID(ctx, tierID)
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "Billing tier not found")
	}

	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	tier, err := billingTierFromGetRow(row)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read billing tier: %v", err)
	}
	rules, rulesErr := loadTierPricingRules(ctx, s.db, tier.Id)
	if rulesErr != nil {
		return nil, status.Errorf(codes.Internal, "load pricing rules: %v", rulesErr)
	}
	tier.PricingRules = rules
	ents, entsErr := loadTierEntitlements(ctx, s.db, tier.Id)
	if entsErr != nil {
		return nil, status.Errorf(codes.Internal, "load entitlements: %v", entsErr)
	}
	tier.Entitlements = ents

	return tier, nil
}

// ============================================================================
// CROSS-SERVICE BILLING STATUS
// ============================================================================

type tenantAdmissionData struct {
	BillingModel         string
	SubscriptionStatus   string
	BalanceCents         sql.NullInt64
	ReservedBalanceCents int64
	Collection           postpaidCollectionFacts
	TierName             string
	TierLevel            int32
	GrantExpiresAt       sql.NullTime
	GraceEndsAt          sql.NullTime
	GraceCreditCents     int64
	MediaRecoveryUntil   sql.NullTime
	AccountVerified      bool
}

func defaultTenantAdmissionStatus() *purserpb.GetTenantAdmissionStatusResponse {
	return &purserpb.GetTenantAdmissionStatusResponse{
		BillingModel:          "prepaid",
		IsBalanceNegative:     true,
		BalanceCents:          0,
		AvailableBalanceCents: 0,
		AccountUnverified:     true,
	}
}

func mapTenantAdmissionStatus(row tenantAdmissionData) *purserpb.GetTenantAdmissionStatusResponse {
	model := row.BillingModel
	if model == "" {
		model = "postpaid"
	}
	balance := int64(0)
	if row.BalanceCents.Valid {
		balance = row.BalanceCents.Int64
	}
	availableBalance := balance - row.ReservedBalanceCents
	collectionReady, collectionProvider := postpaidCollectionReadiness(row.Collection)
	recovery := row.MediaRecoveryUntil
	if row.TierName != "free" {
		recovery = sql.NullTime{}
	}
	grace := paymentGraceSnapshot(model, row.SubscriptionStatus, availableBalance, row.GraceEndsAt, row.GraceCreditCents, recovery)
	grantExpired := row.GrantExpiresAt.Valid && !row.GrantExpiresAt.Time.After(time.Now())
	return &purserpb.GetTenantAdmissionStatusResponse{
		BillingModel:          model,
		IsSuspended:           row.SubscriptionStatus == "suspended" || grantExpired,
		GrantExpired:          grantExpired,
		IsBalanceNegative:     model == "prepaid" && availableBalance <= 0 && !grace.GetActive(),
		PaymentGrace:          grace,
		BalanceCents:          balance,
		ReservedBalanceCents:  row.ReservedBalanceCents,
		AvailableBalanceCents: availableBalance,
		CollectionReady:       collectionReady,
		CollectionProvider:    collectionProvider,
		TierName:              row.TierName,
		TierLevel:             row.TierLevel,
		AccountUnverified:     !row.AccountVerified,
	}
}

// GetTenantAdmissionStatus returns the bounded billing authority decision used
// by latency-sensitive admission paths. It deliberately excludes entitlements,
// allowance usage, retention, and storage pricing.
//
// A user token for another tenant gets foreignTenantAdmission.
func (s *PurserServer) GetTenantAdmissionStatus(ctx context.Context, req *purserpb.GetTenantAdmissionStatusRequest) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	callerTenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	response, err := s.readTenantAdmissionStatus(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if enforceTenant && callerTenantID != tenantID {
		s.recordForeignTenantCompatRead(ctx, "GetTenantAdmissionStatus", tenantID)
		return foreignTenantAdmission(response), nil
	}
	return response, nil
}

// admissionPool is the pool only admission reads use, or the server's one pool.
func (s *PurserServer) admissionPool() *sql.DB {
	if s.admissionDB != nil {
		return s.admissionDB
	}
	return s.db
}

func (s *PurserServer) readTenantAdmissionStatus(ctx context.Context, tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	var row purserdb.GetTenantAdmissionStatusRow
	err := context.DeadlineExceeded
	if budget := tenantAdmissionQueryBudget(ctx); budget > 0 {
		queryCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		err = fwdb.RetryPostgres(queryCtx, fwdb.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			var queryErr error
			row, queryErr = purserdb.New(s.admissionPool()).GetTenantAdmissionStatus(queryCtx, purserdb.GetTenantAdmissionStatusParams{
				TenantID: tenantID,
				Currency: billing.LedgerCurrency,
			})
			return queryErr
		})
	}
	readAt := timestamppb.Now()
	if errors.Is(err, sql.ErrNoRows) {
		s.admissionLastGood.forget(tenantID)
		response := defaultTenantAdmissionStatus()
		response.ReadAt = readAt
		return response, nil
	}
	if err != nil {
		// The last-good answer keeps the read_at of its database read.
		if lastGood, age, ok := s.admissionLastGood.load(tenantID); ok {
			s.logger.WithFields(logging.Fields{
				"tenant_id": tenantID, "error": err, "decision_age": age.String(),
			}).Warn("Serving last-good tenant admission status after database error")
			return lastGood, nil
		}
		s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "error": err}).Error("Database error getting tenant admission status")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	response := mapTenantAdmissionStatus(tenantAdmissionData{
		BillingModel: row.BillingModel, SubscriptionStatus: row.SubscriptionStatus, GrantExpiresAt: row.GrantExpiresAt,
		BalanceCents: row.BalanceCents, ReservedBalanceCents: row.ReservedBalanceCents,
		GraceEndsAt: row.GraceEndsAt, GraceCreditCents: row.GraceCreditCents, MediaRecoveryUntil: row.FreeRecoveryUntil,
		AccountVerified: row.AccountVerified,
		Collection: postpaidCollectionFacts{
			PaymentMethod: row.PaymentMethod, StripeSubscriptionID: row.StripeSubscriptionID,
			MollieSubscriptionID: row.MollieSubscriptionID, StripeCustomerID: row.StripeCustomerID,
			HasValidMollieMandate: row.HasValidMollieMandate, GrantCollection: row.GrantCollection,
			GrantWaiveUsage: row.GrantWaiveUsage, EffectiveBasePrice: row.EffectiveBasePrice,
		},
		TierName: row.TierName, TierLevel: row.TierLevel,
	})
	response.ReadAt = readAt
	if row.GrantExpiresAt.Valid {
		response.ValidUntil = timestamppb.New(row.GrantExpiresAt.Time)
	}
	if grace := response.GetPaymentGrace(); grace.GetActive() {
		deadline := time.Now().Add(time.Minute)
		if grace.EndsAt.AsTime().Before(deadline) {
			deadline = grace.EndsAt.AsTime()
		}
		if response.ValidUntil == nil || deadline.Before(response.ValidUntil.AsTime()) {
			response.ValidUntil = timestamppb.New(deadline)
			response.PrepaidGraceValidity = true
		}
	}
	s.admissionLastGood.store(tenantID, response)
	return response, nil
}

// Leave transport and orchestration headroom inside Commodore's 500 ms
// operation-owned admission budget. A database read that cannot finish in
// this window answers from the tenant's last-good decision, or fails closed
// when there is none; it must not consume the caller's entire budget.
const tenantAdmissionQueryTimeout = 350 * time.Millisecond

// GetTenantBillingStatus returns the full entitlement and pricing snapshot.
func (s *PurserServer) GetTenantBillingStatus(ctx context.Context, req *purserpb.GetTenantBillingStatusRequest) (*purserpb.GetTenantBillingStatusResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	currency := billing.LedgerCurrency
	var billingStatus purserdb.GetTenantBillingStatusRow
	err := fwdb.RetryPostgres(ctx, fwdb.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		billingStatus, queryErr = purserdb.New(s.db).GetTenantBillingStatus(ctx, purserdb.GetTenantBillingStatusParams{
			TenantID: tenantID, Currency: currency, DvrKeys: []string{
				"dvr_default_window_seconds",
				"dvr_max_window_seconds",
				"dvr_default_segment_duration_seconds",
				"dvr_max_entries",
				"dvr_allow_cluster_extension",
			}, ResourceKeys: []string{
				"max_concurrent_streams",
				"max_concurrent_viewers",
			}})
		return queryErr
	})

	if errors.Is(err, sql.ErrNoRows) {
		// Missing billing provisioning must never become implicit postpaid credit.
		// Report a zero-balance prepaid state so rated admission fails closed while
		// the Gateway's non-rated onboarding and payment surfaces remain reachable.
		admission := defaultTenantAdmissionStatus()
		return &purserpb.GetTenantBillingStatusResponse{
			BillingModel: admission.BillingModel, IsBalanceNegative: admission.IsBalanceNegative,
			BalanceCents: admission.BalanceCents, AvailableBalanceCents: admission.AvailableBalanceCents,
			AccountUnverified: admission.AccountUnverified,
		}, nil
	}

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Database error getting billing status")
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	admission := mapTenantAdmissionStatus(tenantAdmissionData{
		BillingModel: billingStatus.BillingModel, SubscriptionStatus: billingStatus.SubscriptionStatus, GrantExpiresAt: billingStatus.GrantExpiresAt,
		BalanceCents: billingStatus.BalanceCents, ReservedBalanceCents: billingStatus.ReservedBalanceCents,
		GraceEndsAt: billingStatus.GraceEndsAt, GraceCreditCents: billingStatus.GraceCreditCents, MediaRecoveryUntil: billingStatus.FreeRecoveryUntil,
		AccountVerified: billingStatus.AccountVerified,
		Collection: postpaidCollectionFacts{
			PaymentMethod: billingStatus.PaymentMethod, StripeSubscriptionID: billingStatus.StripeSubscriptionID,
			MollieSubscriptionID: billingStatus.MollieSubscriptionID, StripeCustomerID: billingStatus.StripeCustomerID,
			HasValidMollieMandate: billingStatus.HasValidMollieMandate, GrantCollection: billingStatus.GrantCollection,
			GrantWaiveUsage: billingStatus.GrantWaiveUsage, EffectiveBasePrice: billingStatus.EffectiveBasePrice,
		},
		TierName: billingStatus.TierName,
	})

	retentionRaw := sql.NullString{String: billingStatus.RetentionValue, Valid: billingStatus.RetentionValue != ""}
	dvrEntitlements := sql.NullString{String: billingStatus.DvrEntitlements, Valid: billingStatus.DvrEntitlements != ""}
	storageLimitRaw := sql.NullString{String: billingStatus.StorageLimitValue, Valid: billingStatus.StorageLimitValue != ""}
	resourceLimitsRaw := sql.NullString{String: billingStatus.ResourceLimits, Valid: billingStatus.ResourceLimits != ""}
	retentionDays := parseRetentionDays(retentionRaw)
	dvrPolicy := parseDVRPolicy(dvrEntitlements)
	// Stamp the tier cap onto DVRPolicy.recording_retention_days. It is the
	// cap, not the customer's choice: Commodore resolves that for the stream
	// when the recording is registered. An uncapped tier leaves it unset.
	if retentionDays > 0 {
		if dvrPolicy == nil {
			dvrPolicy = &sharedpb.DVRPolicy{}
		}
		v := retentionDays
		dvrPolicy.RecordingRetentionDays = &v
	}
	var allowances []*meteringpb.MeterAllowance
	var storagePricing *purserpb.StoragePricing
	if billingStatus.TierID != "" {
		periodStart, periodEnd := resolveCurrentPeriod(billingStatus.BillingPeriodStart, billingStatus.BillingPeriodEnd, time.Now().UTC())
		allowances = s.computeAllowances(ctx, tenantID, billingStatus.TierID, periodStart, periodEnd)
		storagePricing = s.loadStoragePricing(ctx, billingStatus.TierID)
	}

	return &purserpb.GetTenantBillingStatusResponse{
		BillingModel:           admission.BillingModel,
		IsSuspended:            admission.IsSuspended,
		IsBalanceNegative:      admission.IsBalanceNegative,
		BalanceCents:           admission.BalanceCents,
		ReservedBalanceCents:   admission.ReservedBalanceCents,
		AvailableBalanceCents:  admission.AvailableBalanceCents,
		RecordingRetentionDays: retentionDays,
		DvrPolicy:              dvrPolicy,
		Allowances:             allowances,
		StorageLimitBytes:      parseStorageLimitBytes(storageLimitRaw),
		TenantResourceLimits:   trustedTenantResourceLimits(parseTenantResourceLimits(resourceLimitsRaw), admission.AccountUnverified),
		StoragePricing:         storagePricing,
		CollectionReady:        admission.CollectionReady,
		CollectionProvider:     admission.CollectionProvider,
		TierName:               admission.TierName,
		PaymentGrace:           admission.PaymentGrace,
		GrantExpired:           billingStatus.GrantExpiresAt.Valid && !billingStatus.GrantExpiresAt.Time.After(time.Now()),
		AccountUnverified:      admission.AccountUnverified,
	}, nil
}

// loadStoragePricing returns the tenant's marginal storage pricing for the
// customer-facing cold (S3) storage product. Returns nil when the tier has
// no rule. Drives the per-asset cost projection on the storage browser.
// The wire uses GiB-months even when a persisted rule rates GiB-hours.
func (s *PurserServer) loadStoragePricing(ctx context.Context, tierID string) *purserpb.StoragePricing {
	const meter = "storage_gb_seconds_cold"
	row, err := purserdb.New(s.db).GetStoragePricing(ctx, purserdb.GetStoragePricingParams{TierID: tierID, Meter: meter})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"tier_id": tierID,
			"meter":   meter,
		}).Warn("Failed to load storage pricing rule")
		return nil
	}
	var config map[string]any
	if err := json.Unmarshal(row.Config, &config); err != nil {
		s.logger.WithError(err).WithField("tier_id", tierID).Warn("Invalid storage pricing rule config")
		return nil
	}
	included, price := rating.StoragePricingGiBMonths(rating.Rule{
		Meter:            rating.MeterStorageGBSecondsCld,
		IncludedQuantity: decimal.NewFromFloat(row.IncludedQuantity),
		UnitPrice:        decimal.NewFromFloat(row.UnitPrice),
		Config:           config,
	})
	includedFloat, _ := included.Float64()
	priceFloat, _ := price.Float64()
	return &purserpb.StoragePricing{
		IncludedGibMonths:    includedFloat,
		UnitPricePerGibMonth: priceFloat,
		Currency:             row.Currency,
		Model:                row.Model,
	}
}

// parseStorageLimitBytes decodes the storage_limit_gb entitlement (a bare JSON
// integer, in GB) into bytes for the wire response. Returns 0 ("unlimited")
// for unset, zero, or unparseable values — paid tiers without this entitlement
// fall through here. 1 GB = 1<<30 bytes (binary GiB) to match how operators
// reason about storage allocation.
func parseStorageLimitBytes(raw sql.NullString) int64 {
	if !raw.Valid || raw.String == "" {
		return 0
	}
	var gb int64
	if err := json.Unmarshal([]byte(raw.String), &gb); err != nil || gb <= 0 {
		return 0
	}
	return gb * (1 << 30)
}

// parseTenantResourceLimits decodes Free-plan fair-use entitlements into the
// wire shape Foghorn already consumes. These values are tenant-plan policy, not
// cluster capacity; paid tiers normally omit the keys and therefore return nil.
func parseTenantResourceLimits(raw sql.NullString) *tenantlimitspb.TenantResourceLimits {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	var entitlements map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw.String), &entitlements); err != nil {
		return nil
	}
	limits := &tenantlimitspb.TenantResourceLimits{
		MaxStreams: parsePositiveInt32(entitlements["max_concurrent_streams"]),
		MaxViewers: parsePositiveInt32(entitlements["max_concurrent_viewers"]),
	}
	if limits.MaxStreams == 0 && limits.MaxViewers == 0 {
		return nil
	}
	return limits
}

// unverifiedPreviewViewers caps an unverified tenant's concurrent viewers.
// Its only viewers are the owner's own previews, so the cap bounds what a
// shared owner-preview URL can reach.
const unverifiedPreviewViewers = 3

// trustedTenantResourceLimits applies the unverified viewer cap. A verified
// tenant keeps its plan's limits unchanged.
func trustedTenantResourceLimits(limits *tenantlimitspb.TenantResourceLimits, unverified bool) *tenantlimitspb.TenantResourceLimits {
	if !unverified {
		return limits
	}
	capped := &tenantlimitspb.TenantResourceLimits{MaxViewers: unverifiedPreviewViewers}
	if limits != nil {
		capped.MaxStreams = limits.GetMaxStreams()
		if viewers := limits.GetMaxViewers(); viewers > 0 && viewers < unverifiedPreviewViewers {
			capped.MaxViewers = viewers
		}
	}
	return capped
}

func parsePositiveInt32(raw json.RawMessage) int32 {
	if len(raw) == 0 {
		return 0
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil || v <= 0 || v > int64(^uint32(0)>>1) {
		return 0
	}
	return int32(v)
}

// resolveCurrentPeriod returns the billing period bounds, falling back to the
// current calendar month when the subscription has no period set (e.g. brand
// new free-tier signups before the first invoice cycle).
func resolveCurrentPeriod(start, end sql.NullTime, now time.Time) (time.Time, time.Time) {
	if start.Valid && end.Valid && end.Time.After(start.Time) {
		return start.Time, end.Time
	}
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)
	return monthStart, monthEnd
}

// computeAllowances loads the tenant's tier pricing rule for delivered_minutes
// and the corresponding current-period usage, returning a single allowance
// snapshot.
//
// is_free_tier is set from the tier identity (tier_name == 'free'), not from
// the meter's unit_price. A paid tier with a coincidentally zero-priced meter
// is not "free" for admission purposes.
//
// Surfaced via GetTenantBillingStatusResponse.Allowances so Foghorn
// PUSH_REWRITE can apply load-aware admission without a second RPC.
func (s *PurserServer) computeAllowances(ctx context.Context, tenantID, tierID string, periodStart, periodEnd time.Time) []*meteringpb.MeterAllowance {
	const meter = "delivered_minutes"

	var pricing purserdb.GetAllowancePricingRow
	err := fwdb.RetryPostgres(ctx, fwdb.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		pricing, queryErr = purserdb.New(s.db).GetAllowancePricing(ctx, purserdb.GetAllowancePricingParams{
			TierID: tierID, Meter: meter,
		})
		return queryErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"tier_id":   tierID,
			"meter":     meter,
			"error":     err,
		}).Warn("Failed to load pricing rule for allowance")
		return nil
	}

	var priorFree float64
	if pricing.TierName == "free" {
		prior, priorErr := handlers.PriorFreeAllowanceUsage(ctx, s.db, tenantID, periodStart, meter)
		if priorErr != nil {
			s.logger.WithError(priorErr).WithField("tenant_id", tenantID).Warn("Free allowance history unavailable; treating allowance as exhausted")
			return []*meteringpb.MeterAllowance{{Meter: meter, Included: pricing.IncludedQuantity, Used: pricing.IncludedQuantity, Remaining: 0, Exhausted: true, IsFreeTier: true}}
		}
		priorFree, _ = prior.Float64()
	}
	var used float64
	if err := fwdb.RetryPostgres(ctx, fwdb.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		used, queryErr = purserdb.New(s.db).SumAllowanceUsage(ctx, purserdb.SumAllowanceUsageParams{
			TenantID: tenantID, Meter: meter,
			PeriodStart: sql.NullTime{Time: periodStart, Valid: true},
			PeriodEnd:   sql.NullTime{Time: periodEnd, Valid: true},
		})
		return queryErr
	}); err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"meter":     meter,
			"error":     err,
		}).Warn("Failed to sum current-period delivered_minutes for allowance")
		if pricing.TierName == "free" {
			return []*meteringpb.MeterAllowance{{Meter: meter, Included: pricing.IncludedQuantity, Used: pricing.IncludedQuantity, Remaining: 0, Exhausted: true, IsFreeTier: true}}
		}
		return nil
	}

	used += priorFree
	remaining := pricing.IncludedQuantity - used
	if remaining < 0 {
		remaining = 0
	}

	return []*meteringpb.MeterAllowance{
		{
			Meter:      meter,
			Included:   pricing.IncludedQuantity,
			Used:       used,
			Remaining:  remaining,
			Exhausted:  used >= pricing.IncludedQuantity,
			IsFreeTier: pricing.TierName == "free",
		},
	}
}

// parseDVRPolicy decodes the DVR-policy entitlement bundle into pb.DVRPolicy.
// Each key is JSON-encoded in tier_entitlements.value (e.g. 86400, true). Missing
// keys leave the corresponding field at its zero value; pkg/dvrpolicy.Resolve
// then applies its safety fallback.
func parseDVRPolicy(raw sql.NullString) *sharedpb.DVRPolicy {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	var entitlements map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw.String), &entitlements); err != nil {
		return nil
	}
	out := &sharedpb.DVRPolicy{}
	if v, ok := entitlements["dvr_default_window_seconds"]; ok {
		var n int32
		if err := json.Unmarshal(v, &n); err == nil {
			out.DefaultWindowSeconds = n
		}
	}
	if v, ok := entitlements["dvr_max_window_seconds"]; ok {
		var n int32
		if err := json.Unmarshal(v, &n); err == nil {
			out.MaxWindowSeconds = n
		}
	}
	if v, ok := entitlements["dvr_default_segment_duration_seconds"]; ok {
		var n int32
		if err := json.Unmarshal(v, &n); err == nil {
			out.DefaultSegmentDurationSeconds = n
		}
	}
	if v, ok := entitlements["dvr_max_entries"]; ok {
		var n int32
		if err := json.Unmarshal(v, &n); err == nil {
			out.MaxEntries = n
		}
	}
	if v, ok := entitlements["dvr_allow_cluster_extension"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			out.AllowClusterExtension = b
		}
	}
	return out
}

// parseRetentionDays decodes a tier_entitlements / subscription_entitlement_overrides
// value into an int32 days count. The canonical shape is a bare JSON integer
// (e.g. 90). Returns 0 when missing or unparseable so callers fall back to the
// system default.
func parseRetentionDays(raw sql.NullString) int32 {
	if !raw.Valid || raw.String == "" {
		return 0
	}
	var asInt int32
	if err := json.Unmarshal([]byte(raw.String), &asInt); err == nil && asInt > 0 {
		return asInt
	}
	return 0
}

// NOTE: Usage ingestion is handled via Kafka (billing.usage_reports topic)
// consumed by JobManager in handlers/jobs.go. No gRPC ingestion endpoint needed.
// The processUsageSummary and updateInvoiceDraft logic lives in handlers/jobs.go

// GetUsageRecords returns usage records for a tenant with cursor pagination
func (s *PurserServer) GetUsageRecords(ctx context.Context, req *purserpb.GetUsageRecordsRequest) (*purserpb.UsageRecordsResponse, error) {
	tenantID, err := middleware.OwnTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	if req.GetTimeRange() == nil || req.GetTimeRange().GetStart() == nil || req.GetTimeRange().GetEnd() == nil {
		return nil, status.Error(codes.InvalidArgument, "time_range required")
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", err)
	}

	queryParams := purserdb.ListUsageRecordsParams{
		TenantID: tenantID, FilterCluster: req.GetClusterId() != "", ClusterID: req.GetClusterId(),
		FilterUsageType: req.GetUsageType() != "", UsageType: req.GetUsageType(),
		WindowStart: req.GetTimeRange().GetStart().AsTime(), WindowEnd: req.GetTimeRange().GetEnd().AsTime(),
		HasCursor: params.Cursor != nil, Backward: params.Direction == pagination.Backward,
		ResultLimit: int32(params.Limit + 1),
	}
	if params.Cursor != nil {
		queryParams.CursorAt = params.Cursor.Timestamp
		queryParams.CursorID = params.Cursor.ID
	}
	rows, err := purserdb.New(s.db).ListUsageRecords(ctx, queryParams)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	records := make([]*purserpb.UsageRecord, 0, len(rows))
	for _, row := range rows {
		rec := &purserpb.UsageRecord{
			Id: row.ID, TenantId: row.TenantID, ClusterId: row.ClusterID,
			UsageType: row.UsageType, Unit: row.Unit, UsageValue: row.UsageValue, Granularity: row.Granularity,
		}
		if row.CreatedAt.Valid {
			rec.CreatedAt = timestamppb.New(row.CreatedAt.Time)
		}
		if row.PeriodStart.Valid {
			rec.PeriodStart = timestamppb.New(row.PeriodStart.Time)
		}
		if row.PeriodEnd.Valid {
			rec.PeriodEnd = timestamppb.New(row.PeriodEnd.Time)
		}
		if len(row.UsageDetails) > 0 {
			var detailsMap map[string]any
			if json.Unmarshal(row.UsageDetails, &detailsMap) == nil {
				rec.UsageDetails = mapToProtoStruct(detailsMap)
			}
		}
		if len(row.Dimensions) > 0 {
			var dimensionsMap map[string]any
			if json.Unmarshal(row.Dimensions, &dimensionsMap) == nil {
				rec.Dimensions = mapToProtoStruct(dimensionsMap)
			}
		}
		records = append(records, rec)
	}

	// Determine pagination info
	resultsLen := len(records)
	if resultsLen > params.Limit {
		records = records[:params.Limit] // Remove the extra item
	}

	// Reverse results for backward pagination to maintain consistent order
	if params.Direction == pagination.Backward {
		slices.Reverse(records)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(records) > 0 {
		firstRec := records[0]
		lastRec := records[len(records)-1]
		startTime := firstRec.CreatedAt.AsTime()
		if firstRec.PeriodStart != nil {
			startTime = firstRec.PeriodStart.AsTime()
		}
		endTime := lastRec.CreatedAt.AsTime()
		if lastRec.PeriodStart != nil {
			endTime = lastRec.PeriodStart.AsTime()
		}
		startCursor = pagination.EncodeCursor(startTime, firstRec.Id)
		endCursor = pagination.EncodeCursor(endTime, lastRec.Id)
	}

	resp := &purserpb.UsageRecordsResponse{
		UsageRecords: records,
		TenantId:     tenantID,
		Filters: &purserpb.UsageFilters{
			ClusterId: req.GetClusterId(),
			UsageType: req.GetUsageType(),
			TimeRange: req.GetTimeRange(),
		},
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(records)), startCursor, endCursor),
	}

	return resp, nil
}

// GetUsageAggregates rolls canonical 5-minute usage_records into chart buckets.
func (s *PurserServer) GetUsageAggregates(ctx context.Context, req *purserpb.GetUsageAggregatesRequest) (*purserpb.GetUsageAggregatesResponse, error) {
	tenantID, err := middleware.OwnTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	if req.GetTimeRange() == nil || req.GetTimeRange().GetStart() == nil || req.GetTimeRange().GetEnd() == nil {
		return nil, status.Error(codes.InvalidArgument, "time_range required")
	}

	granularity := req.GetGranularity()
	if granularity == "" {
		granularity = "daily"
	}
	switch granularity {
	case "hourly", "daily", "monthly":
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid granularity")
	}

	start := req.GetTimeRange().GetStart().AsTime()
	end := req.GetTimeRange().GetEnd().AsTime()

	rows, err := purserdb.New(s.db).ListUsageAggregates(ctx, purserdb.ListUsageAggregatesParams{
		Granularity: granularity, TenantID: tenantID, WindowStart: start, WindowEnd: end,
		FilterUsageTypes: len(req.GetUsageTypes()) > 0, UsageTypes: req.GetUsageTypes(),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	aggregates := make([]*purserpb.UsageAggregate, 0, len(rows))
	for _, row := range rows {
		agg := &purserpb.UsageAggregate{UsageType: row.UsageType, UsageValue: row.UsageValue,
			Granularity: row.Granularity, PeriodStart: timestamppb.New(row.PeriodStart), PeriodEnd: timestamppb.New(row.PeriodEnd)}
		aggregates = append(aggregates, agg)
	}

	return &purserpb.GetUsageAggregatesResponse{Aggregates: aggregates}, nil
}

// CheckUserLimit checks if a tenant can add more users
func (s *PurserServer) CheckUserLimit(ctx context.Context, req *purserpb.CheckUserLimitRequest) (*purserpb.CheckUserLimitResponse, error) {
	tenantID, err := middleware.OwnTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	// Get current user count via Commodore gRPC (not direct DB access)
	var currentUsers int32
	if s.commodoreClient != nil {
		userCount, err := s.commodoreClient.GetTenantUserCount(ctx, tenantID)
		if err != nil {
			s.logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"error":     err,
			}).Error("Failed to get user count from Commodore")
			return nil, status.Error(codes.Unavailable, "failed to verify user limit")
		}
		currentUsers = userCount.ActiveCount
	} else {
		s.logger.Error("Commodore client not available for user limit check")
		return nil, status.Error(codes.Unavailable, "user limit service unavailable")
	}

	// Get tier limit
	maxUsersJSON, err := purserdb.New(s.db).GetActiveTenantMaxUsers(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		// No subscription, use default limit (10 for free tier)
		maxUsersJSON = "10"
	} else if err != nil {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Failed to get tier limit")
		return nil, status.Error(codes.Internal, "failed to read tier limit")
	}
	var maxUsers int32
	if unmarshalErr := json.Unmarshal([]byte(maxUsersJSON), &maxUsers); unmarshalErr != nil || maxUsers < 0 {
		s.logger.WithError(unmarshalErr).WithField("tenant_id", tenantID).Error("Invalid max_users entitlement")
		return nil, status.Error(codes.Internal, "invalid user limit configuration")
	}

	// Unlimited if max_users is 0.
	if maxUsers == 0 {
		return &purserpb.CheckUserLimitResponse{
			Allowed:      true,
			CurrentUsers: currentUsers,
			MaxUsers:     0, // 0 = unlimited
		}, nil
	}

	allowed := currentUsers < maxUsers
	resp := &purserpb.CheckUserLimitResponse{
		Allowed:      allowed,
		CurrentUsers: currentUsers,
		MaxUsers:     maxUsers,
	}
	if !allowed {
		resp.Error = "User limit reached for your plan"
	}

	return resp, nil
}

// ============================================================================
// SUBSCRIPTION SERVICE
// ============================================================================

// GetSubscription returns the current subscription for a tenant
func (s *PurserServer) GetSubscription(ctx context.Context, req *purserpb.GetSubscriptionRequest) (*purserpb.GetSubscriptionResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	row, err := purserdb.New(s.db).GetCurrentTenantSubscription(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		return &purserpb.GetSubscriptionResponse{
			Error: "No active subscription found",
		}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	sub := tenantSubscriptionFromCurrentRow(row)

	// Per-tenant override rows live in their own tables; load them so the
	// returned subscription reflects the full effective state. Mutation
	// callers (UpdateSubscription) and direct reads must see the same shape.
	if overrides, err := loadSubscriptionPricingOverrides(ctx, s.db, sub.Id); err != nil {
		return nil, status.Errorf(codes.Internal, "load pricing overrides: %v", err)
	} else if len(overrides) > 0 {
		sub.PricingOverrides = overrides
	}
	if overrides, err := loadSubscriptionEntitlementOverrides(ctx, s.db, sub.Id); err != nil {
		return nil, status.Errorf(codes.Internal, "load entitlement overrides: %v", err)
	} else if len(overrides) > 0 {
		sub.EntitlementOverrides = overrides
	}

	return &purserpb.GetSubscriptionResponse{
		Subscription: sub,
	}, nil
}

func tenantSubscriptionFromCurrentRow(row purserdb.GetCurrentTenantSubscriptionRow) *purserpb.TenantSubscription {
	sub := purserpb.TenantSubscription{
		Id: row.ID.String(), TenantId: row.TenantID.String(), TierId: row.TierID.String(), Status: row.Status,
		StartedAt: timestamppb.New(row.StartedAt), CreatedAt: timestamppb.New(row.CreatedAt.Time),
		UpdatedAt: timestamppb.New(row.UpdatedAt.Time), BillingModel: row.BillingModel,
		CustomFeatures:        scanBillingFeatures([]byte(row.CustomFeaturesText)),
		BillingAddress:        scanBillingAddress([]byte(row.BillingAddressText)),
		PresentmentCurrency:   strings.TrimSpace(row.PresentmentCurrency),
		AutomaticPrepaidUsage: row.AutomaticPrepaidUsage,
		PlanChoiceVersion:     row.PlanChoiceVersion,
	}
	if row.BillingEmail.Valid {
		sub.BillingEmail = row.BillingEmail.String
	}
	if row.TrialEndsAt.Valid {
		sub.TrialEndsAt = timestamppb.New(row.TrialEndsAt.Time)
	}
	if row.NextBillingDate.Valid {
		sub.NextBillingDate = timestamppb.New(row.NextBillingDate.Time)
	}
	if row.CancelledAt.Valid {
		sub.CancelledAt = timestamppb.New(row.CancelledAt.Time)
	}
	if row.BillingPeriodStart.Valid {
		sub.BillingPeriodStart = timestamppb.New(row.BillingPeriodStart.Time)
	}
	if row.BillingPeriodEnd.Valid {
		sub.BillingPeriodEnd = timestamppb.New(row.BillingPeriodEnd.Time)
	}
	if row.PaymentMethod.Valid {
		sub.PaymentMethod = &row.PaymentMethod.String
	}
	if row.PaymentReference.Valid {
		sub.PaymentReference = &row.PaymentReference.String
	}
	if row.TaxID.Valid {
		sub.TaxId = &row.TaxID.String
	}
	if row.TaxRate.Valid {
		if taxRate, err := strconv.ParseFloat(row.TaxRate.String, 64); err == nil {
			sub.TaxRate = &taxRate
		}
	}
	if row.StripeCustomerID.Valid {
		sub.StripeCustomerId = &row.StripeCustomerID.String
	}
	if row.StripeSubscriptionID.Valid {
		sub.StripeSubscriptionId = &row.StripeSubscriptionID.String
	}
	if row.StripeSubscriptionStatus.Valid {
		sub.StripeSubscriptionStatus = &row.StripeSubscriptionStatus.String
	}
	if row.StripeCurrentPeriodEnd.Valid {
		sub.StripeCurrentPeriodEnd = timestamppb.New(row.StripeCurrentPeriodEnd.Time)
	}
	if row.DunningAttempts.Valid {
		sub.DunningAttempts = row.DunningAttempts.Int32
	}
	if row.MollieSubscriptionID.Valid {
		sub.MollieSubscriptionId = &row.MollieSubscriptionID.String
	}
	if row.PendingTierID.Valid {
		value := row.PendingTierID.UUID.String()
		sub.PendingTierId = &value
	}
	if row.PendingEffectiveAt.Valid {
		sub.PendingEffectiveAt = timestamppb.New(row.PendingEffectiveAt.Time)
	}
	if row.PendingReason.Valid {
		sub.PendingReason = &row.PendingReason.String
	}
	return &sub
}

// CreateSubscription creates a new subscription for a tenant
func (s *PurserServer) CreateSubscription(ctx context.Context, req *purserpb.CreateSubscriptionRequest) (*purserpb.TenantSubscription, error) {
	tenantID := req.GetTenantId()
	tierID := req.GetTierId()
	billingEmail := req.GetBillingEmail()

	if tenantID == "" || tierID == "" || billingEmail == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id, tier_id, and billing_email are required")
	}

	userID := middleware.GetUserID(ctx)
	// Verify tier exists
	if !globalid.IsUUID(tierID) {
		return nil, status.Error(codes.NotFound, "billing tier not found")
	}
	tierExists, err := purserdb.New(s.db).ActiveBillingTierExists(ctx, tierID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to verify billing tier: %v", err)
	}
	if !tierExists {
		return nil, status.Error(codes.NotFound, "billing tier not found")
	}

	billingModel := req.GetBillingModel()
	if billingModel == "" {
		billingModel = "postpaid"
	}
	if billingModel != "postpaid" && billingModel != "prepaid" {
		return nil, status.Error(codes.InvalidArgument, "billing_model must be postpaid or prepaid")
	}
	featuresJSON, err := marshalBillingFeatures(req.GetCustomFeatures())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid custom_features: %v", err)
	}

	// Create subscription
	subUUID := uuid.New()
	subID := subUUID.String()
	now := time.Now()

	var trialEndsAt sql.NullTime
	if req.GetTrialEndsAt() != nil {
		trialEndsAt = sql.NullTime{Time: req.GetTrialEndsAt().AsTime(), Valid: true}
	}

	periodStart := now
	if req.GetBillingPeriodStart() != nil {
		periodStart = req.GetBillingPeriodStart().AsTime()
	} else {
		periodStart = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	}

	periodEnd := billing.NextMonthlyAnniversary(periodStart)
	if req.GetBillingPeriodEnd() != nil {
		periodEnd = req.GetBillingPeriodEnd().AsTime()
	}
	// The request carries no billing country, so the subscription starts in
	// the default presentment currency until billing details provide one.
	presentmentCurrency := billing.PresentmentCurrencyForCountry("")

	stage, txErr := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := purserdb.New(tx).InsertTenantSubscription(ctx, purserdb.InsertTenantSubscriptionParams{
			ID: subUUID, TenantID: tenantID, TierID: tierID,
			BillingEmail: sql.NullString{String: billingEmail, Valid: true}, BillingModel: billingModel,
			Now: now, TrialEndsAt: trialEndsAt,
			NextBillingDate:    sql.NullTime{Time: periodEnd, Valid: true},
			BillingPeriodStart: sql.NullTime{Time: periodStart, Valid: true},
			BillingPeriodEnd:   sql.NullTime{Time: periodEnd, Valid: true},
			PaymentMethod:      req.GetPaymentMethod(), CustomFeatures: featuresJSON,
			PresentmentCurrency: presentmentCurrency,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to create subscription: %v", err)
		}

		createdEvent, err := billingevents.New(tenantID, subID, &internalv1.SubscriptionCreated{
			SubscriptionId: subID, TierId: tierID, Status: "active",
		}, s.domainActor(ctx))
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "build subscription_created: %v", err)
		}
		if _, err := s.EnqueueBillingEventTx(ctx, tx, eventSubscriptionCreated, tenantID, userID, "subscription", subID, &ipcpb.BillingEvent{
			SubscriptionId: subID,
			Status:         "active",
			Provider:       req.GetPaymentMethod(),
		}, createdEvent); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue subscription_created: %v", err)
		}
		return nil
	})
	switch {
	case txErr == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "begin tx: %v", txErr)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "commit subscription create: %v", txErr)
	default:
		return nil, txErr
	}

	sub := &purserpb.TenantSubscription{
		Id:                    subID,
		TenantId:              tenantID,
		TierId:                tierID,
		Status:                "active",
		BillingEmail:          billingEmail,
		BillingModel:          billingModel,
		StartedAt:             timestamppb.New(now),
		BillingPeriodStart:    timestamppb.New(periodStart),
		BillingPeriodEnd:      timestamppb.New(periodEnd),
		CreatedAt:             timestamppb.New(now),
		UpdatedAt:             timestamppb.New(now),
		PresentmentCurrency:   presentmentCurrency,
		AutomaticPrepaidUsage: true,
	}
	if trialEndsAt.Valid {
		sub.TrialEndsAt = timestamppb.New(trialEndsAt.Time)
	}
	if req.GetPaymentMethod() != "" {
		pm := req.GetPaymentMethod()
		sub.PaymentMethod = &pm
	}
	if req.GetCustomFeatures() != nil {
		sub.CustomFeatures = req.GetCustomFeatures()
	}

	return sub, nil
}

// UpdateSubscription updates an existing subscription, including per-tenant
// pricing/entitlement overrides in purser.subscription_pricing_overrides and
// purser.subscription_entitlement_overrides. The header update and override
// writes commit in a single transaction so a partial failure cannot leave
// custom_features / tier / status touched while overrides rolled back.
// updatedSubscriptionFields lists the subscription fields an update request
// writes, by API name, for the internal billing.subscription_updated event.
// tier_id is absent: UpdateSubscription only accepts the current tier.
func updatedSubscriptionFields(req *purserpb.UpdateSubscriptionRequest) []string {
	var fields []string
	if req.BillingEmail != nil {
		fields = append(fields, "billing_email")
	}
	if req.PaymentMethod != nil {
		fields = append(fields, "payment_method")
	}
	if req.Status != nil {
		fields = append(fields, "status")
	}
	if req.BillingPeriodStart != nil {
		fields = append(fields, "billing_period_start")
	}
	if req.BillingPeriodEnd != nil {
		fields = append(fields, "billing_period_end")
	}
	if req.CustomFeatures != nil {
		fields = append(fields, "custom_features")
	}
	if req.GetClearPricingOverrides() || len(req.GetPricingOverrides()) > 0 {
		fields = append(fields, "pricing_overrides")
	}
	if req.GetClearEntitlementOverrides() || len(req.GetEntitlementOverrides()) > 0 {
		fields = append(fields, "entitlement_overrides")
	}
	return fields
}

func (s *PurserServer) UpdateSubscription(ctx context.Context, req *purserpb.UpdateSubscriptionRequest) (*purserpb.TenantSubscription, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if !middleware.IsServiceCall(ctx) && !ctxkeys.IsPlatformOperator(ctx) {
		callerTenant := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
		if callerTenant == "" || callerTenant != tenantID {
			return nil, status.Error(codes.PermissionDenied, "subscription tenant does not match authenticated tenant")
		}
		if req.GetCustomFeatures() != nil || len(req.GetPricingOverrides()) != 0 ||
			len(req.GetEntitlementOverrides()) != 0 || req.GetClearPricingOverrides() || req.GetClearEntitlementOverrides() {
			return nil, status.Error(codes.PermissionDenied, "custom subscription terms require platform operator access")
		}
		// Status, payment method and billing period are written by Purser's own
		// billing flows; a tenant who reaches Purser directly must not set them.
		if req.Status != nil || req.PaymentMethod != nil || req.BillingPeriodStart != nil || req.BillingPeriodEnd != nil {
			return nil, status.Error(codes.PermissionDenied, "subscription status, payment method and billing period require service or platform operator access")
		}
	}

	userID := middleware.GetUserID(ctx)

	// Tier changes go through ChangeBillingTier so cluster access is reconciled
	// and downgrades are deferred to period end. Accept the field only when it
	// matches the current tier_id (idempotent re-state from callers); reject
	// any mismatch.
	if req.TierId != nil && *req.TierId != "" {
		currentTierID, scanErr := purserdb.New(s.db).GetTenantSubscriptionTierID(ctx, tenantID)
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return nil, status.Error(codes.NotFound, "subscription not found")
			}
			return nil, status.Errorf(codes.Internal, "load current tier: %v", scanErr)
		}
		if *req.TierId != currentTierID {
			return nil, status.Error(codes.FailedPrecondition, "tier_id changes go through ChangeBillingTier")
		}
	}

	update := purserdb.UpdateTenantSubscriptionFieldsParams{
		CustomFeatures: json.RawMessage("{}"), TenantID: tenantID,
	}
	if req.BillingEmail != nil {
		update.SetBillingEmail = true
		update.BillingEmail = *req.BillingEmail
	}
	if req.PaymentMethod != nil {
		update.SetPaymentMethod = true
		update.PaymentMethod = *req.PaymentMethod
	}
	if req.Status != nil {
		update.SetStatus = true
		update.Status = *req.Status
	}
	if req.BillingPeriodStart != nil {
		update.SetBillingPeriodStart = true
		update.BillingPeriodStart = sql.NullTime{Time: req.BillingPeriodStart.AsTime(), Valid: true}
	}
	if req.BillingPeriodEnd != nil {
		update.SetBillingPeriodEnd = true
		update.BillingPeriodEnd = sql.NullTime{Time: req.BillingPeriodEnd.AsTime(), Valid: true}
	}

	if req.CustomFeatures != nil {
		featuresJSON, err := marshalBillingFeatures(req.CustomFeatures)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid custom_features: %v", err)
		}
		update.SetCustomFeatures = true
		update.CustomFeatures = featuresJSON
	}

	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := purserdb.New(tx).UpdateTenantSubscriptionFields(ctx, update)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to update subscription: %v", err)
		}
		if rows == 0 {
			return status.Error(codes.NotFound, "subscription not found")
		}
		if overrideErr := s.applySubscriptionOverridesTx(ctx, tx, tenantID, req); overrideErr != nil {
			return overrideErr
		}

		if eventState, scanErr := purserdb.New(tx).GetUpdatedSubscriptionEventState(ctx, tenantID); scanErr == nil {
			updatedSubID := eventState.ID.String()
			updatedEvent, buildErr := billingevents.New(tenantID, updatedSubID, &internalv1.SubscriptionUpdated{
				SubscriptionId: updatedSubID, TierId: eventState.TierID, Status: eventState.Status,
				ChangedFields: updatedSubscriptionFields(req), Reason: strings.TrimSpace(req.GetReason()),
			}, s.domainActor(ctx))
			if buildErr != nil {
				return txStatusErrorf(buildErr, codes.Internal, "build subscription_updated: %v", buildErr)
			}
			if _, enqErr := s.EnqueueBillingEventTx(ctx, tx, eventSubscriptionUpdated, tenantID, userID, "subscription", updatedSubID, &ipcpb.BillingEvent{
				SubscriptionId: updatedSubID,
				Status:         eventState.Status,
				Provider:       eventState.PaymentMethod,
			}, updatedEvent); enqErr != nil {
				return txStatusErrorf(enqErr, codes.Internal, "enqueue subscription_updated: %v", enqErr)
			}
		}
		return nil
	})
	switch {
	case err == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "begin tx: %v", err)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "commit subscription update: %v", err)
	default:
		return nil, err
	}

	// Runtime policy changes need the same immediate cache refresh as tier changes.
	// The subscription write also queues durable authority convergence in its trigger.
	if (req.TierId != nil || req.Status != nil || req.CustomFeatures != nil || req.GetClearEntitlementOverrides() || len(req.GetEntitlementOverrides()) > 0 || req.GetClearPricingOverrides() || len(req.GetPricingOverrides()) > 0) && s.commodoreClient != nil {
		invalidateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, invErr := s.commodoreClient.InvalidateTenantCache(invalidateCtx, tenantID, "subscription_terms_changed"); invErr != nil {
			s.logger.WithError(invErr).WithField("tenant_id", tenantID).Warn("Subscription policy cache refresh pending")
		}
	}

	// Return updated subscription
	resp, err := s.GetSubscription(ctx, &purserpb.GetSubscriptionRequest{TenantId: tenantID})
	if err != nil {
		return nil, err
	}
	return resp.Subscription, nil
}

// applySubscriptionOverridesTx upserts per-tenant pricing/entitlement overrides
// from an UpdateSubscriptionRequest inside an existing transaction so the
// header update and override writes commit together. Pricing rules and
// entitlement keys are replaced wholesale when the request supplies them;
// ClearPricingOverrides / ClearEntitlementOverrides delete all rows for the
// subscription. Supplying both a clear flag and rows is treated as
// "clear, then insert".
func (s *PurserServer) applySubscriptionOverridesTx(ctx context.Context, tx *sql.Tx, tenantID string, req *purserpb.UpdateSubscriptionRequest) error {
	if !req.GetClearPricingOverrides() && len(req.GetPricingOverrides()) == 0 &&
		!req.GetClearEntitlementOverrides() && len(req.GetEntitlementOverrides()) == 0 {
		return nil
	}

	queries := purserdb.New(tx)
	subscriptionID, err := queries.GetActiveSubscriptionID(ctx, tenantID)
	if err != nil {
		return txStatusErrorf(err, codes.Internal, "lookup subscription id: %v", err)
	}

	if req.GetClearPricingOverrides() || len(req.GetPricingOverrides()) > 0 {
		if err := queries.DeleteSubscriptionPricingOverrides(ctx, subscriptionID); err != nil {
			return txStatusErrorf(err, codes.Internal, "clear pricing overrides: %v", err)
		}
		for _, rule := range req.GetPricingOverrides() {
			if err := validatePricingOverrideRule(rule); err != nil {
				return status.Errorf(codes.InvalidArgument, "invalid pricing override %q: %v", rule.GetMeter(), err)
			}
			currency := normalizeOverrideCurrency(rule.GetCurrency())
			if err := queries.UpsertSubscriptionPricingOverride(ctx, purserdb.UpsertSubscriptionPricingOverrideParams{
				SubscriptionID: subscriptionID, Meter: rule.GetMeter(), Model: rule.GetModel(), Currency: currency,
				IncludedQuantity: rule.GetIncludedQuantity(), UnitPrice: rule.GetUnitPrice(), Config: rule.GetConfigJson(),
			}); err != nil {
				return txStatusErrorf(err, codes.Internal, "upsert pricing override %q: %v", rule.GetMeter(), err)
			}
		}
	}

	if req.GetCheckEntitlementOverrides() {
		rows, err := queries.ListSubscriptionEntitlementOverrides(ctx, subscriptionID.String())
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "read entitlement review: %v", err)
		}
		current := make(map[string]string, len(rows))
		for _, row := range rows {
			current[row.Key] = row.Value
		}
		if !maps.Equal(current, req.GetExpectedEntitlementOverrides()) {
			return billingStatusWithMessage(codes.Aborted, "ENTITLEMENTS_CHANGED", "Subscription entitlements changed since review. Reload before applying.").Err()
		}
	}
	if req.GetClearEntitlementOverrides() || len(req.GetEntitlementOverrides()) > 0 {
		if err := queries.DeleteSubscriptionEntitlementOverrides(ctx, subscriptionID); err != nil {
			return txStatusErrorf(err, codes.Internal, "clear entitlement overrides: %v", err)
		}
		for k, v := range req.GetEntitlementOverrides() {
			if k == "" {
				return status.Error(codes.InvalidArgument, "entitlement override key is required")
			}
			if err := validateEntitlementOverride(k, v); err != nil {
				return billingStatusWithMessage(codes.InvalidArgument, "INVALID_ENTITLEMENT", fmt.Sprintf("Entitlement %q: %v", k, err)).Err()
			}
			if err := queries.UpsertSubscriptionEntitlementOverride(ctx, purserdb.UpsertSubscriptionEntitlementOverrideParams{
				SubscriptionID: subscriptionID, Key: k, Value: json.RawMessage(v),
			}); err != nil {
				return txStatusErrorf(err, codes.Internal, "upsert entitlement override %q: %v", k, err)
			}
		}
	}
	return nil
}

func validatePricingOverrideRule(rule *purserpb.PricingRule) error {
	if rule == nil {
		return errors.New("rule is nil")
	}
	if !rating.ValidMeter(rating.Meter(rule.GetMeter())) {
		return fmt.Errorf("invalid meter %q", rule.GetMeter())
	}
	if rule.GetModel() != "" && !rating.ValidModel(rating.Model(rule.GetModel())) {
		return fmt.Errorf("unsupported model %q", rule.GetModel())
	}
	if currency := normalizeOverrideCurrency(rule.GetCurrency()); currency != "" {
		if len(currency) != 3 {
			return fmt.Errorf("currency %q must be a 3-letter code", rule.GetCurrency())
		}
		for _, ch := range currency {
			if ch < 'A' || ch > 'Z' {
				return fmt.Errorf("currency %q must use letters only", rule.GetCurrency())
			}
		}
	}
	included := decimal.Zero
	if rule.GetIncludedQuantity() != "" {
		d, err := decimal.NewFromString(rule.GetIncludedQuantity())
		if err != nil {
			return fmt.Errorf("included_quantity %q: %w", rule.GetIncludedQuantity(), err)
		}
		if d.IsNegative() {
			return fmt.Errorf("included_quantity cannot be negative")
		}
		included = d
	}
	unitPrice := decimal.Zero
	if rule.GetUnitPrice() != "" {
		d, err := decimal.NewFromString(rule.GetUnitPrice())
		if err != nil {
			return fmt.Errorf("unit_price %q: %w", rule.GetUnitPrice(), err)
		}
		if d.IsNegative() {
			return fmt.Errorf("unit_price cannot be negative")
		}
		unitPrice = d
	}
	config := rule.GetConfigJson()
	if config == "" {
		config = "{}"
	}
	if !json.Valid([]byte(config)) {
		return fmt.Errorf("config_json must be valid JSON")
	}
	var cfg map[string]any
	if config != "{}" {
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			return fmt.Errorf("config_json must be a JSON object: %w", err)
		}
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	if rule.GetModel() != "" {
		if err := rating.ValidateRuleShape(rating.Rule{
			Meter:            rating.Meter(rule.GetMeter()),
			Model:            rating.Model(rule.GetModel()),
			IncludedQuantity: included,
			UnitPrice:        unitPrice,
			Config:           cfg,
		}); err != nil {
			return err
		}
	}
	return nil
}

func normalizeOverrideCurrency(currency string) string {
	return strings.ToUpper(strings.TrimSpace(currency))
}

// ============================================================================
// INVOICE SERVICE
// ============================================================================

// GetInvoice returns a specific invoice with tenant isolation
func (s *PurserServer) GetInvoice(ctx context.Context, req *purserpb.GetInvoiceRequest) (*purserpb.GetInvoiceResponse, error) {
	invoiceID := req.GetInvoiceId()
	if invoiceID == "" {
		return nil, status.Error(codes.InvalidArgument, "invoice_id required")
	}

	ctxTenantID := middleware.GetTenantID(ctx)
	isServiceCall := middleware.IsServiceCall(ctx)
	if !isServiceCall && ctxTenantID == "" {
		return nil, status.Error(codes.PermissionDenied, "tenant context required")
	}
	if !globalid.IsUUID(invoiceID) {
		return nil, status.Error(codes.NotFound, "invoice not found")
	}

	row, err := purserdb.New(s.db).GetInvoiceForCaller(ctx, purserdb.GetInvoiceForCallerParams{
		InvoiceID:     invoiceID,
		EnforceTenant: !isServiceCall,
		TenantID:      ctxTenantID,
	})

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "invoice not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	invoice := purserpb.Invoice{
		Id: row.ID, TenantId: row.TenantID, Amount: row.Amount,
		BaseAmount: row.BaseAmount, MeteredAmount: row.MeteredAmount,
		PrepaidCreditApplied: row.PrepaidCreditApplied, Currency: row.Currency,
		Status: row.Status, DueDate: timestamppb.New(row.DueDate),
		CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		GrossMeteredAmount: row.GrossMeteredAmount,
	}
	invoicePresentment(&invoice, row.PresentmentAmountCents, row.PresentmentCurrency, row.PresentmentUnitsPerEur, row.PresentmentReferenceDate, row.FinalizedAt)
	if row.PaidAt.Valid {
		invoice.PaidAt = timestamppb.New(row.PaidAt.Time)
	}
	if row.PeriodStart.Valid {
		invoice.PeriodStart = timestamppb.New(row.PeriodStart.Time)
	}
	if row.PeriodEnd.Valid {
		invoice.PeriodEnd = timestamppb.New(row.PeriodEnd.Time)
	}

	// Convert usage_details JSONB to protobuf Struct.
	if len(row.UsageDetails) > 0 {
		var detailsMap map[string]any
		if json.Unmarshal(row.UsageDetails, &detailsMap) == nil {
			invoice.UsageDetails = mapToProtoStruct(detailsMap)
		}
	}
	lineItems, lineErr := s.loadInvoiceLineItems(ctx, invoice.Id, invoice.TenantId)
	if lineErr != nil {
		return nil, status.Errorf(codes.Internal, "%v", lineErr)
	}
	invoice.LineItems = lineItems

	// Get tier info. NotFound is tolerated (tier may have been removed since
	// the invoice was issued); other errors fail loud — a broken normalized
	// pricing-rules table must not return a partial invoice with nil tier.
	var tier *purserpb.BillingTier
	if row.TierID != "" {
		tierResp, tierErr := s.GetBillingTier(ctx, &purserpb.GetBillingTierRequest{TierId: row.TierID})
		switch {
		case tierErr == nil:
			tier = tierResp
		case status.Code(tierErr) == codes.NotFound:
			// leave tier nil
		default:
			return nil, tierErr
		}
	}

	return &purserpb.GetInvoiceResponse{
		Invoice: &invoice,
		Tier:    tier,
	}, nil
}

// ListInvoices returns invoices for a tenant
func (s *PurserServer) ListInvoices(ctx context.Context, req *purserpb.ListInvoicesRequest) (*purserpb.ListInvoicesResponse, error) {
	tenantID, err := middleware.OwnTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}

	// Parse bidirectional pagination
	params, err := pagination.ParseUUID(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", err)
	}

	statusFilter := ""
	if req.Status != nil {
		statusFilter = strings.TrimSpace(*req.Status)
	}
	cursorAt := sql.NullTime{}
	cursorID := uuid.Nil.String()
	if params.Cursor != nil {
		cursorAt = sql.NullTime{Time: params.Cursor.Timestamp, Valid: true}
		cursorID = params.Cursor.ID
	}
	rows, err := purserdb.New(s.db).ListInvoicesForTenant(ctx, purserdb.ListInvoicesForTenantParams{
		TenantID: tenantID, FilterStatus: statusFilter != "", Status: statusFilter,
		HasCursor: params.Cursor != nil, Backward: params.Direction == pagination.Backward,
		CursorAt: cursorAt, CursorID: cursorID, ResultLimit: int32(params.Limit + 1),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}
	invoices := make([]*purserpb.Invoice, 0, len(rows))
	for _, row := range rows {
		inv := purserpb.Invoice{
			Id: row.ID, TenantId: row.TenantID, Amount: row.Amount,
			BaseAmount: row.BaseAmount, MeteredAmount: row.MeteredAmount,
			PrepaidCreditApplied: row.PrepaidCreditApplied, Currency: row.Currency,
			Status: row.Status, DueDate: timestamppb.New(row.DueDate),
			CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
			GrossMeteredAmount: row.GrossMeteredAmount,
		}
		invoicePresentment(&inv, row.PresentmentAmountCents, row.PresentmentCurrency, row.PresentmentUnitsPerEur, row.PresentmentReferenceDate, row.FinalizedAt)
		if row.PaidAt.Valid {
			inv.PaidAt = timestamppb.New(row.PaidAt.Time)
		}
		if row.PeriodStart.Valid {
			inv.PeriodStart = timestamppb.New(row.PeriodStart.Time)
		}
		if row.PeriodEnd.Valid {
			inv.PeriodEnd = timestamppb.New(row.PeriodEnd.Time)
		}
		// Convert usage_details JSONB to protobuf Struct.
		if len(row.UsageDetails) > 0 {
			var details map[string]any
			if json.Unmarshal(row.UsageDetails, &details) == nil {
				inv.UsageDetails = mapToProtoStruct(details)
			}
		}
		lineItems, lineErr := s.loadInvoiceLineItems(ctx, inv.Id, inv.TenantId)
		if lineErr != nil {
			return nil, status.Errorf(codes.Internal, "%v", lineErr)
		}
		inv.LineItems = lineItems
		invoices = append(invoices, &inv)
	}

	// Determine pagination info
	resultsLen := len(invoices)
	if resultsLen > params.Limit {
		invoices = invoices[:params.Limit]
	}

	// Reverse results for backward pagination to maintain consistent order
	if params.Direction == pagination.Backward {
		slices.Reverse(invoices)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(invoices) > 0 {
		first := invoices[0]
		last := invoices[len(invoices)-1]
		startTime := first.CreatedAt.AsTime()
		if first.PeriodStart != nil {
			startTime = first.PeriodStart.AsTime()
		}
		endTime := last.CreatedAt.AsTime()
		if last.PeriodStart != nil {
			endTime = last.PeriodStart.AsTime()
		}
		startCursor = pagination.EncodeCursor(startTime, first.Id)
		endCursor = pagination.EncodeCursor(endTime, last.Id)
	}

	resp := &purserpb.ListInvoicesResponse{
		Invoices:   invoices,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, int32(len(invoices)), startCursor, endCursor),
	}

	return resp, nil
}

// ============================================================================
// PAYMENT SERVICE
// ============================================================================

type cryptoPaymentQuoteDetails struct {
	WalletAddress           string
	ExpectedAmountBaseUnits string
	ExpectedAmountToken     string
	QuotedPriceUSD          string
	QuoteSource             string
	AssetSymbol             string
	Network                 string
	QuotedAt                time.Time
	ExpiresAt               time.Time
}

type cryptoPaymentPlan struct {
	Params            handlers.DepositAddressParams
	ExpectedBaseUnits *big.Int
	TokenDecimals     int32
	NetworkName       string
	Asset             string
}

// GetPayment returns a tenant-owned invoice payment. Service callers may read
// across tenants; user callers are always constrained by authenticated context.
func (s *PurserServer) GetPayment(ctx context.Context, req *purserpb.GetPaymentRequest) (*purserpb.Payment, error) {
	paymentID := req.GetPaymentId()
	if paymentID == "" {
		return nil, status.Error(codes.InvalidArgument, "payment_id required")
	}
	ctxTenantID := middleware.GetTenantID(ctx)
	isServiceCall := middleware.IsServiceCall(ctx)
	if !isServiceCall && ctxTenantID == "" {
		return nil, status.Error(codes.PermissionDenied, "tenant context required")
	}
	if !globalid.IsUUID(paymentID) {
		return nil, status.Error(codes.NotFound, "payment not found")
	}

	row, err := purserdb.New(s.db).GetInvoicePaymentForCaller(ctx, purserdb.GetInvoicePaymentForCallerParams{
		PaymentID: paymentID, EnforceTenant: !isServiceCall, TenantID: ctxTenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "payment not found")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get payment: %v", err)
	}
	payment := &purserpb.Payment{
		Id: row.ID, InvoiceId: row.InvoiceID, Method: row.Method,
		Amount: row.Amount, Currency: row.Currency, Status: row.Status,
		CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		Fx: fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate),
	}
	if row.TxID.Valid {
		payment.TxId = row.TxID.String
	}
	if row.ConfirmedAt.Valid {
		payment.ConfirmedAt = timestamppb.New(row.ConfirmedAt.Time)
	}
	return payment, nil
}

// ListPayments returns tenant-owned invoice payments with keyset pagination.
func (s *PurserServer) ListPayments(ctx context.Context, req *purserpb.ListPaymentsRequest) (*purserpb.ListPaymentsResponse, error) {
	tenantID, err := middleware.OwnTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	params, parseErr := pagination.ParseUUID(req.GetPagination())
	if parseErr != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", parseErr)
	}

	invoiceFilter, statusFilter, methodFilter := "", "", ""
	if req.InvoiceId != nil {
		invoiceFilter = strings.TrimSpace(*req.InvoiceId)
	}
	if req.Status != nil {
		statusFilter = strings.TrimSpace(*req.Status)
	}
	if req.Method != nil {
		methodFilter = strings.TrimSpace(*req.Method)
	}
	if invoiceFilter != "" && !globalid.IsUUID(invoiceFilter) {
		return &purserpb.ListPaymentsResponse{
			Payments:   []*purserpb.Payment{},
			Pagination: pagination.BuildResponse(0, params.Limit, params.Direction, 0, "", ""),
		}, nil
	}
	queries := purserdb.New(s.db)
	filterParams := purserdb.CountInvoicePaymentsForTenantParams{
		TenantID: tenantID, FilterInvoice: invoiceFilter != "", InvoiceID: invoiceFilter,
		FilterStatus: statusFilter != "", Status: statusFilter,
		FilterMethod: methodFilter != "", Method: methodFilter,
	}
	totalRows, countErr := queries.CountInvoicePaymentsForTenant(ctx, filterParams)
	if countErr != nil {
		return nil, status.Errorf(codes.Internal, "count payments: %v", countErr)
	}
	totalCount := int32(totalRows)
	if totalRows > int64(^uint32(0)>>1) {
		totalCount = int32(^uint32(0) >> 1)
	}
	cursorAt := sql.NullTime{}
	cursorID := uuid.Nil.String()
	if params.Cursor != nil {
		cursorAt = sql.NullTime{Time: params.Cursor.Timestamp, Valid: true}
		cursorID = params.Cursor.ID
	}
	rows, err := queries.ListInvoicePaymentsForTenant(ctx, purserdb.ListInvoicePaymentsForTenantParams{
		TenantID: tenantID, FilterInvoice: invoiceFilter != "", InvoiceID: invoiceFilter,
		FilterStatus: statusFilter != "", Status: statusFilter,
		FilterMethod: methodFilter != "", Method: methodFilter,
		HasCursor: params.Cursor != nil, Backward: params.Direction == pagination.Backward,
		CursorAt: cursorAt, CursorID: cursorID, ResultLimit: int32(params.Limit + 1),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list payments: %v", err)
	}
	payments := make([]*purserpb.Payment, 0, params.Limit+1)
	for _, row := range rows {
		payment := &purserpb.Payment{
			Id: row.ID, InvoiceId: row.InvoiceID, Method: row.Method,
			Amount: row.Amount, Currency: row.Currency, Status: row.Status,
			CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
			Fx: fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate),
		}
		if row.TxID.Valid {
			payment.TxId = row.TxID.String
		}
		if row.ConfirmedAt.Valid {
			payment.ConfirmedAt = timestamppb.New(row.ConfirmedAt.Time)
		}
		payments = append(payments, payment)
	}
	resultsLen := len(payments)
	if resultsLen > params.Limit {
		payments = payments[:params.Limit]
	}
	if params.Direction == pagination.Backward {
		slices.Reverse(payments)
	}
	var startCursor, endCursor string
	if len(payments) > 0 {
		first := payments[0]
		last := payments[len(payments)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.Id)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.Id)
	}
	return &purserpb.ListPaymentsResponse{
		Payments: payments,
		Pagination: pagination.BuildResponse(
			resultsLen, params.Limit, params.Direction, totalCount, startCursor, endCursor,
		),
	}, nil
}

func (d cryptoPaymentQuoteDetails) apply(resp *purserpb.PaymentResponse) {
	resp.WalletAddress = d.WalletAddress
	resp.ExpectedAmountBaseUnits = d.ExpectedAmountBaseUnits
	resp.ExpectedAmountToken = d.ExpectedAmountToken
	resp.QuotedPriceUsd = d.QuotedPriceUSD
	resp.QuoteSource = d.QuoteSource
	resp.AssetSymbol = d.AssetSymbol
	resp.Network = d.Network
	resp.QuotedAt = timestamppb.New(d.QuotedAt)
	resp.ExpiresAt = timestamppb.New(d.ExpiresAt)
}

// errDepositQuoteNeeded ends a payment transaction that needs the price of the
// invoice's balance.
var errDepositQuoteNeeded = errors.New("deposit quote needed")

// depositQuoteAttempts bounds how often a payment follows a changing balance.
const depositQuoteAttempts = 3

// CreatePayment initiates a payment for an invoice with tenant isolation
func (s *PurserServer) CreatePayment(ctx context.Context, req *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
	invoiceID := req.GetInvoiceId()
	method := strings.ToLower(req.GetMethod())

	if invoiceID == "" || method == "" {
		return nil, status.Error(codes.InvalidArgument, "invoice_id and method are required")
	}

	userID := middleware.GetUserID(ctx)
	ctxTenantID := middleware.GetTenantID(ctx)
	if ctxTenantID == "" {
		return nil, status.Error(codes.PermissionDenied, "tenant context required")
	}

	// Validate payment method is available
	availableMethods := s.getAvailablePaymentMethods(ctx)
	if !slices.Contains(availableMethods, method) {
		return nil, status.Errorf(codes.InvalidArgument, "payment method %s not available", method)
	}

	if !globalid.IsUUID(invoiceID) {
		return nil, status.Error(codes.NotFound, "invoice not found or not payable")
	}
	if err := s.expireStaleInvoicePayments(ctx, invoiceID, ctxTenantID); err != nil {
		if _, isStatus := status.FromError(err); isStatus {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "expire stale invoice payments: %v", err)
	}

	var (
		balance   *invoiceBalance
		existing  *activeInvoicePayment
		paymentID string
		resp      *purserpb.PaymentResponse
		paymentFX *fx.Record
		// A deposit quote needs the chain's price, which is read outside the transaction: it holds the invoice's
		// payment lock. The transaction names the balance to price, and starts again when that is not the quoted one.
		quotedPlan           *cryptoPaymentPlan
		quotedPlanKey        string
		wantedKey            string
		createdAt, expiresAt time.Time
	)
	createPayment := func(dbTx *sql.Tx) error {
		existing = nil
		paymentFX = nil
		if err := lockInvoicePaymentTx(ctx, dbTx, invoiceID); err != nil {
			return txStatusErrorf(err, codes.Internal, "lock payment creation: %v", err)
		}
		var err error
		balance, err = loadInvoiceBalanceTx(ctx, dbTx, invoiceID, ctxTenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "invoice not found or not payable")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "load invoice balance: %v", err)
		}

		active, err := loadActiveInvoicePaymentTx(ctx, dbTx, invoiceID, ctxTenantID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return txStatusErrorf(err, codes.Internal, "load pending invoice payment: %v", err)
		}
		if err == nil {
			if active.ActiveCount != 1 {
				return status.Error(codes.FailedPrecondition, "invoice has multiple pending payments and requires reconciliation")
			}
			if active.Method != method {
				return status.Errorf(codes.FailedPrecondition, "invoice already has a pending %s payment", active.Method)
			}
			if !active.Amount.Equal(balance.AmountDue) {
				return status.Error(codes.FailedPrecondition, "pending payment no longer matches the invoice balance")
			}
			existing = active
			return nil
		}

		if !balance.AmountDue.IsPositive() {
			return status.Error(codes.FailedPrecondition, "invoice has no outstanding balance")
		}

		paymentID = uuid.New().String()
		createdAt = time.Now()
		expiresAt = createdAt.Add(30 * time.Minute)
		var txID string
		invoiceFX, invoiceFXErr := handlers.InvoicePaymentFX(ctx, dbTx, ctxTenantID, invoiceID, balance.Currency, balance.AmountDueMinor)
		if invoiceFXErr != nil {
			return txStatusErrorf(invoiceFXErr, codes.Internal, "record payment in EUR: %v", invoiceFXErr)
		}
		paymentFX = &invoiceFX
		resp = &purserpb.PaymentResponse{
			Id:        paymentID,
			Amount:    decimalFloat(balance.AmountDue),
			Currency:  balance.Currency,
			Status:    "pending",
			Method:    method,
			ExpiresAt: timestamppb.New(expiresAt),
			CreatedAt: timestamppb.New(createdAt),
		}

		if asset, ok := strings.CutPrefix(method, "crypto_"); ok {
			wantedKey = strings.ToUpper(asset) + "|" + strconv.FormatInt(balance.AmountDueMinor, 10) + "|" + balance.Currency
			if quotedPlan == nil || quotedPlanKey != wantedKey {
				return errDepositQuoteNeeded
			}
			plan := *quotedPlan
			plan.Params.ExpiresAt = expiresAt
			plan.Params.Quote.FX = invoiceFX
			details, walletErr := s.createCryptoPaymentTx(ctx, dbTx, &plan)
			if walletErr != nil {
				return txStatusErrorf(walletErr, codes.Internal, "create crypto payment: %v", walletErr)
			}
			details.apply(resp)
			txID = details.WalletAddress
		}

		resp.Fx = fxRecordProto(*paymentFX)
		if err = purserdb.New(dbTx).CreatePendingInvoicePayment(ctx, purserdb.CreatePendingInvoicePaymentParams{
			PaymentID:           paymentID,
			InvoiceID:           invoiceID,
			Method:              method,
			Amount:              balance.AmountDue.StringFixed(2),
			Currency:            balance.Currency,
			TxID:                txID,
			CreatedAt:           sql.NullTime{Time: createdAt, Valid: true},
			OriginalAmountCents: paymentFX.OriginalMinor,
			EurAmountCents:      paymentFX.EURMinor,
			FxUnitsPerEur:       paymentFX.UnitsText(),
			FxSource:            paymentFX.Source,
			FxReferenceDate:     paymentFX.ReferenceDate,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "store pending payment: %v", err)
		}
		paymentEvent, buildErr := billingevents.New(ctxTenantID, paymentID, &internalv1.PaymentCreated{
			PaymentId: paymentID, InvoiceId: invoiceID,
			Amount: billingevents.EUR(paymentFX.EURMinor), Provider: paymentProviderName(method),
		}, s.domainActor(ctx))
		if buildErr != nil {
			return txStatusErrorf(buildErr, codes.Internal, "build payment_created: %v", buildErr)
		}
		if _, err = s.EnqueueBillingEventTx(ctx, dbTx, eventPaymentCreated, ctxTenantID, userID, "payment", paymentID, &ipcpb.BillingEvent{
			PaymentId: paymentID,
			InvoiceId: invoiceID,
			Amount:    decimalFloat(balance.AmountDue),
			Currency:  balance.Currency,
			Provider:  method,
			Status:    "pending",
		}, paymentEvent); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue payment_created: %v", err)
		}
		return nil
	}
	stage, err := runRetryableTx(ctx, s.db, createPayment)
	for quotes := 0; errors.Is(err, errDepositQuoteNeeded); quotes++ {
		if quotes == depositQuoteAttempts {
			return nil, status.Error(codes.Aborted, "the invoice balance keeps changing; retry the payment")
		}
		plan, planErr := s.prepareCryptoPayment(ctx, invoiceID, ctxTenantID, strings.ToUpper(strings.TrimPrefix(method, "crypto_")), balance.AmountDueMinor, balance.Currency, expiresAt)
		if planErr != nil {
			if errors.Is(planErr, fx.ErrUnavailable) {
				return nil, fxStatus(planErr)
			}
			return nil, status.Errorf(codes.Internal, "prepare crypto payment: %v", planErr)
		}
		quotedPlan, quotedPlanKey = plan, wantedKey
		stage, err = runRetryableTx(ctx, s.db, createPayment)
	}
	switch {
	case err == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "begin payment transaction: %v", err)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "commit payment transaction: %v", err)
	default:
		return nil, err
	}
	if existing != nil {
		return s.resumeInvoicePayment(ctx, req, balance, existing)
	}

	if method == "card" {
		if err = s.openCardCheckout(ctx, balance, paymentID, balance.AmountDue, balance.Currency, req.GetReturnUrl(), resp); err != nil {
			return nil, err
		}
	}

	s.logger.WithFields(logging.Fields{
		"payment_id": paymentID,
		"invoice_id": invoiceID,
		"tenant_id":  ctxTenantID,
		"method":     method,
		"amount":     balance.AmountDue.StringFixed(2),
	}).Info("Payment created successfully via gRPC")

	return resp, nil
}

// getAvailablePaymentMethods returns list of configured payment methods
func (s *PurserServer) getAvailablePaymentMethods(ctx context.Context) []string {
	methods := []string{}

	if _, err := configuredInvoiceCardProvider(); err == nil {
		methods = append(methods, "card")
	}

	if s.cryptoDepositConfiguration(ctx) != nil {
		return methods
	}
	ready := map[string]bool{}
	for _, offer := range []struct{ method, asset string }{{"crypto_eth", "ETH"}, {"crypto_usdc", "USDC"}} {
		network := defaultNetworkForAsset(offer.asset)
		if _, checked := ready[network]; !checked {
			err := s.cryptoNetworkReadiness(ctx, network)
			if err != nil {
				s.logger.WithError(err).WithField("network", network).Warn("Crypto payments are not offered while their network is not ready")
			}
			ready[network] = err == nil
		}
		if ready[network] {
			methods = append(methods, offer.method)
		}
	}

	return methods
}

func (s *PurserServer) hasHDWalletXpub(ctx context.Context) bool {
	xpub, err := purserdb.New(s.db).GetHDWalletXpub(ctx)
	if err != nil {
		s.logger.WithError(err).Debug("Failed to read hd_wallet_state")
		return false
	}
	return strings.TrimSpace(xpub) != ""
}

// cryptoDepositReadiness reports why a new deposit on the network cannot be
// taken. The state of other networks does not matter to it.
func (s *PurserServer) cryptoDepositReadiness(ctx context.Context, network string) error {
	if err := s.cryptoDepositConfiguration(ctx); err != nil {
		return err
	}
	return s.cryptoNetworkReadiness(ctx, network)
}

// cryptoDepositConfiguration checks what every crypto deposit depends on.
func (s *PurserServer) cryptoDepositConfiguration(ctx context.Context) error {
	rt := appconfig.Runtime()
	if !rt.CryptoDepositsEnabled {
		return fmt.Errorf("new crypto deposits are temporarily disabled")
	}
	if !s.hasHDWalletXpub(ctx) {
		return fmt.Errorf("HD wallet xpub is not initialized")
	}
	if rt.IsProduction() {
		if rt.SupplierName == "" ||
			rt.SupplierAddress == "" ||
			rt.SupplierVATNumber == "" ||
			rt.SupplierRegistrationNumber == "" ||
			len(countries.Normalize(rt.SupplierCountry)) != 2 {
			return fmt.Errorf("complete supplier invoice configuration is required")
		}
	}
	return nil
}

// cryptoNetworkReadiness checks what a deposit on one network depends on: an
// endpoint, custody of what it receives, and a scan that sees it arrive.
func (s *PurserServer) cryptoNetworkReadiness(ctx context.Context, name string) error {
	network, ok := handlers.Networks[name]
	if !ok {
		return fmt.Errorf("unknown network %q", name)
	}
	if network.GetRPCEndpointWithDefault() == "" {
		return fmt.Errorf("%s is required", network.RPCEndpointEnv)
	}
	if err := handlers.ValidateCryptoScannerStart(network.Name); err != nil {
		return err
	}
	if !appconfig.Runtime().IsProduction() {
		return nil
	}
	for _, asset := range []string{"ETH", "USDC"} {
		if err := handlers.ValidateCryptoCustodyNetwork(ctx, s.rpcClient, network, asset); err != nil {
			return err
		}
	}
	readiness, err := purserdb.New(s.db).GetCryptoScannerReadiness(ctx, network.Name)
	if err != nil {
		return fmt.Errorf("crypto scanner for %s has no readiness state: %w", network.Name, err)
	}
	if err := handlers.CryptoScannerReadinessError(readiness.ScannedAt, readiness.LastError, readiness.LagBlocks, time.Now()); err != nil {
		return fmt.Errorf("crypto scanner for %s %w", network.Name, err)
	}
	return nil
}

// paymentProviderName is the payment rail of an invoice payment method as
// billing.payment_created records it: the configured card provider for card
// payments, crypto for every crypto asset, and the method itself otherwise.
func paymentProviderName(method string) string {
	switch {
	case method == "card":
		if provider, err := configuredInvoiceCardProvider(); err == nil {
			return string(provider)
		}
		return method
	case strings.HasPrefix(method, "crypto_"):
		return "crypto"
	default:
		return method
	}
}

func configuredInvoiceCardProvider() (handlers.CheckoutProvider, error) {
	rt := appconfig.Runtime()
	webappReady := rt.WebAppURL != ""
	stripeReady := webappReady && rt.StripeSecretKey != "" && rt.StripeWebhookSecret != ""
	mollieReady := webappReady && rt.GatewayPublicURL != "" && rt.MollieAPIKey != ""

	switch strings.ToLower(rt.PaymentCardProvider) {
	case "stripe":
		if !stripeReady {
			return "", fmt.Errorf("stripe invoice payments require STRIPE_SECRET_KEY, STRIPE_WEBHOOK_SECRET, and WEBAPP_PUBLIC_URL")
		}
		return handlers.ProviderStripe, nil
	case "mollie":
		if !mollieReady {
			return "", fmt.Errorf("mollie invoice payments require MOLLIE_API_KEY, GATEWAY_PUBLIC_URL, and WEBAPP_PUBLIC_URL")
		}
		return handlers.ProviderMollie, nil
	case "":
	default:
		return "", fmt.Errorf("PAYMENT_CARD_PROVIDER must be stripe or mollie")
	}

	if stripeReady == mollieReady {
		if stripeReady {
			return "", fmt.Errorf("PAYMENT_CARD_PROVIDER is required when Stripe and Mollie are both configured")
		}
		return "", fmt.Errorf("no card payment provider is fully configured")
	}
	if stripeReady {
		return handlers.ProviderStripe, nil
	}
	return handlers.ProviderMollie, nil
}

func (s *PurserServer) createCardInvoiceCheckout(ctx context.Context, paymentID, invoiceID, tenantID string, amount decimal.Decimal, currency, requestedReturnURL string) (string, string, error) {
	provider, err := configuredInvoiceCardProvider()
	if err != nil {
		return "", "", err
	}
	amountCents, err := invoiceAmountMinorUnits(amount, currency)
	if err != nil {
		return "", "", err
	}
	if amountCents <= 0 {
		return "", "", fmt.Errorf("payment amount must be positive")
	}

	successURL, cancelURL, err := invoicePaymentReturnURLs(requestedReturnURL)
	if err != nil {
		return "", "", err
	}
	checkoutSvc := handlers.NewCheckoutService(s.db, s.logger)
	result, err := checkoutSvc.CreateCheckout(ctx, handlers.CheckoutRequest{
		Purpose:        handlers.PurposeInvoice,
		Provider:       provider,
		TenantID:       tenantID,
		ReferenceID:    invoiceID,
		AmountCents:    amountCents,
		Currency:       strings.ToUpper(currency),
		SuccessURL:     successURL,
		CancelURL:      cancelURL,
		Description:    fmt.Sprintf("Invoice %s", invoiceID),
		IdempotencyKey: "invoice-payment-" + paymentID,
	})
	if err != nil {
		return "", "", err
	}
	if result.CheckoutURL == "" || result.SessionID == "" {
		return "", "", fmt.Errorf("provider checkout response missing URL or ID")
	}
	return result.CheckoutURL, result.SessionID, nil
}

func (s *PurserServer) startCardInvoiceCheckout(ctx context.Context, paymentID, invoiceID, tenantID string, amount decimal.Decimal, currency, requestedReturnURL string) (string, string, error) {
	if s.invoiceCardCheckout != nil {
		return s.invoiceCardCheckout(ctx, paymentID, invoiceID, tenantID, amount, currency, requestedReturnURL)
	}
	return s.createCardInvoiceCheckout(ctx, paymentID, invoiceID, tenantID, amount, currency, requestedReturnURL)
}

func invoiceAmountMinorUnits(amount decimal.Decimal, currency string) (int64, error) {
	exponent := handlers.CurrencyMinorUnitExponent(currency)
	if exponent > 2 {
		return 0, fmt.Errorf("currency %s has %d minor units, but Purser invoice amounts support at most 2", strings.ToUpper(currency), exponent)
	}
	return amount.Round(int32(exponent)).Shift(int32(exponent)).IntPart(), nil
}

func invoicePaymentReturnURLs(requestedReturnURL string) (string, string, error) {
	webappBase := appconfig.Runtime().WebAppURL
	if webappBase == "" {
		return "", "", fmt.Errorf("WEBAPP_PUBLIC_URL is required")
	}
	webappURL, err := url.Parse(webappBase)
	if err != nil || webappURL.Scheme == "" || webappURL.Host == "" {
		return "", "", fmt.Errorf("WEBAPP_PUBLIC_URL must be an absolute URL")
	}

	baseURL := strings.TrimRight(webappURL.String(), "/") + "/account/billing"
	trimmedReturnURL := strings.TrimSpace(requestedReturnURL)
	if trimmedReturnURL != "" {
		requestedURL, parseErr := url.Parse(trimmedReturnURL)
		if parseErr != nil {
			return "", "", fmt.Errorf("invalid return_url: %w", parseErr)
		}
		if requestedURL.IsAbs() {
			if requestedURL.Scheme != webappURL.Scheme || requestedURL.Host != webappURL.Host {
				return "", "", fmt.Errorf("return_url must use WEBAPP_PUBLIC_URL origin")
			}
			baseURL = requestedURL.String()
		} else if strings.HasPrefix(trimmedReturnURL, "/") {
			baseURL = webappURL.ResolveReference(requestedURL).String()
		} else {
			return "", "", fmt.Errorf("return_url must be absolute or root-relative")
		}
	}
	successURL, err := withPaymentQuery(baseURL, "success")
	if err != nil {
		return "", "", err
	}
	cancelURL, err := withPaymentQuery(baseURL, "cancelled")
	if err != nil {
		return "", "", err
	}
	return successURL, cancelURL, nil
}

func withPaymentQuery(rawURL, status string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid return_url: %w", err)
	}
	q := u.Query()
	q.Set("payment", status)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// openCardCheckout opens the hosted checkout of a pending card payment and sets its URL on resp. Requests for the same
// payment can overlap: the first one to save a checkout decides its URL, and the others return that URL, whatever the
// provider answered them. A URL that is not saved is never returned, because its payment could not be matched.
func (s *PurserServer) openCardCheckout(ctx context.Context, balance *invoiceBalance, paymentID string, amount decimal.Decimal, currency, returnURL string, resp *purserpb.PaymentResponse) error {
	queries := purserdb.New(s.db)
	paymentURL, providerID, checkoutErr := s.startCardInvoiceCheckout(ctx, paymentID, balance.InvoiceID, balance.TenantID, amount, currency, returnURL)
	if checkoutErr != nil {
		released, err := queries.MarkPendingInvoicePaymentFailed(ctx, paymentID)
		if err != nil {
			s.logger.WithError(err).WithField("payment_id", paymentID).Warn("Failed to release card payment reservation")
		}
		if err != nil || released != 0 {
			return status.Errorf(codes.Internal, "create card checkout: %v", checkoutErr)
		}
		s.logger.WithError(checkoutErr).WithField("payment_id", paymentID).Warn("Card checkout failed for a payment that another request or charge uses")
		return s.useSavedCardCheckout(ctx, balance, paymentID, resp)
	}
	attached, err := queries.AttachCardCheckoutToPendingPayment(ctx, purserdb.AttachCardCheckoutToPendingPaymentParams{
		ProviderID: sql.NullString{String: providerID, Valid: true},
		PaymentUrl: sql.NullString{String: paymentURL, Valid: true},
		PaymentID:  paymentID,
	})
	if err != nil {
		return status.Errorf(codes.Internal, "attach card checkout: %v", err)
	}
	if attached == 0 {
		s.logger.WithField("payment_id", paymentID).Warn("Card checkout was opened but not saved because its payment changed")
		return s.useSavedCardCheckout(ctx, balance, paymentID, resp)
	}
	resp.PaymentUrl = paymentURL
	resp.ExpiresAt = timestamppb.New(time.Now().Add(24 * time.Hour))
	return nil
}

// useSavedCardCheckout sets the saved checkout of a payment on resp, or returns the state of a payment without one.
func (s *PurserServer) useSavedCardCheckout(ctx context.Context, balance *invoiceBalance, paymentID string, resp *purserpb.PaymentResponse) error {
	payment, err := purserdb.New(s.db).GetInvoicePaymentCheckout(ctx, purserdb.GetInvoicePaymentCheckoutParams{
		PaymentID: paymentID, InvoiceID: balance.InvoiceID, TenantID: balance.TenantID,
	})
	if err != nil {
		return status.Errorf(codes.Internal, "read card payment: %v", err)
	}
	switch {
	case payment.Status == "confirmed":
		return billingRefusal("PAYMENT_RECEIVED", "This payment has already been received. Please don't pay again.")
	case payment.Status != "pending":
		// A failed row does not show that the provider took no money.
		return billingRefusal("PAYMENT_ENDED", "This payment can't continue. If you may already have paid, don't pay again. Contact support to check first.")
	case strings.TrimSpace(payment.PaymentUrl.String) == "":
		return errPaymentProcessing()
	}
	resp.PaymentUrl = payment.PaymentUrl.String
	resp.ExpiresAt = timestamppb.New(payment.CreatedAt.Time.Add(24 * time.Hour))
	return nil
}

func errPaymentProcessing() error {
	return billingRefusal("PAYMENT_PROCESSING", "A payment for this invoice is already being processed. Please don't pay again.")
}

func lockInvoicePaymentTx(ctx context.Context, tx *sql.Tx, invoiceID string) error {
	return purserdb.New(tx).LockInvoicePaymentCreation(ctx, invoiceID)
}

// invoiceBalance is the outstanding amount of an invoice in the currency it
// was presented in.
type invoiceBalance struct {
	InvoiceID      string
	TenantID       string
	Currency       string
	AmountDue      decimal.Decimal
	AmountDueMinor int64
}

func loadInvoiceBalanceTx(ctx context.Context, tx *sql.Tx, invoiceID, tenantID string) (*invoiceBalance, error) {
	row, err := purserdb.New(tx).GetPayableInvoiceBalance(ctx, purserdb.GetPayableInvoiceBalanceParams{
		InvoiceID: invoiceID,
		TenantID:  tenantID,
	})
	if err != nil {
		return nil, err
	}
	dueMinor := row.TotalCents - row.NetPaidCents
	if dueMinor < 0 {
		dueMinor = 0
	}
	return &invoiceBalance{
		InvoiceID:      invoiceID,
		TenantID:       row.TenantID,
		Currency:       row.Currency,
		AmountDue:      decimal.New(dueMinor, -2),
		AmountDueMinor: dueMinor,
	}, nil
}

func decimalFloat(value decimal.Decimal) float64 {
	result, _ := value.Float64()
	return result
}

type activeInvoicePayment struct {
	ID          string
	Method      string
	Amount      decimal.Decimal
	Currency    string
	TxID        sql.NullString
	URL         sql.NullString
	CreatedAt   time.Time
	ActiveCount int
	FX          *purserpb.FxConversion
}

func loadActiveInvoicePaymentTx(ctx context.Context, tx *sql.Tx, invoiceID, tenantID string) (*activeInvoicePayment, error) {
	row, err := purserdb.New(tx).GetActiveInvoicePayment(ctx, purserdb.GetActiveInvoicePaymentParams{
		InvoiceID: invoiceID,
		TenantID:  tenantID,
	})
	if err != nil {
		return nil, err
	}
	amount, err := decimal.NewFromString(row.Amount)
	if err != nil {
		return nil, fmt.Errorf("parse pending payment amount: %w", err)
	}
	return &activeInvoicePayment{
		ID: row.ID, Method: row.Method, Amount: amount, Currency: row.Currency,
		TxID: row.TxID, URL: row.PaymentUrl, CreatedAt: row.CreatedAt.Time,
		ActiveCount: int(row.ActiveCount),
		FX:          fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate),
	}, nil
}

func (s *PurserServer) resumeInvoicePayment(ctx context.Context, req *purserpb.PaymentRequest, balance *invoiceBalance, payment *activeInvoicePayment) (*purserpb.PaymentResponse, error) {
	resp := &purserpb.PaymentResponse{
		Id:        payment.ID,
		Amount:    decimalFloat(payment.Amount),
		Currency:  payment.Currency,
		Status:    "pending",
		Method:    payment.Method,
		CreatedAt: timestamppb.New(payment.CreatedAt),
		Fx:        payment.FX,
	}
	if asset, ok := strings.CutPrefix(payment.Method, "crypto_"); ok {
		details, err := s.loadInvoiceCryptoPaymentQuote(ctx, balance.InvoiceID, balance.TenantID, strings.ToUpper(asset))
		if err != nil {
			return nil, status.Errorf(codes.Internal, "load crypto payment quote: %v", err)
		}
		if !payment.TxID.Valid || details.WalletAddress != payment.TxID.String {
			return nil, status.Error(codes.Internal, "pending crypto payment wallet mismatch")
		}
		details.apply(resp)
		return resp, nil
	}
	if payment.Method != "card" {
		return nil, status.Errorf(codes.InvalidArgument, "unsupported payment method: %s", payment.Method)
	}
	if payment.URL.Valid && strings.TrimSpace(payment.URL.String) != "" {
		resp.PaymentUrl = payment.URL.String
		resp.ExpiresAt = timestamppb.New(payment.CreatedAt.Add(24 * time.Hour))
		return resp, nil
	}
	// A customer's payment gets its ID and its URL together. Automatic charges and subscription installments have only
	// an ID, and may have taken the money already.
	if payment.TxID.Valid {
		return nil, errPaymentProcessing()
	}
	if err := s.openCardCheckout(ctx, balance, payment.ID, payment.Amount, payment.Currency, req.GetReturnUrl(), resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *PurserServer) expireStaleInvoicePayments(ctx context.Context, invoiceID, tenantID string) error {
	for _, payment := range []struct {
		asset  string
		method string
	}{
		{asset: "ETH", method: "crypto_eth"},
		{asset: "USDC", method: "crypto_usdc"},
	} {
		if err := s.expireStaleInvoiceCryptoPayments(ctx, invoiceID, tenantID, payment.asset, payment.method); err != nil {
			return err
		}
	}
	queries := purserdb.New(s.db)
	if err := queries.ExpireStaleCardInvoicePayments(ctx, purserdb.ExpireStaleCardInvoicePaymentsParams{
		InvoiceID: invoiceID,
		TenantID:  tenantID,
	}); err != nil {
		return err
	}
	stale, err := queries.ListStaleProviderCardInvoicePayments(ctx, purserdb.ListStaleProviderCardInvoicePaymentsParams{
		InvoiceID: invoiceID,
		TenantID:  tenantID,
	})
	if err != nil {
		return err
	}
	// A payment the provider holds stays pending until the provider says it ended, so it is never replaced by a
	// second payment that could also take the money.
	for _, payment := range stale {
		if s.billing == nil {
			continue
		}
		if err := s.billing.ResolveStaleInvoiceCardPayment(ctx, tenantID, invoiceID, payment.ProviderPaymentID); err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"tenant_id": tenantID, "invoice_id": invoiceID, "payment_id": payment.PaymentID,
			}).Warn("Could not check a day-old card payment with its provider")
			return billingStatusWithMessage(codes.Unavailable, "PAYMENT_CHECK_UNAVAILABLE",
				"We could not check an earlier payment for this invoice. Please don't pay again yet, and try again in a few minutes.").Err()
		}
	}
	return nil
}

func (s *PurserServer) expireStaleInvoiceCryptoPayments(ctx context.Context, invoiceID, tenantID, asset, method string) error {
	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		if err := queries.FailExpiredCryptoInvoicePayments(ctx, purserdb.FailExpiredCryptoInvoicePaymentsParams{
			Method: method, InvoiceID: invoiceID, TenantID: tenantID, Asset: asset,
		}); err != nil {
			return fmt.Errorf("expire payment rows: %w", err)
		}
		if err := queries.ExpireCryptoInvoiceWallets(ctx, purserdb.ExpireCryptoInvoiceWalletsParams{
			InvoiceID: invoiceID, TenantID: tenantID, Asset: asset,
		}); err != nil {
			return fmt.Errorf("expire wallet rows: %w", err)
		}
		return nil
	})
	switch {
	case err == nil:
		return nil
	case stage == txStageBegin:
		return fmt.Errorf("begin expiration transaction: %w", err)
	case stage == txStageCommit:
		return fmt.Errorf("commit expiration transaction: %w", err)
	default:
		return err
	}
}

// prepareCryptoPayment locks the invoice's token quote before any database writes.
func (s *PurserServer) prepareCryptoPayment(ctx context.Context, invoiceID, tenantID, asset string, amountCents int64, currency string, expiresAt time.Time) (*cryptoPaymentPlan, error) {
	switch asset {
	case "ETH", "USDC":
	default:
		return nil, fmt.Errorf("unsupported crypto asset for invoice payment: %s", asset)
	}

	normalizedCurrency := strings.ToUpper(currency)
	if !fx.Supported(normalizedCurrency) {
		return nil, fmt.Errorf("unsupported invoice currency for crypto payment: %s", normalizedCurrency)
	}
	if amountCents <= 0 {
		return nil, fmt.Errorf("invoice amount must be positive")
	}

	networkName := defaultNetworkForAsset(asset)
	if networkName == "" {
		return nil, fmt.Errorf("no default network for asset %s", asset)
	}
	network, ok := handlers.Networks[networkName]
	if !ok {
		return nil, fmt.Errorf("unknown network %q", networkName)
	}
	tokenDecimals, ok := handlers.TokenDecimals(asset)
	if !ok {
		return nil, fmt.Errorf("unknown token decimals for %s", asset)
	}
	quote, expectedBaseUnits, err := s.buildDepositQuote(ctx, network, asset, normalizedCurrency, amountCents, tokenDecimals)
	if err != nil {
		return nil, err
	}

	return &cryptoPaymentPlan{
		Params: handlers.DepositAddressParams{
			TenantID:  tenantID,
			Purpose:   "invoice",
			Asset:     asset,
			Network:   networkName,
			ExpiresAt: expiresAt,
			InvoiceID: &invoiceID,
			Quote:     quote,
		},
		ExpectedBaseUnits: expectedBaseUnits,
		TokenDecimals:     tokenDecimals,
		NetworkName:       networkName,
		Asset:             asset,
	}, nil
}

// createCryptoPaymentTx stores the wallet row inside the payment transaction.
func (s *PurserServer) createCryptoPaymentTx(ctx context.Context, dbTx *sql.Tx, plan *cryptoPaymentPlan) (*cryptoPaymentQuoteDetails, error) {
	walletID, walletAddress, err := s.hdwallet.GenerateDepositAddressTx(ctx, dbTx, plan.Params)
	if err != nil {
		return nil, fmt.Errorf("failed to generate deposit address: %w", err)
	}

	expectedAmountToken := decimal.NewFromBigInt(plan.ExpectedBaseUnits, -plan.TokenDecimals).StringFixedBank(plan.TokenDecimals)
	invoiceID := ""
	if plan.Params.InvoiceID != nil {
		invoiceID = *plan.Params.InvoiceID
	}

	s.logger.WithFields(map[string]any{
		"wallet_id":   walletID,
		"invoice_id":  invoiceID,
		"tenant_id":   plan.Params.TenantID,
		"asset":       plan.Asset,
		"network":     plan.NetworkName,
		"address":     walletAddress,
		"quote_units": plan.ExpectedBaseUnits.String(),
	}).Info("Created crypto payment address for invoice")

	return &cryptoPaymentQuoteDetails{
		WalletAddress:           walletAddress,
		ExpectedAmountBaseUnits: plan.ExpectedBaseUnits.String(),
		ExpectedAmountToken:     expectedAmountToken,
		QuotedPriceUSD:          plan.Params.Quote.QuotedPriceUSD.String(),
		QuoteSource:             plan.Params.Quote.QuoteSource,
		AssetSymbol:             plan.Asset,
		Network:                 plan.NetworkName,
		QuotedAt:                plan.Params.Quote.QuotedAt,
		ExpiresAt:               plan.Params.ExpiresAt,
	}, nil
}

func (s *PurserServer) loadInvoiceCryptoPaymentQuote(ctx context.Context, invoiceID, tenantID, asset string) (*cryptoPaymentQuoteDetails, error) {
	row, err := purserdb.New(s.db).GetActiveInvoiceCryptoPaymentQuote(ctx, purserdb.GetActiveInvoiceCryptoPaymentQuoteParams{
		InvoiceID: invoiceID, TenantID: tenantID, Asset: asset,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("pending crypto wallet not found")
	}
	if err != nil {
		return nil, err
	}
	details := &cryptoPaymentQuoteDetails{
		WalletAddress: row.WalletAddress, ExpectedAmountBaseUnits: row.ExpectedAmountBaseUnits,
		QuotedPriceUSD: row.QuotedPriceUsd, QuoteSource: row.QuoteSource.String,
		AssetSymbol: row.Asset, Network: row.Network, QuotedAt: row.QuotedAt.Time,
		ExpiresAt: row.ExpiresAt,
	}
	tokenDecimals, ok := handlers.TokenDecimals(details.AssetSymbol)
	if !ok {
		return nil, fmt.Errorf("unknown token decimals for %s", details.AssetSymbol)
	}
	baseUnits, ok := new(big.Int).SetString(details.ExpectedAmountBaseUnits, 10)
	if !ok || baseUnits.Sign() <= 0 {
		return nil, fmt.Errorf("invalid expected_amount_base_units")
	}
	details.ExpectedAmountToken = decimal.NewFromBigInt(baseUnits, -tokenDecimals).StringFixedBank(tokenDecimals)
	return details, nil
}

// GetPaymentMethods returns available payment methods for a tenant
func (s *PurserServer) GetPaymentMethods(ctx context.Context, req *purserpb.GetPaymentMethodsRequest) (*purserpb.PaymentMethodResponse, error) {
	// Return available payment methods based on configured env vars
	return &purserpb.PaymentMethodResponse{
		Methods: s.getAvailablePaymentMethods(ctx),
	}, nil
}

// GetBillingStatus returns subscription, tier, pending invoices, recent
// payments, and available payment methods for a tenant.
func (s *PurserServer) GetBillingStatus(ctx context.Context, req *purserpb.GetBillingStatusRequest) (*purserpb.BillingStatusResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	// Get tenant's current subscription and tier with full details
	subscription, tier, err := s.getSubscriptionAndTier(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("Failed to get subscription/tier")
		return nil, status.Errorf(codes.Internal, "failed to get billing status: %v", err)
	}

	// Get pending invoices
	pendingInvoices, err := s.getPendingInvoices(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get pending invoices: %v", err)
	}

	// Get recent payments
	recentPayments, err := s.getRecentPayments(ctx, tenantID, 5)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get recent payments: %v", err)
	}

	// Calculate outstanding amount
	var outstanding float64
	for _, inv := range pendingInvoices {
		outstanding += inv.Amount
	}

	billingStatus := subscription.GetStatus()
	if billingStatus == "" {
		billingStatus = "none"
	}
	currency := billing.LedgerCurrency
	if tier.GetCurrency() != "" {
		currency = tier.GetCurrency()
	}

	// Build response
	resp := &purserpb.BillingStatusResponse{
		TenantId:          tenantID,
		Subscription:      subscription,
		Tier:              tier,
		BillingStatus:     billingStatus,
		OutstandingAmount: outstanding,
		Currency:          currency,
		PendingInvoices:   pendingInvoices,
		RecentPayments:    recentPayments,
		PaymentMethods:    s.getAvailablePaymentMethods(ctx),
		SetupProviders:    s.getAvailablePostpaidProviders(),
	}
	admission, err := s.readTenantAdmissionStatus(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	resp.CollectionReady = admission.GetCollectionReady()
	resp.CollectionProvider = admission.GetCollectionProvider()
	if grant, grantErr := s.loadOperatorGrant(ctx, tenantID); grantErr != nil {
		return nil, grantErr
	} else if grant.GetActive() {
		resp.OperatorGrant = tenantSafeOperatorGrant(grant)
	}
	lifecycle, err := purserdb.New(s.db).GetTenantBillingLifecycle(ctx, tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "failed to get billing lifecycle: %v", err)
	}
	if err == nil {
		applyBillingLifecycle(resp, lifecycle, time.Now())
	}

	if subscription.GetNextBillingDate() != nil {
		resp.NextBillingDate = subscription.GetNextBillingDate()
	}

	return resp, nil
}

// tenantSafeOperatorGrant keeps the terms a tenant is billed under and drops
// operator bookkeeping: the free-text reason, who granted it and expiry retries.
func tenantSafeOperatorGrant(grant *purserpb.OperatorBillingGrant) *purserpb.OperatorBillingGrant {
	return &purserpb.OperatorBillingGrant{
		SubscriptionId:   grant.GetSubscriptionId(),
		BasePrice:        grant.BasePrice,
		WaiveUsage:       grant.GetWaiveUsage(),
		Collection:       grant.GetCollection(),
		ExpiresAt:        grant.GetExpiresAt(),
		GrantedAt:        grant.GetGrantedAt(),
		Active:           grant.GetActive(),
		FallbackTierName: grant.GetFallbackTierName(),
	}
}

// applyBillingLifecycle states the scheduled move to Free and the progress of
// a staged downgrade the way the tenant can act on them. resp.CollectionProvider
// must already be set.
func applyBillingLifecycle(resp *purserpb.BillingStatusResponse, row purserdb.GetTenantBillingLifecycleRow, now time.Time) {
	resp.EffectiveBasePrice = row.EffectiveBasePrice
	resp.PendingTierDisplayName = row.PendingTierDisplayName
	if resp.OperatorGrant != nil {
		resp.OperatorGrant.FallbackTierDisplayName = row.FallbackTierDisplayName
	}
	if row.DowngradeEffectiveAt.Valid {
		resp.DowngradeEffectiveAt = timestamppb.New(row.DowngradeEffectiveAt.Time)
		// Only a provider subscription has a stop that makes a move to Free final;
		// a saved provider customer without one keeps the downgrade undoable.
		if p := resp.GetCollectionProvider(); row.HasProviderSubscription && (p == "stripe" || p == "mollie") {
			resp.FreeMoveFinalAt = timestamppb.New(row.DowngradeEffectiveAt.Time.Add(-handlers.FreeDowngradeStopLead))
		}
	}
	if row.FreeFallbackAt.Valid {
		// A staged move to Free starts its fallback FreeDowngradeStopLead early
		// to stop the provider; the tenant keeps the paid tier until the
		// downgrade's effective time, as paid_advance_until does.
		moveAt := row.FreeFallbackAt.Time
		if row.PendingReason == "downgrade" && row.FreeFallbackReason == subscriptions.FallbackCancelled &&
			row.PendingEffectiveAt.Valid && row.PendingEffectiveAt.Time.After(moveAt) {
			moveAt = row.PendingEffectiveAt.Time
		}
		stage := "scheduled"
		switch {
		case row.FreeFallbackMoved:
			stage = "moved"
		case !moveAt.After(now):
			stage = "applying"
		}
		resp.FreeFallback = &purserpb.FreeFallbackStatus{
			Reason: row.FreeFallbackReason, At: timestamppb.New(moveAt),
			Stage: stage, ProviderCancelled: row.ProviderCancelled,
		}
	}
	if row.PendingReason == "downgrade" {
		switch {
		case row.ProviderStopStarted:
			resp.PendingTierState = "final"
		case row.PendingEffectiveAt.Valid && !row.PendingEffectiveAt.Time.After(now):
			resp.PendingTierState = "applying"
		default:
			resp.PendingTierState = "scheduled"
		}
	}
}

func (s *PurserServer) getAvailablePostpaidProviders() []string {
	providers := make([]string, 0, 2)
	rt := appconfig.Runtime()
	webappReady := rt.WebAppURL != ""
	if s.stripeClient != nil && webappReady && rt.StripeSecretKey != "" && rt.StripeWebhookSecret != "" {
		providers = append(providers, "stripe")
	}
	if s.mollieClient != nil && webappReady && rt.GatewayPublicURL != "" && rt.MollieAPIKey != "" {
		providers = append(providers, "mollie")
	}
	return providers
}

// getSubscriptionAndTier fetches full subscription and tier details for a tenant
func (s *PurserServer) getSubscriptionAndTier(ctx context.Context, tenantID string) (*purserpb.TenantSubscription, *purserpb.BillingTier, error) {
	s.logger.WithField("tenant_id", tenantID).Info("getSubscriptionAndTier: querying subscription for tenant")

	queries := purserdb.New(s.db)
	subscriptionRow, err := queries.GetCurrentTenantSubscription(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		s.logger.WithField("tenant_id", tenantID).Warn("getSubscriptionAndTier: no active subscription")
		return nil, nil, nil
	}
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Error("getSubscriptionAndTier: query error")
		return nil, nil, err
	}
	subscription := tenantSubscriptionFromCurrentRow(subscriptionRow)
	tierRow, err := queries.GetBillingTierByID(ctx, subscription.TierId)
	if err != nil {
		return nil, nil, fmt.Errorf("load billing tier %s: %w", subscription.TierId, err)
	}
	tier, err := billingTierFromGetRow(tierRow)
	if err != nil {
		return nil, nil, err
	}

	s.logger.WithFields(map[string]any{
		"tenant_id":    tenantID,
		"tier_name":    tier.TierName,
		"display_name": tier.DisplayName,
		"base_price":   tier.BasePrice,
		"status":       subscription.Status,
	}).Info("getSubscriptionAndTier: FOUND subscription")

	// Load per-tenant pricing/entitlement overrides. Errors surface — a
	// missing/broken override table must fail loudly, not silently return a
	// subscription with empty overrides.
	pricingOverrides, poErr := loadSubscriptionPricingOverrides(ctx, s.db, subscription.Id)
	if poErr != nil {
		return nil, nil, fmt.Errorf("load subscription pricing overrides: %w", poErr)
	}
	subscription.PricingOverrides = pricingOverrides
	entOverrides, eoErr := loadSubscriptionEntitlementOverrides(ctx, s.db, subscription.Id)
	if eoErr != nil {
		return nil, nil, fmt.Errorf("load subscription entitlement overrides: %w", eoErr)
	}
	subscription.EntitlementOverrides = entOverrides

	// Load normalized tier children. Errors are surfaced — a missing or broken
	// normalized table must not return a tier with silently empty pricing.
	rules, rulesErr := loadTierPricingRules(ctx, s.db, tier.Id)
	if rulesErr != nil {
		return nil, nil, fmt.Errorf("load pricing rules for tier %s: %w", tier.Id, rulesErr)
	}
	tier.PricingRules = rules
	ents, entsErr := loadTierEntitlements(ctx, s.db, tier.Id)
	if entsErr != nil {
		return nil, nil, fmt.Errorf("load entitlements for tier %s: %w", tier.Id, entsErr)
	}
	tier.Entitlements = ents
	return subscription, tier, nil
}

// getPendingInvoices fetches invoices that can still be paid by the tenant.
func (s *PurserServer) getPendingInvoices(ctx context.Context, tenantID string) ([]*purserpb.Invoice, error) {
	rows, err := purserdb.New(s.db).ListPayableInvoices(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	invoices := make([]*purserpb.Invoice, 0, len(rows))
	for _, row := range rows {
		inv := &purserpb.Invoice{
			Id: row.ID.String(), TenantId: row.TenantID.String(), Amount: row.AmountDue,
			BaseAmount: row.BaseAmount, MeteredAmount: row.MeteredAmount,
			PrepaidCreditApplied: row.PrepaidCreditApplied, GrossMeteredAmount: row.GrossMeteredAmount,
			Currency: row.Currency, Status: row.Status, DueDate: timestamppb.New(row.DueDate),
			CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
		}
		invoicePresentment(inv, row.PresentmentAmountCents, row.PresentmentCurrency, row.PresentmentUnitsPerEur, row.PresentmentReferenceDate, row.FinalizedAt)
		if row.PaidAt.Valid {
			inv.PaidAt = timestamppb.New(row.PaidAt.Time)
		}
		if row.PeriodStart.Valid {
			inv.PeriodStart = timestamppb.New(row.PeriodStart.Time)
		}
		if row.PeriodEnd.Valid {
			inv.PeriodEnd = timestamppb.New(row.PeriodEnd.Time)
		}
		if len(row.UsageDetails) > 0 {
			var details map[string]any
			if json.Unmarshal(row.UsageDetails, &details) == nil {
				inv.UsageDetails = mapToProtoStruct(details)
			}
		}
		lineItems, lineErr := s.loadInvoiceLineItems(ctx, inv.GetId(), inv.GetTenantId())
		if lineErr != nil {
			return nil, lineErr
		}
		inv.LineItems = lineItems
		invoices = append(invoices, inv)
	}

	return invoices, nil
}

// getRecentPayments fetches recent payments for a tenant
func (s *PurserServer) getRecentPayments(ctx context.Context, tenantID string, limit int) ([]*purserpb.Payment, error) {
	rows, err := purserdb.New(s.db).ListRecentPayments(ctx, purserdb.ListRecentPaymentsParams{
		TenantID: tenantID, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	payments := make([]*purserpb.Payment, 0, len(rows))
	for _, row := range rows {
		pay := &purserpb.Payment{
			Id: row.ID.String(), InvoiceId: row.InvoiceID.String(), Method: row.Method,
			Amount: row.Amount, Currency: row.Currency, Status: row.Status,
			CreatedAt: timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
			Fx: fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate),
		}
		if row.TxID.Valid {
			pay.TxId = row.TxID.String
		}
		if row.ConfirmedAt.Valid {
			pay.ConfirmedAt = timestamppb.New(row.ConfirmedAt.Time)
		}
		payments = append(payments, pay)
	}

	return payments, nil
}

func (s *PurserServer) getSubscriptionPeriod(ctx context.Context, tenantID string, now time.Time) (time.Time, time.Time) {
	period, err := purserdb.New(s.db).GetActiveSubscriptionPeriod(ctx, tenantID)
	if err == nil && period.BillingPeriodStart.Valid && period.BillingPeriodEnd.Valid && period.BillingPeriodEnd.Time.After(period.BillingPeriodStart.Time) {
		return period.BillingPeriodStart.Time, period.BillingPeriodEnd.Time
	}

	utcNow := now.UTC()
	periodStart := time.Date(utcNow.Year(), utcNow.Month(), 1, 0, 0, 0, 0, time.UTC)
	periodEnd := billing.NextMonthlyAnniversary(periodStart)
	return periodStart, periodEnd
}

// scanBillingAddress scans JSONB into BillingAddress proto
func scanBillingAddress(data []byte) *purserpb.BillingAddress {
	if len(data) == 0 {
		return nil
	}
	var raw struct {
		Street     string `json:"street"`
		City       string `json:"city"`
		State      string `json:"state"`
		PostalCode string `json:"postal_code"`
		Country    string `json:"country"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	return &purserpb.BillingAddress{
		Street:     raw.Street,
		City:       raw.City,
		State:      raw.State,
		PostalCode: raw.PostalCode,
		Country:    raw.Country,
	}
}

// ============================================================================
// USAGE SERVICE - GetTenantUsage
// ============================================================================

// GetTenantUsage returns aggregated usage for a tenant
func (s *PurserServer) GetTenantUsage(ctx context.Context, req *purserpb.TenantUsageRequest) (*purserpb.TenantUsageResponse, error) {
	tenantID, err := middleware.OwnTenant(ctx, req.GetTenantId())
	if err != nil {
		return nil, err
	}
	startDate := req.GetStartDate()
	endDate := req.GetEndDate()

	if startDate == "" || endDate == "" {
		return nil, status.Error(codes.InvalidArgument, "start_date and end_date required")
	}
	parsedStartDate, err := time.Parse("2006-01-02", startDate)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "start_date must use YYYY-MM-DD")
	}
	parsedEndDate, err := time.Parse("2006-01-02", endDate)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "end_date must use YYYY-MM-DD")
	}

	// Aggregate canonical-meter deltas by cluster and usage_type. Cost
	// previews must use the same cluster-aware pricing resolver as invoice
	// finalization, otherwise marketplace/custom cluster pricing would
	// preview one amount and invoice another.
	queries := purserdb.New(s.db)
	rows, err := queries.ListTenantUsageTotals(ctx, purserdb.ListTenantUsageTotalsParams{
		TenantID: tenantID, StartDate: parsedStartDate, EndDate: parsedEndDate,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	usage := make(map[string]float64)
	perClusterUsage := map[string]map[string]float64{}
	for _, row := range rows {
		usage[row.UsageType] += row.Total
		if perClusterUsage[row.ClusterID] == nil {
			perClusterUsage[row.ClusterID] = map[string]float64{}
		}
		perClusterUsage[row.ClusterID][row.UsageType] = row.Total
	}

	perClusterDimensioned := map[string][]rating.DimensionedQuantity{}
	dimensionRows, dimensionErr := queries.ListTenantDimensionedUsage(ctx, purserdb.ListTenantDimensionedUsageParams{
		TenantID: tenantID, StartDate: parsedStartDate, EndDate: parsedEndDate,
	})
	if dimensionErr != nil {
		return nil, status.Errorf(codes.Internal, "query dimensioned usage: %v", dimensionErr)
	}
	for _, row := range dimensionRows {
		dimensions := map[string]string{}
		if len(row.Dimensions) > 0 {
			if decodeErr := json.Unmarshal(row.Dimensions, &dimensions); decodeErr != nil {
				return nil, status.Errorf(codes.Internal, "decode dimensions for %s: %v", row.UsageType, decodeErr)
			}
		}
		quantity, parseErr := decimal.NewFromString(row.Quantity)
		if parseErr != nil {
			return nil, status.Errorf(codes.Internal, "parse dimensioned quantity for %s: %v", row.UsageType, parseErr)
		}
		perClusterDimensioned[row.ClusterID] = append(perClusterDimensioned[row.ClusterID], rating.DimensionedQuantity{
			Meter: rating.Meter(row.UsageType), Unit: row.Unit, Dimensions: dimensions, Quantity: quantity,
		})
	}

	// Rate via the engine. Same path as monthly invoice / draft / prepaid;
	// this is the only place that turns metered usage into cost. Errors
	// surface — a broken effective-tier load or rating call must NOT silently
	// return a zero-cost response that would mask billing breakage.
	tier, err := billingpkg.LoadEffectiveTier(ctx, s.db, tenantID)
	currency := billing.LedgerCurrency
	resp := &purserpb.TenantUsageResponse{
		TenantId:      tenantID,
		BillingPeriod: startDate + " to " + endDate,
		Usage:         usage,
		Costs:         map[string]float64{},
		Currency:      currency,
	}
	if errors.Is(err, sql.ErrNoRows) {
		// No subscription is a legitimate steady state, not a billing failure.
		return resp, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load effective tier: %v", err)
	}
	resp.Currency = tier.Currency

	if !tier.MeteringEnabled {
		return resp, nil
	}

	// Preview line_items are metered only — base subscription is a fixed
	// monthly fee separately surfaced via BaseAmount, not a per-period charge.
	usageAmount := decimal.Zero
	asOf := time.Now()
	if parsedStart, parseErr := time.Parse("2006-01-02", startDate); parseErr == nil {
		asOf = parsedStart
	}
	periodSuffix := asOf.Format("200601")
	clusterIDs := make([]string, 0, len(perClusterUsage))
	for clusterID := range perClusterUsage {
		clusterIDs = append(clusterIDs, clusterID)
	}
	slices.Sort(clusterIDs)
	for _, clusterID := range clusterIDs {
		clusterUsage := perClusterUsage[clusterID]
		var (
			resolved   *pricing.ClusterPricing
			resolveErr error
		)
		if clusterID == "" {
			resolved = &pricing.ClusterPricing{
				Model:              pricing.ModelTierInherit,
				Kind:               pricing.KindPlatformOfficial,
				Currency:           tier.Currency,
				MeteredRules:       tier.Rules,
				PricingSource:      pricing.SourceTier,
				IsPlatformOfficial: true,
			}
		} else {
			resolved, resolveErr = pricing.ResolveClusterPricing(ctx, pricing.ResolveInputs{
				DB:                s.db,
				QM:                s.quartermasterClient,
				ConsumingTenantID: tenantID,
				ClusterID:         clusterID,
				AsOf:              asOf,
				TierRules:         tier.Rules,
				TierCurrency:      tier.Currency,
			})
			if resolveErr != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "resolve cluster pricing for %s: %v", clusterID, resolveErr)
			}
		}
		if resolved.Currency != resp.Currency {
			return nil, status.Errorf(codes.FailedPrecondition, "cluster %s prices in %s but response currency is %s", clusterID, resolved.Currency, resp.Currency)
		}
		in := buildRatingInputForUsage(clusterUsage, perClusterDimensioned[clusterID], resolved.Currency, decimal.Zero, resolved.MeteredRules, tier.WaivesUsage(appconfig.Runtime().WaiveUsageCharges))
		res, rateErr := rating.Rate(in)
		if rateErr != nil {
			return nil, status.Errorf(codes.Internal, "rate usage for cluster %s: %v", clusterID, rateErr)
		}
		for _, line := range res.UsageLines {
			suffixed := line
			if clusterID != "" {
				suffixed.LineKey = clusterScopedLineKey(line.LineKey, clusterID, periodSuffix)
			}
			protoLine := lineItemToProto(suffixed)
			clusterKind := ""
			if clusterID != "" {
				clusterKind = string(resolved.Kind)
				protoLine.ClusterId = clusterID
				protoLine.ClusterKind = clusterKind
				protoLine.PricingSource = string(resolved.PricingSource)
				protoLine.PricingLabel = pricingLabelFor(protoLine.PricingSource, clusterKind)
			}
			// Usage that rated to a real amount but was waived to €0 is stamped
			// with its waiver source regardless of attribution, so the preview
			// matches the invoice. The live label names who waived it.
			if suffixed.GrossAmount.IsPositive() && suffixed.Amount.IsZero() {
				platformWaiver := appconfig.Runtime().WaiveUsageCharges
				protoLine.PricingSource = string(pricing.WaivedSource(platformWaiver))
				protoLine.PricingLabel = pricing.WaiverLabel(platformWaiver)
			}
			resp.LineItems = append(resp.LineItems, protoLine)
			amount, _ := suffixed.Amount.Float64()
			if suffixed.Meter != "" {
				resp.Costs[string(suffixed.Meter)] += amount
			}
			usageAmount = usageAmount.Add(suffixed.Amount)
		}
	}
	enrichLineItemClusterNames(ctx, s, resp.LineItems)
	resp.BaseAmount = tier.BasePrice.String()
	resp.UsageAmount = usageAmount.String()
	resp.TotalCost, _ = usageAmount.Float64() // = sum of line_items, matches Costs map
	return resp, nil
}

// ============================================================================
// CLUSTER PRICING SERVICE
// ============================================================================

func formatOptionalMoney(raw sql.NullString) (string, error) {
	if !raw.Valid {
		return "", nil
	}
	value, err := decimal.NewFromString(raw.String)
	if err != nil {
		return "", err
	}
	return value.Round(2).StringFixed(2), nil
}

// GetClusterPricing retrieves pricing configuration for a cluster. Every
// customer may read the price; see hideStripeIDsFromOthers for the rest.
func (s *PurserServer) GetClusterPricing(ctx context.Context, req *purserpb.GetClusterPricingRequest) (*purserpb.ClusterPricing, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	pricing, err := s.readClusterPricing(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	s.hideStripeIDsFromOthers(ctx, pricing)
	return pricing, nil
}

// hideStripeIDsFromOthers clears the Stripe product, price and meter of a
// cluster unless the caller is a service, a platform operator or the tenant
// that owns the cluster. They stay hidden when the owner cannot be read.
func (s *PurserServer) hideStripeIDsFromOthers(ctx context.Context, pricing *purserpb.ClusterPricing) {
	if pricing.StripeProductId == nil && pricing.StripePriceIdMonthly == nil && pricing.StripeMeterEventName == nil {
		return
	}
	tenantID, enforce, err := middleware.CustomerTenant(ctx)
	if err == nil && !enforce {
		return
	}
	if err == nil && s.quartermasterClient != nil {
		resp, ownerErr := s.quartermasterClient.GetClusterAsService(ctx, pricing.GetClusterId())
		if ownerErr != nil {
			s.logger.WithError(ownerErr).WithField("cluster_id", pricing.GetClusterId()).Warn("Cluster owner unavailable; Stripe IDs left out of its pricing")
		} else if resp.GetCluster().GetOwnerTenantId() == tenantID {
			return
		}
	}
	pricing.StripeProductId, pricing.StripePriceIdMonthly, pricing.StripeMeterEventName = nil, nil, nil
}

func (s *PurserServer) readClusterPricing(ctx context.Context, clusterID string) (*purserpb.ClusterPricing, error) {
	row, err := purserdb.New(s.db).GetClusterPricingConfig(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		// Return default pricing for clusters without explicit config
		defaultPricing := &purserpb.ClusterPricing{
			ClusterId:         clusterID,
			PricingModel:      "tier_inherit",
			Currency:          "EUR",
			RequiredTierLevel: 0,
			AllowFreeTier:     false,
		}
		if officialIDs, qmErr := s.getOfficialClusterIDs(ctx); qmErr == nil && officialIDs != nil {
			defaultPricing.IsPlatformOfficial = officialIDs[clusterID]
		}
		return defaultPricing, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	pricing, err := clusterPricingFromFields(
		row.ID, row.ClusterID, row.PricingModel,
		row.StripeProductID, row.StripePriceIDMonthly, row.StripeMeterEventName,
		row.BasePrice, row.Currency, row.MeteredRates,
		row.RequiredTierLevel, row.AllowFreeTier, row.DefaultQuotas,
		row.CreatedAt, row.UpdatedAt,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "invalid cluster pricing: %v", err)
	}

	// Enrich is_platform_official from Quartermaster (cached)
	if officialIDs, qmErr := s.getOfficialClusterIDs(ctx); qmErr == nil && officialIDs != nil {
		pricing.IsPlatformOfficial = officialIDs[clusterID]
	}

	return pricing, nil
}

func clusterPricingFromFields(
	id, clusterID, pricingModel string,
	stripeProductID, stripePriceIDMonthly, stripeMeterEventName sql.NullString,
	basePrice string, currency sql.NullString, meteredRates []byte,
	requiredTierLevel sql.NullInt32, allowFreeTier sql.NullBool, defaultQuotas []byte,
	createdAt, updatedAt sql.NullTime,
) (*purserpb.ClusterPricing, error) {
	pricing := &purserpb.ClusterPricing{
		Id: id, ClusterId: clusterID, PricingModel: pricingModel,
		RequiredTierLevel: requiredTierLevel.Int32, AllowFreeTier: allowFreeTier.Bool,
		Currency: "EUR", CreatedAt: timestamppb.New(createdAt.Time), UpdatedAt: timestamppb.New(updatedAt.Time),
	}
	if stripeProductID.Valid {
		pricing.StripeProductId = &stripeProductID.String
	}
	if stripePriceIDMonthly.Valid {
		pricing.StripePriceIdMonthly = &stripePriceIDMonthly.String
	}
	if stripeMeterEventName.Valid {
		pricing.StripeMeterEventName = &stripeMeterEventName.String
	}
	if basePrice != "" {
		formatted, err := formatOptionalMoney(sql.NullString{String: basePrice, Valid: true})
		if err != nil {
			return nil, err
		}
		pricing.BasePrice = formatted
	}
	if currency.Valid {
		pricing.Currency = currency.String
	}
	if len(meteredRates) > 0 {
		var err error
		pricing.MeteredRates, err = structpb.NewStruct(jsonToMap(meteredRates))
		if err != nil {
			return nil, fmt.Errorf("decode metered rates: %w", err)
		}
	}
	if len(defaultQuotas) > 0 {
		var err error
		pricing.DefaultQuotas, err = structpb.NewStruct(jsonToMap(defaultQuotas))
		if err != nil {
			return nil, fmt.Errorf("decode default quotas: %w", err)
		}
	}
	return pricing, nil
}

// GetClustersPricingBatch retrieves pricing configuration for multiple clusters
func (s *PurserServer) GetClustersPricingBatch(ctx context.Context, req *purserpb.GetClustersPricingBatchRequest) (*purserpb.GetClustersPricingBatchResponse, error) {
	clusterIDs := req.GetClusterIds()
	if len(clusterIDs) == 0 {
		return &purserpb.GetClustersPricingBatchResponse{
			Pricings: make(map[string]*purserpb.ClusterPricing),
		}, nil
	}

	tenantID := req.GetTenantId()

	// Resolve tenant tier level for eligibility checks (default to 0 if not found)
	var tenantTierLevel int32
	if tenantID != "" {
		var err error
		tenantTierLevel, err = purserdb.New(s.db).GetActiveTenantTierLevel(ctx, tenantID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).Warn("Failed to get tenant tier level for batch pricing")
		}
	}

	rows, err := purserdb.New(s.db).ListClusterPricingConfigs(ctx, purserdb.ListClusterPricingConfigsParams{
		FilterClusters: true, ClusterIds: clusterIDs, ResultLimit: int32(len(clusterIDs)),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	result := make(map[string]*purserpb.ClusterPricing)
	for _, row := range rows {
		pricing, mapErr := clusterPricingFromFields(
			row.ID, row.ClusterID, row.PricingModel,
			row.StripeProductID, row.StripePriceIDMonthly, row.StripeMeterEventName,
			row.BasePrice, row.Currency, row.MeteredRates,
			row.RequiredTierLevel, row.AllowFreeTier, row.DefaultQuotas,
			row.CreatedAt, row.UpdatedAt,
		)
		if mapErr != nil {
			return nil, status.Errorf(codes.Internal, "invalid cluster pricing: %v", mapErr)
		}
		result[pricing.ClusterId] = pricing
	}

	// Flag clusters without explicit pricing configuration
	for _, clusterID := range clusterIDs {
		if _, found := result[clusterID]; !found {
			s.logger.WithField("cluster_id", clusterID).Warn("Missing cluster pricing configuration")
			pricing := &purserpb.ClusterPricing{
				ClusterId:    clusterID,
				PricingModel: "tier_inherit",
				IsEligible:   false,
			}
			denial := "Pricing not configured. Contact support."
			pricing.DenialReason = &denial
			result[clusterID] = pricing
		}
	}

	// Enrich is_platform_official from Quartermaster (cached)
	if officialIDs, qmErr := s.getOfficialClusterIDs(ctx); qmErr == nil && officialIDs != nil {
		for _, p := range result {
			p.IsPlatformOfficial = officialIDs[p.ClusterId]
		}
	}
	for _, p := range result {
		s.applyCommercialEligibility(ctx, tenantID, tenantTierLevel, p)
		s.hideStripeIDsFromOthers(ctx, p)
	}

	return &purserpb.GetClustersPricingBatchResponse{
		Pricings: result,
	}, nil
}

func applyEligibility(tenantID string, tenantTierLevel int32, pricing *purserpb.ClusterPricing) {
	if pricing == nil {
		return
	}
	if tenantID == "" {
		pricing.IsEligible = true
		pricing.DenialReason = nil
		return
	}

	if tenantTierLevel < pricing.RequiredTierLevel {
		pricing.IsEligible = false
		denial := "Requires a higher billing tier. Contact us to upgrade."
		pricing.DenialReason = &denial
		return
	}
	if pricing.IsPlatformOfficial && !pricing.AllowFreeTier && tenantTierLevel == 0 {
		pricing.IsEligible = false
		denial := "Requires a higher billing tier. Contact us to upgrade."
		pricing.DenialReason = &denial
		return
	}

	pricing.IsEligible = true
	pricing.DenialReason = nil
}

type commercialClusterKind string

const (
	commercialKindPlatformOfficial commercialClusterKind = "platform_official"
	commercialKindTenantPrivate    commercialClusterKind = "tenant_private"
	commercialKindThirdParty       commercialClusterKind = "third_party_marketplace"
)

func (s *PurserServer) classifyCommercialCluster(ctx context.Context, consumingTenantID, clusterID string) (commercialClusterKind, *uuid.UUID, bool, error) {
	if s.quartermasterClient == nil {
		return "", nil, false, status.Error(codes.Unavailable, "quartermaster client not configured")
	}
	resp, err := s.quartermasterClient.GetCluster(ctx, clusterID)
	if err != nil {
		return "", nil, false, status.Errorf(codes.Internal, "get cluster: %v", err)
	}
	c := resp.GetCluster()
	if c == nil {
		return "", nil, false, status.Error(codes.NotFound, "cluster not found")
	}
	if c.GetIsPlatformOfficial() {
		return commercialKindPlatformOfficial, nil, c.GetRequiresApproval(), nil
	}
	owner := c.GetOwnerTenantId()
	if owner == "" {
		return "", nil, false, status.Error(codes.FailedPrecondition, "cluster ownership is ambiguous")
	}
	ownerID, err := uuid.Parse(owner)
	if err != nil {
		return "", nil, false, status.Errorf(codes.FailedPrecondition, "invalid cluster owner_tenant_id: %v", err)
	}
	if ownerID.String() == consumingTenantID {
		return commercialKindTenantPrivate, &ownerID, c.GetRequiresApproval(), nil
	}
	return commercialKindThirdParty, &ownerID, c.GetRequiresApproval(), nil
}

func (s *PurserServer) requireMarketplaceOwnerApproved(ctx context.Context, ownerID uuid.UUID) error {
	owner, err := purserdb.New(s.db).GetMarketplaceOwnerApproval(ctx, ownerID.String())
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.FailedPrecondition, "cluster operator is not approved for marketplace")
	}
	if err != nil {
		return status.Errorf(codes.Internal, "query cluster operator approval: %v", err)
	}
	if owner.Status != "approved" || !owner.PayoutEligible {
		return status.Error(codes.FailedPrecondition, "cluster operator is not payout eligible")
	}
	return nil
}

func marketplaceApprovalRequired(requiresApproval bool, pricingModel string) (bool, error) {
	if requiresApproval && pricingModel == "monthly" {
		return false, status.Error(codes.FailedPrecondition, "monthly marketplace access cannot combine checkout and owner approval in v0.3")
	}
	return requiresApproval || pricingModel == "custom", nil
}

func (s *PurserServer) applyCommercialEligibility(ctx context.Context, tenantID string, tenantTierLevel int32, pricing *purserpb.ClusterPricing) {
	if pricing != nil && !pricing.IsEligible && pricing.DenialReason != nil {
		return
	}
	applyEligibility(tenantID, tenantTierLevel, pricing)
	if pricing == nil || !pricing.IsEligible || tenantID == "" {
		return
	}
	kind, ownerID, requiresApproval, err := s.classifyCommercialCluster(ctx, tenantID, pricing.ClusterId)
	if err != nil {
		pricing.IsEligible = false
		reason := status.Convert(err).Message()
		pricing.DenialReason = &reason
		return
	}
	if kind != commercialKindThirdParty {
		return
	}
	if _, approvalErr := marketplaceApprovalRequired(requiresApproval, pricing.PricingModel); approvalErr != nil {
		pricing.IsEligible = false
		reason := status.Convert(approvalErr).Message()
		pricing.DenialReason = &reason
		return
	}
	if pricing.Id == "" {
		pricing.IsEligible = false
		reason := "third-party cluster pricing is not configured"
		pricing.DenialReason = &reason
		return
	}
	if ownerID == nil {
		pricing.IsEligible = false
		reason := "cluster operator is not approved for marketplace"
		pricing.DenialReason = &reason
		return
	}
	if err := s.requireMarketplaceOwnerApproved(ctx, *ownerID); err != nil {
		pricing.IsEligible = false
		reason := status.Convert(err).Message()
		pricing.DenialReason = &reason
	}
}

// grantClusterAccessForKind grants access on the caller's behalf: the caller
// of this RPC is named on the Quartermaster request, so the access events
// Quartermaster records name that caller rather than Purser.
func (s *PurserServer) grantClusterAccessForKind(ctx context.Context, tenantID, clusterID string, kind commercialClusterKind) error {
	if s.quartermasterClient == nil {
		return status.Error(codes.FailedPrecondition, "quartermaster client not configured")
	}
	actor := events.RequestActor(s.domainActor(ctx))
	if kind == commercialKindPlatformOfficial {
		if err := s.quartermasterClient.BootstrapClusterAccess(ctx, tenantID, clusterID, nil, actor); err != nil {
			return status.Errorf(codes.Internal, "grant platform cluster access: %v", err)
		}
		return nil
	}
	accessSource := clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION
	if kind == commercialKindTenantPrivate {
		accessSource = clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_OWNER
	}
	if err := s.quartermasterClient.MaterializeClusterAccess(ctx, &quartermasterpb.MaterializeClusterAccessRequest{
		TenantId: tenantID, ClusterId: clusterID, AccessSource: accessSource,
		AuthorizationReference: "purser:" + string(kind),
		Actor:                  actor,
	}); err != nil {
		return status.Errorf(codes.Internal, "materialize cluster access: %v", err)
	}
	return nil
}

func (s *PurserServer) requestMarketplaceApproval(ctx context.Context, tenantID, clusterID string) error {
	if s.quartermasterClient == nil {
		return status.Error(codes.FailedPrecondition, "quartermaster client not configured")
	}
	if err := s.quartermasterClient.MaterializeClusterAccess(ctx, &quartermasterpb.MaterializeClusterAccessRequest{
		TenantId: tenantID, ClusterId: clusterID,
		AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
		AuthorizationReference: "purser:marketplace-approval",
		SubscriptionStatus:     "pending_approval",
		Actor:                  events.RequestActor(s.domainActor(ctx)),
	}); err != nil {
		return status.Errorf(codes.Internal, "record marketplace approval request: %v", err)
	}
	return nil
}

func (s *PurserServer) authorizeClusterPricingMutation(ctx context.Context, clusterID string) error {
	if middleware.IsServiceCall(ctx) || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	tenantID := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
	identity := authz.Identity{
		UserID: ctxkeys.GetUserID(ctx), TenantID: tenantID, Role: ctxkeys.GetRole(ctx),
		Permissions: ctxkeys.GetPermissions(ctx), PlatformOperator: ctxkeys.IsPlatformOperator(ctx),
	}
	if decision := authz.Default.Can(ctx, identity, authz.ActionManageEdgeCluster, authz.Resource{OwnerTenantID: tenantID}); !decision.Allow {
		return status.Error(codes.PermissionDenied, "cluster pricing mutation requires cluster owner/admin or platform operator")
	}
	if s.quartermasterClient == nil {
		return status.Error(codes.Unavailable, "cluster ownership authority unavailable")
	}
	resp, err := s.quartermasterClient.GetClusterAsService(ctx, clusterID)
	if err != nil || resp == nil || resp.GetCluster() == nil || strings.TrimSpace(resp.GetCluster().GetOwnerTenantId()) != tenantID {
		return status.Error(codes.PermissionDenied, "cluster pricing mutation requires cluster owner/admin or platform operator")
	}
	return nil
}

// ListClusterPricings returns pricing configs for clusters owned by a tenant
func (s *PurserServer) ListClusterPricings(ctx context.Context, req *purserpb.ListClusterPricingsRequest) (*purserpb.ListClusterPricingsResponse, error) {
	ownerTenantID := req.GetOwnerTenantId()
	// Only a service call or an operator session may leave the owner out to list
	// the pricing of every cluster.
	if _, enforceTenant, err := middleware.CustomerTenant(ctx); err != nil {
		return nil, err
	} else if enforceTenant {
		if ownerTenantID, err = middleware.OwnTenant(ctx, ownerTenantID); err != nil {
			return nil, err
		}
	}
	var clusterIDs []string
	if ownerTenantID != "" {
		// Get cluster IDs owned by this tenant via Quartermaster gRPC (not direct DB access)
		if s.quartermasterClient == nil {
			return nil, status.Error(codes.Unavailable, "quartermaster client not configured")
		}

		paginationReq := &commonpb.CursorPaginationRequest{First: 200}

		for {
			clustersResp, err := s.quartermasterClient.ListClustersByOwner(ctx, ownerTenantID, paginationReq)
			if err != nil {
				s.logger.WithFields(logging.Fields{
					"owner_tenant_id": ownerTenantID,
					"error":           err,
				}).Error("Failed to get clusters from Quartermaster")
				return nil, status.Errorf(codes.Internal, "failed to get clusters: %v", err)
			}

			for _, cluster := range clustersResp.Clusters {
				if cluster.OwnerTenantId != nil && *cluster.OwnerTenantId == ownerTenantID {
					clusterIDs = append(clusterIDs, cluster.ClusterId)
				}
			}

			pagination := clustersResp.GetPagination()
			if pagination == nil || !pagination.GetHasNextPage() || pagination.GetEndCursor() == "" {
				break
			}
			endCursor := pagination.GetEndCursor()
			paginationReq = &commonpb.CursorPaginationRequest{
				First: paginationReq.First,
				After: &endCursor,
			}
		}

		if len(clusterIDs) == 0 {
			// No clusters owned by this tenant - legitimate empty result
			return &purserpb.ListClusterPricingsResponse{Pricings: []*purserpb.ClusterPricing{}}, nil
		}
	}

	// Apply pagination
	limit := int32(50)
	if req.GetPagination() != nil && req.GetPagination().GetFirst() > 0 {
		limit = req.GetPagination().GetFirst()
	}
	rows, err := purserdb.New(s.db).ListClusterPricingConfigs(ctx, purserdb.ListClusterPricingConfigsParams{
		FilterClusters: ownerTenantID != "", ClusterIds: clusterIDs, ResultLimit: limit + 1,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	var pricings []*purserpb.ClusterPricing
	for _, row := range rows {
		pricing, mapErr := clusterPricingFromFields(
			row.ID, row.ClusterID, row.PricingModel,
			row.StripeProductID, row.StripePriceIDMonthly, row.StripeMeterEventName,
			row.BasePrice, row.Currency, row.MeteredRates,
			row.RequiredTierLevel, row.AllowFreeTier, row.DefaultQuotas,
			row.CreatedAt, row.UpdatedAt,
		)
		if mapErr != nil {
			return nil, status.Errorf(codes.Internal, "invalid cluster pricing: %v", mapErr)
		}
		pricings = append(pricings, pricing)
	}

	// Enrich is_platform_official from Quartermaster (cached)
	if officialIDs, qmErr := s.getOfficialClusterIDs(ctx); qmErr == nil && officialIDs != nil {
		for _, p := range pricings {
			p.IsPlatformOfficial = officialIDs[p.ClusterId]
		}
	}

	resp := &purserpb.ListClusterPricingsResponse{Pricings: pricings}
	if int32(len(pricings)) > limit {
		resp.Pricings = pricings[:limit]
		resp.Pagination = &commonpb.CursorPaginationResponse{HasNextPage: true}
	}

	return resp, nil
}

// CheckClusterAccess verifies if a tenant can subscribe to a cluster
func (s *PurserServer) CheckClusterAccess(ctx context.Context, req *purserpb.CheckClusterAccessRequest) (*purserpb.CheckClusterAccessResponse, error) {
	tenantID := req.GetTenantId()
	clusterID := req.GetClusterId()

	if tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and cluster_id required")
	}

	// Get tenant's billing tier level from Purser's own tables (no cross-service DB access)
	tenantTierLevel, err := purserdb.New(s.db).GetActiveTenantTierLevel(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		// No active subscription = free tier (level 0)
		tenantTierLevel = 0
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	// Get cluster pricing config
	pricing, err := s.readClusterPricing(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	resp := &purserpb.CheckClusterAccessResponse{
		TenantTierLevel:   tenantTierLevel,
		RequiredTierLevel: pricing.RequiredTierLevel,
		PricingModel:      pricing.PricingModel,
	}

	// Check tier requirement
	if tenantTierLevel < pricing.RequiredTierLevel {
		resp.Allowed = false
		resp.DenialReason = fmt.Sprintf("requires tier level %d, you have %d", pricing.RequiredTierLevel, tenantTierLevel)
		return resp, nil
	}

	// Check free tier access for platform clusters
	if pricing.IsPlatformOfficial && !pricing.AllowFreeTier && tenantTierLevel == 0 {
		resp.Allowed = false
		resp.DenialReason = "this platform cluster requires a paid subscription"
		return resp, nil
	}
	kind, ownerID, _, err := s.classifyCommercialCluster(ctx, tenantID, clusterID)
	if err != nil {
		resp.Allowed = false
		resp.DenialReason = status.Convert(err).Message()
		return resp, nil
	}
	if kind == commercialKindThirdParty {
		if pricing.Id == "" {
			resp.Allowed = false
			resp.DenialReason = "third-party cluster pricing is not configured"
			return resp, nil
		}
		if ownerID == nil {
			resp.Allowed = false
			resp.DenialReason = "cluster operator is not approved for marketplace"
			return resp, nil
		}
		if err := s.requireMarketplaceOwnerApproved(ctx, *ownerID); err != nil {
			resp.Allowed = false
			resp.DenialReason = status.Convert(err).Message()
			return resp, nil
		}
	}

	resp.Allowed = true

	// Estimate cost for display
	switch pricing.PricingModel {
	case "free_unmetered":
		resp.EstimatedCost = "Free"
	case "monthly":
		resp.EstimatedCost = fmt.Sprintf("%s %s/month", pricing.BasePrice, pricing.Currency)
	case "metered":
		resp.EstimatedCost = "Usage-based pricing"
	case "tier_inherit":
		resp.EstimatedCost = "Included in your plan"
	case "custom":
		resp.EstimatedCost = "Contact for pricing"
	}

	return resp, nil
}

// CreateClusterSubscription creates a subscription for a tenant to a cluster
// Note: Invite-based subscriptions go through Quartermaster.AcceptClusterInvite instead
func (s *PurserServer) CreateClusterSubscription(ctx context.Context, req *purserpb.CreateClusterSubscriptionRequest) (*purserpb.ClusterSubscriptionResponse, error) {
	tenantID := req.GetTenantId()
	clusterID := req.GetClusterId()

	if tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and cluster_id required")
	}
	kind, ownerID, requiresApproval, err := s.classifyCommercialCluster(ctx, tenantID, clusterID)
	if err != nil {
		return nil, err
	}
	resp := &purserpb.ClusterSubscriptionResponse{
		ClusterId: clusterID,
		TenantId:  tenantID,
	}

	// A tenant's own private cluster is inherent ownership, not a commercial
	// subscription. Materialize the owner provenance without consulting pricing
	// or creating provider-side billing work.
	if kind == commercialKindTenantPrivate {
		if grantErr := s.grantClusterAccessForKind(ctx, tenantID, clusterID, kind); grantErr != nil {
			return nil, grantErr
		}
		resp.Status = "active"
		return resp, nil
	}

	// Check if tenant can access this cluster
	accessResp, err := s.CheckClusterAccess(ctx, &purserpb.CheckClusterAccessRequest{
		TenantId:  tenantID,
		ClusterId: clusterID,
	})
	if err != nil {
		return nil, err
	}
	if !accessResp.Allowed {
		return nil, status.Errorf(codes.PermissionDenied, "access denied: %s", accessResp.DenialReason)
	}

	// Platform-official access is provisioned by the tenant's billing tier.
	// Cluster pricing must never turn it into a second Stripe subscription.
	if kind == commercialKindPlatformOfficial {
		if grantErr := s.grantClusterAccessForKind(ctx, tenantID, clusterID, kind); grantErr != nil {
			return nil, grantErr
		}
		resp.Status = "active"
		return resp, nil
	}

	// Get cluster pricing to determine subscription type
	pricing, err := s.readClusterPricing(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	if ownerID == nil {
		return nil, status.Error(codes.FailedPrecondition, "cluster operator is not approved for marketplace")
	}
	if err := s.requireMarketplaceOwnerApproved(ctx, *ownerID); err != nil {
		return nil, err
	}
	approvalRequired, approvalErr := marketplaceApprovalRequired(requiresApproval, pricing.PricingModel)
	if approvalErr != nil {
		return nil, approvalErr
	}
	if approvalRequired {
		if err := s.requestMarketplaceApproval(ctx, tenantID, clusterID); err != nil {
			return nil, err
		}
		resp.Status = "pending_approval"
		return resp, nil
	}

	// Resolve based on pricing model: free/tier_inherit/metered grant
	// Quartermaster access immediately; monthly redirects to Stripe
	// checkout (access on webhook); custom requires owner approval.
	switch pricing.PricingModel {
	case "free_unmetered", "tier_inherit":
		// No payment gate. Purser still grants access because this is where
		// pricing, operator vetting, and self-hosted classification are checked.
		if grantErr := s.grantClusterAccessForKind(ctx, tenantID, clusterID, kind); grantErr != nil {
			return nil, grantErr
		}
		resp.Status = "active"

	case "monthly":
		// A tenant presented outside EUR has no Stripe subscriptions: the
		// cluster's monthly fee is a line on its Purser invoices, collected
		// with the payment method its tier activation saved.
		clusterPresentment, presentmentErr := s.tenantPresentmentCurrency(ctx, tenantID)
		if presentmentErr != nil {
			return nil, presentmentErr
		}
		if clusterPresentment != billing.LedgerCurrency {
			profile, profileErr := purserdb.New(s.db).GetTenantCollectionProfile(ctx, tenantID)
			if profileErr != nil {
				return nil, status.Errorf(codes.Internal, "load collection profile: %v", profileErr)
			}
			if profile.PaymentMethod.String != "stripe" && profile.PaymentMethod.String != "mollie" {
				return nil, status.Error(codes.FailedPrecondition, "add a card payment method before subscribing to a monthly cluster")
			}
			var subscriptionID string
			// The grant is repeatable and comes first, so a fee is never billed
			// for a cluster the tenant cannot use. Quartermaster is asked while
			// the tenant's subscription is free for others.
			openErr := subscriptions.WithOpenAccount(ctx, s.db, tenantID, func(*sql.Tx) error { return nil })
			if errors.Is(openErr, subscriptions.ErrTenantBillingClosed) {
				return nil, tenantPricingRefusal(openErr)
			}
			if openErr != nil {
				return nil, status.Errorf(codes.Internal, "record cluster subscription: %v", openErr)
			}
			if grantErr := s.grantClusterAccessForKind(ctx, tenantID, clusterID, kind); grantErr != nil {
				return nil, status.Errorf(codes.Internal, "record cluster subscription: %v", grantErr)
			}
			activateErr := subscriptions.WithOpenAccount(ctx, s.db, tenantID, func(tx *sql.Tx) error {
				var writeErr error
				subscriptionID, writeErr = purserdb.New(tx).ActivatePurserInvoicedClusterSubscription(ctx, purserdb.ActivatePurserInvoicedClusterSubscriptionParams{TenantID: tenantID, ClusterID: clusterID})
				return writeErr
			})
			if errors.Is(activateErr, subscriptions.ErrTenantBillingClosed) {
				if revokeErr := s.quartermasterClient.RevokeMaterializedClusterAccess(ctx, &quartermasterpb.RevokeMaterializedClusterAccessRequest{
					TenantId: tenantID, ClusterId: clusterID,
					AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
					AuthorizationReference: "purser:account-closed",
				}); revokeErr != nil {
					s.logger.WithError(revokeErr).WithField("tenant_id", tenantID).WithField("cluster_id", clusterID).Error("Failed to revoke cluster access of an account that closed while subscribing")
				}
				return nil, tenantPricingRefusal(activateErr)
			}
			if errors.Is(activateErr, sql.ErrNoRows) {
				return nil, status.Error(codes.FailedPrecondition, "cluster already has a Stripe subscription")
			}
			if activateErr != nil {
				return nil, status.Errorf(codes.Internal, "record cluster subscription: %v", activateErr)
			}
			resp.SubscriptionId = subscriptionID
			resp.Status = "active"
			break
		}

		// For paid monthly clusters, create Stripe checkout session
		if s.stripeClient == nil {
			s.logger.Warn("Stripe client not configured for monthly cluster subscription")
			resp.Status = "pending_payment"
			break
		}

		// A tenant that still holds a subscription to the cluster would get
		// a second Stripe subscription.
		if err := s.refuseLiveClusterSubscription(ctx, tenantID, clusterID); err != nil {
			return nil, err
		}
		clusterCurrency := strings.ToUpper(pricing.GetCurrency())
		if clusterCurrency == "" {
			clusterCurrency = billing.LedgerCurrency
		}

		// Durable intent before any Stripe side effect. Idempotency key is
		// deterministic on (tenant, cluster); repeated calls for the same
		// cluster collapse to one intent row.
		intentKey := fmt.Sprintf("stripe-cluster-checkout:%s:%s", tenantID, clusterID)
		var clusterIntentID string
		intentErr := subscriptions.WithOpenAccount(ctx, s.db, tenantID, func(tx *sql.Tx) error {
			var reserveErr error
			clusterIntentID, reserveErr = purserdb.New(tx).UpsertStripeClusterCheckoutIntent(ctx, purserdb.UpsertStripeClusterCheckoutIntentParams{TenantID: tenantID, Currency: clusterCurrency, IdempotencyKey: intentKey})
			return reserveErr
		})
		if errors.Is(intentErr, subscriptions.ErrTenantBillingClosed) {
			return nil, tenantPricingRefusal(intentErr)
		}
		if intentErr != nil {
			s.logger.WithError(intentErr).Error("Failed to record Stripe cluster checkout intent")
			return nil, status.Error(codes.Internal, "failed to record checkout intent")
		}

		priceID, err := s.clusterCheckoutStripePrice(ctx, pricing, clusterCurrency)
		if err != nil {
			s.markProviderIntentFailed(ctx, tenantID, clusterIntentID, "cluster_price_unavailable", err)
			return nil, err
		}

		// Get/create Stripe customer for this tenant
		billingEmail := req.GetBillingEmail()
		if billingEmail == "" {
			billingEmail = fmt.Sprintf("tenant+%s@example.com", tenantID[:8]) // Fallback
		}
		cust, err := s.stripeClient.CreateOrGetCustomer(ctx, stripe.CustomerInfo{
			TenantID:       tenantID,
			Email:          billingEmail,
			Name:           fmt.Sprintf("Tenant %s", tenantID[:8]),
			IdempotencyKey: "stripe-customer:" + tenantID,
			Metadata: map[string]string{
				"cluster_id": clusterID,
			},
		})
		if err != nil {
			s.logger.Error("Failed to create Stripe customer", "error", err)
			s.markProviderIntentFailed(ctx, tenantID, clusterIntentID, "customer_create_failed", err)
			return nil, status.Errorf(codes.Internal, "failed to setup payment: %v", err)
		}
		if cust.ID != "" {
			if updateErr := purserdb.New(s.db).LinkProviderIntentCustomer(ctx, purserdb.LinkProviderIntentCustomerParams{
				CustomerID: sql.NullString{String: cust.ID, Valid: true}, IntentID: clusterIntentID, TenantID: tenantID,
			}); updateErr != nil {
				s.logger.WithError(updateErr).WithField("intent_id", clusterIntentID).Warn("Failed to record provider_customer_id")
			}
		}

		// Create checkout session
		successURL := req.GetSuccessUrl()
		if successURL == "" {
			webappURL := appconfig.Runtime().WebAppURL
			if webappURL == "" {
				return nil, status.Error(codes.FailedPrecondition, "WEBAPP_PUBLIC_URL is required")
			}
			successURL = fmt.Sprintf("%s/clusters/%s?status=success", webappURL, clusterID)
		}
		cancelURL := req.GetCancelUrl()
		if cancelURL == "" {
			webappURL := appconfig.Runtime().WebAppURL
			if webappURL == "" {
				return nil, status.Error(codes.FailedPrecondition, "WEBAPP_PUBLIC_URL is required")
			}
			cancelURL = fmt.Sprintf("%s/clusters/%s?status=cancelled", webappURL, clusterID)
		}

		taxProfile, taxErr := handlers.AssessStripeTaxProfile(ctx, s.db, tenantID, ctxkeys.GetClientIP(ctx))
		if taxErr != nil {
			return nil, billingTaxRequirementError(taxErr)
		}
		if taxErr = handlers.RetainProviderTaxExpectation(ctx, s.db, tenantID, taxProfile); taxErr != nil {
			return nil, status.Error(codes.Unavailable, "retain cluster subscription tax before checkout")
		}
		taxRateID, prepareTaxErr := s.stripeClient.PrepareCustomerTax(ctx, tenantID, cust.ID, *taxProfile)
		if prepareTaxErr != nil {
			return nil, status.Error(codes.Unavailable, "prepare cluster subscription tax before checkout")
		}
		sess, err := s.stripeClient.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
			TaxRateID:      taxRateID,
			TaxProfile:     taxProfile,
			CustomerID:     cust.ID,
			TenantID:       tenantID,
			Purpose:        "cluster_subscription",
			ReservationID:  clusterIntentID,
			ReferenceID:    clusterID,
			ClusterID:      clusterID,
			PriceID:        priceID,
			Currency:       clusterCurrency,
			SuccessURL:     successURL,
			CancelURL:      cancelURL,
			IdempotencyKey: intentKey,
		})
		if err != nil {
			s.logger.Error("Failed to create Stripe checkout session", "error", err)
			s.markProviderIntentFailed(ctx, tenantID, clusterIntentID, "checkout_session_create_failed", err)
			return nil, status.Errorf(codes.Internal, "failed to create checkout: %v", err)
		}
		if sess != nil && sess.ID != "" {
			if updateErr := purserdb.New(s.db).SetProviderIntentSessionOpen(ctx, purserdb.SetProviderIntentSessionOpenParams{
				SessionID: sql.NullString{String: sess.ID, Valid: true}, IntentID: clusterIntentID, TenantID: tenantID,
			}); updateErr != nil {
				s.logger.WithError(updateErr).WithField("intent_id", clusterIntentID).Warn("Failed to record provider_session_id")
			}
		}

		var subscriptionID string
		err = subscriptions.WithOpenAccount(ctx, s.db, tenantID, func(tx *sql.Tx) error {
			var persistErr error
			subscriptionID, persistErr = purserdb.New(tx).UpsertPendingClusterCheckoutSubscription(ctx, purserdb.UpsertPendingClusterCheckoutSubscriptionParams{
				TenantID: tenantID, ClusterID: clusterID,
				CustomerID: sql.NullString{String: cust.ID, Valid: cust.ID != ""},
				SessionID:  sql.NullString{String: sess.ID, Valid: sess.ID != ""}, IntentID: clusterIntentID,
			})
			return persistErr
		})
		if errors.Is(err, subscriptions.ErrTenantBillingClosed) {
			return nil, tenantPricingRefusal(err)
		}
		if err != nil {
			s.logger.WithError(err).WithField("session_id", sess.ID).Error("Failed to record cluster subscription checkout")
			if expireErr := s.stripeClient.ExpireCheckoutSession(ctx, sess.ID); expireErr != nil {
				s.logger.WithError(expireErr).WithField("session_id", sess.ID).Error("Failed to expire Stripe checkout session after local persist failure")
			}
			s.markProviderIntentFailed(ctx, tenantID, clusterIntentID, "cluster_subscription_persist_failed", err)
			if errors.Is(err, sql.ErrNoRows) {
				// The subscription became live while this checkout was prepared.
				return nil, status.Error(codes.FailedPrecondition, "cluster subscription is already active")
			}
			return nil, status.Error(codes.Internal, "failed to record cluster subscription")
		}

		resp.SubscriptionId = subscriptionID
		resp.Status = "pending_payment"
		checkoutURL := sess.URL
		resp.CheckoutUrl = &checkoutURL
		s.logger.Info("Created Stripe checkout for cluster subscription",
			"tenant", tenantID, "cluster", clusterID, "session", sess.ID)

	case "metered":
		// Metered clusters activate immediately — usage rates against the
		// cluster's metered_rates at invoice time, no upfront payment.
		if grantErr := s.grantClusterAccessForKind(ctx, tenantID, clusterID, kind); grantErr != nil {
			return nil, grantErr
		}
		resp.Status = "active"

	case "custom":
		return nil, status.Error(codes.Internal, "custom marketplace approval was not resolved")
	}

	return resp, nil
}

// CancelClusterSubscription cancels a tenant's subscription to a cluster
func (s *PurserServer) CancelClusterSubscription(ctx context.Context, req *purserpb.CancelClusterSubscriptionRequest) (*emptypb.Empty, error) {
	tenantID := req.GetTenantId()
	clusterID := req.GetClusterId()

	if tenantID == "" || clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and cluster_id required")
	}
	kind, _, _, err := s.classifyCommercialCluster(ctx, tenantID, clusterID)
	if err != nil {
		return nil, err
	}
	switch kind {
	case commercialKindPlatformOfficial:
		return nil, status.Error(codes.FailedPrecondition, "platform-official access is managed by the tenant billing tier")
	case commercialKindTenantPrivate:
		return nil, status.Error(codes.FailedPrecondition, "cluster owners cannot cancel inherent owner access")
	}

	// Get cluster pricing to check if there's a Stripe subscription to cancel
	pricing, err := s.readClusterPricing(ctx, clusterID)
	if err != nil {
		return nil, err
	}

	if pricing.PricingModel == "monthly" {
		// A checkout that has not activated is withdrawn at the provider, so
		// it can neither be paid nor activate the cluster after this call.
		if s.billing != nil {
			withdrawn, withdrawErr := s.billing.WithdrawPendingClusterCheckout(ctx, tenantID, clusterID)
			if errors.Is(withdrawErr, billing.ErrCheckoutSettlementPending) {
				return nil, status.Error(codes.Unavailable, "the cluster checkout payment is still settling; unsubscribe again once it completes")
			}
			if withdrawErr != nil {
				s.logger.WithError(withdrawErr).WithField("tenant_id", tenantID).WithField("cluster_id", clusterID).Error("Failed to withdraw pending cluster checkout")
				return nil, status.Error(codes.Unavailable, "failed to withdraw the cluster checkout; retry")
			}
			if withdrawn {
				return &emptypb.Empty{}, nil
			}
		}
		invoiced, cancelErr := purserdb.New(s.db).CancelPurserInvoicedClusterSubscription(ctx, purserdb.CancelPurserInvoicedClusterSubscriptionParams{
			TenantID: tenantID, ClusterID: clusterID,
		})
		if cancelErr != nil {
			return nil, status.Errorf(codes.Internal, "cancel cluster subscription: %v", cancelErr)
		}
		if invoiced == 1 {
			if s.quartermasterClient != nil {
				if revokeErr := s.quartermasterClient.RevokeMaterializedClusterAccess(ctx, &quartermasterpb.RevokeMaterializedClusterAccessRequest{
					TenantId: tenantID, ClusterId: clusterID,
					AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
					AuthorizationReference: "purser:cancel",
				}); revokeErr != nil {
					s.logger.WithError(revokeErr).Warn("Failed to revoke cluster access for Purser-invoiced monthly cluster")
				}
			}
			return &emptypb.Empty{}, nil
		}
		if s.stripeClient == nil {
			return nil, status.Error(codes.Unavailable, "Stripe not configured")
		}

		stripeSubID, lookupErr := purserdb.New(s.db).GetClusterStripeSubscriptionID(ctx, purserdb.GetClusterStripeSubscriptionIDParams{
			TenantID: tenantID, ClusterID: clusterID,
		})
		if errors.Is(lookupErr, sql.ErrNoRows) || !stripeSubID.Valid {
			return nil, status.Error(codes.NotFound, "no Stripe subscription found for cluster")
		}
		if lookupErr != nil {
			return nil, status.Error(codes.Internal, "failed to load cluster subscription")
		}

		sub, cancelErr := s.stripeClient.CancelSubscription(ctx, stripeSubID.String)
		if cancelErr != nil {
			s.logger.WithError(cancelErr).Error("Failed to cancel Stripe cluster subscription")
			return nil, status.Error(codes.Internal, "failed to cancel Stripe subscription")
		}

		var periodEnd *time.Time
		if sub.Items != nil && len(sub.Items.Data) > 0 && sub.Items.Data[0].CurrentPeriodEnd > 0 {
			t := time.Unix(sub.Items.Data[0].CurrentPeriodEnd, 0)
			periodEnd = &t
		}
		ourStatus := handlers.MapStripeSubscriptionStatus(string(sub.Status), sub.CancelAtPeriodEnd)

		periodEndValue := sql.NullTime{}
		if periodEnd != nil {
			periodEndValue = sql.NullTime{Time: *periodEnd, Valid: true}
		}
		err = purserdb.New(s.db).UpdateCancelledClusterSubscription(ctx, purserdb.UpdateCancelledClusterSubscriptionParams{
			Status: ourStatus, StripeStatus: sql.NullString{String: string(sub.Status), Valid: true},
			PeriodEnd: periodEndValue, TenantID: tenantID, ClusterID: clusterID,
		})
		if err != nil {
			s.logger.WithError(err).Warn("Failed to update cluster subscription after cancellation")
		}
	} else if s.quartermasterClient != nil {
		err = s.quartermasterClient.RevokeMaterializedClusterAccess(ctx, &quartermasterpb.RevokeMaterializedClusterAccessRequest{
			TenantId: tenantID, ClusterId: clusterID,
			AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
			AuthorizationReference: "purser:cancel",
		})
		if err != nil {
			s.logger.WithError(err).Warn("Failed to revoke cluster access for non-monthly cluster")
		}
	}

	return &emptypb.Empty{}, nil
}

// ListMarketplaceClusterPricings returns paginated cluster pricings filtered by tenant tier level.
// Gateway uses this as the primary marketplace query, then enriches with Quartermaster metadata.
func (s *PurserServer) ListMarketplaceClusterPricings(ctx context.Context, req *purserpb.ListMarketplaceClusterPricingsRequest) (*purserpb.ListMarketplaceClusterPricingsResponse, error) {
	tenantID := req.GetTenantId()

	// Get tenant's billing tier level (0 if not found or no subscription)
	var tenantTierLevel int32
	if tenantID != "" {
		var err error
		tenantTierLevel, err = purserdb.New(s.db).GetActiveTenantTierLevel(ctx, tenantID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.logger.WithError(err).Warn("Failed to get tenant tier level")
		}
	}

	// Parse bidirectional pagination
	params, err := pagination.Parse(req.GetPagination())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pagination: %v", err)
	}

	totalRows, countErr := purserdb.New(s.db).CountMarketplaceClusterPricings(ctx, tenantTierLevel)
	if countErr != nil {
		return nil, status.Errorf(codes.Internal, "count query failed: %v", countErr)
	}
	total := int32(totalRows)
	if totalRows > int64(^uint32(0)>>1) {
		total = int32(^uint32(0) >> 1)
	}
	cursorAt := sql.NullTime{}
	cursorID := ""
	if params.Cursor != nil {
		cursorAt = sql.NullTime{Time: params.Cursor.Timestamp, Valid: true}
		cursorID = params.Cursor.ID
	}
	rows, err := purserdb.New(s.db).ListMarketplaceClusterPricingPage(ctx, purserdb.ListMarketplaceClusterPricingPageParams{
		TierLevel: tenantTierLevel, HasCursor: params.Cursor != nil,
		Backward: params.Direction == pagination.Backward,
		CursorAt: cursorAt, CursorID: cursorID, ResultLimit: int32(params.Limit + 1),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	var pricings []*purserpb.MarketplaceClusterPricing
	for _, row := range rows {
		p := &purserpb.MarketplaceClusterPricing{
			ClusterId: row.ClusterID, PricingModel: row.PricingModel,
			RequiredTierLevel: row.RequiredTierLevel.Int32,
			Currency:          "EUR", CreatedAt: timestamppb.New(row.CreatedAt.Time),
		}
		if row.BasePrice != "" {
			value, err := decimal.NewFromString(row.BasePrice)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "invalid base_price: %v", err)
			}
			p.MonthlyPriceCents = int32(value.Mul(decimal.NewFromInt(100)).Round(0).IntPart())
		}
		if row.Currency.Valid {
			p.Currency = row.Currency.String
		}
		pricings = append(pricings, p)
	}

	// Enrich is_platform_official from Quartermaster (cached)
	if officialIDs, qmErr := s.getOfficialClusterIDs(ctx); qmErr == nil && officialIDs != nil {
		for _, p := range pricings {
			p.IsPlatformOfficial = officialIDs[p.ClusterId]
		}
	}

	// Determine pagination info
	resultsLen := len(pricings)
	hasMore := resultsLen > int(params.Limit)
	if hasMore {
		pricings = pricings[:params.Limit]
		resultsLen = int(params.Limit)
	}

	// Reverse results for backward pagination
	if params.Direction == pagination.Backward {
		slices.Reverse(pricings)
	}

	// Build cursors
	var startCursor, endCursor string
	if len(pricings) > 0 {
		first := pricings[0]
		last := pricings[len(pricings)-1]
		startCursor = pagination.EncodeCursor(first.CreatedAt.AsTime(), first.ClusterId)
		endCursor = pagination.EncodeCursor(last.CreatedAt.AsTime(), last.ClusterId)
	}

	return &purserpb.ListMarketplaceClusterPricingsResponse{
		Pricings:   pricings,
		Pagination: pagination.BuildResponse(resultsLen, params.Limit, params.Direction, total, startCursor, endCursor),
	}, nil
}

// jsonToMap is a helper to convert JSON bytes to map for structpb
func jsonToMap(data []byte) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return make(map[string]any)
	}
	return m
}

const (
	eventPaymentCreated       = "payment_created"
	eventPaymentSucceeded     = "payment_succeeded"
	eventPaymentFailed        = "payment_failed"
	eventSubscriptionCreated  = "subscription_created"
	eventSubscriptionUpdated  = "subscription_updated"
	eventInvoicePaid          = "invoice_paid"
	eventInvoicePaymentFailed = "invoice_payment_failed"
	eventTopupCreated         = "topup_created"
	eventTopupCredited        = "topup_credited"
	eventTopupFailed          = "topup_failed"
)

// ============================================================================
// SERVER SETUP
// ============================================================================

// GRPCServerConfig contains configuration for creating a Purser gRPC server
type GRPCServerConfig struct {
	DB *sql.DB
	// AdmissionDB serves only the admission read, whose deadline is shorter than
	// a new connection's first use of its tables. Nil reads through DB.
	AdmissionDB          *sql.DB
	Logger               logging.Logger
	ServiceToken         string
	ServiceTokenAccepted string
	JWTSecret            []byte
	ValidateSession      func(context.Context, string) error
	MetadataPolicy       middleware.ServiceTokenMetadataPolicy
	GeoIPReader          *geoip.Reader
	Metrics              *ServerMetrics
	StripeClient         *stripe.Client
	MollieClient         *mollie.Client
	QuartermasterClient  *qmclient.GRPCClient
	// TenantStates tells which tenants an operator suspended. Without it every
	// suspension-guarded method is refused.
	TenantStates    *tenantstate.Guard
	CommodoreClient handlers.CommodoreClient
	ConfirmErasure  erasureserver.Confirm
	DecklogClient   *decklogclient.BatchedClient
	Billing         *handlers.Service
	WalletDiagnosis func(context.Context) (*purserpb.DiagnoseWalletsResponse, error)
	TokenHasher     *events.TokenHasher
	CertFile        string
	KeyFile         string
	AllowInsecure   bool
	// Workers runs the server's background workers; the process stops them before it closes DB. Nil gives the
	// server a set of its own that nothing stops.
	Workers *fwserver.Workers
}

func purserServiceOnlyMethods() []string {
	return []string{
		purserpb.ClusterPricingService_GetMediaPlacementQuote_FullMethodName,
		purserpb.WebhookService_ProcessWebhook_FullMethodName,
		purserpb.X402Service_GetPaymentRequirements_FullMethodName,
		purserpb.X402Service_VerifyX402Payment_FullMethodName,
		purserpb.X402Service_SettleX402Payment_FullMethodName,
		purserpb.X402Service_GetTenantX402Address_FullMethodName,
		purserpb.X402Service_ClaimX402MutationResult_FullMethodName,
		purserpb.X402Service_CompleteX402MutationResult_FullMethodName,
	}
}

func purserAuthConfig(cfg GRPCServerConfig) middleware.GRPCAuthConfig {
	return middleware.GRPCAuthConfig{
		ServiceToken:             cfg.ServiceToken,
		ServiceTokenAccepted:     cfg.ServiceTokenAccepted,
		JWTSecret:                cfg.JWTSecret,
		ValidateSession:          cfg.ValidateSession,
		RequireSessionValidation: true,
		DelegatedJWTAudience:     "purser",
		MetadataPolicy:           cfg.MetadataPolicy,
		Logger:                   cfg.Logger,
		SkipMethods: []string{
			"/grpc.health.v1.Health/Check",
			"/grpc.health.v1.Health/Watch",
		},
		ServiceOnlyMethods: purserServiceOnlyMethods(),
	}
}

func purserUnaryInterceptors(cfg GRPCServerConfig) []grpc.UnaryServerInterceptor {
	authInterceptor := middleware.GRPCAuthInterceptor(purserAuthConfig(cfg))
	var requests *prometheus.CounterVec
	var duration *prometheus.HistogramVec
	if cfg.Metrics != nil {
		requests = cfg.Metrics.GRPCRequests
		duration = cfg.Metrics.GRPCDuration
	}
	return []grpc.UnaryServerInterceptor{
		middleware.GRPCMetricsInterceptor(requests, duration),
		unaryInterceptor(cfg.Logger),
		authInterceptor,
		middleware.RequestTenantInterceptor(purserpb.BillingService_GetTenantAdmissionStatus_FullMethodName),
		apiTokenAuthorizationInterceptor(),
		billingMutationAuthorizationInterceptor(),
		tenantSuspensionInterceptor(cfg.TenantStates),
		middleware.DelegatedJWTReplayInterceptor(cfg.DB, "purser"),
		middleware.TenantIDFormatInterceptor(),
	}
}

// NewGRPCServer creates the Purser gRPC server. It waits up to two minutes for
// the gRPC TLS files, and returns early when ctx is cancelled.
func NewGRPCServer(ctx context.Context, cfg GRPCServerConfig) (*grpc.Server, error) {
	// GRPCMetricsInterceptor sits outermost so Unauthenticated / PermissionDenied
	// rejections from the auth interceptor still show up in
	// purser_grpc_requests_total.
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(purserUnaryInterceptors(cfg)...),
		grpc.ChainStreamInterceptor(
			middleware.GRPCStreamAuthInterceptor(purserAuthConfig(cfg)),
			middleware.DelegatedJWTStreamReplayInterceptor(cfg.DB, "purser"),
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
		return nil, fmt.Errorf("wait for Purser gRPC TLS files: %w", err)
	}
	tlsOpt, err := grpcutil.ServerTLS(tlsCfg, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Purser gRPC TLS: %w", err)
	}
	if tlsOpt != nil {
		opts = append(opts, tlsOpt)
	}

	if cfg.TokenHasher == nil {
		return nil, errors.New("purser gRPC server needs the usage token hasher for domain event actors")
	}
	server := grpcutil.NewServer(opts...)
	purserServer := NewPurserServer(cfg.DB, cfg.Logger, cfg.Metrics, cfg.StripeClient, cfg.MollieClient, cfg.QuartermasterClient, cfg.CommodoreClient, cfg.DecklogClient, cfg.Billing, cfg.GeoIPReader)
	purserServer.admissionDB = cfg.AdmissionDB
	purserServer.tokenHasher = cfg.TokenHasher
	purserServer.walletDiagnosis = cfg.WalletDiagnosis
	purserServer.x402handler.SetTenantStates(cfg.TenantStates)

	workers := cfg.Workers
	if workers == nil {
		workers = fwserver.NewWorkers()
	}
	purserServer.startWorkers(ctx, workers)

	purserServer.confirmErasure = cfg.ConfirmErasure
	registerPurserServices(server, purserServer)

	// Register gRPC health checking service
	hs := health.NewServer()
	fwserver.RegisterHealthServer(server, hs)
	reflection.Register(server)

	return server, nil
}

func registerPurserServices(server *grpc.Server, purserServer *PurserServer) {
	purserpb.RegisterBillingServiceServer(server, purserServer)
	purserpb.RegisterUsageServiceServer(server, purserServer)
	purserpb.RegisterSubscriptionServiceServer(server, purserServer)
	purserpb.RegisterInvoiceServiceServer(server, purserServer)
	purserpb.RegisterPaymentServiceServer(server, purserServer)
	purserpb.RegisterClusterPricingServiceServer(server, purserServer)
	purserpb.RegisterOperatorRevenueServiceServer(server, purserServer)
	purserpb.RegisterPrepaidServiceServer(server, purserServer)
	purserpb.RegisterWebhookServiceServer(server, purserServer)
	purserpb.RegisterStripeServiceServer(server, purserServer)
	purserpb.RegisterMollieServiceServer(server, purserServer)
	purserpb.RegisterX402ServiceServer(server, purserServer)
	purserpb.RegisterCryptoSweepServiceServer(server, purserServer)
	erasurepb.RegisterTenantErasureServiceServer(server, purserServer.tenantErasure())
}

// unaryInterceptor logs gRPC requests
func unaryInterceptor(logger logging.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		entry := logger.WithFields(logging.Fields{
			"method":     info.FullMethod,
			"duration":   time.Since(start),
			"error":      err,
			"request_id": ctxkeys.GetRequestID(ctx),
		})
		// SanitizeError hides the cause of a server fault from the caller.
		if grpcutil.IsServerFault(err) {
			entry.Warn("gRPC request failed")
		} else {
			entry.Info("gRPC request processed")
		}
		return resp, grpcutil.SanitizeError(err)
	}
}

// ============================================================================
// PREPAID BALANCE SERVICE IMPLEMENTATION
// ============================================================================

// GetPrepaidBalance retrieves the current prepaid balance for a tenant
func (s *PurserServer) GetPrepaidBalance(ctx context.Context, req *purserpb.GetPrepaidBalanceRequest) (*purserpb.PrepaidBalance, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	row, err := purserdb.New(s.db).GetPrepaidBalance(ctx, purserdb.GetPrepaidBalanceParams{
		TenantID: tenantID, Currency: billing.LedgerCurrency,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "no prepaid balance found for tenant %s", tenantID)
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get prepaid balance")
		return nil, status.Error(codes.Internal, "failed to get prepaid balance")
	}

	balance := purserpb.PrepaidBalance{
		Id: row.ID.String(), TenantId: row.TenantID.String(), BalanceCents: row.BalanceCents,
		Currency: row.Currency, LowBalanceThresholdCents: row.LowBalanceThresholdCents,
		ReservedBalanceCents: row.ReservedBalanceCents,
		CreatedAt:            timestamppb.New(row.CreatedAt.Time), UpdatedAt: timestamppb.New(row.UpdatedAt.Time),
	}
	balance.AvailableBalanceCents = balance.BalanceCents - balance.ReservedBalanceCents
	balance.IsLowBalance = balance.AvailableBalanceCents < balance.LowBalanceThresholdCents
	recovery := row.FreeRecoveryUntil
	if row.TierName != "free" {
		recovery = sql.NullTime{}
	}
	balance.PaymentGrace = paymentGraceSnapshot(row.BillingModel, row.SubscriptionStatus, balance.AvailableBalanceCents, row.GraceEndsAt, row.GraceCreditCents, recovery)

	// Calculate drain rate from last hour's usage deductions
	usageLastHour, err := purserdb.New(s.db).GetPrepaidDrainRate(ctx, tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.logger.WithError(err).Warn("Failed to calculate drain rate, defaulting to 0")
		usageLastHour = 0
	}
	balance.DrainRateCentsPerHour = usageLastHour

	return &balance, nil
}

// InitializePrepaidBalance creates a new prepaid balance record for a tenant
func (s *PurserServer) InitializePrepaidBalance(ctx context.Context, req *purserpb.InitializePrepaidBalanceRequest) (*purserpb.PrepaidBalance, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	currency := billing.LedgerCurrency

	threshold := req.GetLowBalanceThresholdCents()
	if threshold == 0 {
		threshold = 500 // Default $5
	}

	id := uuid.New()
	now := time.Now()

	_, err := purserdb.New(s.db).InitializePrepaidBalanceRow(ctx, purserdb.InitializePrepaidBalanceRowParams{
		ID: id, TenantID: tenantID, BalanceCents: req.GetInitialBalanceCents(), Currency: currency,
		LowBalanceThresholdCents: sql.NullInt64{Int64: threshold, Valid: true},
		Now:                      sql.NullTime{Time: now, Valid: true},
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to initialize prepaid balance")
		return nil, status.Error(codes.Internal, "failed to initialize prepaid balance")
	}

	// Fetch and return the balance (could be existing if ON CONFLICT hit)
	return s.GetPrepaidBalance(ctx, &purserpb.GetPrepaidBalanceRequest{
		TenantId: tenantID,
	})
}

// InitializePrepaidAccount creates subscription + prepaid balance for wallet provisioning.
// getOfficialClusterIDs returns the set of platform-official cluster IDs,
// cached for 5 minutes via the shared tieraccess.Reconciler. Returns nil when
// no reconciler is configured (test wiring or local dev without Quartermaster).
func (s *PurserServer) getOfficialClusterIDs(ctx context.Context) (map[string]bool, error) {
	if s.tierReconciler == nil {
		return nil, nil
	}
	return s.tierReconciler.OfficialClusterIDs(ctx)
}

// reconcileTierClusterAccess delegates to the shared tieraccess.Reconciler.
// See package tieraccess for the bidirectional grant/suspend logic and the
// deployment_tier stamp. Returns empty values when no reconciler is
// configured (test wiring).
func (s *PurserServer) reconcileTierClusterAccess(ctx context.Context, tenantID string, tierLevel int32, tierName string) ([]string, string, error) {
	if s.tierReconciler == nil {
		return nil, "", nil
	}
	return s.tierReconciler.Reconcile(ctx, tenantID, tierLevel, tierName)
}

// reconcileCanonicalTierClusterAccess prevents an earlier request from leaving
// cluster grants at a tier that was superseded by a concurrently committed
// subscription change. Each pass applies the current canonical tier and then
// verifies that the tier did not change while the external reconcile ran.
func (s *PurserServer) reconcileCanonicalTierClusterAccess(ctx context.Context, tenantID string) ([]string, string, error) {
	if s.tierReconciler == nil {
		return nil, "", nil
	}
	queries := purserdb.New(s.db)
	for attempt := 0; attempt < 4; attempt++ {
		canonical, err := queries.GetCanonicalSubscriptionTier(ctx, tenantID)
		if err != nil {
			return nil, "", fmt.Errorf("load canonical tier: %w", err)
		}
		eligible, primary, err := s.reconcileTierClusterAccess(ctx, tenantID, canonical.TierLevel, canonical.TierName)
		if err != nil {
			return nil, "", err
		}
		currentTierID, err := queries.GetTenantSubscriptionTierID(ctx, tenantID)
		if err != nil {
			return nil, "", fmt.Errorf("verify canonical tier after reconcile: %w", err)
		}
		if currentTierID == canonical.TierID {
			return eligible, primary, nil
		}
	}
	return nil, "", fmt.Errorf("subscription tier kept changing during cluster reconciliation")
}

func (s *PurserServer) invalidateTenantCache(ctx context.Context, tenantID, reason string) error {
	if s.commodoreClient == nil {
		return nil
	}
	invalidateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := s.commodoreClient.InvalidateTenantCache(invalidateCtx, tenantID, reason); err != nil {
		return err
	}
	return nil
}

func (s *PurserServer) InitializePrepaidAccount(ctx context.Context, req *purserpb.InitializePrepaidAccountRequest) (*purserpb.InitializePrepaidAccountResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	currency := billing.LedgerCurrency

	subscriptionID := uuid.New()
	balanceID := uuid.New()
	now := time.Now()

	// Use a transaction to create both subscription and balance atomically
	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		// 1. Resolve default prepaid tier
		queries := purserdb.New(tx)
		defaultTier, err := queries.GetDefaultBillingTier(ctx, true)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.FailedPrecondition, "no default prepaid billing tier configured")
		}
		if err != nil {
			s.logger.WithError(err).Error("Failed to resolve default prepaid tier")
			return txStatusErrorf(err, codes.Internal, "failed to resolve billing tier")
		}

		// 2. Create subscription with billing_model='prepaid', status='active'
		_, err = queries.EnsureDefaultTenantSubscription(ctx, purserdb.EnsureDefaultTenantSubscriptionParams{
			ID: subscriptionID, TenantID: tenantID, TierID: defaultTier.ID,
			BillingModel: "prepaid", Now: sql.NullTime{Time: now, Valid: true},
		})
		if err != nil {
			s.logger.WithError(err).Error("Failed to create prepaid subscription")
			return txStatusErrorf(err, codes.Internal, "failed to create subscription")
		}

		// 3. Create prepaid balance with initial balance 0
		_, err = queries.EnsureRuntimePrepaidBalance(ctx, purserdb.EnsureRuntimePrepaidBalanceParams{
			ID: balanceID, TenantID: tenantID, Currency: currency,
			Now: sql.NullTime{Time: now, Valid: true},
		})
		if err != nil {
			s.logger.WithError(err).Error("Failed to create prepaid balance")
			return txStatusErrorf(err, codes.Internal, "failed to create prepaid balance")
		}
		return nil
	})
	switch {
	case err == nil:
	case stage == txStageBegin:
		return nil, status.Error(codes.Internal, "failed to start transaction")
	case stage == txStageCommit:
		return nil, status.Error(codes.Internal, "failed to commit transaction")
	default:
		return nil, err
	}

	// An email and wallet signup may converge on the same tenant. Read the
	// winning subscription after ON CONFLICT instead of returning/reconciling
	// the default tier this request attempted to insert.
	actual, err := purserdb.New(s.db).GetInitializedPrepaidAccount(ctx, purserdb.GetInitializedPrepaidAccountParams{
		Currency: currency, TenantID: tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load initialized prepaid account: %v", err)
	}

	eligibleClusters, primaryCluster, clusterErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID)
	if clusterErr != nil {
		s.logger.WithError(clusterErr).WithField("tenant_id", tenantID).Warn("Failed to provision cluster access for prepaid account")
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":       tenantID,
		"subscription_id": actual.SubscriptionID.String(),
		"balance_id":      actual.BalanceID.String(),
		"tier_level":      actual.TierLevel,
	}).Info("Initialized prepaid account")

	return &purserpb.InitializePrepaidAccountResponse{
		SubscriptionId:     actual.SubscriptionID.String(),
		BalanceId:          actual.BalanceID.String(),
		TierLevel:          actual.TierLevel,
		EligibleClusterIds: eligibleClusters,
		PrimaryClusterId:   primaryCluster,
	}, nil
}

// InitializePostpaidAccount is the compatibility entry point for older callers.
func (s *PurserServer) InitializePostpaidAccount(ctx context.Context, req *purserpb.InitializePostpaidAccountRequest) (*purserpb.InitializePostpaidAccountResponse, error) {
	return s.EnsureFreeAccount(ctx, req)
}

// EnsureFreeAccount creates the default zero-priced postpaid Free subscription
// after email verification and reconciles its cluster access.
func (s *PurserServer) EnsureFreeAccount(ctx context.Context, req *purserpb.InitializePostpaidAccountRequest) (*purserpb.InitializePostpaidAccountResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	subscriptionID := uuid.New()
	now := time.Now()

	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		// Resolve default postpaid tier
		queries := purserdb.New(tx)
		defaultTier, err := queries.GetDefaultBillingTier(ctx, false)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.FailedPrecondition, "no default postpaid billing tier configured")
		}
		if err != nil {
			s.logger.WithError(err).Error("Failed to resolve default postpaid tier")
			return txStatusErrorf(err, codes.Internal, "failed to resolve billing tier")
		}

		// Create subscription with billing_model='postpaid', status='active'
		_, err = queries.EnsureDefaultTenantSubscription(ctx, purserdb.EnsureDefaultTenantSubscriptionParams{
			ID: subscriptionID, TenantID: tenantID, TierID: defaultTier.ID,
			BillingModel: "postpaid", Now: sql.NullTime{Time: now, Valid: true},
		})
		if err != nil {
			s.logger.WithError(err).Error("Failed to create postpaid subscription")
			return txStatusErrorf(err, codes.Internal, "failed to create subscription")
		}
		return nil
	})
	switch {
	case err == nil:
	case stage == txStageBegin:
		return nil, status.Error(codes.Internal, "failed to start transaction")
	case stage == txStageCommit:
		return nil, status.Error(codes.Internal, "failed to commit transaction")
	default:
		return nil, err
	}

	// Read the winning subscription after ON CONFLICT. A concurrent wallet
	// provisioning request may already have established prepaid billing.
	actual, err := purserdb.New(s.db).GetInitializedPostpaidAccount(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "load initialized free account: %v", err)
	}

	eligibleClusters, primaryCluster, clusterErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID)
	if clusterErr != nil {
		s.logger.WithError(clusterErr).WithField("tenant_id", tenantID).Warn("Failed to provision cluster access for postpaid account")
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":       tenantID,
		"subscription_id": actual.SubscriptionID.String(),
		"tier_level":      actual.TierLevel,
	}).Info("Initialized postpaid account")

	return &purserpb.InitializePostpaidAccountResponse{
		SubscriptionId:     actual.SubscriptionID.String(),
		TierLevel:          actual.TierLevel,
		EligibleClusterIds: eligibleClusters,
		PrimaryClusterId:   primaryCluster,
	}, nil
}

// TopupBalance adds funds to a tenant's prepaid balance
func (s *PurserServer) TopupBalance(ctx context.Context, req *purserpb.TopupBalanceRequest) (*purserpb.BalanceTransaction, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	amountCents := req.GetAmountCents()
	if amountCents <= 0 {
		return nil, status.Error(codes.InvalidArgument, "amount_cents must be positive")
	}

	currency := billing.LedgerCurrency

	return s.recordBalanceTransaction(ctx, tenantID, currency, amountCents, "topup", req.GetDescription(), req.ReferenceId, req.ReferenceType)
}

// DeductBalance removes funds from a tenant's prepaid balance
func (s *PurserServer) DeductBalance(ctx context.Context, req *purserpb.DeductBalanceRequest) (*purserpb.BalanceTransaction, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	amountCents := req.GetAmountCents()
	if amountCents <= 0 {
		return nil, status.Error(codes.InvalidArgument, "amount_cents must be positive")
	}

	currency := billing.LedgerCurrency

	// Deduction is stored as negative
	return s.recordBalanceTransaction(ctx, tenantID, currency, -amountCents, "usage", req.GetDescription(), req.ReferenceId, req.ReferenceType)
}

// AdjustBalance manually adjusts a tenant's prepaid balance (admin)
func (s *PurserServer) AdjustBalance(ctx context.Context, req *purserpb.AdjustBalanceRequest) (*purserpb.BalanceTransaction, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	description := req.GetDescription()
	if description == "" {
		return nil, status.Error(codes.InvalidArgument, "description is required for adjustments")
	}

	currency := billing.LedgerCurrency

	txType := "adjustment"
	if req.GetAmountCents() > 0 {
		txType = "refund" // Positive adjustments are typically refunds
	}

	var credit *operatorCredit
	if req.GetAmountCents() > 0 && req.GetReferenceType() == "operator_adjustment" && req.ReferenceId != nil {
		credit = &operatorCredit{separateFromRefund: strings.TrimSpace(req.GetSeparateFromRefundId())}
	}
	return s.recordBalanceTransactionChecked(ctx, tenantID, currency, req.GetAmountCents(), txType, description, req.ReferenceId, req.ReferenceType, credit)
}

// operatorCredit marks a wallet credit granted by staff. A staff card refund
// may already have reimbursed the purchase the credit is meant for.
type operatorCredit struct {
	// separateFromRefund is the tenant's latest staff refund, named by the
	// operator to confirm the credit reimburses something else.
	separateFromRefund string
}

// lock takes the subscription lock that approving a refund takes, so a credit
// and a refund can't both pass their checks. A tenant without a subscription
// can't have a staff refund.
func (c *operatorCredit) lock(ctx context.Context, queries *purserdb.Queries, tenantID string) error {
	if _, err := queries.LockTenantSubscriptionForProviderChange(ctx, tenantID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return txStatusErrorf(err, codes.Internal, "failed to lock the subscription for an operator credit")
	}
	return nil
}

// check refuses the credit unless it names the tenant's latest staff refund,
// or the tenant has none and the credit names none.
func (c *operatorCredit) check(ctx context.Context, queries *purserdb.Queries, tenantID string) error {
	refundID, err := queries.GetLatestOperatorInvoiceRefundID(ctx, tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return txStatusErrorf(err, codes.Internal, "failed to check staff refunds")
	}
	switch refundID {
	case c.separateFromRefund:
		return nil
	case "":
		return billingStatusWithMessage(codes.FailedPrecondition, "BALANCE_REFUND_MISMATCH",
			"This customer has no staff card refund. Remove the refund reference and try again.").Err()
	default:
		return grpcutil.BalanceRefundReviewRequired(refundID)
	}
}

func balanceTransactionFromReferenceRow(row purserdb.GetBalanceTransactionByReferenceRow) *purserpb.BalanceTransaction {
	txn := &purserpb.BalanceTransaction{
		Id: row.ID.String(), TenantId: row.TenantID.String(), AmountCents: row.AmountCents,
		BalanceAfterCents: row.BalanceAfterCents, TransactionType: row.TransactionType,
		Description: row.Description, CreatedAt: timestamppb.New(row.CreatedAt.Time),
	}
	if row.ReferenceID.Valid {
		value := row.ReferenceID.UUID.String()
		txn.ReferenceId = &value
	}
	if row.ReferenceType.Valid {
		txn.ReferenceType = &row.ReferenceType.String
	}
	return txn
}

// recordBalanceTransaction atomically updates balance and records the transaction
func (s *PurserServer) recordBalanceTransaction(
	ctx context.Context,
	tenantID, currency string,
	amountCents int64,
	txType, description string,
	referenceID, referenceType *string,
) (*purserpb.BalanceTransaction, error) {
	return s.recordBalanceTransactionChecked(ctx, tenantID, currency, amountCents, txType, description, referenceID, referenceType, nil)
}

// recordBalanceTransactionChecked is recordBalanceTransaction with the refund
// check of an operator credit. A credit that isn't nil needs a reference.
func (s *PurserServer) recordBalanceTransactionChecked(
	ctx context.Context,
	tenantID, currency string,
	amountCents int64,
	txType, description string,
	referenceID, referenceType *string,
	credit *operatorCredit,
) (*purserpb.BalanceTransaction, error) {
	// The reference is the call's idempotency key: a re-sent call with it
	// returns the first receipt, while a call without one would move the
	// balance again.
	if referenceID == nil || strings.TrimSpace(*referenceID) == "" || referenceType == nil || strings.TrimSpace(*referenceType) == "" {
		return nil, status.Error(codes.InvalidArgument, "reference_id and reference_type are required so a re-sent balance change applies once")
	}
	if !globalid.IsUUID(*referenceID) {
		return nil, status.Error(codes.InvalidArgument, "reference_id must be a UUID")
	}
	reason := description
	if credit != nil && credit.separateFromRefund != "" {
		reason += " (separate from refund " + credit.separateFromRefund + ")"
	}
	userID := middleware.GetUserID(ctx)
	actorKind := "system"
	actorID := sql.NullString{}
	if userID != "" {
		actorKind = "user"
		if _, parseErr := uuid.Parse(userID); parseErr == nil {
			actorID = sql.NullString{String: userID, Valid: true}
		}
	}
	evidenceRef := sql.NullString{String: *referenceID, Valid: true}
	txUUID := uuid.New()
	txID := txUUID.String()
	now := time.Now()
	var (
		newBalance     int64
		existingTxn    *purserpb.BalanceTransaction
		standingChange handlers.PrepaidStandingChange
	)
	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		existingTxn = nil
		standingChange = handlers.PrepaidStandingUnchanged
		queries := purserdb.New(tx)
		if credit != nil {
			if err := credit.lock(ctx, queries, tenantID); err != nil {
				return err
			}
		}
		// A credit sets the subscription's status from the balance it leaves, so it locks the subscription before the
		// balance like every other path that holds both. A debit is left to the threshold enforcer, which also stops
		// streams.
		var (
			standing *handlers.PrepaidStanding
			err      error
		)
		if amountCents > 0 {
			if standing, err = handlers.LockPrepaidStandingTx(ctx, tx, tenantID); err != nil {
				return txStatusErrorf(err, codes.Internal, "lock subscription before balance change: %v", err)
			}
		}
		if err = queries.EnsurePrepaidBalanceRow(ctx, purserdb.EnsurePrepaidBalanceRowParams{
			TenantID: tenantID, Currency: currency,
		}); err != nil {
			s.logger.WithError(err).Error("Failed to ensure prepaid balance")
			return txStatusErrorf(err, codes.Internal, "failed to initialize balance")
		}

		// Idempotency: use ON CONFLICT DO NOTHING so we can safely query in-tx
		// without aborting the transaction.
		_, insertErr := queries.InsertReferencedBalanceTransaction(ctx, purserdb.InsertReferencedBalanceTransactionParams{
			ID: txUUID, TenantID: tenantID, AmountCents: amountCents, TransactionType: txType,
			Description: sql.NullString{String: description, Valid: true}, ReferenceID: *referenceID,
			ReferenceType: sql.NullString{String: *referenceType, Valid: true},
			ActorKind:     sql.NullString{String: actorKind, Valid: true}, ActorID: actorID,
			Reason: sql.NullString{String: reason, Valid: true}, EvidenceRef: evidenceRef,
			CreatedAt: sql.NullTime{Time: now, Valid: true},
		})
		if insertErr != nil {
			if !errors.Is(insertErr, sql.ErrNoRows) {
				s.logger.WithError(insertErr).Error("Failed to insert balance transaction")
				return txStatusErrorf(insertErr, codes.Internal, "failed to record transaction")
			}

			// Conflict: return the existing transaction (and do NOT mutate balance again).
			existing, scanErr := queries.GetBalanceTransactionByReference(ctx, purserdb.GetBalanceTransactionByReferenceParams{
				TenantID: tenantID, ReferenceType: sql.NullString{String: *referenceType, Valid: true}, ReferenceID: *referenceID,
			})
			if scanErr != nil {
				if errors.Is(scanErr, sql.ErrNoRows) {
					return status.Error(codes.Internal, "duplicate transaction detected but existing record missing")
				}
				s.logger.WithError(scanErr).Error("Failed to load existing balance transaction")
				return txStatusErrorf(scanErr, codes.Internal, "failed to load existing transaction")
			}

			if existing.AmountCents != amountCents || existing.TransactionType != txType || existing.Description != description {
				return billingStatusWithMessage(codes.AlreadyExists, "BALANCE_REFERENCE_CONFLICT", "This balance reference already records a different adjustment. Inspect the original receipt before creating another adjustment.").Err()
			}

			// The balance-row ensure above must not persist on this path, so the
			// sentinel makes the helper roll back instead of commit.
			existingTxn = balanceTransactionFromReferenceRow(existing)
			return errBalanceTransactionExists
		}

		// A retry of a recorded credit returned its receipt above, so only a
		// new credit is checked. A refusal rolls back its ledger row.
		if credit != nil {
			if err = credit.check(ctx, queries, tenantID); err != nil {
				return err
			}
		}

		// Update balance and get new balance in one query
		newBalance, err = queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
			AmountCents: amountCents, TenantID: tenantID, Currency: currency,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return status.Errorf(codes.NotFound, "no prepaid balance found for tenant %s", tenantID)
		}
		if err != nil {
			s.logger.WithError(err).Error("Failed to update balance")
			return txStatusErrorf(err, codes.Internal, "failed to update balance")
		}
		if standing != nil {
			if standingChange, err = standing.SettleTx(ctx, tx); err != nil {
				return txStatusErrorf(err, codes.Internal, "set subscription status from balance: %v", err)
			}
		}

		_, err = queries.SetBalanceTransactionResult(ctx, purserdb.SetBalanceTransactionResultParams{
			BalanceAfterCents: newBalance, ID: txUUID,
		})
		if err != nil {
			s.logger.WithError(err).Error("Failed to update balance transaction")
			return txStatusErrorf(err, codes.Internal, "failed to record transaction")
		}

		if txType == "topup" && amountCents > 0 {
			topupID := *referenceID
			creditedTopupID := topupID
			creditedEvent, buildErr := billingevents.New(tenantID, creditedTopupID, &publicv1.TopupCredited{
				TopupId: creditedTopupID, Amount: &publicv1.Money{AmountMinor: amountCents, Currency: currency},
			}, s.domainActor(ctx))
			if buildErr != nil {
				return txStatusErrorf(buildErr, codes.Internal, "build topup_credited: %v", buildErr)
			}
			if _, enqErr := s.EnqueueBillingEventTx(ctx, tx, eventTopupCredited, tenantID, userID, "topup", txID, &ipcpb.BillingEvent{
				TopupId:  topupID,
				Amount:   float64(amountCents) / 100.0,
				Currency: currency,
				Status:   "credited",
			}, creditedEvent); enqErr != nil {
				s.logger.WithError(enqErr).Error("Failed to enqueue topup_credited event")
				return txStatusErrorf(enqErr, codes.Internal, "failed to enqueue topup credited event")
			}
		}
		return nil
	})
	switch {
	case err == nil:
	case errors.Is(err, errBalanceTransactionExists):
		if amountCents > 0 && s.billing != nil {
			if convergeErr := s.billing.ConvergeTenantEntitlements(ctx, tenantID); convergeErr != nil {
				s.logger.WithError(convergeErr).WithField("tenant_id", tenantID).Warn("Balance replay activation pending")
			}
		}
		return existingTxn, nil
	case stage == txStageBegin:
		return nil, status.Error(codes.Internal, "failed to begin transaction")
	case stage == txStageCommit:
		return nil, status.Error(codes.Internal, "failed to commit transaction")
	default:
		return nil, err
	}
	if amountCents > 0 && s.billing != nil {
		if convergeErr := s.billing.ConvergeTenantEntitlements(ctx, tenantID); convergeErr != nil {
			s.logger.WithError(convergeErr).WithField("tenant_id", tenantID).Warn("Balance credit activation pending")
		}
	}
	previousBalance := newBalance - amountCents

	if s.thresholdEnforcer != nil {
		if err := s.thresholdEnforcer.EnforcePrepaidThresholds(ctx, tenantID, previousBalance, newBalance); err != nil {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to enforce prepaid thresholds after balance update")
		}
	}

	// The credit set the subscription's status in its own transaction.
	if standingChange == handlers.PrepaidStandingReactivated {
		s.logger.WithFields(map[string]any{
			"tenant_id":        tenantID,
			"new_balance":      newBalance,
			"transaction_type": txType,
		}).Info("Reactivated suspended tenant after balance top-up")

		// Immediately invalidate media plane caches so reactivation takes effect
		if s.commodoreClient != nil {
			go func() {
				invalidateCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				resp, err := s.commodoreClient.InvalidateTenantCache(invalidateCtx, tenantID, "balance_topped_up")
				if err != nil {
					s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to invalidate tenant cache after reactivation")
				} else {
					s.logger.WithFields(map[string]any{
						"tenant_id":           tenantID,
						"entries_invalidated": resp.EntriesInvalidated,
					}).Info("Invalidated media plane cache after reactivation")
				}
			}()
		}
		if _, _, reconcileErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID); reconcileErr != nil {
			s.logger.WithError(reconcileErr).WithField("tenant_id", tenantID).Warn("Failed to restore DNS entitlements after balance reactivation")
		}
	}

	return &purserpb.BalanceTransaction{
		Id:                txID,
		TenantId:          tenantID,
		AmountCents:       amountCents,
		BalanceAfterCents: newBalance,
		TransactionType:   txType,
		Description:       description,
		ReferenceId:       referenceID,
		ReferenceType:     referenceType,
		CreatedAt:         timestamppb.New(now),
	}, nil
}

// ListBalanceTransactions returns transaction history for a tenant
func (s *PurserServer) ListBalanceTransactions(ctx context.Context, req *purserpb.ListBalanceTransactionsRequest) (*purserpb.ListBalanceTransactionsResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	params := purserdb.ListBalanceTransactionsParams{TenantID: tenantID}
	if req.TransactionType != nil && *req.TransactionType != "" {
		params.FilterType = true
		params.TransactionType = *req.TransactionType
	}

	if req.TimeRange != nil {
		if req.TimeRange.Start != nil {
			params.FilterStart = true
			params.StartAt = sql.NullTime{Time: req.TimeRange.Start.AsTime(), Valid: true}
		}
		if req.TimeRange.End != nil {
			params.FilterEnd = true
			params.EndAt = sql.NullTime{Time: req.TimeRange.End.AsTime(), Valid: true}
		}
	}

	rows, err := purserdb.New(s.db).ListBalanceTransactions(ctx, params)
	if err != nil {
		s.logger.WithError(err).Error("Failed to list transactions")
		return nil, status.Error(codes.Internal, "failed to list transactions")
	}
	transactions := make([]*purserpb.BalanceTransaction, 0, len(rows))
	for _, row := range rows {
		transactions = append(transactions, balanceTransactionFromListRow(row))
	}

	return &purserpb.ListBalanceTransactionsResponse{
		Transactions: transactions,
	}, nil
}

func balanceTransactionFromListRow(row purserdb.ListBalanceTransactionsRow) *purserpb.BalanceTransaction {
	txn := &purserpb.BalanceTransaction{
		Id: row.ID.String(), TenantId: row.TenantID.String(), AmountCents: row.AmountCents,
		BalanceAfterCents: row.BalanceAfterCents, TransactionType: row.TransactionType,
		Description: row.Description, CreatedAt: timestamppb.New(row.CreatedAt.Time),
	}
	if row.ReferenceID.Valid {
		value := row.ReferenceID.UUID.String()
		txn.ReferenceId = &value
	}
	if row.ReferenceType.Valid {
		txn.ReferenceType = &row.ReferenceType.String
	}
	return txn
}

// ============================================================================
// CARD TOP-UP METHODS
// ============================================================================

// CreateCardTopup creates a Stripe/Mollie checkout session for prepaid balance top-up
func (s *PurserServer) CreateCardTopup(ctx context.Context, req *purserpb.CreateCardTopupRequest) (*purserpb.CreateCardTopupResponse, error) {
	tenantID := req.GetTenantId()
	amountCents := req.GetAmountCents()
	provider := req.GetProvider()
	successURL := req.GetSuccessUrl()
	cancelURL := req.GetCancelUrl()

	// Validation
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if successURL == "" || cancelURL == "" {
		return nil, status.Error(codes.InvalidArgument, "success_url and cancel_url are required")
	}
	if provider != "stripe" && provider != "mollie" {
		return nil, status.Error(codes.InvalidArgument, "provider must be 'stripe' or 'mollie'")
	}
	// The top-up is charged in the tenant's presentment currency; the EUR
	// amount it credits is fixed at the ECB rate when the checkout is created.
	currency, currencyErr := s.tenantPresentmentCurrency(ctx, tenantID)
	if currencyErr != nil {
		return nil, currencyErr
	}
	minimumCents, minimumErr := billing.FiatTopupMinimumCents(provider, currency)
	if minimumErr != nil {
		return nil, status.Error(codes.InvalidArgument, minimumErr.Error())
	}
	if amountCents < minimumCents {
		return nil, status.Errorf(codes.InvalidArgument, "minimum %s top-up through %s is %d cents", currency, provider, minimumCents)
	}
	if amountCents > billing.MaximumTopupCents {
		return nil, status.Errorf(codes.InvalidArgument, "maximum top-up is %d cents", billing.MaximumTopupCents)
	}
	if detailsErr := s.requireCompleteBillingDetails(ctx, tenantID); detailsErr != nil {
		return nil, detailsErr
	}

	topupFX, quoteErr := fx.QuoteToEUR(ctx, s.db, currency, amountCents, time.Now().UTC())
	if quoteErr != nil {
		return nil, fxStatus(quoteErr)
	}

	advance, cash, retainedTax, taxErr := handlers.QuoteFiatPrepaidAdvance(ctx, s.db, tenantID, topupFX)
	if taxErr != nil {
		return nil, billingTaxRequirementError(taxErr)
	}
	amountCents, topupFX = cash.OriginalMinor, cash
	if amountCents > billing.MaximumTopupCents {
		return nil, status.Error(codes.InvalidArgument, "gross top-up exceeds the maximum payment amount")
	}

	userID := middleware.GetUserID(ctx)
	topupID := uuid.New().String()
	intentKey := fmt.Sprintf("prepaid-topup:%s", topupID)
	provisionalExpiresAt := time.Now().Add(24 * time.Hour)
	open, err := purserdb.New(s.db).CountOpenCardTopups(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).Error("Failed to count open top-ups")
		return nil, status.Error(codes.Internal, "failed to check open top-ups")
	}
	if open >= resourcelimits.OpenTopupsPerTenant {
		return nil, grpcutil.ResourceLimitError(grpcutil.LimitedOpenTopups, resourcelimits.OpenTopupsPerTenant)
	}
	providerIntentID, err := purserdb.New(s.db).UpsertPrepaidTopupProviderIntent(ctx, purserdb.UpsertPrepaidTopupProviderIntentParams{
		TenantID: tenantID, Provider: provider, TopupID: topupID, Currency: currency,
		AmountCents: amountCents, IdempotencyKey: intentKey,
		ExpiresAt: sql.NullTime{Time: provisionalExpiresAt, Valid: true},
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to record prepaid top-up intent")
		return nil, status.Error(codes.Internal, "failed to record top-up intent")
	}

	err = purserdb.New(s.db).InsertPendingCardTopup(ctx, purserdb.InsertPendingCardTopupParams{
		TopupID: topupID, TenantID: tenantID, Provider: provider,
		AmountCents: amountCents, Currency: currency, ExpiresAt: provisionalExpiresAt,
		BillingEmail: sqlNullString(req.BillingEmail), BillingName: sqlNullString(req.BillingName),
		BillingCompany: sqlNullString(req.BillingCompany), BillingVatNumber: sqlNullString(req.BillingVatNumber),
		IntentID:       providerIntentID,
		EurAmountCents: topupFX.EURMinor, FxUnitsPerEur: topupFX.UnitsText(),
		FxSource: topupFX.Source, FxReferenceDate: topupFX.ReferenceDate,
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to create pending topup")
		return nil, status.Error(codes.Internal, "failed to create topup record")
	}

	frozen, taxErr := purserdb.New(s.db).FreezePendingTopupTax(ctx, purserdb.FreezePendingTopupTaxParams{TenantID: tenantID, TopupID: topupID, NetEurCents: sql.NullInt64{Int64: advance.NetEUR, Valid: true}, VatEurCents: sql.NullInt64{Int64: advance.VATEUR, Valid: true}, GrossEurCents: sql.NullInt64{Int64: advance.GrossEUR, Valid: true}, TaxAssessment: retainedTax})
	if taxErr != nil || frozen != 1 {
		return nil, status.Error(codes.Internal, "retain top-up tax quote before collection")
	}

	checkoutSvc := handlers.NewCheckoutService(s.db, s.logger)
	result, err := checkoutSvc.CreateCheckout(ctx, handlers.CheckoutRequest{
		Purpose:        handlers.PurposePrepaid,
		Provider:       handlers.CheckoutProvider(provider),
		TenantID:       tenantID,
		ReferenceID:    topupID,
		AmountCents:    amountCents,
		Currency:       currency,
		SuccessURL:     successURL,
		CancelURL:      cancelURL,
		Description:    "Video streaming & infrastructure credits",
		BillingEmail:   derefString(req.BillingEmail),
		BillingName:    derefString(req.BillingName),
		BillingCompany: derefString(req.BillingCompany),
		IdempotencyKey: intentKey,
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to create checkout session")
		s.markProviderIntentFailed(ctx, tenantID, providerIntentID, "checkout_session_create_failed", err)
		failStage, failErr := runRetryableTx(ctx, s.db, func(failTx *sql.Tx) error {
			if _, markErr := purserdb.New(failTx).FailPendingCardTopup(ctx, topupID); markErr != nil {
				s.logger.WithError(markErr).WithField("topup_id", topupID).Warn("Failed to mark prepaid top-up failed")
				return markErr
			}
			if _, enqErr := s.EnqueueBillingEventTx(ctx, failTx, eventTopupFailed, tenantID, userID, "topup", topupID, &ipcpb.BillingEvent{
				TopupId:  topupID,
				Amount:   float64(amountCents) / 100.0,
				Currency: currency,
				Provider: provider,
				Status:   "failed",
			}, nil); enqErr != nil {
				s.logger.WithError(enqErr).WithField("topup_id", topupID).Warn("Failed to enqueue topup_failed event")
				return enqErr
			}
			return nil
		})
		switch {
		case failErr == nil:
		case failStage == txStageBegin:
			s.logger.WithError(failErr).WithField("topup_id", topupID).Warn("Failed to begin tx for topup_failed")
		case failStage == txStageCommit:
			s.logger.WithError(failErr).WithField("topup_id", topupID).Warn("Failed to commit topup_failed tx")
		}
		return nil, status.Errorf(codes.Internal, "failed to create checkout: %v", err)
	}

	stage, txErr := runRetryableTx(ctx, s.db, func(createdTx *sql.Tx) error {
		createdQueries := purserdb.New(createdTx)
		if err := createdQueries.OpenPrepaidTopupProviderIntent(ctx, purserdb.OpenPrepaidTopupProviderIntentParams{
			SessionID: sql.NullString{String: result.SessionID, Valid: result.SessionID != ""},
			ExpiresAt: sql.NullTime{Time: result.ExpiresAt, Valid: true}, IntentID: providerIntentID,
		}); err != nil {
			s.logger.WithError(err).WithField("intent_id", providerIntentID).Error("Failed to attach provider session to top-up intent")
			return txStatusErrorf(err, codes.Internal, "failed to attach checkout to payment intent")
		}
		if _, err := createdQueries.AttachCheckoutToPendingTopup(ctx, purserdb.AttachCheckoutToPendingTopupParams{
			SessionID: sql.NullString{String: result.SessionID, Valid: result.SessionID != ""},
			ExpiresAt: result.ExpiresAt, TopupID: topupID,
		}); err != nil {
			s.logger.WithError(err).WithField("checkout_id", result.SessionID).Error("Failed to attach provider checkout to topup")
			return txStatusErrorf(err, codes.Internal, "failed to attach checkout to topup")
		}
		if _, err := s.EnqueueBillingEventTx(ctx, createdTx, eventTopupCreated, tenantID, userID, "topup", topupID, &ipcpb.BillingEvent{
			TopupId:  topupID,
			Amount:   float64(amountCents) / 100.0,
			Currency: currency,
			Provider: provider,
			Status:   "pending",
		}, nil); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue topup_created: %v", err)
		}
		return nil
	})
	switch {
	case txErr == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "begin topup created tx: %v", txErr)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "commit topup created tx: %v", txErr)
	default:
		return nil, txErr
	}

	return &purserpb.CreateCardTopupResponse{
		TopupId:     topupID,
		CheckoutUrl: result.CheckoutURL,
		CheckoutId:  result.SessionID,
		Provider:    provider,
		AmountCents: amountCents,
		Currency:    currency,
		ExpiresAt:   timestamppb.New(result.ExpiresAt),
		Fx:          fxRecordProto(topupFX),
	}, nil
}

// GetPendingTopup returns the status of a pending top-up
func (s *PurserServer) GetPendingTopup(ctx context.Context, req *purserpb.GetPendingTopupRequest) (*purserpb.PendingTopup, error) {
	tenantID, enforceTenant, err := middleware.CustomerTenant(ctx)
	if err != nil {
		return nil, err
	}
	queries := purserdb.New(s.db)
	var topup *purserpb.PendingTopup
	if req.GetTopupId() != "" {
		if !globalid.IsUUID(req.GetTopupId()) {
			return nil, status.Error(codes.NotFound, "topup not found")
		}
		var row purserdb.GetPendingTopupByIDRow
		row, err = queries.GetPendingTopupByID(ctx, purserdb.GetPendingTopupByIDParams{
			TopupID: req.GetTopupId(), EnforceTenant: enforceTenant, TenantID: tenantID,
		})
		topup = pendingTopupFromFields(row.ID, row.TenantID, row.Provider, row.CheckoutID, row.AmountCents,
			row.Currency, row.Status, row.ExpiresAt, row.CompletedAt, row.BalanceTransactionID, row.CreatedAt, row.UpdatedAt)
		topup.Fx = fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		topup.Card = paymentCardProto(row.CardBrand, row.CardLast4, row.CardExpMonth, row.CardExpYear)
	} else if req.GetCheckoutId() != "" && req.GetProvider() != "" {
		var row purserdb.GetPendingTopupByCheckoutRow
		row, err = queries.GetPendingTopupByCheckout(ctx, purserdb.GetPendingTopupByCheckoutParams{
			Provider: req.GetProvider(), CheckoutID: sql.NullString{String: req.GetCheckoutId(), Valid: true},
			EnforceTenant: enforceTenant, TenantID: tenantID,
		})
		topup = pendingTopupFromFields(row.ID, row.TenantID, row.Provider, row.CheckoutID, row.AmountCents,
			row.Currency, row.Status, row.ExpiresAt, row.CompletedAt, row.BalanceTransactionID, row.CreatedAt, row.UpdatedAt)
		topup.Fx = fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		topup.Card = paymentCardProto(row.CardBrand, row.CardLast4, row.CardExpMonth, row.CardExpYear)
	} else {
		return nil, status.Error(codes.InvalidArgument, "topup_id or (provider + checkout_id) required")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "topup not found")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to get topup")
	}

	return topup, nil
}

// ListPendingTopups returns a list of top-ups for a tenant
func (s *PurserServer) ListPendingTopups(ctx context.Context, req *purserpb.ListPendingTopupsRequest) (*purserpb.ListPendingTopupsResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	params := purserdb.ListPendingTopupsParams{TenantID: tenantID}
	if req.Status != nil && *req.Status != "" {
		params.FilterStatus = true
		params.Status = *req.Status
	}
	rows, err := purserdb.New(s.db).ListPendingTopups(ctx, params)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to list topups")
	}
	topups := make([]*purserpb.PendingTopup, 0, len(rows))
	for _, row := range rows {
		topup := pendingTopupFromFields(row.ID, row.TenantID, row.Provider, row.CheckoutID, row.AmountCents,
			row.Currency, row.Status, row.ExpiresAt, row.CompletedAt, row.BalanceTransactionID, row.CreatedAt, row.UpdatedAt)
		topup.Fx = fxConversionProto(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		topup.Card = paymentCardProto(row.CardBrand, row.CardLast4, row.CardExpMonth, row.CardExpYear)
		topups = append(topups, topup)
	}

	return &purserpb.ListPendingTopupsResponse{
		Topups: topups,
	}, nil
}

// paymentCardProto returns the stored card of a top-up, or nil when none was
// recorded.
func paymentCardProto(brand, last4 string, expMonth, expYear int32) *purserpb.PaymentCard {
	if last4 == "" {
		return nil
	}
	return &purserpb.PaymentCard{Brand: brand, Last4: last4, ExpMonth: expMonth, ExpYear: expYear}
}

func pendingTopupFromFields(
	id, tenantID uuid.UUID,
	provider, checkoutID string,
	amountCents int64,
	currency, topupStatus string,
	expiresAt time.Time,
	completedAt sql.NullTime,
	balanceTransactionID uuid.NullUUID,
	createdAt, updatedAt sql.NullTime,
) *purserpb.PendingTopup {
	topup := &purserpb.PendingTopup{
		Id: id.String(), TenantId: tenantID.String(), Provider: provider, CheckoutId: checkoutID,
		AmountCents: amountCents, Currency: currency, Status: topupStatus,
		ExpiresAt: timestamppb.New(expiresAt), CreatedAt: timestamppb.New(createdAt.Time), UpdatedAt: timestamppb.New(updatedAt.Time),
	}
	if completedAt.Valid {
		topup.CompletedAt = timestamppb.New(completedAt.Time)
	}
	if balanceTransactionID.Valid {
		value := balanceTransactionID.UUID.String()
		topup.BalanceTransactionId = &value
	}
	return topup
}

// ============================================================================
// CRYPTO TOP-UP
// ============================================================================

// defaultNetworkForAsset returns the network on which an invoice payment or
// prepaid top-up of the given asset is settled. Arbitrum across the board:
// cheap, fast, has the Chainlink ETH/USD feed and USDC.
func defaultNetworkForAsset(asset string) string {
	switch asset {
	case "ETH", "USDC":
		return "arbitrum"
	default:
		return ""
	}
}

// cryptoQuoteRates returns the rate that converts amounts in currency to EUR
// and the USD rate that prices crypto assets, both on one ECB reference date.
// EUR takes the identity rate on the USD rate's reference date.
func (s *PurserServer) cryptoQuoteRates(ctx context.Context, currency string, on time.Time) (fx.Rate, fx.Rate, error) {
	usdRate, err := fx.Lookup(ctx, s.db, fx.USD, on)
	if err != nil {
		return fx.Rate{}, fx.Rate{}, fmt.Errorf("%w: %w", fx.ErrUnavailable, err)
	}
	switch currency {
	case fx.EUR:
		return fx.Identity(usdRate.ReferenceDate), usdRate, nil
	case fx.USD:
		return usdRate, usdRate, nil
	}
	presentmentRate, err := fx.Lookup(ctx, s.db, currency, on)
	if err != nil {
		return fx.Rate{}, fx.Rate{}, fmt.Errorf("%w: %w", fx.ErrUnavailable, err)
	}
	if !presentmentRate.ReferenceDate.Equal(usdRate.ReferenceDate) {
		return fx.Rate{}, fx.Rate{}, fmt.Errorf("%w: %s and USD reference dates differ", fx.ErrUnavailable, currency)
	}
	return presentmentRate, usdRate, nil
}

// buildDepositQuote prices amountMinor of currency in asset units: currency
// to EUR for the credit and to USD for the asset price, on one ECB reference
// date.
func (s *PurserServer) buildDepositQuote(ctx context.Context, network handlers.NetworkConfig, asset, currency string, amountMinor int64, tokenDecimals int32) (*handlers.DepositQuote, *big.Int, error) {
	presentmentRate, usdRate, err := s.cryptoQuoteRates(ctx, currency, time.Now().UTC())
	if err != nil {
		return nil, nil, err
	}
	record, err := fx.RecordToEUR(amountMinor, presentmentRate)
	if err != nil {
		return nil, nil, err
	}
	usdCentsMinor, err := fx.Cross(amountMinor, presentmentRate, usdRate)
	if err != nil {
		return nil, nil, err
	}
	if record.EURMinor <= 0 || usdCentsMinor <= 0 {
		return nil, nil, fmt.Errorf("computed deposit amount is zero")
	}

	priceQuote, err := s.priceFeed.GetAssetUSDPrice(ctx, network, asset)
	if err != nil {
		s.logger.WithError(err).WithFields(logging.Fields{
			"asset":   asset,
			"network": network.Name,
		}).Error("Failed to read asset USD price")
		return nil, nil, fmt.Errorf("price feed unavailable for %s: %w", asset, err)
	}

	amountUSD := decimal.NewFromInt(usdCentsMinor).Div(decimal.NewFromInt(100))
	amountToken := amountUSD.Div(priceQuote.PriceUSD)
	expectedBaseUnitsDec := amountToken.Mul(decimal.New(1, tokenDecimals))
	expectedBaseUnits := expectedBaseUnitsDec.Ceil().BigInt()
	if expectedBaseUnits.Sign() <= 0 {
		return nil, nil, fmt.Errorf("computed deposit amount is zero")
	}

	return &handlers.DepositQuote{
		ExpectedAmountBaseUnits: expectedBaseUnits,
		QuotedPriceUSD:          priceQuote.PriceUSD,
		FX:                      record,
		QuotedAt:                time.Now(),
		QuoteSource:             priceQuote.Source,
		CreditedAmountCurrency:  billing.LedgerCurrency,
	}, expectedBaseUnits, nil
}

// tenantPresentmentCurrency returns the currency the tenant is presented and
// charged in.
func (s *PurserServer) tenantPresentmentCurrency(ctx context.Context, tenantID string) (string, error) {
	profile, err := purserdb.New(s.db).GetTenantCollectionProfile(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", status.Error(codes.FailedPrecondition, "tenant has no billing subscription")
	}
	if err != nil {
		return "", status.Errorf(codes.Internal, "load presentment currency: %v", err)
	}
	return strings.ToUpper(strings.TrimSpace(profile.PresentmentCurrency)), nil
}

// fxStatus maps a conversion failure to a gRPC status; a missing or stale ECB
// reference rate is Unavailable so the caller retries later.
func fxStatus(err error) error {
	if errors.Is(err, fx.ErrUnavailable) || errors.Is(err, fx.ErrNoRate) || errors.Is(err, fx.ErrStaleRate) {
		return status.Errorf(codes.Unavailable, "ECB reference rate unavailable: %v", err)
	}
	return status.Errorf(codes.Internal, "currency conversion failed: %v", err)
}

// CreateCryptoTopup generates an HD-derived deposit address for prepaid balance top-up.
// This is the agent-friendly payment method - no human-in-the-loop required.
//
// The price quote is locked at this call: we read the Chainlink USD price for
// non-USDC assets, persist it on the wallet row, and credit
// `received_amount × locked_price` when the deposit confirms. The user is
// quoted an exact token amount to send.
func (s *PurserServer) CreateCryptoTopup(ctx context.Context, req *purserpb.CreateCryptoTopupRequest) (*purserpb.CreateCryptoTopupResponse, error) {
	if !appconfig.Runtime().CryptoDepositsEnabled {
		return nil, status.Error(codes.Unavailable, "new crypto deposits are temporarily disabled; existing deposits continue reconciling")
	}
	tenantID := req.GetTenantId()
	expectedAmountCents := req.GetExpectedAmountCents()
	asset := req.GetAsset()

	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if expectedAmountCents < billing.CryptoTopupFloorCents {
		return nil, status.Errorf(codes.InvalidArgument, "minimum crypto top-up is %d cent", billing.CryptoTopupFloorCents)
	}
	if expectedAmountCents > billing.MaximumTopupCents {
		return nil, status.Errorf(codes.InvalidArgument, "maximum top-up is %d cents", billing.MaximumTopupCents)
	}
	// The expected amount is denominated in the tenant's presentment currency
	// and always credits the EUR ledger.
	normalizedCurrency, currencyErr := s.tenantPresentmentCurrency(ctx, tenantID)
	if currencyErr != nil {
		return nil, currencyErr
	}
	userID := middleware.GetUserID(ctx)

	var assetStr, assetSymbol string
	switch asset {
	case purserpb.CryptoAsset_CRYPTO_ASSET_ETH:
		assetStr, assetSymbol = "ETH", "ETH"
	case purserpb.CryptoAsset_CRYPTO_ASSET_USDC:
		assetStr, assetSymbol = "USDC", "USDC"
	case purserpb.CryptoAsset_CRYPTO_ASSET_LPT:
		return nil, status.Error(codes.InvalidArgument, "LPT prepaid top-ups are not yet supported")
	default:
		return nil, status.Error(codes.InvalidArgument, "asset must be ETH or USDC")
	}

	networkName := defaultNetworkForAsset(assetStr)
	if networkName == "" {
		return nil, status.Errorf(codes.InvalidArgument, "no default network for asset %s", assetStr)
	}
	network, ok := handlers.Networks[networkName]
	if !ok {
		return nil, status.Errorf(codes.Internal, "unknown network %q", networkName)
	}
	if err := s.cryptoDepositReadiness(ctx, networkName); err != nil {
		return nil, status.Errorf(codes.Unavailable, "new crypto deposits are not ready: %v", err)
	}
	tokenDecimals, ok := handlers.TokenDecimals(assetStr)
	if !ok {
		return nil, status.Errorf(codes.Internal, "unknown token decimals for %s", assetStr)
	}

	quote, _, err := s.buildDepositQuote(ctx, network, assetStr, normalizedCurrency, expectedAmountCents, tokenDecimals)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	documentRequirement, requirementErr := s.x402handler.ApplyCryptoAdvanceQuote(ctx, tenantID, quote, req.GetClientIp())
	expectedBaseUnits := quote.ExpectedAmountBaseUnits
	expectedAmountCents = quote.FX.OriginalMinor
	if requirementErr != nil {
		return nil, billingTaxRequirementError(requirementErr)
	}
	if documentRequirement.RequiresCompleteProfile {
		return nil, cryptoBillingProfileRequiredError(documentRequirement)
	}
	quote.TaxDocumentKind = documentRequirement.DocumentKind
	quote.TaxProfile = documentRequirement.Profile

	now := time.Now()
	expiresAt, expiryErr := documentRequirement.Profile.TaxAssessment.QuoteExpiry(now.Add(24*time.Hour), now)
	if expiryErr != nil {
		return nil, billingTaxRequirementError(expiryErr)
	}

	// Re-derive token amount from the ceiled base units so the displayed
	// "send exactly X" matches what the monitor compares against.
	expectedAmountToken := decimal.NewFromBigInt(expectedBaseUnits, -tokenDecimals).StringFixedBank(tokenDecimals)

	var walletID, address string
	stage, txErr := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		if err := queries.LockTenantOpenTopups(ctx, tenantID); err != nil {
			return txStatusErrorf(err, codes.Internal, "lock open top-ups: %v", err)
		}
		open, err := queries.CountOpenCryptoTopups(ctx, tenantID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "count open top-ups: %v", err)
		}
		if open >= resourcelimits.OpenTopupsPerTenant {
			return grpcutil.ResourceLimitError(grpcutil.LimitedOpenTopups, resourcelimits.OpenTopupsPerTenant)
		}
		walletID, address, err = s.hdwallet.GenerateDepositAddressTx(ctx, tx, handlers.DepositAddressParams{
			TenantID:            tenantID,
			Purpose:             "prepaid",
			Asset:               assetStr,
			Network:             networkName,
			ExpiresAt:           expiresAt,
			ExpectedAmountCents: &expectedAmountCents,
			ClientIP:            req.GetClientIp(),
			Quote:               quote,
		})
		if err != nil {
			s.logger.WithError(err).Error("Failed to generate deposit address")
			return txStatusErrorf(err, codes.Internal, "failed to generate deposit address: %v", err)
		}

		if _, err := s.EnqueueBillingEventTx(ctx, tx, eventTopupCreated, tenantID, userID, "topup", walletID, &ipcpb.BillingEvent{
			TopupId:  walletID,
			Amount:   float64(expectedAmountCents) / 100.0,
			Currency: normalizedCurrency,
			Provider: "crypto",
			Status:   "pending",
			Asset:    assetStr,
			Network:  networkName,
		}, nil); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue crypto topup_created: %v", err)
		}
		return nil
	})
	switch {
	case txErr == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "begin crypto topup tx: %v", txErr)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "commit crypto topup tx: %v", txErr)
	default:
		return nil, txErr
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":             tenantID,
		"wallet_id":             walletID,
		"asset":                 assetStr,
		"network":               networkName,
		"address":               address,
		"expected_cents":        expectedAmountCents,
		"expected_amount_token": expectedAmountToken,
		"quoted_price_usd":      quote.QuotedPriceUSD.String(),
		"quote_source":          quote.QuoteSource,
	}).Info("Created crypto top-up deposit address")

	return &purserpb.CreateCryptoTopupResponse{
		TopupId:                 walletID,
		DepositAddress:          address,
		Asset:                   asset,
		AssetSymbol:             assetSymbol,
		ExpectedAmountCents:     expectedAmountCents,
		ExpiresAt:               timestamppb.New(expiresAt),
		ExpectedAmountBaseUnits: expectedBaseUnits.String(),
		ExpectedAmountToken:     expectedAmountToken,
		QuotedPriceUsd:          quote.QuotedPriceUSD.String(),
		QuoteSource:             quote.QuoteSource,
		QuotedAt:                timestamppb.New(quote.QuotedAt),
		Network:                 networkName,
		Fx:                      fxRecordProto(quote.FX),
	}, nil
}

// GetCryptoTopup returns the status of a crypto top-up
func (s *PurserServer) GetCryptoTopup(ctx context.Context, req *purserpb.GetCryptoTopupRequest) (*purserpb.CryptoTopup, error) {
	topupID := req.GetTopupId()
	if topupID == "" {
		return nil, status.Error(codes.InvalidArgument, "topup_id is required")
	}
	ctxTenantID := middleware.GetTenantID(ctx)
	isServiceCall := middleware.IsServiceCall(ctx)
	if !isServiceCall && ctxTenantID == "" {
		return nil, status.Error(codes.PermissionDenied, "tenant context required")
	}
	if !globalid.IsUUID(topupID) {
		return nil, status.Error(codes.NotFound, "crypto topup not found")
	}

	row, err := purserdb.New(s.db).GetPrepaidCryptoTopup(ctx, purserdb.GetPrepaidCryptoTopupParams{
		TopupID: topupID, EnforceTenant: ctxTenantID != "", TenantID: ctxTenantID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "crypto topup not found")
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get crypto topup")
		return nil, status.Error(codes.Internal, "failed to get crypto topup")
	}

	// API-facing expired state for rows that the expiry sweep hasn't yet
	// reached: pending|confirming past expires_at look 'expired' to clients.
	topup := purserpb.CryptoTopup{
		Id: row.ID, TenantId: row.TenantID, DepositAddress: row.WalletAddress,
		AssetSymbol: row.Asset, ExpectedAmountCents: row.ExpectedAmountCents.Int64,
		Status: row.Status, Confirmations: row.Confirmations,
		ExpiresAt: timestamppb.New(row.ExpiresAt), CreatedAt: timestamppb.New(row.CreatedAt.Time),
	}
	if (topup.Status == "pending" || topup.Status == "confirming") && row.ExpiresAt.Before(time.Now()) {
		topup.Status = "expired"
	}

	switch topup.AssetSymbol {
	case "ETH":
		topup.Asset = purserpb.CryptoAsset_CRYPTO_ASSET_ETH
	case "USDC":
		topup.Asset = purserpb.CryptoAsset_CRYPTO_ASSET_USDC
	case "LPT":
		topup.Asset = purserpb.CryptoAsset_CRYPTO_ASSET_LPT
	}

	topup.Currency = billing.LedgerCurrency
	if row.CreditedAmountCurrency.Valid && row.CreditedAmountCurrency.String != "" {
		topup.Currency = row.CreditedAmountCurrency.String
		topup.CreditedAmountCurrency = row.CreditedAmountCurrency.String
	}
	if row.TxHash.Valid {
		topup.TxHash = row.TxHash.String
	}
	if row.ReceivedAmountBaseUnits != "" {
		topup.ReceivedAmountBaseUnits = row.ReceivedAmountBaseUnits
		if dec, decErr := decimal.NewFromString(row.ReceivedAmountBaseUnits); decErr == nil {
			if td, ok := handlers.TokenDecimals(topup.AssetSymbol); ok {
				topup.ReceivedAmountToken = dec.Shift(-td).String()
			}
		}
	}
	if row.CreditedAmountCents.Valid {
		topup.CreditedAmountCents = row.CreditedAmountCents.Int64
	}
	if row.QuoteSource.Valid {
		topup.QuoteSource = row.QuoteSource.String
	}
	if row.Network != "" {
		topup.Network = row.Network
	}
	if row.OriginalAmountCents.Valid && row.EurAmountCents.Valid && row.FxReferenceDate.Valid {
		topup.Fx = fxConversionProto(row.OriginalAmountCents.Int64, row.OriginalCurrency, row.EurAmountCents.Int64, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate.Time)
	}
	if row.DetectedAt.Valid {
		topup.DetectedAt = timestamppb.New(row.DetectedAt.Time)
	}
	if row.CompletedAt.Valid {
		topup.CompletedAt = timestamppb.New(row.CompletedAt.Time)
	}

	return &topup, nil
}

// PromoteToPaid upgrades a prepaid account to postpaid. When req.tier_id is
// provided it must reference an active postpaid tier (tier_level >= 1, not
// is_default_prepaid); empty selects is_default_postpaid as the floor.
// Prepaid balance is carried forward as credit. The prepaid phase's closing
// statement is rated before the transaction; a subscription or usage that
// changed in between rates it again, and after the last attempt the caller
// gets codes.Aborted.
func (s *PurserServer) PromoteToPaid(ctx context.Context, req *purserpb.PromoteToPaidRequest) (*purserpb.PromoteToPaidResponse, error) {
	identityChecked := false
	for attempt := 1; ; attempt++ {
		resp, err := s.promoteToPaidOnce(ctx, req, identityChecked)
		if errors.Is(err, errFreeTierIdentityNeeded) {
			// Commodore answers with the tenant's subscription free for others.
			if refusal := s.requireFreeTierIdentity(ctx, req.GetTenantId()); refusal != nil {
				return nil, refusal
			}
			identityChecked = true
			resp, err = s.promoteToPaidOnce(ctx, req, identityChecked)
		}
		if errors.Is(err, errPhaseChangedWhileRated) && attempt < phaseCloseAttempts {
			continue
		}
		return resp, err
	}
}

// errFreeTierIdentityNeeded ends a promotion transaction that needs to know
// whether the tenant may hold a Free account.
var errFreeTierIdentityNeeded = errors.New("free tier identity needed")

// requireFreeTierIdentity refuses a move onto Free unless Commodore confirms
// the tenant has an active owner or admin with a verified email. Purser
// enforces this itself so every caller of PromoteToPaid is held to it.
func (s *PurserServer) requireFreeTierIdentity(ctx context.Context, tenantID string) error {
	if s.commodoreClient == nil {
		return status.Error(codes.Unavailable, "verified identity proof unavailable")
	}
	identityCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	eligible, err := handlers.TenantFreeTierEligible(identityCtx, s.commodoreClient, tenantID)
	if err != nil {
		return status.Errorf(codes.Unavailable, "verify identity for Free: %v", err)
	}
	if !eligible {
		return status.Error(codes.FailedPrecondition, "link and verify an email address before switching to Free")
	}
	return nil
}

func (s *PurserServer) promoteToPaidOnce(ctx context.Context, req *purserpb.PromoteToPaidRequest, identityChecked bool) (*purserpb.PromoteToPaidResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	// The promotion closes the prepaid phase with its statement, rated here
	// outside the transaction.
	phase, prepareErr := s.preparePrepaidPhaseClose(ctx, tenantID)
	if prepareErr != nil {
		return nil, prepareErr
	}
	phaseClosed := false
	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		phaseClosed = false
		queries := purserdb.New(tx)
		if _, guardErr := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.ChangePricing); guardErr != nil {
			if subscriptions.IsPricingRefusal(guardErr) {
				return tenantPricingRefusal(guardErr)
			}
			if errors.Is(guardErr, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "no subscription found for tenant")
			}
			return txStatusErrorf(guardErr, codes.Internal, "guard subscription pricing change: %v", guardErr)
		}
		subscription, err := queries.LockTenantSubscriptionForPromotion(ctx, tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "no subscription found for tenant")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to lock subscription: %v", err)
		}

		requestedTierID := strings.TrimSpace(req.GetTierId())
		if subscription.BillingModel == "postpaid" {
			if requestedTierID != "" && requestedTierID != subscription.TierID {
				return status.Error(codes.FailedPrecondition, "already postpaid on a different tier; use changeBillingTier")
			}
			if requestedTierID != "" {
				return s.retainCurrentFreeFundingPreferenceTx(ctx, tx, tenantID, requestedTierID)
			}
			return nil
		}

		if requestedTierID != "" && !globalid.IsUUID(requestedTierID) {
			return status.Error(codes.NotFound, "tier not found")
		}
		tier, err := queries.GetPostpaidPromotionTier(ctx, purserdb.GetPostpaidPromotionTierParams{
			HasRequestedTier: requestedTierID != "", RequestedTierID: requestedTierID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			if requestedTierID != "" {
				return status.Error(codes.NotFound, "tier not found")
			}
			return status.Error(codes.FailedPrecondition, "no default postpaid billing tier configured")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "failed to resolve tier: %v", err)
		}
		eligibleTier, eligibilityErr := queries.GetTierForBillingChange(ctx, tier.ID)
		if eligibilityErr != nil {
			return txStatusErrorf(eligibilityErr, codes.Internal, "load self-service promotion tier: %v", eligibilityErr)
		}
		if eligibilityErr = subscriptions.ValidateSelfServiceTier(eligibleTier); eligibilityErr != nil {
			return tenantPricingRefusal(eligibilityErr)
		}
		if strings.EqualFold(tier.TierName, "free") {
			if !identityChecked {
				return errFreeTierIdentityNeeded
			}
		} else {
			address := scanBillingAddress(subscription.BillingAddress)
			profileComplete := subscription.BillingName.Valid && strings.TrimSpace(subscription.BillingName.String) != "" &&
				subscription.BillingEmail.Valid && strings.TrimSpace(subscription.BillingEmail.String) != "" && address != nil &&
				address.Street != "" && address.City != "" && address.PostalCode != "" && address.Country != ""
			if !profileComplete {
				return invoiceProfileRequiredError(subscription.BillingName.String, subscription.BillingEmail.String, address)
			}
			providerReady := subscription.PaymentMethod.String == "stripe" && subscription.StripeSubscriptionID.Valid && subscription.StripeSubscriptionID.String != "" ||
				subscription.PaymentMethod.String == "mollie" && subscription.MollieSubscriptionID.Valid && subscription.MollieSubscriptionID.String != ""
			if !providerReady {
				return status.Error(codes.FailedPrecondition, "complete Stripe or Mollie subscription setup before enabling paid postpaid billing")
			}
		}

		if subscription.BillingModel == "prepaid" {
			if phaseClosed, err = commitPrepaidPhaseClose(ctx, tx, phase); err != nil {
				return err
			}
			if tier.TierName == "free" {
				if err = queries.BeginFreeMediaRecovery(ctx, tenantID); err != nil {
					return err
				}
			}

			_, err = queries.PromotePrepaidTenantSubscription(ctx, purserdb.PromotePrepaidTenantSubscriptionParams{
				TierID: tier.ID, TenantID: tenantID,
			})
			if err != nil {
				return txStatusErrorf(err, codes.Aborted, "subscription changed during promotion: %v", err)
			}
		}
		return nil
	})
	switch {
	case err == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "failed to begin transaction: %v", err)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "failed to commit: %v", err)
	default:
		return nil, err
	}
	if phaseClosed {
		phase.Log()
	}

	canonical, err := purserdb.New(s.db).GetCanonicalPromotedSubscription(ctx, purserdb.GetCanonicalPromotedSubscriptionParams{
		Currency: billing.LedgerCurrency, TenantID: tenantID,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "promotion committed but canonical subscription read failed: %v", err)
	}
	if canonical.BillingModel != "postpaid" {
		return nil, status.Error(codes.Aborted, "promotion did not converge to postpaid billing")
	}
	eligibleClusters, primaryCluster, clusterErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID)
	if clusterErr != nil {
		s.logger.WithError(clusterErr).WithField("tenant_id", tenantID).Error("Failed to re-evaluate cluster access after promotion")
		return nil, status.Errorf(codes.Internal, "promoted to postpaid but failed to reconcile cluster access: %v", clusterErr)
	}

	// Invalidate downstream caches so the new tier's caps + allowance state
	// propagate to Foghorn's streamContext on the next admission. Same
	// mechanism as UpdateSubscription / balance-change paths.
	if invErr := s.invalidateTenantCache(ctx, tenantID, "tier_changed"); invErr != nil {
		s.logger.WithError(invErr).WithField("tenant_id", tenantID).Error("Failed to invalidate tenant cache on promote-to-paid")
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":      tenantID,
		"tier_id":        canonical.TierID,
		"tier_level":     canonical.TierLevel.Int32,
		"credit_balance": canonical.BalanceCents,
	}).Info("Tenant promoted from prepaid to postpaid")

	return &purserpb.PromoteToPaidResponse{
		Success:            true,
		Message:            "Switched to postpaid billing",
		NewBillingModel:    "postpaid",
		CreditBalanceCents: canonical.BalanceCents,
		SubscriptionId:     canonical.SubscriptionID,
		TierLevel:          canonical.TierLevel.Int32,
		EligibleClusterIds: eligibleClusters,
		PrimaryClusterId:   primaryCluster,
	}, nil
}

// ChangeBillingTier swaps a postpaid tenant's tier. Upgrades start a fresh
// month with an unused paid-fee credit after provider and usage reconciliation.
// Accepted upgrades can remain pending. Downgrades stage
// pending_tier_id/pending_effective_at and are applied by the billing-close
// job after the current invoice clears — this avoids cutting paid
// entitlements mid-period. A staged downgrade queues the durable provider step
// that changes the next renewal; selecting the current tier cancels it.
//
// Prepaid → postpaid transitions belong on PromoteToPaid (which carries the
// prepaid balance forward as credit). Returning to prepaid is not supported.
//
// Every committed choice increments plan_choice_version. A request carrying an
// older expected_plan_version is refused with PLAN_CHANGED; a re-send with the
// request_id of the choice that last committed repeats it.
func (s *PurserServer) ChangeBillingTier(ctx context.Context, req *purserpb.ChangeBillingTierRequest) (*purserpb.ChangeBillingTierResponse, error) {
	var planVersion int64
	resp, err := s.changeBillingTier(ctx, req, &planVersion)
	if resp != nil {
		resp.PlanChoiceVersion = planVersion
	}
	return resp, err
}

func (s *PurserServer) changeBillingTier(ctx context.Context, req *purserpb.ChangeBillingTierRequest, planVersion *int64) (*purserpb.ChangeBillingTierResponse, error) {
	tenantID := req.GetTenantId()
	targetTierID := req.GetTierId()
	if tenantID == "" || targetTierID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and tier_id are required")
	}
	requestID := strings.TrimSpace(req.GetRequestId())
	if len(requestID) > 128 {
		return nil, status.Error(codes.InvalidArgument, "request_id is longer than 128 characters")
	}

	const (
		tierChangeUnchanged = iota
		tierChangeUpgrade
		tierChangeDowngrade
	)
	var (
		current   purserdb.LockTenantSubscriptionForTierChangeRow
		target    purserdb.GetTierForBillingChangeRow
		outcome   int
		effective time.Time
		upgradeID string
		// downgradeCancelled reports that selecting the current tier ended a staged downgrade.
		downgradeCancelled bool
	)
	changeTier := func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		var err error
		upgradeID = ""
		downgradeCancelled = false
		locked, guardErr := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.ChangePricing)
		if guardErr != nil {
			if errors.Is(guardErr, subscriptions.ErrPendingTierUpgrade) {
				pending, pendingErr := queries.GetPendingTierUpgrade(ctx, tenantID)
				if pendingErr != nil {
					return txStatusErrorf(pendingErr, codes.Internal, "load accepted tier upgrade: %v", pendingErr)
				}
				if pending.TierID != targetTierID {
					return tenantPricingRefusal(guardErr)
				}
				upgradeID, outcome = pending.ID, tierChangeUpgrade
				return nil
			}
			if subscriptions.IsPricingRefusal(guardErr) {
				return tenantPricingRefusal(guardErr)
			}
			if errors.Is(guardErr, sql.ErrNoRows) {
				return status.Error(codes.NotFound, "no subscription found for tenant")
			}
			return txStatusErrorf(guardErr, codes.Internal, "guard subscription pricing change: %v", guardErr)
		}
		current, err = queries.LockTenantSubscriptionForTierChange(ctx, tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "no subscription found for tenant")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "load subscription: %v", err)
		}
		if current.BillingModel != "postpaid" {
			return status.Error(codes.FailedPrecondition, "ChangeBillingTier requires postpaid billing; use PromoteToPaid for prepaid → postpaid")
		}

		if !globalid.IsUUID(targetTierID) {
			return status.Error(codes.NotFound, "target tier not found")
		}
		target, err = queries.GetTierForBillingChange(ctx, targetTierID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "target tier not found")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "load target tier: %v", err)
		}
		if reviewErr := loadCancellationReview(ctx, queries, tenantID, target.TierName, target.TierLevel.Int32, current.TierLevel.Int32); reviewErr != nil {
			return reviewErr
		}
		if eligibilityErr := subscriptions.ValidateSelfServiceTier(target); eligibilityErr != nil {
			return tenantPricingRefusal(eligibilityErr)
		}
		// Keeping the current tier (which also cancels a staged downgrade)
		// starts no new paid commitment, so it needs no billing profile or
		// collection setup.
		if targetTierID != current.TierID && !strings.EqualFold(target.TierName, "free") {
			if settleErr := s.requireSettledOnFree(ctx, queries, tenantID); settleErr != nil {
				return settleErr
			}
			collection, collectionErr := queries.GetPostpaidCollectionSetup(ctx, purserdb.GetPostpaidCollectionSetupParams{
				TenantID: tenantID, TargetTierID: targetTierID,
			})
			if collectionErr != nil {
				return txStatusErrorf(collectionErr, codes.Internal, "verify postpaid collection setup: %v", collectionErr)
			}
			address := scanBillingAddress(collection.BillingAddress)
			profileComplete := collection.BillingName.Valid && strings.TrimSpace(collection.BillingName.String) != "" &&
				collection.BillingEmail.Valid && strings.TrimSpace(collection.BillingEmail.String) != "" && address != nil &&
				address.Street != "" && address.City != "" && address.PostalCode != "" && address.Country != ""
			if !profileComplete {
				return invoiceProfileRequiredError(collection.BillingName.String, collection.BillingEmail.String, address)
			}
			collectionReady, _ := postpaidCollectionReadiness(postpaidCollectionFacts{
				PaymentMethod: collection.PaymentMethod, StripeSubscriptionID: collection.StripeSubscriptionID,
				MollieSubscriptionID: collection.MollieSubscriptionID, StripeCustomerID: collection.StripeCustomerID,
				HasValidMollieMandate: collection.HasValidMollieMandate, GrantCollection: collection.GrantCollection,
				GrantWaiveUsage: collection.GrantWaiveUsage, EffectiveBasePrice: collection.EffectiveBasePrice,
			})
			if !collectionReady {
				return billingRefusal(RefusalCollectionSetup, "complete Stripe or Mollie subscription setup before selecting a paid tier")
			}
		}

		now := time.Now()
		resolvedPeriodStart, resolvedPeriodEnd, periodErr := resolveBillingPeriod(ctx, tx, tenantID, current.BillingPeriodStart, current.BillingPeriodEnd, now)
		if periodErr != nil {
			return txStatusErrorf(periodErr, codes.Internal, "resolve billing period: %v", periodErr)
		}

		providerBilled := locked.Current.StripeSubscriptionID.String != "" || locked.Current.MollieSubscriptionID.String != ""
		downgradeStaged := locked.Current.PendingReason.String == "downgrade"
		if providerBilled && locked.Current.FreeFallbackProviderEndedAt.Valid && (downgradeStaged || targetTierID != current.TierID) {
			return billingRefusal(RefusalPaidTermEnding, "your subscription is already cancelled: the paid term runs to its end and the account then moves to Free; choose a new plan after that move")
		}
		if providerBilled && downgradeStaged {
			due, dueErr := queries.IsConfirmedDowngradeDue(ctx, tenantID)
			if dueErr != nil {
				return txStatusErrorf(dueErr, codes.Internal, "read scheduled downgrade: %v", dueErr)
			}
			if due {
				return billingRefusal(RefusalDowngradeHeld, "the scheduled downgrade is being applied with the billing period that just closed; retry after it completes")
			}
		}
		releaseFreeStop := func() error {
			if !providerBilled || !downgradeStaged {
				return nil
			}
			if s.billing == nil {
				return status.Error(codes.Unavailable, "billing transition service is unavailable")
			}
			if releaseErr := s.billing.ReleaseFreeDowngradeStopTx(ctx, tx, tenantID); releaseErr != nil {
				return txStatusErrorf(releaseErr, codes.Internal, "withdraw move to Free: %v", releaseErr)
			}
			return nil
		}
		requestProviderSync := func() error {
			if !providerBilled {
				return nil
			}
			if s.billing == nil {
				return status.Error(codes.Unavailable, "billing transition service is unavailable")
			}
			syncErr := s.billing.RequestProviderTierSyncTx(ctx, tx, tenantID)
			if errors.Is(syncErr, billing.ErrProviderTierRefused) {
				return status.Error(codes.FailedPrecondition, syncErr.Error())
			}
			if syncErr != nil {
				return txStatusErrorf(syncErr, codes.Internal, "queue provider tier change: %v", syncErr)
			}
			return nil
		}

		if targetTierID == current.TierID {
			outcome = tierChangeUnchanged
			if periodUpdateErr := queries.BackfillTenantBillingPeriod(ctx, purserdb.BackfillTenantBillingPeriodParams{
				PeriodStart: sql.NullTime{Time: resolvedPeriodStart, Valid: true},
				PeriodEnd:   sql.NullTime{Time: resolvedPeriodEnd, Valid: true}, TenantID: tenantID,
			}); periodUpdateErr != nil {
				return txStatusErrorf(periodUpdateErr, codes.Internal, "backfill billing period: %v", periodUpdateErr)
			}
			// Selecting the current tier keeps it, so a staged downgrade ends here.
			if !downgradeStaged {
				return nil
			}
			downgradeCancelled = true
			if releaseErr := releaseFreeStop(); releaseErr != nil {
				return releaseErr
			}
			if _, cancelErr := queries.CancelTenantTierDowngrade(ctx, tenantID); cancelErr != nil {
				return txStatusErrorf(cancelErr, codes.Internal, "cancel scheduled downgrade: %v", cancelErr)
			}
			return requestProviderSync()
		}

		if target.TierLevel.Int32 >= current.TierLevel.Int32 {
			if s.billing == nil {
				return status.Error(codes.Unavailable, "billing transition service is unavailable")
			}
			upgradeID, err = s.billing.StageTierUpgradeTx(ctx, tx, tenantID, targetTierID, resolvedPeriodStart, resolvedPeriodEnd)
			if subscriptions.IsPricingRefusal(err) || errors.Is(err, subscriptions.ErrPendingCheckout) {
				return tenantPricingRefusal(err)
			}
			if errors.Is(err, billing.ErrTierUpgradeRejected) || errors.Is(err, sql.ErrNoRows) {
				return status.Errorf(codes.FailedPrecondition, "start paid tier upgrade: %v", err)
			}
			if err != nil {
				return txStatusErrorf(err, codes.Internal, "record paid tier upgrade: %v", err)
			}
			outcome = tierChangeUpgrade
			return nil
		}

		// DOWNGRADE — stage for end of period. The post-commit applier in
		// jobs.go flips tier_id and reconciles after the period's invoice clears.
		outcome = tierChangeDowngrade
		if current.StripeCurrentPeriodEnd.Valid {
			effective = current.StripeCurrentPeriodEnd.Time
		} else if current.BillingPeriodEnd.Valid {
			effective = current.BillingPeriodEnd.Time
		} else {
			effective = resolvedPeriodEnd
		}
		if effective.IsZero() {
			return status.Error(codes.FailedPrecondition, "subscription has no billing_period_end; cannot schedule downgrade")
		}
		if !resolvedPeriodStart.Before(effective) {
			resolvedPeriodStart = billing.PreviousMonthlyAnniversary(effective)
		}

		if releaseErr := releaseFreeStop(); releaseErr != nil {
			return releaseErr
		}
		if err := queries.ScheduleTenantTierDowngrade(ctx, purserdb.ScheduleTenantTierDowngradeParams{
			TierID: targetTierID, EffectiveAt: sql.NullTime{Time: effective, Valid: true},
			PeriodStart: sql.NullTime{Time: resolvedPeriodStart, Valid: true},
			PeriodEnd:   sql.NullTime{Time: effective, Valid: true}, TenantID: tenantID,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "schedule downgrade: %v", err)
		}
		if err := requestProviderSync(); err != nil {
			return err
		}
		return finishCancellationReview(ctx, tenantID, targetTierID, effective)
	}
	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		choice, choiceErr := queries.LockTenantPlanChoice(ctx, tenantID)
		if errors.Is(choiceErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "no subscription found for tenant")
		}
		if choiceErr != nil {
			return txStatusErrorf(choiceErr, codes.Internal, "lock plan choice: %v", choiceErr)
		}
		*planVersion = choice.PlanChoiceVersion
		// A re-send of the choice that last committed repeats it. Any other
		// request made against an older plan is refused, so a late re-send
		// cannot undo a newer choice.
		replay := requestID != "" && requestID == choice.PlanChoiceRequestID
		if !replay && req.ExpectedPlanVersion != nil && req.GetExpectedPlanVersion() != choice.PlanChoiceVersion {
			return billingRefusal(RefusalPlanChanged, "Your plan changed after this page loaded. Reload it and choose again.")
		}
		if changeErr := changeTier(tx); changeErr != nil {
			return changeErr
		}
		if replay {
			return nil
		}
		recorded, recordErr := queries.RecordTenantPlanChoice(ctx, purserdb.RecordTenantPlanChoiceParams{RequestID: requestID, TenantID: tenantID})
		if recordErr != nil {
			return txStatusErrorf(recordErr, codes.Internal, "record plan choice: %v", recordErr)
		}
		*planVersion = recorded
		return nil
	})
	switch {
	case err == nil:
	case stage == txStageBegin:
		return nil, status.Errorf(codes.Internal, "begin tier change: %v", err)
	case stage == txStageCommit && outcome == tierChangeUnchanged:
		return nil, status.Errorf(codes.Internal, "commit unchanged tier: %v", err)
	case stage == txStageCommit && outcome == tierChangeUpgrade:
		return nil, status.Errorf(codes.Internal, "commit tier upgrade: %v", err)
	case stage == txStageCommit:
		return nil, status.Errorf(codes.Internal, "commit scheduled downgrade: %v", err)
	default:
		return nil, err
	}

	if outcome == tierChangeUnchanged {
		eligibleClusters, primaryCluster, clusterErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID)
		if clusterErr != nil {
			s.logger.WithError(clusterErr).WithField("tenant_id", tenantID).Error("reconcile cluster access for unchanged tier")
			return nil, status.Errorf(codes.Internal, "failed to reconcile cluster access for current tier: %v", clusterErr)
		}
		if invErr := s.invalidateTenantCache(ctx, tenantID, "tier_changed"); invErr != nil {
			s.logger.WithError(invErr).WithField("tenant_id", tenantID).Error("invalidate tenant cache for unchanged tier")
		}
		message := "Already on requested tier"
		if downgradeCancelled {
			message = "Scheduled downgrade cancelled"
		}
		return &purserpb.ChangeBillingTierResponse{
			Success:            true,
			Message:            message,
			AppliedTierId:      current.TierID,
			EligibleClusterIds: eligibleClusters,
			PrimaryClusterId:   primaryCluster,
		}, nil
	}

	if outcome == tierChangeUpgrade {
		_, processErr := s.billing.ProcessTierUpgrade(ctx, tenantID, upgradeID)
		canonical, readErr := purserdb.New(s.db).GetTenantCollectionProfile(ctx, tenantID)
		if readErr != nil {
			return nil, status.Errorf(codes.Unavailable, "upgrade accepted; outcome read failed: %v", readErr)
		}
		if canonical.TierID != targetTierID {
			closed, closureErr := purserdb.New(s.db).IsTenantBillingClosed(ctx, tenantID)
			if closureErr != nil {
				return nil, status.Errorf(codes.Unavailable, "upgrade accepted; account outcome read failed: %v", closureErr)
			}
			if closed {
				return nil, status.Error(codes.FailedPrecondition, subscriptions.ErrTenantBillingClosed.Error())
			}
			if errors.Is(processErr, billing.ErrTierUpgradeRejected) {
				return nil, status.Error(codes.FailedPrecondition, processErr.Error())
			}
			if processErr != nil {
				s.logger.WithError(processErr).WithField("tenant_id", tenantID).Warn("Accepted tier upgrade awaits durable reconciliation")
			}
			return &purserpb.ChangeBillingTierResponse{Success: true, Message: "Upgrade accepted; payment and billing boundary are being reconciled", PendingTierId: targetTierID}, nil
		}
		if processErr != nil {
			s.logger.WithError(processErr).WithField("tenant_id", tenantID).Warn("Tier upgrade committed; post-commit work will retry")
		}
		eligibleClusters, primaryCluster, clusterErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID)
		if clusterErr != nil {
			s.logger.WithError(clusterErr).WithField("tenant_id", tenantID).Error("reconcile cluster access after tier change")
			// The durable upgrade inbox retries convergence after the pricing commit.

		}
		if invErr := s.invalidateTenantCache(ctx, tenantID, "tier_changed"); invErr != nil {
			s.logger.WithError(invErr).WithField("tenant_id", tenantID).Error("invalidate tenant cache after tier change")
		}

		s.logger.WithFields(logging.Fields{
			"tenant_id":  tenantID,
			"to_tier":    targetTierID,
			"upgrade_id": upgradeID,
		}).Info("Billing tier upgraded")

		return &purserpb.ChangeBillingTierResponse{
			Success:            true,
			Message:            "Tier upgrade applied",
			AppliedTierId:      targetTierID,
			EligibleClusterIds: eligibleClusters,
			PrimaryClusterId:   primaryCluster,
		}, nil
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":    tenantID,
		"from_tier":    current.TierID,
		"to_tier":      targetTierID,
		"effective_at": effective,
	}).Info("Billing tier downgrade scheduled")

	return &purserpb.ChangeBillingTierResponse{
		Success:       true,
		Message:       "Downgrade scheduled for end of current billing period",
		PendingTierId: targetTierID,
		EffectiveAt:   timestamppb.New(effective),
	}, nil
}

// Helper functions for optional proto fields
func sqlNullString(s *string) sql.NullString {
	if s == nil || *s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// txStage names the step of a retrying transaction that produced its final
// error, so RPC handlers keep distinct begin, body, and commit failure messages.
type txStage int

const (
	txStageBegin txStage = iota
	txStageBody
	txStageCommit
)

// runRetryableTx runs fn through fwdb.WithRetryablePostgresTxWithHook. fn may
// run more than once, so it must only touch the database through tx.
func runRetryableTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) (txStage, error) {
	stage := txStageBegin
	err := fwdb.WithRetryablePostgresTxWithHook(ctx, db, nil, func(error, int) {
		stage = txStageBegin
	}, func(tx *sql.Tx) error {
		stage = txStageBody
		if err := fn(tx); err != nil {
			return err
		}
		stage = txStageCommit
		return nil
	})
	return stage, err
}

// txStatusError is a gRPC status that still unwraps to its database cause, so
// fwdb.IsRetryablePostgresError can classify failures raised inside a
// retrying transaction body.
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

// errBalanceTransactionExists rolls back recordBalanceTransaction when its
// reference already has a recorded transaction.
var errBalanceTransactionExists = errors.New("balance transaction reference already recorded")

func currentBillingPeriod(now time.Time) (time.Time, time.Time) {
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	return start, start.AddDate(0, 1, 0)
}

func resolveBillingPeriod(ctx context.Context, queryer purserdb.DBTX, tenantID string, start, end sql.NullTime, now time.Time) (time.Time, time.Time, error) {
	if start.Valid && end.Valid && end.Time.After(start.Time) {
		return start.Time, end.Time, nil
	}

	invoice, err := purserdb.New(queryer).GetOpenInvoiceBillingPeriod(ctx, purserdb.GetOpenInvoiceBillingPeriodParams{
		TenantID: tenantID, Now: sql.NullTime{Time: now, Valid: true},
	})
	if err == nil && invoice.PeriodStart.Valid && invoice.PeriodEnd.Valid && invoice.PeriodEnd.Time.After(invoice.PeriodStart.Time) {
		return invoice.PeriodStart.Time, invoice.PeriodEnd.Time, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, time.Time{}, fmt.Errorf("load open invoice period: %w", err)
	}

	periodStart, periodEnd := currentBillingPeriod(now)
	return periodStart, periodEnd, nil
}

// Ensure unused imports don't cause errors
// ============================================================================
// WEBHOOK SERVICE IMPLEMENTATION
// ============================================================================

// ProcessWebhook handles incoming webhooks from the Gateway.
// The Gateway packages raw HTTP (body + headers) into a WebhookRequest and
// routes it here via gRPC. Signature verification happens in the handlers.
func (s *PurserServer) ProcessWebhook(ctx context.Context, req *sharedpb.WebhookRequest) (*sharedpb.WebhookResponse, error) {
	provider := req.GetProvider()
	body := req.GetBody()
	headers := req.GetHeaders()

	s.logger.WithFields(logging.Fields{
		"provider":  provider,
		"body_size": len(body),
		"source_ip": req.GetSourceIp(),
	}).Info("Processing webhook via gRPC")

	var success bool
	var errMsg string
	var statusCode int

	switch provider {
	case "stripe":
		success, errMsg, statusCode = s.billing.ProcessStripeWebhookGRPC(body, headers)
	case "mollie":
		success, errMsg, statusCode = s.billing.ProcessMollieWebhookGRPC(body, headers)
	default:
		s.logger.WithField("provider", provider).Warn("Unknown webhook provider")
		return &sharedpb.WebhookResponse{
			Success:    false,
			Error:      "unknown provider: " + provider,
			StatusCode: 400,
		}, nil
	}

	return &sharedpb.WebhookResponse{
		Success:    success,
		Error:      errMsg,
		StatusCode: int32(statusCode),
	}, nil
}

// ============================================================================
// STRIPE SERVICE IMPLEMENTATION
// ============================================================================

// CreateCheckoutSession creates a Stripe Checkout Session for subscription
func (s *PurserServer) CreateCheckoutSession(ctx context.Context, req *purserpb.CreateStripeCheckoutRequest) (*purserpb.CreateStripeCheckoutResponse, error) {
	if s.stripeClient == nil {
		return nil, status.Error(codes.Unavailable, "Stripe not configured")
	}

	tenantID := req.GetTenantId()
	tierID := req.GetTierId()
	billingPeriod := req.GetBillingPeriod()
	successURL := req.GetSuccessUrl()
	cancelURL := req.GetCancelUrl()

	if tenantID == "" || tierID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and tier_id are required")
	}
	if successURL == "" || cancelURL == "" {
		return nil, status.Error(codes.InvalidArgument, "success_url and cancel_url are required")
	}
	if err := s.requireCompleteBillingDetails(ctx, tenantID); err != nil {
		return nil, err
	}

	if policyErr := s.requireProviderCheckout(ctx, tenantID); policyErr != nil {
		return nil, policyErr
	}

	if eligibilityErr := s.requireSelfServiceCheckout(ctx, tenantID, tierID, "stripe"); eligibilityErr != nil {
		return nil, eligibilityErr
	}

	// Get billing tier to find Stripe price ID
	queries := purserdb.New(s.db)
	tier, err := queries.GetStripeTierCheckoutConfig(ctx, purserdb.GetStripeTierCheckoutConfigParams{
		Yearly: billingPeriod == "yearly", TierID: tierID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "tier not found: %s", tierID)
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get billing tier")
		return nil, status.Error(codes.Internal, "failed to get billing tier")
	}
	// Tenants presented outside EUR have no Stripe subscription: a Stripe
	// price is fixed in EUR, so Checkout only saves a card and Purser charges
	// the base fee off-session at the ECB rate of each period start.
	presentmentCurrency, presentmentErr := s.tenantPresentmentCurrency(ctx, tenantID)
	if presentmentErr != nil {
		return nil, presentmentErr
	}
	setupMode := presentmentCurrency != billing.LedgerCurrency
	if tier.PriceID == "" && !setupMode {
		return nil, status.Errorf(codes.FailedPrecondition, "tier %s has no Stripe %s price configured", tier.TierName, billingPeriod)
	}
	currency := strings.ToUpper(tier.Currency)
	if currency == "" {
		currency = billing.LedgerCurrency
	}
	if setupMode {
		currency = presentmentCurrency
	}

	// Preflight: confirm a tenant_subscriptions row exists and isn't holding
	// an unrelated staged tier change. Read-only so a Commodore / Stripe
	// failure later cannot leak a pending_tier_id write. The actual stage
	// happens after the Stripe session is accepted.
	pending, preflightErr := queries.GetTenantPendingTierState(ctx, tenantID)
	if errors.Is(preflightErr, sql.ErrNoRows) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"no tenant_subscriptions row for tenant %s; bootstrap must seed one before checkout", tenantID)
	}
	if preflightErr != nil {
		s.logger.WithError(preflightErr).Error("Failed to read pending tier state")
		return nil, status.Error(codes.Internal, "failed to read pending tier state")
	}
	if pending.PendingTierID != "" && pending.PendingReason.String != "" && pending.PendingReason.String != "stripe_checkout" {
		return nil, status.Errorf(codes.FailedPrecondition,
			"a %s is already staged for this tenant (pending_tier_id=%s); cancel it before starting a new checkout",
			pending.PendingReason.String, pending.PendingTierID)
	}

	// Get tenant primary user info via Commodore gRPC (not direct DB access)
	primaryUser, err := s.commodoreClient.GetTenantPrimaryUser(ctx, tenantID)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, status.Error(codes.FailedPrecondition, "no billing email on account")
		}
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID,
			"error":     err,
		}).Error("Failed to get tenant primary user from Commodore")
		return nil, status.Error(codes.Internal, "failed to get tenant info")
	}
	email := primaryUser.Email
	name := primaryUser.Name
	if name == "" {
		name = email
	}

	// Insert a durable payment_provider_intents row before any external
	// side effect so a crash or timeout between provider calls never leaves
	// a Stripe customer/session without local audit trail. The
	// logical key identifies (tenant, tier). An outstanding attempt retains
	// its provider key; a new attempt preserves the settled receipt.
	intentKey := fmt.Sprintf("stripe-tenant-checkout:%s:%s", tenantID, tierID)
	if setupMode {
		intentKey = fmt.Sprintf("stripe-tenant-setup:%s:%s:%s", tenantID, tierID, presentmentCurrency)
	}
	intentID, intentErr := subscriptions.ReserveCheckout(ctx, s.db, tenantID, func(tx *sql.Tx) (string, error) {
		return purserdb.New(tx).UpsertStripeTenantCheckoutIntent(ctx, purserdb.UpsertStripeTenantCheckoutIntentParams{
			TenantID: tenantID, TierID: tierID, Currency: currency, IdempotencyKey: intentKey,
		})
	})
	if intentErr != nil {
		if subscriptions.IsPricingRefusal(intentErr) || errors.Is(intentErr, subscriptions.ErrPendingCheckout) {
			return nil, tenantPricingRefusal(intentErr)
		}
		s.logger.WithError(intentErr).Error("Failed to record Stripe tenant checkout intent")
		return nil, status.Error(codes.Internal, "failed to record checkout intent")
	}
	intentKey, err = purserdb.New(s.db).GetProviderCheckoutReservationKey(ctx, purserdb.GetProviderCheckoutReservationKeyParams{TenantID: tenantID, IntentID: intentID})
	if err != nil {
		s.markProviderIntentFailed(ctx, tenantID, intentID, "checkout_preflight_failed", err)
		return nil, status.Errorf(codes.Internal, "load checkout reservation key: %v", err)
	}
	reservation, err := purserdb.New(s.db).GetProviderCheckoutReservation(ctx, purserdb.GetProviderCheckoutReservationParams{TenantID: tenantID, IntentID: intentID})
	if err != nil {
		s.markProviderIntentFailed(ctx, tenantID, intentID, "checkout_preflight_failed", err)
		return nil, status.Errorf(codes.Internal, "load checkout deadline: %v", err)
	}
	if !reservation.ExpiresAt.Valid || !reservation.ExpiresAt.Time.After(time.Now()) {
		return nil, status.Error(codes.FailedPrecondition, "checkout expired; start a fresh checkout")
	}

	// Get or create Stripe customer
	customer, err := s.stripeClient.CreateOrGetCustomer(ctx, stripe.CustomerInfo{
		TenantID:       tenantID,
		Email:          email,
		Name:           name,
		IdempotencyKey: "stripe-customer:" + tenantID,
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to create/get Stripe customer")
		s.markProviderIntentFailed(ctx, tenantID, intentID, "customer_create_failed", err)
		return nil, status.Error(codes.Internal, "failed to create Stripe customer")
	}
	if customer.ID != "" {
		if updateErr := queries.SetProviderIntentCustomer(ctx, purserdb.SetProviderIntentCustomerParams{TenantID: tenantID,
			CustomerID: sql.NullString{String: customer.ID, Valid: true}, IntentID: intentID,
		}); updateErr != nil {
			s.markProviderIntentFailed(ctx, tenantID, intentID, "customer_mapping_failed", updateErr)
			return nil, status.Errorf(codes.Internal, "record checkout customer: %v", updateErr)
		}
	}

	// Create checkout session
	var sess *stripelib.CheckoutSession
	if setupMode {
		providerParams := stripe.SetupCheckoutParams{
			CustomerID:     customer.ID,
			TenantID:       tenantID,
			TierID:         tierID,
			Currency:       currency,
			SuccessURL:     successURL,
			CancelURL:      cancelURL,
			IdempotencyKey: intentKey, ReservationID: intentID, ExpiresAt: reservation.ExpiresAt.Time, ExistingSessionID: reservation.ProviderSessionID.String, ResumeOnly: reservation.AttemptCount > 0,
		}
		journal, journalErr := subscriptions.SaveProviderRequest(ctx, s.db, tenantID, intentID, "stripe", "stripe_setup", s.stripeClient.CredentialFingerprint(), &providerParams)
		if journalErr != nil {
			return nil, checkoutRequestError(journalErr)
		}
		providerParams.ReplayBefore = journal.ReplayBefore
		providerParams.ResumeOnly = reservation.AttemptCount > 0
		providerParams.ExistingSessionID = reservation.ProviderSessionID.String
		sess, err = s.stripeClient.CreateSetupCheckoutSession(ctx, providerParams)
	} else {
		taxProfile, taxErr := handlers.AssessStripeTaxProfile(ctx, s.db, tenantID, ctxkeys.GetClientIP(ctx))
		if taxErr != nil {
			return nil, billingTaxRequirementError(taxErr)
		}
		if taxErr = handlers.RetainProviderTaxExpectation(ctx, s.db, tenantID, taxProfile); taxErr != nil {
			return nil, status.Error(codes.Unavailable, "retain subscription tax before checkout")
		}
		taxRateID, prepareTaxErr := s.stripeClient.PrepareCustomerTax(ctx, tenantID, customer.ID, *taxProfile)
		if prepareTaxErr != nil {
			return nil, status.Error(codes.Unavailable, "prepare subscription tax before checkout")
		}
		providerParams := stripe.CheckoutSessionParams{
			TaxRateID:      taxRateID,
			TaxProfile:     taxProfile,
			CustomerID:     customer.ID,
			TenantID:       tenantID,
			TierID:         tierID,
			Purpose:        "subscription",
			ReferenceID:    tierID,
			PriceID:        tier.PriceID,
			Currency:       currency,
			SuccessURL:     successURL,
			CancelURL:      cancelURL,
			IdempotencyKey: intentKey, ReservationID: intentID, ExpiresAt: reservation.ExpiresAt.Time, ExistingSessionID: reservation.ProviderSessionID.String, ResumeOnly: reservation.AttemptCount > 0,
		}
		journal, journalErr := subscriptions.SaveProviderRequest(ctx, s.db, tenantID, intentID, "stripe", "stripe_checkout", s.stripeClient.CredentialFingerprint(), &providerParams)
		if journalErr != nil {
			return nil, checkoutRequestError(journalErr)
		}
		providerParams.ReplayBefore = journal.ReplayBefore
		providerParams.ResumeOnly = reservation.AttemptCount > 0
		providerParams.ExistingSessionID = reservation.ProviderSessionID.String
		sess, err = s.stripeClient.CreateCheckoutSession(ctx, providerParams)
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to create Stripe checkout session")
		s.markProviderIntentFailed(ctx, tenantID, intentID, "checkout_session_create_failed", err)
		return nil, status.Error(codes.Internal, "failed to create checkout session")
	}
	if sess != nil && sess.Status == "expired" {
		if err = s.finishProviderCheckout(ctx, tenantID, intentID, "expired", sess.ID, ""); err != nil {
			return nil, status.Errorf(codes.Internal, "record expired checkout: %v", err)
		}
		return nil, status.Error(codes.FailedPrecondition, "previous checkout expired; retry to start a fresh checkout")
	}
	if sess != nil && sess.ID != "" {
		if updateErr := queries.SetProviderIntentSessionOpen(ctx, purserdb.SetProviderIntentSessionOpenParams{TenantID: tenantID,
			SessionID: sql.NullString{String: sess.ID, Valid: true}, IntentID: intentID,
		}); updateErr != nil {
			s.logger.WithError(updateErr).WithField("intent_id", intentID).Warn("Failed to record provider_session_id")
			if expireErr := s.expireProviderCheckout(ctx, tenantID, intentID, sess.ID); expireErr != nil {
				s.logger.WithError(expireErr).WithField("intent_id", intentID).Warn("Checkout response binding failed; provider session could not be expired")
			}
			return nil, status.Errorf(codes.Internal, "checkout response binding failed; retry: %v", updateErr)
		}
	}

	// Stage the target tier only after Stripe accepts the session so a
	// failed preflight call earlier in this RPC doesn't leak a half-staged
	// tier. The WHERE guard still refuses to overwrite a non-Stripe pending
	// change in case a race opened a downgrade since the preflight read.
	stageRows, stageErr := queries.StageStripeCheckoutTier(ctx, purserdb.StageStripeCheckoutTierParams{
		TierID: tierID, IntentID: intentID, TenantID: tenantID,
	})
	if stageErr != nil {
		s.logger.WithError(stageErr).WithField("session_id", sess.ID).Error("Failed to stage pending tier after Stripe checkout creation")
		if expireErr := s.expireProviderCheckout(ctx, tenantID, intentID, sess.ID); expireErr != nil {
			s.logger.WithError(expireErr).WithField("session_id", sess.ID).Error("Failed to expire Stripe checkout session after local staging failure")
			return nil, status.Errorf(codes.Internal, "failed to stage pending tier and failed to expire Stripe checkout session %s: %v", sess.ID, expireErr)
		}
		return nil, status.Error(codes.Internal, "failed to stage pending tier")
	}
	if stageRows == 0 {
		state, readErr := queries.GetProviderCheckoutReservationStatus(ctx, purserdb.GetProviderCheckoutReservationStatusParams{TenantID: tenantID, IntentID: intentID})
		if readErr != nil {
			return nil, status.Errorf(codes.Internal, "read checkout reservation: %v", readErr)
		}
		if state == "succeeded" {
			return &purserpb.CreateStripeCheckoutResponse{SessionId: sess.ID, CheckoutUrl: sess.URL}, nil
		}

		// Race: a non-Stripe pending change appeared between preflight and
		// stage. Expire the live Stripe session so external checkout state
		// cannot advance while Purser refuses to stage the local target tier.
		s.logger.WithFields(logging.Fields{
			"tenant_id":  tenantID,
			"session_id": sess.ID,
		}).Warn("Stripe checkout session created but pending_tier_id stage skipped due to race; expiring session")
		if expireErr := s.expireProviderCheckout(ctx, tenantID, intentID, sess.ID); expireErr != nil {
			s.logger.WithError(expireErr).WithField("session_id", sess.ID).Error("Failed to expire Stripe checkout session after pending-tier race")
			return nil, status.Errorf(codes.Internal, "pending tier changed during checkout and failed to expire Stripe checkout session %s: %v", sess.ID, expireErr)
		}
		return nil, status.Error(codes.FailedPrecondition, "pending tier changed during checkout; start a new checkout after resolving the pending change")
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":  tenantID,
		"tier_id":    tierID,
		"session_id": sess.ID,
	}).Info("Created Stripe checkout session")

	return &purserpb.CreateStripeCheckoutResponse{
		CheckoutUrl: sess.URL,
		SessionId:   sess.ID,
	}, nil
}

// CreateBillingPortalSession creates a Stripe Billing Portal session
func (s *PurserServer) CreateBillingPortalSession(ctx context.Context, req *purserpb.CreateBillingPortalRequest) (*purserpb.CreateBillingPortalResponse, error) {
	if s.stripeClient == nil {
		return nil, status.Error(codes.Unavailable, "Stripe not configured")
	}

	tenantID := req.GetTenantId()
	returnURL := req.GetReturnUrl()

	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}
	if returnURL == "" {
		return nil, status.Error(codes.InvalidArgument, "return_url is required")
	}

	// Get Stripe customer ID from subscription
	stripeCustomerID, err := purserdb.New(s.db).GetTenantStripeCustomerID(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) || !stripeCustomerID.Valid {
		return nil, status.Error(codes.NotFound, "no Stripe subscription found for tenant")
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get Stripe customer ID")
		return nil, status.Error(codes.Internal, "failed to get subscription")
	}

	sess, err := s.stripeClient.CreateBillingPortalSession(ctx, stripeCustomerID.String, returnURL)
	if err != nil {
		s.logger.WithError(err).Error("Failed to create billing portal session")
		return nil, status.Error(codes.Internal, "failed to create billing portal session")
	}

	return &purserpb.CreateBillingPortalResponse{
		PortalUrl: sess.URL,
	}, nil
}

// SyncSubscription syncs subscription state from Stripe (admin/debug)
func (s *PurserServer) SyncSubscription(ctx context.Context, req *purserpb.SyncStripeSubscriptionRequest) (*purserpb.TenantSubscription, error) {
	if s.stripeClient == nil {
		return nil, status.Error(codes.Unavailable, "Stripe not configured")
	}

	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	// Get Stripe subscription ID
	stripeSubID, err := purserdb.New(s.db).GetTenantStripeSubscriptionID(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) || !stripeSubID.Valid {
		return nil, status.Error(codes.NotFound, "no Stripe subscription found for tenant")
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get Stripe subscription ID")
		return nil, status.Error(codes.Internal, "failed to get subscription")
	}

	// Fetch from Stripe
	sub, err := s.stripeClient.GetSubscription(ctx, stripeSubID.String)
	if err != nil {
		s.logger.WithError(err).Error("Failed to fetch Stripe subscription")
		return nil, status.Error(codes.Internal, "failed to fetch from Stripe")
	}

	info := s.stripeClient.ExtractSubscriptionInfo(sub)

	currentPeriodStart := sql.NullTime{}
	if !info.CurrentPeriodStart.IsZero() {
		currentPeriodStart = sql.NullTime{Time: info.CurrentPeriodStart, Valid: true}
	}
	currentPeriodEnd := sql.NullTime{}
	if !info.CurrentPeriodEnd.IsZero() {
		currentPeriodEnd = sql.NullTime{Time: info.CurrentPeriodEnd, Valid: true}
	}

	err = purserdb.New(s.db).UpdateTenantStripeSubscriptionSync(ctx, purserdb.UpdateTenantStripeSubscriptionSyncParams{
		Status:    sql.NullString{String: info.Status, Valid: info.Status != ""},
		PeriodEnd: currentPeriodEnd, PeriodStart: currentPeriodStart, TenantID: tenantID, SubscriptionID: sub.ID,
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to update subscription from Stripe")
		return nil, status.Error(codes.Internal, "failed to update subscription")
	}

	// Return updated subscription
	resp, err := s.GetSubscription(ctx, &purserpb.GetSubscriptionRequest{TenantId: tenantID})
	if err != nil {
		return nil, err
	}
	return resp.GetSubscription(), nil
}

// ============================================================================
// MOLLIE SERVICE IMPLEMENTATION
// ============================================================================

// CreateFirstPayment creates a Mollie first payment to establish a mandate
func (s *PurserServer) CreateFirstPayment(ctx context.Context, req *purserpb.CreateMollieFirstPaymentRequest) (*purserpb.CreateMollieFirstPaymentResponse, error) {
	if s.mollieClient == nil {
		return nil, status.Error(codes.Unavailable, "Mollie not configured")
	}

	tenantID := req.GetTenantId()
	tierID := req.GetTierId()
	method := req.GetMethod()
	redirectURL := req.GetRedirectUrl()

	if tenantID == "" || tierID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and tier_id are required")
	}
	if method == "" {
		return nil, status.Error(codes.InvalidArgument, "method is required (ideal, creditcard, bancontact)")
	}
	switch method {
	case "ideal", "creditcard", "bancontact":
	default:
		return nil, status.Error(codes.InvalidArgument, "method must be ideal, creditcard, or bancontact")
	}
	if redirectURL == "" {
		return nil, status.Error(codes.InvalidArgument, "redirect_url is required")
	}
	if err := s.requireCompleteBillingDetails(ctx, tenantID); err != nil {
		return nil, err
	}

	if policyErr := s.requireProviderCheckout(ctx, tenantID); policyErr != nil {
		return nil, policyErr
	}

	if eligibilityErr := s.requireSelfServiceCheckout(ctx, tenantID, tierID, "mollie"); eligibilityErr != nil {
		return nil, eligibilityErr
	}

	// Get tier price
	queries := purserdb.New(s.db)
	tier, err := queries.GetMollieTierPrice(ctx, tierID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "tier not found: %s", tierID)
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get billing tier")
		return nil, status.Error(codes.Internal, "failed to get billing tier")
	}
	basePrice, err := decimal.NewFromString(tier.BasePrice)
	if err != nil {
		s.logger.WithError(err).WithField("tier_id", tierID).Error("Failed to parse billing tier base price")
		return nil, status.Error(codes.Internal, "failed to parse billing tier price")
	}

	// A tenant presented outside EUR gets no Mollie subscription: a zero-amount
	// card payment creates the mandate, and Purser charges the base fee on it
	// at the ECB rate of each period start.
	presentmentCurrency, presentmentErr := s.tenantPresentmentCurrency(ctx, tenantID)
	if presentmentErr != nil {
		return nil, presentmentErr
	}
	// The intent records the currency the payment is created in, which is the
	// presentment currency: the Mollie webhook activates advance billing by it.
	if presentmentCurrency == billing.LedgerCurrency && !strings.EqualFold(tier.Currency, billing.LedgerCurrency) {
		return nil, status.Errorf(codes.FailedPrecondition, "tier %s is priced in %s, not the %s price list", tierID, tier.Currency, billing.LedgerCurrency)
	}
	firstPaymentCurrency := billing.LedgerCurrency
	firstPaymentAmount := basePrice.Round(2)
	firstPaymentIntentKey := fmt.Sprintf("mollie-first-payment:%s:%s", tenantID, tierID)
	if presentmentCurrency != billing.LedgerCurrency {
		if method != "creditcard" {
			return nil, status.Errorf(codes.InvalidArgument, "tenants billed in %s set up a creditcard mandate", presentmentCurrency)
		}
		firstPaymentCurrency = presentmentCurrency
		firstPaymentAmount = decimal.Zero
		firstPaymentIntentKey = fmt.Sprintf("mollie-mandate-setup:%s:%s:%s", tenantID, tierID, presentmentCurrency)
	}
	var firstTaxTerms *mollie.TaxTerms
	if firstPaymentAmount.IsPositive() {
		firstTaxTerms, err = handlers.AssessMollieTaxTerms(ctx, s.db, tenantID, firstPaymentAmount.Shift(2).IntPart())
		if err != nil {
			return nil, billingTaxRequirementError(err)
		}
		firstPaymentAmount = decimal.New(firstTaxTerms.GrossMinor, -2)
	}
	firstPaymentIntentID, intentErr := s.reserveMollieCheckout(ctx, tenantID, func(tx *sql.Tx) (string, error) {
		if fundingErr := subscriptions.CheckMollieFirstPayment(ctx, tx, tenantID); fundingErr != nil {
			return "", fundingErr
		}
		return purserdb.New(tx).UpsertMollieFirstPaymentIntent(ctx, purserdb.UpsertMollieFirstPaymentIntentParams{
			TenantID: tenantID, TierID: tierID, Currency: firstPaymentCurrency,
			AmountCents: firstPaymentAmount.Shift(2).IntPart(), IdempotencyKey: firstPaymentIntentKey,
		})
	})
	if intentErr != nil {
		if status.Code(intentErr) == codes.Unavailable {
			return nil, intentErr
		}
		if subscriptions.IsPricingRefusal(intentErr) || errors.Is(intentErr, subscriptions.ErrPendingCheckout) ||
			errors.Is(intentErr, subscriptions.ErrUnusedMollieFunding) {
			return nil, tenantPricingRefusal(intentErr)
		}
		s.logger.WithError(intentErr).Error("Failed to record Mollie first-payment intent")
		return nil, status.Error(codes.Internal, "failed to record first-payment intent")
	}
	firstPaymentIntentKey, err = purserdb.New(s.db).GetProviderCheckoutReservationKey(ctx, purserdb.GetProviderCheckoutReservationKeyParams{TenantID: tenantID, IntentID: firstPaymentIntentID})
	if err != nil {
		s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "checkout_preflight_failed", err)
		return nil, status.Errorf(codes.Internal, "load checkout reservation key: %v", err)
	}
	reservation, err := purserdb.New(s.db).GetProviderCheckoutReservation(ctx, purserdb.GetProviderCheckoutReservationParams{TenantID: tenantID, IntentID: firstPaymentIntentID})
	if err != nil {
		s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "checkout_preflight_failed", err)
		return nil, status.Errorf(codes.Internal, "load checkout deadline: %v", err)
	}
	if !reservation.ExpiresAt.Valid || !reservation.ExpiresAt.Time.After(time.Now()) {
		return nil, status.Error(codes.FailedPrecondition, "checkout expired; start a fresh checkout")
	}

	// Get or create Mollie customer
	mollieCustomerID, err := queries.GetMollieCustomerID(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		// Get tenant primary user info via Commodore gRPC (not direct DB access)
		primaryUser, primaryErr := s.commodoreClient.GetTenantPrimaryUser(ctx, tenantID)
		if primaryErr != nil {
			if status.Code(primaryErr) == codes.NotFound {
				s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "missing_billing_email", primaryErr)
				return nil, status.Error(codes.FailedPrecondition, "no billing email on account")
			}
			s.logger.WithFields(logging.Fields{
				"tenant_id": tenantID,
				"error":     primaryErr,
			}).Error("Failed to get tenant primary user from Commodore")
			s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "tenant_primary_user_lookup_failed", primaryErr)
			return nil, status.Error(codes.Internal, "failed to get tenant info")
		}
		email := primaryUser.Email
		name := primaryUser.Name
		if name == "" {
			name = email
		}

		customer, customerErr := s.mollieClient.CreateOrGetCustomer(ctx, mollie.CustomerInfo{
			TenantID:       tenantID,
			Email:          email,
			Name:           name,
			IdempotencyKey: "mollie-customer:" + tenantID,
		})
		if customerErr != nil {
			s.logger.WithError(customerErr).Error("Failed to create Mollie customer")
			s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "customer_create_failed", customerErr)
			return nil, status.Error(codes.Internal, "failed to create Mollie customer")
		}

		// Store customer mapping
		err = queries.UpsertMollieCustomer(ctx, purserdb.UpsertMollieCustomerParams{
			TenantID: tenantID, MollieCustomerID: customer.ID,
		})
		if err != nil {
			s.logger.WithError(err).Error("Failed to store Mollie customer mapping")
			s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "customer_mapping_failed", err)
			return nil, status.Error(codes.Internal, "failed to store customer mapping")
		}

		mollieCustomerID = customer.ID
	} else if err != nil {
		s.logger.WithError(err).Error("Failed to get Mollie customer")
		s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "customer_lookup_failed", err)
		return nil, status.Error(codes.Internal, "failed to get Mollie customer")
	}

	if linkErr := queries.LinkProviderIntentCustomer(ctx, purserdb.LinkProviderIntentCustomerParams{TenantID: tenantID,
		CustomerID: sql.NullString{String: mollieCustomerID, Valid: mollieCustomerID != ""}, IntentID: firstPaymentIntentID,
	}); linkErr != nil {
		s.logger.WithError(linkErr).WithField("intent_id", firstPaymentIntentID).Warn("Failed to link Mollie customer to first-payment intent")
		s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "customer_intent_link_failed", linkErr)
		return nil, status.Error(codes.Internal, "failed to link first-payment intent")
	}

	// Build webhook URL (routed through Gateway)
	webhookBaseURL := appconfig.Runtime().GatewayPublicBaseURL()
	webhookURL := ""
	if webhookBaseURL != "" {
		webhookURL = webhookBaseURL + "/webhooks/billing/mollie"
	}

	// Create first payment
	providerParams := mollie.FirstPaymentParams{
		TaxTerms:       firstTaxTerms,
		CustomerID:     mollieCustomerID,
		TenantID:       tenantID,
		TierID:         tierID,
		Amount:         mollie.Amount(firstPaymentAmount.StringFixed(2), firstPaymentCurrency),
		Description:    fmt.Sprintf("Subscription setup: %s", tier.TierName),
		Method:         getMolliePaymentMethod(method),
		RedirectURL:    redirectURL,
		WebhookURL:     webhookURL,
		IdempotencyKey: firstPaymentIntentKey, ReservationID: firstPaymentIntentID, ExistingPaymentID: reservation.ProviderPaymentID.String, ResumeOnly: reservation.AttemptCount > 0,
	}
	journal, journalErr := subscriptions.SaveProviderRequest(ctx, s.db, tenantID, firstPaymentIntentID, "mollie", "mollie_first", s.mollieClient.CredentialFingerprint(), &providerParams)
	if journalErr != nil {
		return nil, checkoutRequestError(journalErr)
	}
	if providerParams.Amount == nil {
		return nil, status.Error(codes.Internal, "frozen first payment amount missing")
	}
	firstPaymentAmount, err = decimal.NewFromString(providerParams.Amount.Value)
	if err != nil {
		return nil, status.Error(codes.Internal, "frozen first payment amount invalid")
	}
	firstPaymentCurrency = providerParams.Amount.Currency
	providerParams.ReplayBefore = journal.ReplayBefore
	providerParams.ResumeOnly = reservation.AttemptCount > 0
	providerParams.ExistingPaymentID = reservation.ProviderPaymentID.String
	payment, err := s.mollieClient.CreateFirstPayment(ctx, providerParams)
	if err != nil {
		s.logger.WithError(err).Error("Failed to create Mollie first payment")
		s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "first_payment_create_failed", err)
		return nil, status.Error(codes.Internal, "failed to create first payment")
	}
	if payment == nil || payment.ID == "" {
		s.markProviderIntentFailed(ctx, tenantID, firstPaymentIntentID, "first_payment_missing_id", errors.New("mollie returned no payment id"))
		return nil, status.Error(codes.Internal, "failed to create first payment")
	}

	if payment.ExpiresAt != nil {
		if deadlineErr := queries.SetProviderCheckoutDeadline(ctx, purserdb.SetProviderCheckoutDeadlineParams{TenantID: tenantID, IntentID: firstPaymentIntentID, ExpiresAt: *payment.ExpiresAt}); deadlineErr != nil {
			return nil, status.Errorf(codes.Internal, "save provider checkout expiry: %v", deadlineErr)
		}
	}
	if recordErr := s.recordMollieFirstPaymentOpen(ctx, tenantID, firstPaymentIntentID, payment.ID,
		&publicv1.Money{AmountMinor: firstPaymentAmount.Shift(2).IntPart(), Currency: firstPaymentCurrency}); recordErr != nil {
		s.logger.WithError(recordErr).WithField("intent_id", firstPaymentIntentID).Error("Failed to record Mollie first payment")
		return nil, status.Error(codes.Internal, "failed to record first payment")
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":   tenantID,
		"tier_id":     tierID,
		"payment_id":  payment.ID,
		"customer_id": mollieCustomerID,
	}).Info("Created Mollie first payment")

	return &purserpb.CreateMollieFirstPaymentResponse{
		PaymentUrl:       payment.Links.Checkout.Href,
		PaymentId:        payment.ID,
		MollieCustomerId: mollieCustomerID,
	}, nil
}

// CreateMollieSubscription activates a Mollie subscription or compensates refused funding.
func (s *PurserServer) CreateMollieSubscription(ctx context.Context, req *purserpb.CreateMollieSubscriptionRequest) (*purserpb.CreateMollieSubscriptionResponse, error) {
	response, err := s.createMollieSubscription(ctx, req)
	if !subscriptions.IsDefinitiveMollieActivationRefusal(err) {
		return response, err
	}
	mandateID := ""
	if errors.Is(err, subscriptions.ErrInvalidMollieMandate) {
		mandateID = req.GetMandateId()
	}
	if queueErr := s.compensateRefusedMollieFunding(ctx, req.GetTenantId(), req.GetTierId(), status.Convert(err).Message(), mandateID); queueErr != nil {
		s.logger.WithError(queueErr).WithField("tenant_id", req.GetTenantId()).Error("Failed to queue refused Mollie first-payment compensation")
		return nil, status.Error(codes.Internal, "failed to queue refused first-payment compensation; retry activation")
	}
	return response, err
}

func (s *PurserServer) createMollieSubscription(ctx context.Context, req *purserpb.CreateMollieSubscriptionRequest) (*purserpb.CreateMollieSubscriptionResponse, error) {
	if s.mollieClient == nil {
		return nil, status.Error(codes.Unavailable, "Mollie not configured")
	}

	tenantID := req.GetTenantId()
	tierID := req.GetTierId()
	mandateID := req.GetMandateId()

	if tenantID == "" || tierID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and tier_id are required")
	}
	if err := s.requireCompleteBillingDetails(ctx, tenantID); err != nil {
		return nil, err
	}
	// A Mollie subscription charges a fixed amount; outside EUR the base fee
	// must follow the ECB rate, so Purser charges it on the mandate instead.
	presentmentCurrency, presentmentErr := s.tenantPresentmentCurrency(ctx, tenantID)
	if presentmentErr != nil {
		return nil, presentmentErr
	}
	if presentmentCurrency != billing.LedgerCurrency {
		return nil, status.Errorf(codes.FailedPrecondition, "tenants billed in %s have no Mollie subscription; the base fee is charged on the mandate", presentmentCurrency)
	}
	// The subscription activation is a pricing/model transition. Outstanding
	// grants must end through their billing boundary before a provider can do it.
	if policyErr := s.requireProviderCheckout(ctx, tenantID); policyErr != nil {
		return nil, policyErr
	}

	if eligibilityErr := s.requireSelfServiceCheckout(ctx, tenantID, tierID, "mollie"); eligibilityErr != nil {
		return nil, eligibilityErr
	}

	// Precondition: a tenant_subscriptions row must exist before we ask
	// Mollie to create a live subscription. The post-Mollie UPDATE later
	// requires this row; if it's missing, Mollie would charge a customer
	// while Purser stayed unaware. Fail closed here so no external state
	// gets ahead of internal state.
	queries := purserdb.New(s.db)
	tenantSubExists, preflightErr := queries.TenantSubscriptionExists(ctx, tenantID)
	if preflightErr == nil && !tenantSubExists {
		return nil, status.Errorf(codes.FailedPrecondition,
			"no tenant_subscriptions row for tenant %s; bootstrap must seed one before subscribing", tenantID)
	}
	if preflightErr != nil {
		s.logger.WithError(preflightErr).Error("Failed to preflight tenant_subscriptions row")
		return nil, status.Error(codes.Internal, "failed to preflight tenant subscription")
	}

	// Get Mollie customer ID
	mollieCustomerID, err := queries.GetMollieCustomerID(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.FailedPrecondition, "no Mollie customer found - complete first payment first")
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get Mollie customer")
		return nil, status.Error(codes.Internal, "failed to get Mollie customer")
	}

	// Resolve the mandate against this exact customer. A caller-supplied opaque
	// mandate ID is not trusted until Mollie confirms both ownership and status.
	if mandateID == "" {
		mandates, listErr := s.mollieClient.ListMandates(ctx, mollieCustomerID)
		if listErr != nil {
			s.logger.WithError(listErr).Error("Failed to list Mollie mandates")
			return nil, status.Error(codes.Internal, "failed to list mandates")
		}
		for _, mandate := range mandates {
			if mandate == nil {
				continue
			}
			if mandate.Status == "invalid" {
				if queueErr := s.compensateRefusedMollieFunding(
					ctx, tenantID, tierID, subscriptions.ErrInvalidMollieMandate.Error(), mandate.ID,
				); queueErr != nil {
					s.logger.WithError(queueErr).WithField("tenant_id", tenantID).
						Error("Failed to queue invalid-mandate funding compensation")
					return nil, status.Error(codes.Internal,
						"failed to queue invalid-mandate funding compensation; retry activation")
				}
			} else if mandate.Status == "valid" && mandateID == "" {
				mandateID = mandate.ID
			}
		}
		if mandateID == "" {
			return nil, status.Error(codes.FailedPrecondition,
				"no valid mandate is available; if you already paid, retry activation when the mandate is ready instead of paying again")
		}
	} else {
		mandate, mandateErr := s.mollieClient.GetMandate(ctx, mollieCustomerID, mandateID)
		if mandateErr != nil {
			s.logger.WithError(mandateErr).WithField("customer_id", mollieCustomerID).Warn("Failed to verify Mollie mandate")
			return nil, status.Error(codes.Unavailable,
				"failed to verify Mollie mandate; retry activation")
		}
		if mandate != nil && mandate.ID == mandateID && mandate.Status == "invalid" {
			return nil, checkoutPolicyStatus(codes.FailedPrecondition,
				subscriptions.ErrInvalidMollieMandate.Error(), subscriptions.ErrInvalidMollieMandate)
		}
		if mandate == nil || mandate.ID != mandateID || mandate.Status != "valid" {
			return nil, status.Error(codes.FailedPrecondition,
				"mandate is not ready for recurring collection; retry activation when Mollie confirms it instead of paying again")
		}
	}

	// Get tier price
	tier, err := queries.GetMollieTierPrice(ctx, tierID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, checkoutPolicyStatus(codes.NotFound, fmt.Sprintf("tier not found: %s", tierID), subscriptions.ErrSelfServiceTier)
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get billing tier")
		return nil, status.Error(codes.Internal, "failed to get billing tier")
	}
	basePrice, err := decimal.NewFromString(tier.BasePrice)
	if err != nil {
		s.logger.WithError(err).WithField("tier_id", tierID).Error("Failed to parse billing tier base price")
		return nil, status.Error(codes.Internal, "failed to parse billing tier price")
	}

	// Build webhook URL
	webhookBaseURL := appconfig.Runtime().GatewayPublicBaseURL()
	webhookURL := ""
	if webhookBaseURL != "" {
		webhookURL = webhookBaseURL + "/webhooks/billing/mollie"
	}

	// The first payment covers a month from activation. Mollie's recurring
	// startDate has no time of day, so round up instead of shortening that month.
	periodStart := time.Now().UTC().Truncate(time.Microsecond)
	periodEnd := billing.NextMonthlyDateBoundary(periodStart)
	startDate := periodEnd.Format(time.DateOnly)

	// Reserve before Mollie subscription creation. Retries of an outstanding
	// (tenant, tier, mandate) attempt share its stored provider key. A fresh
	// attempt preserves the old receipt; compensation records cancellation
	// when activation fails after the external subscription was created.
	subscriptionIntentKey := fmt.Sprintf("mollie-subscription:%s:%s:%s", tenantID, tierID, mandateID)
	subscriptionIntentID, intentErr := s.reserveMollieCheckout(ctx, tenantID, func(tx *sql.Tx) (string, error) {
		id, reserveErr := purserdb.New(tx).UpsertMollieSubscriptionIntent(ctx, purserdb.UpsertMollieSubscriptionIntentParams{
			TenantID: tenantID, TierID: tierID,
			CustomerID: sql.NullString{String: mollieCustomerID, Valid: true},
			Currency:   tier.Currency, AmountCents: basePrice.Round(2).Shift(2).IntPart(),
			IdempotencyKey: subscriptionIntentKey,
		})
		if reserveErr != nil {
			return "", reserveErr
		}
		if fundingErr := purserdb.New(tx).LinkMollieCheckoutFunding(ctx, purserdb.LinkMollieCheckoutFundingParams{TenantID: tenantID, IntentID: id, MandateID: mandateID}); fundingErr != nil {
			return "", fundingErr
		}
		if receiptErr := subscriptions.CheckReceipt(ctx, tx, tenantID, id); receiptErr != nil {
			return "", receiptErr
		}
		return id, nil
	})
	if intentErr != nil {
		if status.Code(intentErr) == codes.Unavailable {
			return nil, intentErr
		}
		if subscriptions.IsPricingRefusal(intentErr) || errors.Is(intentErr, subscriptions.ErrPendingCheckout) || errors.Is(intentErr, subscriptions.ErrCheckoutExpired) {
			return nil, mollieActivationStatus(intentErr)
		}
		s.logger.WithError(intentErr).Error("Failed to record Mollie subscription intent")
		return nil, status.Error(codes.Internal, "failed to record subscription intent")
	}
	subscriptionIntentKey, err = purserdb.New(s.db).GetProviderCheckoutReservationKey(ctx, purserdb.GetProviderCheckoutReservationKeyParams{TenantID: tenantID, IntentID: subscriptionIntentID})
	if err != nil {
		s.markProviderIntentFailed(ctx, tenantID, subscriptionIntentID, "checkout_preflight_failed", err)
		return nil, status.Errorf(codes.Internal, "load checkout reservation key: %v", err)
	}
	reservation, err := purserdb.New(s.db).GetProviderCheckoutReservation(ctx, purserdb.GetProviderCheckoutReservationParams{TenantID: tenantID, IntentID: subscriptionIntentID})
	if err != nil {
		s.markProviderIntentFailed(ctx, tenantID, subscriptionIntentID, "checkout_preflight_failed", err)
		return nil, status.Errorf(codes.Internal, "load checkout deadline: %v", err)
	}
	if !reservation.ExpiresAt.Valid || !reservation.ExpiresAt.Time.After(time.Now()) {
		return nil, mollieActivationStatus(subscriptions.ErrCheckoutExpired)
	}

	subscriptionTaxTerms, taxErr := handlers.AssessMollieTaxTerms(ctx, s.db, tenantID, basePrice.Round(2).Shift(2).IntPart())
	if taxErr != nil {
		return nil, billingTaxRequirementError(taxErr)
	}
	// The journal freezes the gross amount and tax profile before the provider write.
	providerParams := mollie.SubscriptionParams{
		TaxTerms:       subscriptionTaxTerms,
		CustomerID:     mollieCustomerID,
		TenantID:       tenantID,
		TierID:         tierID,
		MandateID:      mandateID,
		Amount:         mollie.Amount(decimal.New(subscriptionTaxTerms.GrossMinor, -2).StringFixed(2), tier.Currency),
		Interval:       "1 month",
		Description:    fmt.Sprintf("Subscription: %s", tier.TierName),
		StartDate:      startDate,
		WebhookURL:     webhookURL,
		IdempotencyKey: subscriptionIntentKey, ReservationID: subscriptionIntentID, ExistingSubscriptionID: reservation.ProviderSubscriptionID.String, ResumeOnly: reservation.AttemptCount > 0,
	}
	journal, journalErr := subscriptions.SaveProviderRequest(ctx, s.db, tenantID, subscriptionIntentID, "mollie", "mollie_subscription", s.mollieClient.CredentialFingerprint(), &providerParams)
	if journalErr != nil {
		return nil, checkoutRequestError(journalErr)
	}
	providerParams.ReplayBefore = journal.ReplayBefore
	providerParams.ResumeOnly = reservation.AttemptCount > 0
	providerParams.ExistingSubscriptionID = reservation.ProviderSubscriptionID.String
	sub, err := s.mollieClient.CreateSubscription(ctx, providerParams)
	if err != nil {
		s.logger.WithError(err).Error("Failed to create Mollie subscription")
		s.markProviderIntentFailed(ctx, tenantID, subscriptionIntentID, "subscription_create_failed", err)
		return nil, status.Error(codes.Internal, "failed to create subscription")
	}

	if sub != nil && (sub.Status == "canceled" || sub.Status == "completed") {
		if err = s.finishProviderCheckout(ctx, tenantID, subscriptionIntentID, "cancelled", "", sub.ID); err != nil {
			return nil, status.Errorf(codes.Internal, "record cancelled checkout: %v", err)
		}
		return nil, status.Error(codes.FailedPrecondition, "previous Mollie subscription was cancelled; retry activation using the existing first payment")
	}
	nextPayment := startDate
	nextPaymentDate := periodEnd
	if sub.NextPaymentDate != nil {
		nextPayment = sub.NextPaymentDate.String()
		parsedNextPayment, parseErr := time.Parse("2006-01-02", nextPayment)
		if parseErr != nil {
			return nil, status.Errorf(codes.Internal, "invalid Mollie next payment date: %v", parseErr)
		}
		nextPaymentDate = parsedNextPayment
	}

	// Persist the Mollie subscription state on the existing tenant_subscriptions
	// row. Sets tier_id + payment_method so downstream entitlement / invoicing
	// readers see a coherent state immediately, and clears any staged
	// pending_tier_id (since this activation supersedes a pending change).
	// Mollie's authoritative next-payment date anchors the invoice period.
	//
	// If the persist fails (DB error or row vanished post-preflight), we
	// have to compensate by cancelling the Mollie subscription so the
	// customer isn't charged for a sub Purser doesn't know about. The
	// preflight earlier in the RPC catches the no-row case; this guard
	// covers transient DB failures and concurrent deletes.
	rows, err := s.activateMollieSubscription(ctx, purserdb.ActivateMollieTenantSubscriptionParams{
		SubscriptionID:  sql.NullString{String: sub.ID, Valid: true},
		NextPaymentDate: nextPaymentDate,
		PeriodStart:     sql.NullTime{Time: periodStart, Valid: true},
		PeriodEnd:       sql.NullTime{Time: periodEnd, Valid: true}, TierID: tierID, TenantID: tenantID,
	}, subscriptionIntentID)
	if errors.Is(err, subscriptions.ErrCheckoutCompensationQueued) {
		s.logger.WithError(err).WithField("subscription_id", sub.ID).Warn("Mollie activation refused; durable checkout recovery owns unactivated subscription cleanup")
		return nil, mollieActivationStatus(err)
	}
	if err != nil {
		s.logger.WithError(err).WithField("subscription_id", sub.ID).Error("Failed to persist Mollie subscription state; compensating cancel")
		if cancelErr := s.mollieClient.CancelSubscription(ctx, mollieCustomerID, sub.ID); cancelErr != nil {
			s.logger.WithError(cancelErr).WithField("subscription_id", sub.ID).Error("Compensating Mollie subscription cancel failed; durable checkout recovery will retry at its deadline")
			return nil, status.Errorf(codes.Internal, "created Mollie subscription %s but failed to persist it locally and failed to cancel it: %v", sub.ID, cancelErr)
		}
		if finishErr := s.finishProviderCheckout(ctx, tenantID, subscriptionIntentID, "cancelled", "", sub.ID); finishErr != nil {
			s.logger.WithError(finishErr).WithField("intent_id", subscriptionIntentID).Warn("Mollie subscription cancelled; its checkout receipt still needs recovery")
		}
		if subscriptions.IsPricingRefusal(err) {
			return nil, mollieActivationStatus(err)
		}
		return nil, status.Error(codes.Internal, "failed to persist Mollie subscription state")
	}
	if rows == 0 {
		s.logger.WithFields(logging.Fields{
			"tenant_id":       tenantID,
			"subscription_id": sub.ID,
		}).Error("tenant subscription changed before Mollie activation; compensating cancel")
		if cancelErr := s.mollieClient.CancelSubscription(ctx, mollieCustomerID, sub.ID); cancelErr != nil {
			s.logger.WithError(cancelErr).WithField("subscription_id", sub.ID).Error("Compensating Mollie subscription cancel failed; durable checkout recovery will retry at its deadline")
			return nil, status.Errorf(codes.Internal, "created Mollie subscription %s but local subscription row disappeared and compensating cancel failed: %v", sub.ID, cancelErr)
		}
		if finishErr := s.finishProviderCheckout(ctx, tenantID, subscriptionIntentID, "cancelled", "", sub.ID); finishErr != nil {
			s.logger.WithError(finishErr).WithField("intent_id", subscriptionIntentID).Warn("Mollie subscription cancelled; its checkout receipt still needs recovery")
		}
		return nil, status.Errorf(codes.FailedPrecondition,
			"tenant %s subscription disappeared during Mollie signup. Mollie subscription was cancelled", tenantID)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":       tenantID,
		"tier_id":         tierID,
		"subscription_id": sub.ID,
		"next_payment":    nextPayment,
	}).Info("Created Mollie subscription")

	return &purserpb.CreateMollieSubscriptionResponse{
		SubscriptionId:  sub.ID,
		Status:          string(sub.Status),
		NextPaymentDate: nextPayment,
	}, nil
}

// ListMandates lists available Mollie mandates for a tenant
func (s *PurserServer) ListMandates(ctx context.Context, req *purserpb.ListMollieMandatesRequest) (*purserpb.ListMollieMandatesResponse, error) {
	if s.mollieClient == nil {
		return nil, status.Error(codes.Unavailable, "Mollie not configured")
	}

	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	// Get Mollie customer ID
	mollieCustomerID, err := purserdb.New(s.db).GetMollieCustomerID(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return &purserpb.ListMollieMandatesResponse{Mandates: []*purserpb.MollieMandate{}}, nil
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get Mollie customer")
		return nil, status.Error(codes.Internal, "failed to get Mollie customer")
	}

	mandates, err := s.mollieClient.ListMandates(ctx, mollieCustomerID)
	if err != nil {
		s.logger.WithError(err).Error("Failed to list Mollie mandates")
		return nil, status.Error(codes.Internal, "failed to list mandates")
	}

	result := make([]*purserpb.MollieMandate, 0, len(mandates))
	for _, m := range mandates {
		info := s.mollieClient.ExtractMandateInfo(m, mollieCustomerID)
		details, _ := structpb.NewStruct(info.Details)
		result = append(result, &purserpb.MollieMandate{
			MollieMandateId:  info.MollieMandateID,
			MollieCustomerId: info.MollieCustomerID,
			Status:           info.Status,
			Method:           info.Method,
			Details:          details,
			CreatedAt:        timestamppb.New(info.CreatedAt),
		})
	}

	return &purserpb.ListMollieMandatesResponse{Mandates: result}, nil
}

// CancelSubscription cancels a Mollie subscription
func (s *PurserServer) CancelMollieSubscription(ctx context.Context, req *purserpb.CancelMollieSubscriptionRequest) (*emptypb.Empty, error) {
	if s.mollieClient == nil {
		return nil, status.Error(codes.Unavailable, "Mollie not configured")
	}

	tenantID := req.GetTenantId()
	subscriptionID := req.GetSubscriptionId()

	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id is required")
	}

	// Get Mollie customer ID
	queries := purserdb.New(s.db)
	mollieCustomerID, err := queries.GetMollieCustomerID(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no Mollie customer found")
	}
	if err != nil {
		s.logger.WithError(err).Error("Failed to get Mollie customer")
		return nil, status.Error(codes.Internal, "failed to get Mollie customer")
	}

	// Explicit requests must name this tenant's current native subscription.
	subID, subErr := queries.GetTenantMollieSubscriptionID(ctx, tenantID)
	if errors.Is(subErr, sql.ErrNoRows) || subErr == nil && !subID.Valid {
		return nil, status.Error(codes.NotFound, "no Mollie subscription found")
	}
	if subErr != nil {
		return nil, status.Errorf(codes.Unavailable, "read Mollie subscription: %v", subErr)
	}
	if subscriptionID != "" && subscriptionID != subID.String {
		return nil, status.Error(codes.FailedPrecondition, "subscription is no longer the tenant's current Mollie subscription")
	}
	subscriptionID = subID.String

	err = s.mollieClient.CancelSubscription(ctx, mollieCustomerID, subscriptionID)
	if err != nil {
		s.logger.WithError(err).Error("Failed to cancel Mollie subscription")
		return nil, status.Error(codes.Internal, "failed to cancel subscription")
	}

	// Keep the provider identity until its final payments have settled. A replacement
	// activated during the provider call keeps its own pricing and collection.
	err = fwdb.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if _, lockErr := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing); lockErr != nil {
			return lockErr
		}
		return purserdb.New(tx).CancelLocalMollieSubscription(ctx, purserdb.CancelLocalMollieSubscriptionParams{TenantID: tenantID, SubscriptionID: subscriptionID})
	})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "record confirmed Mollie cancellation: %v", err)
	}

	return &emptypb.Empty{}, nil
}

// getMolliePaymentMethod converts string to Mollie payment method
func getMolliePaymentMethod(method string) mollielib.PaymentMethod {
	return mollielib.PaymentMethod(method)
}

// ============================================================================
// BILLING DETAILS MANAGEMENT
// ============================================================================

// GetBillingDetails returns billing details for a tenant
func (s *PurserServer) GetBillingDetails(ctx context.Context, req *purserpb.GetBillingDetailsRequest) (*purserpb.BillingDetails, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	row, err := purserdb.New(s.db).GetTenantBillingDetails(ctx, tenantID)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "no subscription found for tenant")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "database error: %v", err)
	}

	details := &purserpb.BillingDetails{
		CustomerType:        row.CustomerType,
		TenantId:            tenantID,
		UpdatedAt:           timestamppb.New(row.UpdatedAt.Time),
		PresentmentCurrency: strings.TrimSpace(row.PresentmentCurrency),
		TaxReviewRequired:   row.TaxReviewRequired,
	}

	if row.BillingEmail.Valid {
		details.Email = strings.TrimSpace(row.BillingEmail.String)
	}
	if row.BillingName.Valid {
		details.Name = strings.TrimSpace(row.BillingName.String)
	}
	if row.BillingCompany.Valid {
		details.Company = strings.TrimSpace(row.BillingCompany.String)
	}
	if row.TaxID.Valid {
		details.VatNumber = strings.TrimSpace(row.TaxID.String)
	}
	details.Address = scanBillingAddress(row.BillingAddress)
	if address := details.Address; address != nil {
		address.Street = strings.TrimSpace(address.Street)
		address.City = strings.TrimSpace(address.City)
		address.State = strings.TrimSpace(address.State)
		address.PostalCode = strings.TrimSpace(address.PostalCode)
		address.Country = countries.Normalize(address.Country)
	}

	// IsComplete means the profile can be used for a full customer invoice.
	details.IsComplete = details.Name != "" && details.Email != "" && details.Address != nil &&
		details.Address.Street != "" && details.Address.City != "" &&
		details.Address.PostalCode != "" && countries.IsValid(details.Address.Country)

	return details, nil
}

func (s *PurserServer) requireCompleteBillingDetails(ctx context.Context, tenantID string) error {
	details, err := s.GetBillingDetails(ctx, &purserpb.GetBillingDetailsRequest{TenantId: tenantID})
	if err != nil {
		return err
	}
	if !details.GetIsComplete() {
		return invoiceProfileRequiredError(details.GetName(), details.GetEmail(), details.GetAddress())
	}
	return nil
}

// invoiceProfileRequiredError refuses an operation whose invoice needs the
// customer's name, email and address, and names the ones that are missing.
func invoiceProfileRequiredError(name, email string, address *purserpb.BillingAddress) error {
	return billingProfileRequiredError("add a legal name, billing email, and postal address to your billing profile before continuing",
		missingInvoiceProfileFields(name, email, address))
}

func missingInvoiceProfileFields(name, email string, address *purserpb.BillingAddress) []string {
	var fields []string
	for _, field := range []struct {
		name    string
		present bool
	}{
		{"name", strings.TrimSpace(name) != ""},
		{"email", strings.TrimSpace(email) != ""},
		{"street", strings.TrimSpace(address.GetStreet()) != ""},
		{"city", strings.TrimSpace(address.GetCity()) != ""},
		{"postal_code", strings.TrimSpace(address.GetPostalCode()) != ""},
		{"country", countries.IsValid(countries.Normalize(address.GetCountry()))},
	} {
		if !field.present {
			fields = append(fields, field.name)
		}
	}
	return fields
}

func cryptoBillingProfileRequiredError(requirement handlers.CryptoDocumentRequirement) error {
	return billingProfileRequiredError(cryptoBillingProfileRequirementMessage(requirement), cryptoBillingProfileRequiredFields(requirement))
}

// billingProfileRequiredError carries the code and the fields by which a client
// sends the customer to the billing profile. The gateway replaces the text of a
// refusal without them.
func billingProfileRequiredError(message string, fields []string) error {
	st := status.New(codes.FailedPrecondition, message)
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: "BILLING_PROFILE_REQUIRED",
		Domain: "billing.frameworks.network",
		Metadata: map[string]string{
			"required_fields": strings.Join(fields, ","),
			"public_message":  message,
		},
	})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

func cryptoBillingProfileRequirementMessage(requirement handlers.CryptoDocumentRequirement) string {
	if requirement.RequiresCustomerType {
		return "choose personal or business billing in your billing profile before paying"
	}
	if requirement.RequiresBillingCountry {
		return "confirm your billing country in your billing profile before paying"
	}
	reason := "this payment requires a full customer tax invoice"
	if requirement.HasVATClaim {
		reason = "a submitted VAT number requires a complete customer billing profile"
	}
	return reason + "; add a legal name, billing email, and postal address before paying"
}

func cryptoBillingProfileRequiredFields(requirement handlers.CryptoDocumentRequirement) []string {
	var fields []string
	if requirement.RequiresCustomerType {
		fields = append(fields, "customer_type")
	}
	if requirement.RequiresBillingCountry && !requirement.NeedsFullDocument {
		fields = append(fields, "country")
	}
	if requirement.NeedsFullDocument {
		if strings.TrimSpace(requirement.Profile.Name) == "" {
			fields = append(fields, "name")
		}
		if strings.TrimSpace(requirement.Profile.Email) == "" {
			fields = append(fields, "email")
		}
		var address map[string]string
		if err := json.Unmarshal(requirement.Profile.Address, &address); err != nil {
			address = nil
		}
		for _, field := range []string{"street", "city", "postal_code", "country"} {
			if strings.TrimSpace(address[field]) == "" || (field == "country" && !countries.IsValid(address[field])) {
				fields = append(fields, field)
			}
		}
	}
	return fields
}

const presentmentCurrencyLockedReason = "PRESENTMENT_CURRENCY_LOCKED"

func presentmentCurrencyLockedError(current, desired string) error {
	message := fmt.Sprintf("%s: the billing country would change the presentment currency from %s to %s, which is not allowed while a provider subscription, an open invoice, or a pending first payment exists",
		presentmentCurrencyLockedReason, current, desired)
	st := status.New(codes.FailedPrecondition, message)
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason: presentmentCurrencyLockedReason,
		Domain: "billing.frameworks.network",
		Metadata: map[string]string{
			"presentment_currency": current,
			"requested_currency":   desired,
		},
	})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// isPresentmentCurrencyLockedDBError reports whether the tenant_subscriptions
// presentment currency trigger refused an update.
func isPresentmentCurrencyLockedDBError(err error) bool {
	return err != nil && strings.Contains(err.Error(), presentmentCurrencyLockedReason)
}

// UpdateBillingDetails updates billing details for a tenant
// changedBillingDetailFields returns the billing detail fields, by API name,
// whose requested value differs from the stored one. addressJSON is the
// normalized address the update writes.
func changedBillingDetailFields(before purserdb.GetTenantBillingDetailsForUpdateRow, req *purserpb.UpdateBillingDetailsRequest, addressJSON []byte) ([]string, error) {
	var fields []string
	if req.CustomerType != nil && *req.CustomerType != before.CustomerType {
		fields = append(fields, "customer_type")
	}
	if req.Email != nil && *req.Email != before.BillingEmail {
		fields = append(fields, "email")
	}
	if req.Name != nil && *req.Name != before.BillingName {
		fields = append(fields, "name")
	}
	if req.Company != nil && *req.Company != before.BillingCompany {
		fields = append(fields, "company")
	}
	if req.VatNumber != nil && *req.VatNumber != before.TaxID {
		fields = append(fields, "vat_number")
	}
	if req.Address != nil {
		var updated map[string]string
		if err := json.Unmarshal(addressJSON, &updated); err != nil {
			return nil, fmt.Errorf("decode requested address: %w", err)
		}
		// A stored address that is not a flat string object differs from any
		// address this RPC writes.
		var stored map[string]string
		if err := json.Unmarshal(before.BillingAddress, &stored); err != nil || !maps.Equal(stored, updated) {
			fields = append(fields, "address")
		}
	}
	return fields, nil
}

func (s *PurserServer) UpdateBillingDetails(ctx context.Context, req *purserpb.UpdateBillingDetailsRequest) (*purserpb.BillingDetails, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}
	req = normalizeBillingDetailsUpdate(req)

	if req.CustomerType != nil && *req.CustomerType != "consumer" && *req.CustomerType != "business" {
		return nil, status.Error(codes.InvalidArgument, "customer_type must be consumer or business")
	}
	if req.Email == nil && req.Name == nil && req.Company == nil && req.VatNumber == nil && req.Address == nil && req.CustomerType == nil {
		return s.GetBillingDetails(ctx, &purserpb.GetBillingDetailsRequest{TenantId: tenantID})
	}
	addressJSON := []byte(`{}`)
	countryCode := ""
	if req.Address != nil {
		// Validate and normalize country code
		countryCode = countries.Normalize(req.Address.Country)
		if !countries.IsValid(countryCode) {
			return nil, status.Errorf(codes.InvalidArgument, "invalid country code %q: must be a valid ISO 3166-1 alpha-2 code (e.g., US, DE, NL)", req.Address.Country)
		}

		// Convert proto address to JSONB
		var err error
		addressJSON, err = json.Marshal(map[string]string{
			"street":      req.Address.Street,
			"city":        req.Address.City,
			"state":       req.Address.State,
			"postal_code": req.Address.PostalCode,
			"country":     countryCode,
		})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to serialize address: %v", err)
		}
	}

	// The billing country sets the presentment currency. The subscription row
	// stays locked from the lock check to the update so a provider
	// subscription created meanwhile cannot slip between them; the database
	// trigger refuses the change if one does.
	var current purserdb.LockTenantPresentmentCurrencyRow
	stage, err := runRetryableTx(ctx, s.db, func(tx *sql.Tx) error {
		update := normalizeBillingDetailsUpdate(req)
		queries := purserdb.New(tx)
		var lockErr error
		current, lockErr = queries.LockTenantPresentmentCurrency(ctx, tenantID)
		if errors.Is(lockErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "no active subscription found for tenant")
		}
		if lockErr != nil {
			return txStatusErrorf(lockErr, codes.Internal, "database error: %v", lockErr)
		}
		before, detailErr := queries.GetTenantBillingDetailsForUpdate(ctx, tenantID)
		if detailErr != nil {
			return txStatusErrorf(detailErr, codes.Internal, "database error: %v", detailErr)
		}
		if normalizationErr := normalizeBillingUpdateVAT(update, before.BillingAddress); normalizationErr != nil {
			return normalizationErr
		}
		changedFields, detailErr := changedBillingDetailFields(before, update, addressJSON)
		if detailErr != nil {
			return status.Errorf(codes.Internal, "compare billing details: %v", detailErr)
		}
		customerType, vatNumber := before.CustomerType, before.TaxID
		if update.CustomerType != nil {
			customerType = *update.CustomerType
		}
		if update.VatNumber != nil {
			vatNumber = *update.VatNumber
		}
		if customerType == "consumer" && strings.TrimSpace(vatNumber) != "" {
			return status.Error(codes.InvalidArgument, "personal billing cannot claim a business VAT number; clear it or select business billing")
		}
		if update.Address != nil {
			desired := billing.PresentmentCurrencyForCountry(countryCode)
			if desired != current.PresentmentCurrency {
				if current.PresentmentLocked {
					return presentmentCurrencyLockedError(current.PresentmentCurrency, desired)
				}
				if _, setErr := queries.SetTenantPresentmentCurrency(ctx, purserdb.SetTenantPresentmentCurrencyParams{
					PresentmentCurrency: desired, TenantID: tenantID,
				}); setErr != nil {
					if isPresentmentCurrencyLockedDBError(setErr) {
						return presentmentCurrencyLockedError(current.PresentmentCurrency, desired)
					}
					return txStatusErrorf(setErr, codes.Internal, "database error: %v", setErr)
				}
				changedFields = append(changedFields, "presentment_currency")
			}
		}
		rowsAffected, updateErr := queries.UpdateTenantBillingDetails(ctx, purserdb.UpdateTenantBillingDetailsParams{
			SetEmail: update.Email != nil, Email: derefString(update.Email),
			SetName: update.Name != nil, Name: derefString(update.Name),
			SetCompany: update.Company != nil, Company: derefString(update.Company),
			SetVatNumber: update.VatNumber != nil, VatNumber: derefString(update.VatNumber),
			SetAddress: update.Address != nil, Address: addressJSON, TenantID: tenantID,
			SetCustomerType: update.CustomerType != nil, CustomerType: derefString(update.CustomerType),
		})
		if updateErr != nil {
			return txStatusErrorf(updateErr, codes.Internal, "database error: %v", updateErr)
		}
		if rowsAffected == 0 {
			return status.Error(codes.NotFound, "no active subscription found for tenant")
		}
		saved := handlers.BillingProfile{Name: before.BillingName, Email: before.BillingEmail, Address: before.BillingAddress}
		if update.Name != nil {
			saved.Name = *update.Name
		}
		if update.Email != nil {
			saved.Email = *update.Email
		}
		if update.Address != nil {
			saved.Address = addressJSON
		}
		if startErr := handlers.StartAssessedTaxHandlingForSavedProfile(ctx, tx, tenantID, saved); startErr != nil {
			return txStatusErrorf(startErr, codes.Internal, "database error: %v", startErr)
		}
		if len(changedFields) > 0 {
			if eventErr := billingevents.NewAndEnqueue(ctx, tx, tenantID, tenantID, &publicv1.BillingDetailsUpdated{
				ChangedFields: changedFields,
			}, s.domainActor(ctx)); eventErr != nil {
				return txStatusErrorf(eventErr, codes.Internal, "enqueue billing.details_updated: %v", eventErr)
			}
		}
		return nil
	})
	if err != nil {
		if isPresentmentCurrencyLockedDBError(err) {
			return nil, presentmentCurrencyLockedError(current.PresentmentCurrency, billing.PresentmentCurrencyForCountry(countryCode))
		}
		if stage == txStageBegin || stage == txStageCommit {
			return nil, status.Errorf(codes.Internal, "database error: %v", err)
		}
		return nil, err
	}

	s.logger.WithField("tenant_id", tenantID).Info("Billing details updated")

	// Return updated billing details
	return s.GetBillingDetails(ctx, &purserpb.GetBillingDetailsRequest{TenantId: tenantID})
}

// ============================================================================
// X402 Service Methods
// ============================================================================

// GetPaymentRequirements returns the x402 payment requirements for a 402 response
// Returns every network that can settle a payment now (Base, Arbitrum) so clients can choose their preferred network.
// Each requirement is bound to the tenant that will receive the prepaid credit.
//
//nolint:nilerr // x402 advertises protocol failures in the response document, not as gRPC transport errors.
func (s *PurserServer) GetPaymentRequirements(ctx context.Context, req *purserpb.GetPaymentRequirementsRequest) (*purserpb.PaymentRequirements, error) {
	if !appconfig.Runtime().X402PaymentsEnabled {
		return &purserpb.PaymentRequirements{
			X402Version: 2,
			Error:       "x402 payments are temporarily disabled",
			TopupUrl:    "/account/billing",
		}, nil
	}
	networks, err := s.x402handler.ReadyNetworks(ctx)
	if err != nil {
		s.logger.WithError(err).Warn("x402 requirements withheld because settlement is not ready")
		return &purserpb.PaymentRequirements{
			X402Version: 2,
			Error:       err.Error(),
			TopupUrl:    "/account/billing",
		}, nil
	}
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return &purserpb.PaymentRequirements{
			X402Version: 2,
			Error:       "tenant-bound payment target required",
			TopupUrl:    "/account/billing",
		}, nil
	}
	if rateLimitErr := s.x402handler.EnforceQuoteRateLimits(ctx, tenantID, req.GetClientIp()); rateLimitErr != nil {
		return &purserpb.PaymentRequirements{
			X402Version: 2,
			Error:       rateLimitErr.Error(),
			TopupUrl:    "/account/billing",
		}, nil
	}

	payToAddr, _, _, err := s.x402handler.GetOrCreateTenantX402Address(ctx, tenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"error":     err,
			"tenant_id": tenantID,
		}).Error("Failed to get tenant x402 address")
		//nolint:nilerr // error returned in response struct for client handling
		return &purserpb.PaymentRequirements{
			X402Version: 2,
			Error:       "failed to get payment address",
			TopupUrl:    "/account/billing",
		}, nil
	}

	resource := req.GetResource()

	resourceURL := x402ResourceURL(resource)
	if rt := appconfig.Runtime(); rt.IsProduction() && rt.GatewayPublicBaseURL() == "" {
		return &purserpb.PaymentRequirements{
			X402Version: 2,
			Error:       "x402 not ready: GATEWAY_PUBLIC_URL",
			TopupUrl:    "/account/billing",
		}, nil
	}

	quotes, documentRequirement, quoteErr := s.x402handler.CreatePaymentQuotes(ctx, tenantID, resource, payToAddr, networks, req.GetClientIp())
	if quoteErr != nil {
		s.logger.WithError(quoteErr).WithField("tenant_id", tenantID).Warn("Failed to create x402 quotes")
		return billingTaxPaymentFailure(quoteErr, "failed to create payment quote"), nil
	}
	if documentRequirement.RequiresCompleteProfile {
		return &purserpb.PaymentRequirements{X402Version: 2, Error: cryptoBillingProfileRequirementMessage(documentRequirement), ErrorCode: "BILLING_PROFILE_REQUIRED", RequiredFields: cryptoBillingProfileRequiredFields(documentRequirement), TopupUrl: "/account/billing"}, nil
	}
	accepts := make([]*purserpb.PaymentRequirement, 0, len(quotes))
	for index, quote := range quotes {
		network := networks[index]
		accepts = append(accepts, &purserpb.PaymentRequirement{
			Scheme:            "exact",
			Network:           quote.CAIP2Network,
			MaxAmountRequired: quote.AmountAtomic,
			Amount:            quote.AmountAtomic,
			PayTo:             payToAddr,
			Asset:             network.USDCContract,
			MaxTimeoutSeconds: 60,
			Resource:          resource,
			Description:       "Streaming, transcoding & storage credits via " + network.DisplayName,
			ExtraJson:         quote.ExtraJSON,
			QuoteId:           quote.ID,
		})
	}

	response := &purserpb.PaymentRequirements{
		X402Version:         2,
		Accepts:             accepts,
		TopupUrl:            "/account/billing",
		ResourceUrl:         resourceURL,
		ResourceDescription: "FrameWorks prepaid usage credit",
		ResourceMimeType:    "application/json",
	}
	canonical, err := sharedx402.EncodePaymentRequired(response)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode x402 requirements: %v", err)
	}
	response.CanonicalJson = canonical
	return response, nil
}

func x402ResourceURL(resource string) string {
	resource = strings.TrimSpace(resource)
	if parsed, err := url.Parse(resource); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
		return parsed.String()
	}
	base := appconfig.Runtime().GatewayPublicBaseURL()
	if base == "" {
		base = "http://localhost:18005"
	}
	if strings.HasPrefix(resource, "/") {
		return base + resource
	}
	if strings.HasPrefix(strings.ToLower(resource), "viewer://") {
		return base + "/api/viewer/resolve"
	}
	return base + "/graphql"
}

// VerifyX402Payment verifies a tenant-bound x402 payment without settling.
func (s *PurserServer) VerifyX402Payment(ctx context.Context, req *purserpb.VerifyX402PaymentRequest) (*purserpb.VerifyX402PaymentResponse, error) {
	tenantID := req.GetTenantId()
	handlerPayload, err := s.admitX402Payment(ctx, tenantID, req.GetPayment())
	if err != nil {
		return nil, err
	}
	result, err := s.x402handler.VerifyPayment(ctx, tenantID, handlerPayload, req.GetClientIp())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "verification failed: %v", err)
	}

	return &purserpb.VerifyX402PaymentResponse{
		Valid:                  result.Valid,
		Error:                  result.Error,
		PayerAddress:           result.PayerAddress,
		AmountCents:            result.AmountCents,
		RequiresBillingDetails: result.RequiresBillingDetails,
		IsAuthOnly:             result.IsAuthOnly,
	}, nil
}

// admitX402Payment converts a payment and refuses a new one that cannot be taken
// now. A payment that already has a settlement needs nothing but its record, so
// its result stays available.
func (s *PurserServer) admitX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload) (*handlers.X402PaymentPayload, error) {
	if payment == nil {
		return nil, status.Error(codes.InvalidArgument, "payment required")
	}
	payload := x402PaymentFromProto(payment)
	earlier, err := s.x402handler.EarlierSettlement(ctx, tenantID, payload)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "look up earlier settlement: %v", err)
	}
	if earlier != nil {
		return payload, nil
	}
	if !appconfig.Runtime().X402PaymentsEnabled {
		return nil, status.Error(codes.Unavailable, "x402 payments are temporarily disabled; submitted settlements continue reconciling")
	}
	if err := s.x402handler.PaymentReadiness(ctx, payload.Accepted); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return payload, nil
}

// x402PaymentFromProto converts a payment for the x402 handler. The scheme and
// network of an x402 v2 payment are those of its accepted requirements, which
// the quote is bound to. The v2 format has no top-level scheme or network, so
// what a sender puts there is ignored, like any other unknown field. In v1 they
// are the payment's own; no new v1 payment is taken, but a retry of a settled
// one gets its result.
func x402PaymentFromProto(payment *x402pb.X402PaymentPayload) *handlers.X402PaymentPayload {
	handlerPayload := &handlers.X402PaymentPayload{
		X402Version:          int(payment.GetX402Version()),
		CanonicalPayloadJSON: append([]byte(nil), payment.GetCanonicalPayloadJson()...),
		QuoteID:              payment.GetQuoteId(),
	}
	if payment.GetX402Version() == 2 {
		handlerPayload.Scheme, handlerPayload.Network = payment.GetAccepted().GetScheme(), payment.GetAccepted().GetNetwork()
	} else {
		handlerPayload.Scheme, handlerPayload.Network = payment.GetScheme(), payment.GetNetwork()
	}
	if payment.GetAccepted() != nil {
		accepted := payment.GetAccepted()
		handlerPayload.Accepted = &handlers.X402AcceptedRequirements{
			Scheme:            accepted.GetScheme(),
			Network:           accepted.GetNetwork(),
			Asset:             accepted.GetAsset(),
			Amount:            accepted.GetAmount(),
			PayTo:             accepted.GetPayTo(),
			MaxTimeoutSeconds: int(accepted.GetMaxTimeoutSeconds()),
			ExtraJSON:         append([]byte(nil), accepted.GetExtraJson()...),
		}
	}
	if payment.GetPayload() != nil {
		handlerPayload.Payload = &handlers.X402ExactPayload{
			Signature: payment.GetPayload().GetSignature(),
		}
		if payment.GetPayload().GetAuthorization() != nil {
			auth := payment.GetPayload().GetAuthorization()
			handlerPayload.Payload.Authorization = &handlers.X402Authorization{
				From:        auth.GetFrom(),
				To:          auth.GetTo(),
				Value:       auth.GetValue(),
				ValidAfter:  auth.GetValidAfter(),
				ValidBefore: auth.GetValidBefore(),
				Nonce:       auth.GetNonce(),
			}
		}
	}
	return handlerPayload
}

// SettleX402Payment settles a tenant-bound x402 payment and credits the balance.
func (s *PurserServer) SettleX402Payment(ctx context.Context, req *purserpb.SettleX402PaymentRequest) (*purserpb.SettleX402PaymentResponse, error) {
	tenantID := req.GetTenantId()
	handlerPayload, err := s.admitX402Payment(ctx, tenantID, req.GetPayment())
	if err != nil {
		return nil, err
	}
	result, err := s.x402handler.SettlePayment(ctx, tenantID, handlerPayload, req.GetClientIp())
	if errors.Is(err, handlers.ErrTenantMayNotSettle) {
		return nil, err
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "settlement failed: %v", err)
	}

	if result.Success && !result.IsAuthOnly && result.NewBalanceCents > 0 && s.billing != nil {
		if convergeErr := s.billing.ConvergeTenantEntitlements(ctx, tenantID); convergeErr != nil {
			s.logger.WithError(convergeErr).WithField("tenant_id", tenantID).Warn("X402 funded account activation pending")
		}
	}
	// The credit set the subscription's status from the balance in its own transaction. A credit that lifted the
	// balance over the suspension threshold may have reactivated the tenant, so the caches and DNS follow it.
	if result.Success && !result.IsAuthOnly && tenantID != "" && result.CreditedCents > 0 &&
		handlers.CrossedSuspensionThreshold(result.NewBalanceCents-result.CreditedCents, result.NewBalanceCents) {
		if s.commodoreClient != nil {
			go func() {
				invalidateCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				resp, err := s.commodoreClient.InvalidateTenantCache(invalidateCtx, tenantID, "balance_topped_up")
				if err != nil {
					s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to invalidate tenant cache after x402 reactivation")
				} else {
					s.logger.WithFields(map[string]any{
						"tenant_id":           tenantID,
						"entries_invalidated": resp.EntriesInvalidated,
					}).Info("Invalidated media plane cache after x402 reactivation")
				}
			}()
		}
		if _, _, reconcileErr := s.reconcileCanonicalTierClusterAccess(ctx, tenantID); reconcileErr != nil {
			s.logger.WithError(reconcileErr).WithField("tenant_id", tenantID).Warn("Failed to restore DNS entitlements after x402 reactivation")
		}
	}

	return &purserpb.SettleX402PaymentResponse{
		Success:          result.Success,
		Error:            result.Error,
		TxHash:           result.TxHash,
		CreditedCents:    result.CreditedCents,
		Currency:         result.Currency,
		NewBalanceCents:  result.NewBalanceCents,
		InvoiceNumber:    result.InvoiceNumber,
		IsAuthOnly:       result.IsAuthOnly,
		PayerAddress:     result.PayerAddress,
		SettlementStatus: result.SettlementStatus,
		ErrorCode:        result.ErrorCode,
		Network:          result.Network,
	}, nil
}

// GetTenantX402Address returns the per-tenant x402 deposit address
func (s *PurserServer) GetTenantX402Address(ctx context.Context, req *purserpb.GetTenantX402AddressRequest) (*purserpb.GetTenantX402AddressResponse, error) {
	tenantID := req.GetTenantId()
	if tenantID == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant_id required")
	}

	address, derivationIndex, newlyCreated, err := s.x402handler.GetOrCreateTenantX402Address(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get x402 address: %v", err)
	}

	return &purserpb.GetTenantX402AddressResponse{
		Address:         address,
		DerivationIndex: derivationIndex,
		NewlyCreated:    newlyCreated,
	}, nil
}

const maxX402MutationResultBytes = 2 << 20

func validSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ClaimX402MutationResult durably owns one quote-bound application mutation.
// An abandoned claim is never released for blind re-execution. Old ambiguous
// claims move to operator_review so an operator can attach the known result.
func (s *PurserServer) ClaimX402MutationResult(ctx context.Context, req *purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
	tenantID := strings.TrimSpace(req.GetTenantId())
	quoteID := strings.TrimSpace(req.GetQuoteId())
	key := strings.TrimSpace(req.GetIdempotencyKey())
	fingerprint := strings.TrimSpace(req.GetRequestFingerprint())
	protocol := strings.TrimSpace(req.GetProtocol())
	operation := strings.TrimSpace(req.GetOperation())
	if _, err := uuid.Parse(tenantID); err != nil {
		return nil, status.Error(codes.InvalidArgument, "valid tenant_id required")
	}
	if !globalid.IsUUID(quoteID) {
		return nil, status.Error(codes.InvalidArgument, "valid quote_id required")
	}
	if len(key) < 8 || len(key) > 255 {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key must contain 8-255 characters")
	}
	if !validSHA256Hex(fingerprint) {
		return nil, status.Error(codes.InvalidArgument, "request_fingerprint must be lowercase SHA-256 hex")
	}
	if protocol != "http" && protocol != "mcp" {
		return nil, status.Error(codes.InvalidArgument, "protocol must be http or mcp")
	}
	if operation == "" || len(operation) > 255 {
		return nil, status.Error(codes.InvalidArgument, "operation required")
	}

	queries := purserdb.New(s.db)
	inserted, err := queries.ClaimX402Mutation(ctx, purserdb.ClaimX402MutationParams{
		TenantID: tenantID, QuoteID: quoteID, IdempotencyKey: key,
		RequestFingerprint: fingerprint, Protocol: protocol, Operation: operation,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "claim x402 mutation result: %v", err)
	}
	stored, err := queries.GetX402MutationClaim(ctx, purserdb.GetX402MutationClaimParams{
		TenantID: tenantID, IdempotencyKey: key,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.FailedPrecondition, "quote is not a confirmed tenant-bound settlement or was already bound to another mutation")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read x402 mutation result claim: %v", err)
	}
	if stored.QuoteID != quoteID || stored.RequestFingerprint != fingerprint || stored.Protocol != protocol || stored.Operation != operation {
		return nil, status.Error(codes.AlreadyExists, "idempotency key or paid quote is already bound to a different request")
	}
	if inserted > 0 {
		return &purserpb.ClaimX402MutationResultResponse{State: "claimed"}, nil
	}
	if stored.Status == "completed" {
		return &purserpb.ClaimX402MutationResultResponse{
			State:       "completed",
			Result:      stored.Result,
			ContentType: stored.ContentType.String,
			StatusCode:  stored.StatusCode.Int32,
		}, nil
	}
	if stored.Status != "operator_review" && time.Since(stored.UpdatedAt) >= 15*time.Minute {
		if updateErr := queries.MarkX402MutationOperatorReview(ctx, purserdb.MarkX402MutationOperatorReviewParams{
			TenantID: tenantID, IdempotencyKey: key,
		}); updateErr != nil {
			return nil, status.Errorf(codes.Internal, "mark abandoned x402 mutation for review: %v", updateErr)
		}
		stored.Status = "operator_review"
	}
	if stored.Status == "operator_review" {
		return &purserpb.ClaimX402MutationResultResponse{
			State: "operator_review", Error: "mutation outcome requires operator review; do not execute it again",
		}, nil
	}
	return &purserpb.ClaimX402MutationResultResponse{State: "in_progress"}, nil
}

func (s *PurserServer) CompleteX402MutationResult(ctx context.Context, req *purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
	tenantID := strings.TrimSpace(req.GetTenantId())
	quoteID := strings.TrimSpace(req.GetQuoteId())
	key := strings.TrimSpace(req.GetIdempotencyKey())
	fingerprint := strings.TrimSpace(req.GetRequestFingerprint())
	if _, err := uuid.Parse(tenantID); err != nil {
		return nil, status.Error(codes.InvalidArgument, "valid tenant_id required")
	}
	if !globalid.IsUUID(quoteID) {
		return nil, status.Error(codes.InvalidArgument, "valid quote_id required")
	}
	if !validSHA256Hex(fingerprint) {
		return nil, status.Error(codes.InvalidArgument, "request_fingerprint must be lowercase SHA-256 hex")
	}
	if len(req.GetResult()) > maxX402MutationResultBytes {
		return nil, status.Error(codes.InvalidArgument, "mutation result exceeds 2 MiB limit")
	}
	if req.GetStatusCode() < 100 || req.GetStatusCode() > 599 {
		return nil, status.Error(codes.InvalidArgument, "valid status_code required")
	}

	queries := purserdb.New(s.db)
	updated, err := queries.CompleteX402Mutation(ctx, purserdb.CompleteX402MutationParams{
		TenantID: tenantID, QuoteID: quoteID, IdempotencyKey: key, RequestFingerprint: fingerprint,
		Result: req.GetResult(), ContentType: req.GetContentType(), StatusCode: req.GetStatusCode(),
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "complete x402 mutation result: %v", err)
	}
	if updated == 0 {
		completed, readErr := queries.IsX402MutationCompleted(ctx, purserdb.IsX402MutationCompletedParams{
			TenantID: tenantID, QuoteID: quoteID, IdempotencyKey: key, RequestFingerprint: fingerprint,
		})
		if errors.Is(readErr, sql.ErrNoRows) {
			return nil, status.Error(codes.FailedPrecondition, "matching mutation claim not found")
		}
		if readErr != nil {
			return nil, status.Errorf(codes.Internal, "read x402 mutation completion: %v", readErr)
		}
		return &purserpb.CompleteX402MutationResultResponse{Completed: completed}, nil
	}
	return &purserpb.CompleteX402MutationResultResponse{Completed: true}, nil
}

// loadInvoiceLineItems reads persisted line items from purser.invoice_line_items.
// New invoices always populate this table via the rating engine; an empty result
// for an invoice is itself an integrity signal — the writer is supposed to
// upsert line items in the same transaction as the invoice header.
//
// tenantID is required: line items are tenant-scoped financial-audit rows and
// reads must filter by tenant per the cross-service tenant rule.
func (s *PurserServer) loadInvoiceLineItems(ctx context.Context, invoiceID, tenantID string) ([]*purserpb.LineItem, error) {
	rows, err := purserdb.New(s.db).ListInvoiceLineItemsForTenant(ctx, purserdb.ListInvoiceLineItemsForTenantParams{
		InvoiceID: invoiceID, TenantID: tenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("query line items for invoice %s: %w", invoiceID, err)
	}
	items := make([]*purserpb.LineItem, 0, len(rows))
	for _, row := range rows {
		li := &purserpb.LineItem{
			LineKey: row.LineKey, Meter: row.Meter, Unit: row.Unit, Description: row.Description,
			Quantity: row.Quantity, IncludedQuantity: row.IncludedQuantity, BillableQuantity: row.BillableQuantity,
			UnitPrice: row.UnitPrice, Total: row.Amount, Currency: row.Currency,
			ClusterId: row.ClusterID, ClusterKind: row.ClusterKind, PricingSource: row.PricingSource,
		}
		if len(row.Dimensions) > 0 {
			li.Dimensions = mapToProtoStruct(jsonToMap(row.Dimensions))
		}
		li.PricingLabel = pricingLabelFor(li.PricingSource, li.ClusterKind)
		items = append(items, li)
	}
	// Best-effort cluster_name enrichment from Quartermaster — same shape
	// as the email path. One RPC per distinct cluster_id; failures degrade
	// silently (the dashboard renders the cluster_id as a fallback). This
	// keeps the gateway from needing its own enrichment layer.
	enrichLineItemClusterNames(ctx, s, items)
	return items, nil
}

// enrichLineItemClusterNames populates LineItem.cluster_name on each item
// with a non-empty cluster_id by looking up Quartermaster. Idempotent and
// best-effort.
func enrichLineItemClusterNames(ctx context.Context, s *PurserServer, items []*purserpb.LineItem) {
	if s.quartermasterClient == nil || len(items) == 0 {
		return
	}
	names := map[string]string{}
	for _, li := range items {
		if li.ClusterId == "" {
			continue
		}
		if _, ok := names[li.ClusterId]; ok {
			continue
		}
		resp, err := s.quartermasterClient.GetCluster(ctx, li.ClusterId)
		if err != nil || resp == nil || resp.GetCluster() == nil {
			names[li.ClusterId] = ""
			continue
		}
		names[li.ClusterId] = resp.GetCluster().GetClusterName()
	}
	for _, li := range items {
		if li.ClusterId != "" {
			li.ClusterName = names[li.ClusterId]
		}
	}
}

// pricingLabelFor maps a (pricing_source, cluster_kind) tuple to the
// human-readable badge rendered on invoice presentation surfaces (email,
// dashboard, gRPC clients without locale logic). The labels are deliberately
// neutral and short — UI may localize at render time.
func pricingLabelFor(pricingSource, clusterKind string) string {
	switch pricingSource {
	case "tier":
		return "Subscription tier"
	case "cluster_metered":
		if clusterKind == "third_party_marketplace" {
			return "Marketplace metered"
		}
		return "Cluster metered"
	case "cluster_monthly":
		return "Cluster monthly"
	case "cluster_custom":
		return "Custom contract"
	case "free_unmetered":
		return "Free (no charge)"
	case "self_hosted":
		return "Self-hosted (no charge)"
	case "included_subscription":
		return "Included in subscription"
	case "beta_free":
		return pricing.WaivedLineLabel
	case "grant_waived":
		return pricing.WaiverLabel(false)
	default:
		return ""
	}
}
