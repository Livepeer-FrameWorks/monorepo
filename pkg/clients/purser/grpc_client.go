package purser

import (
	"context"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const DefaultServerName = "purser.internal"

// GRPCClient is the gRPC client for Purser
type GRPCClient struct {
	conn           *grpc.ClientConn
	billing        purserpb.BillingServiceClient
	subscription   purserpb.SubscriptionServiceClient
	invoice        purserpb.InvoiceServiceClient
	payment        purserpb.PaymentServiceClient
	usage          purserpb.UsageServiceClient
	clusterPricing purserpb.ClusterPricingServiceClient
	prepaid        purserpb.PrepaidServiceClient
	webhook        purserpb.WebhookServiceClient
	stripe         purserpb.StripeServiceClient
	mollie         purserpb.MollieServiceClient
	x402           purserpb.X402ServiceClient
	cryptoSweep    purserpb.CryptoSweepServiceClient
	logger         logging.Logger
}

// GRPCConfig represents the configuration for the gRPC client
type GRPCConfig struct {
	// GRPCAddr is the gRPC server address (host:port, no scheme), or a
	// comma-separated list of replica addresses. RPCs are balanced across
	// every healthy replica (grpcutil.ReplicaTarget).
	GRPCAddr string
	// Timeout for gRPC calls
	Timeout time.Duration
	// Logger for the client
	Logger logging.Logger
	// ServiceToken for service-to-service authentication (fallback when no user JWT)
	ServiceToken string
	// DelegatedJWTSecret mints a fresh API-token assertion for each RPC attempt.
	DelegatedJWTSecret []byte
	// PreferServiceToken sends a pure service identity, without caller identity
	// metadata, even when the context carries a user or delegated API token.
	PreferServiceToken bool
	AllowInsecure      bool
	CACertFile         string
	CACertPEM          string
	ServerName         string
}

type serviceAuthContextKey struct{}

func withServiceAuth(ctx context.Context) context.Context {
	return context.WithValue(ctx, serviceAuthContextKey{}, struct{}{})
}

// timeoutInterceptor bounds every call at the configured timeout while
// preserving a caller's shorter deadline.
func timeoutInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if timeout <= 0 {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// authInterceptor propagates authentication to gRPC metadata.
// This reads user_id, tenant_id, and jwt_token from the Go context (set by Gateway middleware)
// and adds them to outgoing gRPC metadata for downstream services.
// If no user JWT is available, it falls back to the service token for service-to-service calls.
func authInterceptor(serviceToken string, preferServiceToken bool, delegatedJWTSecret ...[]byte) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		forceServiceAuth := ctx.Value(serviceAuthContextKey{}) != nil || preferServiceToken
		if forceServiceAuth && serviceToken == "" {
			return status.Error(codes.Unauthenticated, "service token not configured")
		}
		md := metadata.MD{}
		if existingMD, ok := metadata.FromOutgoingContext(ctx); ok {
			md = existingMD.Copy()
		}
		md.Delete("authorization")
		md.Delete("x-user-id")
		md.Delete("x-tenant-id")

		if userID := ctxkeys.GetUserID(ctx); userID != "" && !forceServiceAuth {
			md.Set("x-user-id", userID)
		}
		if tenantID := ctxkeys.GetTenantID(ctx); tenantID != "" && !forceServiceAuth {
			md.Set("x-tenant-id", tenantID)
		}
		if ctxkeys.IsDemoMode(ctx) {
			md.Set("x-demo-mode", "true")
		}

		var signingSecret []byte
		if len(delegatedJWTSecret) != 0 {
			signingSecret = delegatedJWTSecret[0]
		}
		if forceServiceAuth {
			md.Set("authorization", "Bearer "+serviceToken)
		} else {
			delegatedToken, err := clients.DelegatedJWTForRPC(ctx, "purser", signingSecret)
			if err != nil {
				return status.Errorf(codes.Unauthenticated, "mint Purser API-token delegation: %v", err)
			}
			if delegatedToken != "" {
				md.Set("authorization", "Bearer "+delegatedToken)
			} else if jwtToken := ctxkeys.GetJWTToken(ctx); jwtToken != "" {
				md.Set("authorization", "Bearer "+jwtToken)
			} else if serviceToken != "" {
				md.Set("authorization", "Bearer "+serviceToken)
			}
		}

		ctx = metadata.NewOutgoingContext(ctx, md)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// NewGRPCClient creates a new gRPC client for Purser
func NewGRPCClient(config GRPCConfig) (*GRPCClient, error) {
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}

	tlsCfg := grpcutil.ClientTLSConfig{
		CACertFile:        config.CACertFile,
		CACertPEM:         config.CACertPEM,
		ServerName:        config.ServerName,
		DefaultServerName: DefaultServerName,
		AllowInsecure:     config.AllowInsecure,
	}
	transport, err := grpcutil.ClientTLS(tlsCfg, config.Logger)
	if err != nil {
		return nil, fmt.Errorf("configure Purser gRPC TLS: %w", err)
	}

	// Connect to gRPC server with auth interceptor for user context and service token fallback
	target, opts := grpcutil.ReplicaTarget(config.GRPCAddr)
	opts = append(opts,
		transport,
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
		grpc.WithChainUnaryInterceptor(
			clients.MediaRequestObserverInterceptor("purser"),
			timeoutInterceptor(config.Timeout),
			// Webhook forwarding has its own retry and breaker state: a provider
			// burst that times out must not open the breaker that billing and
			// admission checks on this connection use.
			clients.FailsafeUnaryInterceptorWithMethodIsolation("purser", map[string]string{
				purserpb.WebhookService_ProcessWebhook_FullMethodName: "purser-webhooks",
			}, config.Logger),
			authInterceptor(config.ServiceToken, config.PreferServiceToken, config.DelegatedJWTSecret),
		),
	)
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Purser gRPC: %w", err)
	}

	return &GRPCClient{
		conn:           conn,
		billing:        purserpb.NewBillingServiceClient(conn),
		subscription:   purserpb.NewSubscriptionServiceClient(conn),
		invoice:        purserpb.NewInvoiceServiceClient(conn),
		payment:        purserpb.NewPaymentServiceClient(conn),
		usage:          purserpb.NewUsageServiceClient(conn),
		clusterPricing: purserpb.NewClusterPricingServiceClient(conn),
		prepaid:        purserpb.NewPrepaidServiceClient(conn),
		webhook:        purserpb.NewWebhookServiceClient(conn),
		stripe:         purserpb.NewStripeServiceClient(conn),
		mollie:         purserpb.NewMollieServiceClient(conn),
		x402:           purserpb.NewX402ServiceClient(conn),
		cryptoSweep:    purserpb.NewCryptoSweepServiceClient(conn),
		logger:         config.Logger,
	}, nil
}

// Close closes the gRPC connection
func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// ============================================================================
// CROSS-SERVICE BILLING STATUS
// ============================================================================

// GetTenantAdmissionStatus returns the bounded status used by latency-sensitive
// admission paths. The caller decides whose admission it needs: playback is
// admitted on the content owner's status, not on the viewer's, so the call
// carries the service credential instead of the viewer's.
func (c *GRPCClient) GetTenantAdmissionStatus(ctx context.Context, tenantID string) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	return c.billing.GetTenantAdmissionStatus(withServiceAuth(ctx), &purserpb.GetTenantAdmissionStatusRequest{TenantId: tenantID})
}

// GetTenantBillingStatus returns the full entitlement and pricing snapshot.
func (c *GRPCClient) GetTenantBillingStatus(ctx context.Context, tenantID string) (*purserpb.GetTenantBillingStatusResponse, error) {
	return c.billing.GetTenantBillingStatus(ctx, &purserpb.GetTenantBillingStatusRequest{
		TenantId: tenantID,
	})
}

// ListTenantBillingSnapshots returns the cross-tenant billing snapshot for
// the platform-operator god view. The server only answers service-credential
// calls; callers must not carry user/tenant identity in ctx.
func (c *GRPCClient) ListTenantBillingSnapshots(ctx context.Context, tenantIDs []string, limit int32) (*purserpb.ListTenantBillingSnapshotsResponse, error) {
	return c.billing.ListTenantBillingSnapshots(ctx, &purserpb.ListTenantBillingSnapshotsRequest{
		TenantIds: tenantIDs,
		Limit:     limit,
	})
}

// ============================================================================
// BILLING TIER OPERATIONS
// ============================================================================

// GetBillingTiers returns available billing tiers with cursor pagination
func (c *GRPCClient) GetBillingTiers(ctx context.Context, includeInactive bool, pagination *commonpb.CursorPaginationRequest) (*purserpb.GetBillingTiersResponse, error) {
	return c.billing.GetBillingTiers(ctx, &purserpb.GetBillingTiersRequest{
		IncludeInactive: includeInactive,
		Pagination:      pagination,
	})
}

// ListMeterDefinitions returns Purser's active canonical meter catalog.
func (c *GRPCClient) ListMeterDefinitions(ctx context.Context) (*purserpb.ListMeterDefinitionsResponse, error) {
	return c.billing.ListMeterDefinitions(ctx, &emptypb.Empty{})
}

// GetBillingTier returns a specific billing tier
func (c *GRPCClient) GetBillingTier(ctx context.Context, tierID string) (*purserpb.BillingTier, error) {
	return c.billing.GetBillingTier(ctx, &purserpb.GetBillingTierRequest{
		TierId: tierID,
	})
}

// CreateBillingTier creates a new billing tier
func (c *GRPCClient) CreateBillingTier(ctx context.Context, req *purserpb.CreateBillingTierRequest) (*purserpb.BillingTier, error) {
	return c.billing.CreateBillingTier(ctx, req)
}

// UpdateBillingTier updates a billing tier
func (c *GRPCClient) UpdateBillingTier(ctx context.Context, req *purserpb.UpdateBillingTierRequest) (*purserpb.BillingTier, error) {
	return c.billing.UpdateBillingTier(ctx, req)
}

// ============================================================================
// SUBSCRIPTION OPERATIONS
// ============================================================================

// GetSubscription gets a tenant's subscription
func (c *GRPCClient) GetSubscription(ctx context.Context, tenantID string) (*purserpb.GetSubscriptionResponse, error) {
	return c.subscription.GetSubscription(ctx, &purserpb.GetSubscriptionRequest{
		TenantId: tenantID,
	})
}

// CreateSubscription creates a new subscription
func (c *GRPCClient) CreateSubscription(ctx context.Context, req *purserpb.CreateSubscriptionRequest) (*purserpb.TenantSubscription, error) {
	return c.subscription.CreateSubscription(ctx, req)
}

// UpdateSubscription updates a subscription
func (c *GRPCClient) UpdateSubscription(ctx context.Context, req *purserpb.UpdateSubscriptionRequest) (*purserpb.TenantSubscription, error) {
	return c.subscription.UpdateSubscription(ctx, req)
}

// ============================================================================
// INVOICE OPERATIONS
// ============================================================================

// GetInvoice gets an invoice by ID
func (c *GRPCClient) GetInvoice(ctx context.Context, invoiceID string) (*purserpb.GetInvoiceResponse, error) {
	return c.invoice.GetInvoice(ctx, &purserpb.GetInvoiceRequest{
		InvoiceId: invoiceID,
	})
}

// ListInvoices lists invoices for a tenant with cursor pagination
func (c *GRPCClient) ListInvoices(ctx context.Context, tenantID string, status *string, pagination *commonpb.CursorPaginationRequest) (*purserpb.ListInvoicesResponse, error) {
	req := &purserpb.ListInvoicesRequest{
		TenantId:   tenantID,
		Pagination: pagination,
	}
	if status != nil {
		req.Status = status
	}
	return c.invoice.ListInvoices(ctx, req)
}

// ListBillingDocuments returns retained customer-facing invoices, receipts, and credit notes.
func (c *GRPCClient) ListBillingDocuments(ctx context.Context, tenantID string) (*purserpb.ListBillingDocumentsResponse, error) {
	return c.invoice.ListBillingDocuments(ctx, &purserpb.ListBillingDocumentsRequest{TenantId: tenantID})
}

// GetBillingDocument returns one tenant-owned immutable document download.
func (c *GRPCClient) GetBillingDocument(ctx context.Context, tenantID, kind, documentID string) (*purserpb.GetBillingDocumentResponse, error) {
	return c.invoice.GetBillingDocument(ctx, &purserpb.GetBillingDocumentRequest{
		TenantId: tenantID, Kind: kind, DocumentId: documentID,
	})
}

// ============================================================================
// PAYMENT OPERATIONS
// ============================================================================

// CreatePayment initiates a payment for an invoice
func (c *GRPCClient) CreatePayment(ctx context.Context, req *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
	return c.payment.CreatePayment(ctx, req)
}

// GetPayment gets one tenant-owned invoice payment.
func (c *GRPCClient) GetPayment(ctx context.Context, paymentID string) (*purserpb.Payment, error) {
	return c.payment.GetPayment(ctx, &purserpb.GetPaymentRequest{PaymentId: paymentID})
}

// ListPayments lists tenant-owned invoice payments with server pagination.
func (c *GRPCClient) ListPayments(ctx context.Context, req *purserpb.ListPaymentsRequest) (*purserpb.ListPaymentsResponse, error) {
	return c.payment.ListPayments(ctx, req)
}

// GetPaymentMethods returns available payment methods
func (c *GRPCClient) GetPaymentMethods(ctx context.Context, tenantID string) (*purserpb.PaymentMethodResponse, error) {
	return c.payment.GetPaymentMethods(ctx, &purserpb.GetPaymentMethodsRequest{
		TenantId: tenantID,
	})
}

// GetBillingStatus returns billing status for a tenant
func (c *GRPCClient) GetBillingStatus(ctx context.Context, tenantID string) (*purserpb.BillingStatusResponse, error) {
	return c.payment.GetBillingStatus(ctx, &purserpb.GetBillingStatusRequest{
		TenantId: tenantID,
	})
}

// ============================================================================
// USAGE OPERATIONS
// NOTE: Usage ingestion is handled via Kafka (billing.usage_reports topic),
// not gRPC. Periscope sends usage summaries to Kafka, and Purser's JobManager
// consumes them.
// ============================================================================

// GetUsageRecords returns usage records for a tenant with cursor pagination
func (c *GRPCClient) GetUsageRecords(ctx context.Context, tenantID, clusterID, usageType string, timeRange *commonpb.TimeRange, pagination *commonpb.CursorPaginationRequest) (*purserpb.UsageRecordsResponse, error) {
	return c.usage.GetUsageRecords(ctx, &purserpb.GetUsageRecordsRequest{
		TenantId:   tenantID,
		ClusterId:  clusterID,
		UsageType:  usageType,
		TimeRange:  timeRange,
		Pagination: pagination,
	})
}

// CheckUserLimit checks if a tenant can add more users
func (c *GRPCClient) CheckUserLimit(ctx context.Context, tenantID, email string) (*purserpb.CheckUserLimitResponse, error) {
	return c.usage.CheckUserLimit(ctx, &purserpb.CheckUserLimitRequest{
		TenantId: tenantID,
		Email:    email,
	})
}

// GetTenantUsage returns usage summary for a tenant over a date range
func (c *GRPCClient) GetTenantUsage(ctx context.Context, tenantID, startDate, endDate string) (*purserpb.TenantUsageResponse, error) {
	return c.usage.GetTenantUsage(ctx, &purserpb.TenantUsageRequest{
		TenantId:  tenantID,
		StartDate: startDate,
		EndDate:   endDate,
	})
}

// GetUsageAggregates returns rollup-backed usage aggregates for charts
func (c *GRPCClient) GetUsageAggregates(ctx context.Context, tenantID string, timeRange *commonpb.TimeRange, granularity string, usageTypes []string) (*purserpb.GetUsageAggregatesResponse, error) {
	return c.usage.GetUsageAggregates(ctx, &purserpb.GetUsageAggregatesRequest{
		TenantId:    tenantID,
		TimeRange:   timeRange,
		Granularity: granularity,
		UsageTypes:  usageTypes,
	})
}

// ============================================================================
// CLUSTER PRICING OPERATIONS
// ============================================================================

// GetClusterPricing returns pricing config for a cluster
func (c *GRPCClient) GetClusterPricing(ctx context.Context, clusterID string) (*purserpb.ClusterPricing, error) {
	return c.clusterPricing.GetClusterPricing(ctx, &purserpb.GetClusterPricingRequest{
		ClusterId: clusterID,
	})
}

// GetClustersPricingBatch returns pricing configs for multiple clusters with eligibility info.
func (c *GRPCClient) GetClustersPricingBatch(ctx context.Context, tenantID string, clusterIDs []string) (map[string]*purserpb.ClusterPricing, error) {
	req := &purserpb.GetClustersPricingBatchRequest{ClusterIds: clusterIDs}
	if tenantID != "" {
		req.TenantId = &tenantID
	}
	resp, err := c.clusterPricing.GetClustersPricingBatch(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp.Pricings, nil
}

func (c *GRPCClient) GetMediaPlacementQuote(ctx context.Context, request *placementpb.CommercialQuoteRequest) (*placementpb.CommercialQuoteResponse, error) {
	scope, _, err := placement.CanonicalCommercialQuoteRequest(request)
	if err != nil {
		return nil, err
	}
	response, err := c.clusterPricing.GetMediaPlacementQuote(withServiceAuth(ctx), scope, grpc.MaxCallRecvMsgSize(16<<20))
	if err != nil {
		return nil, err
	}
	if err := placement.ValidateCommercialQuoteResponse(scope, response, time.Now()); err != nil {
		return nil, err
	}
	return response, nil
}

// SetClusterPricing creates or updates pricing config for a cluster
func (c *GRPCClient) SetClusterPricing(ctx context.Context, req *purserpb.SetClusterPricingRequest) (*purserpb.ClusterPricing, error) {
	return c.clusterPricing.SetClusterPricing(ctx, req)
}

// AdminDiagnoseClusterPricing reports every cluster's pricing against its
// saved Stripe price and its pricing history. Read only.
func (c *GRPCClient) AdminDiagnoseClusterPricing(ctx context.Context, req *purserpb.AdminDiagnoseClusterPricingRequest) (*purserpb.AdminDiagnoseClusterPricingResponse, error) {
	return c.clusterPricing.AdminDiagnoseClusterPricing(ctx, req)
}

// AdminListUnsubscribedClusterBilling lists the cluster subscriptions Purser
// still bills although the tenant has no access to the cluster. Read only.
func (c *GRPCClient) AdminListUnsubscribedClusterBilling(ctx context.Context, req *purserpb.AdminListUnsubscribedClusterBillingRequest) (*purserpb.AdminListUnsubscribedClusterBillingResponse, error) {
	return c.clusterPricing.AdminListUnsubscribedClusterBilling(ctx, req)
}

// ListClusterPricings returns pricing configs for clusters owned by a tenant
func (c *GRPCClient) ListClusterPricings(ctx context.Context, ownerTenantID string, pagination *commonpb.CursorPaginationRequest) (*purserpb.ListClusterPricingsResponse, error) {
	return c.clusterPricing.ListClusterPricings(ctx, &purserpb.ListClusterPricingsRequest{
		OwnerTenantId: ownerTenantID,
		Pagination:    pagination,
	})
}

// CheckClusterAccess checks if a tenant can subscribe to a cluster
func (c *GRPCClient) CheckClusterAccess(ctx context.Context, tenantID, clusterID string) (*purserpb.CheckClusterAccessResponse, error) {
	return c.clusterPricing.CheckClusterAccess(ctx, &purserpb.CheckClusterAccessRequest{
		TenantId:  tenantID,
		ClusterId: clusterID,
	})
}

// CreateClusterSubscription creates a subscription for a tenant to a cluster
func (c *GRPCClient) CreateClusterSubscription(ctx context.Context, tenantID, clusterID, inviteToken string) (*purserpb.ClusterSubscriptionResponse, error) {
	req := &purserpb.CreateClusterSubscriptionRequest{
		TenantId:  tenantID,
		ClusterId: clusterID,
	}
	if inviteToken != "" {
		req.InviteToken = &inviteToken
	}
	return c.clusterPricing.CreateClusterSubscription(ctx, req)
}

// CancelClusterSubscription cancels a tenant's subscription to a cluster
func (c *GRPCClient) CancelClusterSubscription(ctx context.Context, tenantID, clusterID string) error {
	_, err := c.clusterPricing.CancelClusterSubscription(ctx, &purserpb.CancelClusterSubscriptionRequest{
		TenantId:  tenantID,
		ClusterId: clusterID,
	})
	return err
}

// ListMarketplaceClusterPricings returns paginated cluster pricings filtered by tenant tier level.
// Used as the primary marketplace query - Gateway enriches with Quartermaster metadata.
func (c *GRPCClient) ListMarketplaceClusterPricings(ctx context.Context, req *purserpb.ListMarketplaceClusterPricingsRequest) (*purserpb.ListMarketplaceClusterPricingsResponse, error) {
	return c.clusterPricing.ListMarketplaceClusterPricings(ctx, req)
}

// ============================================================================
// PREPAID BALANCE OPERATIONS
// ============================================================================

// GetPrepaidBalance returns the tenant's EUR prepaid balance
func (c *GRPCClient) GetPrepaidBalance(ctx context.Context, tenantID string) (*purserpb.PrepaidBalance, error) {
	return c.prepaid.GetPrepaidBalance(ctx, &purserpb.GetPrepaidBalanceRequest{
		TenantId: tenantID,
	})
}

// InitializePrepaidBalance creates a new EUR prepaid balance for a tenant
func (c *GRPCClient) InitializePrepaidBalance(ctx context.Context, tenantID string, initialBalanceCents, thresholdCents int64) (*purserpb.PrepaidBalance, error) {
	return c.prepaid.InitializePrepaidBalance(ctx, &purserpb.InitializePrepaidBalanceRequest{
		TenantId:                 tenantID,
		InitialBalanceCents:      initialBalanceCents,
		LowBalanceThresholdCents: thresholdCents,
	})
}

// InitializePrepaidAccount creates subscription + prepaid balance for wallet provisioning.
// Called by Commodore during GetOrCreateWalletUser to avoid cross-service DB inserts.
// Creates: 1) subscription with billing_model='prepaid', 2) EUR prepaid balance at 0.
func (c *GRPCClient) InitializePrepaidAccount(ctx context.Context, tenantID string) (*purserpb.InitializePrepaidAccountResponse, error) {
	return c.prepaid.InitializePrepaidAccount(ctx, &purserpb.InitializePrepaidAccountRequest{
		TenantId: tenantID,
	})
}

// InitializePostpaidAccount creates a postpaid subscription for email registration.
// Resolves the default postpaid tier and provisions cluster access.
func (c *GRPCClient) InitializePostpaidAccount(ctx context.Context, tenantID string) (*purserpb.InitializePostpaidAccountResponse, error) {
	return c.prepaid.InitializePostpaidAccount(ctx, &purserpb.InitializePostpaidAccountRequest{
		TenantId: tenantID,
	})
}

// EnsureFreeAccount idempotently activates Free after email verification.
func (c *GRPCClient) EnsureFreeAccount(ctx context.Context, tenantID string) (*purserpb.InitializePostpaidAccountResponse, error) {
	return c.prepaid.EnsureFreeAccount(ctx, &purserpb.InitializePostpaidAccountRequest{
		TenantId: tenantID,
	})
}

// TopupBalance adds EUR cents to a tenant's prepaid balance
func (c *GRPCClient) TopupBalance(ctx context.Context, tenantID string, amountCents int64, description string, referenceID, referenceType *string) (*purserpb.BalanceTransaction, error) {
	return c.prepaid.TopupBalance(ctx, &purserpb.TopupBalanceRequest{
		TenantId:      tenantID,
		AmountCents:   amountCents,
		Description:   description,
		ReferenceId:   referenceID,
		ReferenceType: referenceType,
	})
}

// DeductBalance removes EUR cents from a tenant's prepaid balance
func (c *GRPCClient) DeductBalance(ctx context.Context, tenantID string, amountCents int64, description string, referenceID, referenceType *string) (*purserpb.BalanceTransaction, error) {
	return c.prepaid.DeductBalance(ctx, &purserpb.DeductBalanceRequest{
		TenantId:      tenantID,
		AmountCents:   amountCents,
		Description:   description,
		ReferenceId:   referenceID,
		ReferenceType: referenceType,
	})
}

// AdjustBalance manually adjusts a tenant's EUR prepaid balance (admin only)
func (c *GRPCClient) AdjustBalance(ctx context.Context, req *purserpb.AdjustBalanceRequest) (*purserpb.BalanceTransaction, error) {
	return c.prepaid.AdjustBalance(ctx, req)
}

// ListBalanceTransactions returns transaction history for a tenant
func (c *GRPCClient) ListBalanceTransactions(ctx context.Context, tenantID string, transactionType *string, timeRange *commonpb.TimeRange, pagination *commonpb.CursorPaginationRequest) (*purserpb.ListBalanceTransactionsResponse, error) {
	return c.prepaid.ListBalanceTransactions(ctx, &purserpb.ListBalanceTransactionsRequest{
		TenantId:        tenantID,
		TransactionType: transactionType,
		TimeRange:       timeRange,
		Pagination:      pagination,
	})
}

// CreateCardTopup creates a pending card top-up and returns a checkout URL
func (c *GRPCClient) CreateCardTopup(ctx context.Context, req *purserpb.CreateCardTopupRequest) (*purserpb.CreateCardTopupResponse, error) {
	return c.prepaid.CreateCardTopup(ctx, req)
}

// CreateCryptoTopup generates a crypto deposit address for prepaid balance top-up
func (c *GRPCClient) CreateCryptoTopup(ctx context.Context, req *purserpb.CreateCryptoTopupRequest) (*purserpb.CreateCryptoTopupResponse, error) {
	return c.prepaid.CreateCryptoTopup(ctx, req)
}

// GetCryptoTopup returns the status of a crypto top-up
func (c *GRPCClient) GetCryptoTopup(ctx context.Context, topupID string) (*purserpb.CryptoTopup, error) {
	return c.prepaid.GetCryptoTopup(ctx, &purserpb.GetCryptoTopupRequest{TopupId: topupID})
}

// PromoteToPaid upgrades a prepaid account to postpaid billing
func (c *GRPCClient) PromoteToPaid(ctx context.Context, tenantID, tierID string) (*purserpb.PromoteToPaidResponse, error) {
	return c.prepaid.PromoteToPaid(ctx, &purserpb.PromoteToPaidRequest{
		TenantId: tenantID,
		TierId:   tierID,
	})
}

// ChangeBillingTier starts a paid upgrade with a fresh month and unused-fee
// credit, or schedules a downgrade. Accepted upgrades can await reconciliation.
// A transport retry carries the same request_id, so Purser repeats a choice
// that already committed instead of refusing it.
func (c *GRPCClient) ChangeBillingTier(ctx context.Context, req *purserpb.ChangeBillingTierRequest) (*purserpb.ChangeBillingTierResponse, error) {
	return c.prepaid.ChangeBillingTier(ctx, req)
}

// AdminAssignTier assigns a tenant's tier and billing model as an operator
// decision. Purser admits only service or platform-operator authentication.
func (c *GRPCClient) AdminAssignTier(ctx context.Context, req *purserpb.AdminAssignTierRequest) (*purserpb.AdminAssignTierResponse, error) {
	return c.prepaid.AdminAssignTier(ctx, req)
}

// AdminSetBillingGrant records an operator billing arrangement for a tenant.
func (c *GRPCClient) AdminSetBillingGrant(ctx context.Context, req *purserpb.AdminSetBillingGrantRequest) (*purserpb.AdminBillingGrantResponse, error) {
	return c.prepaid.AdminSetBillingGrant(ctx, req)
}

// AdminGetBillingGrant returns a tenant's operator billing arrangement.
func (c *GRPCClient) AdminGetBillingGrant(ctx context.Context, tenantID string) (*purserpb.AdminBillingGrantResponse, error) {
	return c.prepaid.AdminGetBillingGrant(ctx, &purserpb.AdminGetBillingGrantRequest{TenantId: tenantID})
}

// AdminRevokeBillingGrant removes a tenant's operator billing arrangement.
func (c *GRPCClient) AdminRevokeBillingGrant(ctx context.Context, tenantID, reason, recoveryTier string) (*purserpb.AdminBillingGrantResponse, error) {
	req := &purserpb.AdminRevokeBillingGrantRequest{TenantId: tenantID, Reason: reason, TierName: recoveryTier}
	return c.prepaid.AdminRevokeBillingGrant(ctx, req)
}

// AdminRecordInvoicePayment records a payment received outside any provider.
func (c *GRPCClient) AdminRecordInvoicePayment(ctx context.Context, req *purserpb.AdminRecordInvoicePaymentRequest) (*purserpb.AdminRecordInvoicePaymentResponse, error) {
	return c.prepaid.AdminRecordInvoicePayment(ctx, req)
}

// AdminListPrepaidDoubleCharges lists invoices that charged prepaid tenants
// again for usage their prepaid balance had already paid.
func (c *GRPCClient) AdminListPrepaidDoubleCharges(ctx context.Context, req *purserpb.AdminListPrepaidDoubleChargesRequest) (*purserpb.AdminListPrepaidDoubleChargesResponse, error) {
	return c.prepaid.AdminListPrepaidDoubleCharges(ctx, req)
}

// ============================================================================
// WEBHOOK OPERATIONS
// ============================================================================

// ProcessWebhook forwards an incoming webhook to Purser for processing.
// This is called by the Gateway's webhook router - signature verification
// happens in Purser (secrets stay there).
func (c *GRPCClient) ProcessWebhook(ctx context.Context, req *sharedpb.WebhookRequest) (*sharedpb.WebhookResponse, error) {
	return c.webhook.ProcessWebhook(withServiceAuth(ctx), req)
}

// ============================================================================
// STRIPE OPERATIONS
// ============================================================================

// CreateStripeCheckoutSession creates a Stripe Checkout Session for subscription setup
func (c *GRPCClient) CreateStripeCheckoutSession(ctx context.Context, tenantID, tierID, billingPeriod, successURL, cancelURL string) (*purserpb.CreateStripeCheckoutResponse, error) {
	return c.stripe.CreateCheckoutSession(ctx, &purserpb.CreateStripeCheckoutRequest{
		TenantId:      tenantID,
		TierId:        tierID,
		BillingPeriod: billingPeriod,
		SuccessUrl:    successURL,
		CancelUrl:     cancelURL,
	})
}

// CreateStripeBillingPortal creates a Stripe Billing Portal session for subscription management
func (c *GRPCClient) CreateStripeBillingPortal(ctx context.Context, tenantID, returnURL string) (*purserpb.CreateBillingPortalResponse, error) {
	return c.stripe.CreateBillingPortalSession(ctx, &purserpb.CreateBillingPortalRequest{
		TenantId:  tenantID,
		ReturnUrl: returnURL,
	})
}

// SyncStripeSubscription syncs subscription state from Stripe (admin/debug)
func (c *GRPCClient) SyncStripeSubscription(ctx context.Context, tenantID string) (*purserpb.TenantSubscription, error) {
	return c.stripe.SyncSubscription(ctx, &purserpb.SyncStripeSubscriptionRequest{
		TenantId: tenantID,
	})
}

// ============================================================================
// MOLLIE OPERATIONS
// ============================================================================

// CreateMollieFirstPayment creates a Mollie first payment to establish a mandate.
// After successful payment, a SEPA DD mandate is created for recurring billing.
func (c *GRPCClient) CreateMollieFirstPayment(ctx context.Context, tenantID, tierID, method, redirectURL string) (*purserpb.CreateMollieFirstPaymentResponse, error) {
	return c.mollie.CreateFirstPayment(ctx, &purserpb.CreateMollieFirstPaymentRequest{
		TenantId:    tenantID,
		TierId:      tierID,
		Method:      method,
		RedirectUrl: redirectURL,
	})
}

// CreateMollieSubscription creates a Mollie subscription after mandate is valid
func (c *GRPCClient) CreateMollieSubscription(ctx context.Context, tenantID, tierID, mandateID, description string) (*purserpb.CreateMollieSubscriptionResponse, error) {
	return c.mollie.CreateMollieSubscription(ctx, &purserpb.CreateMollieSubscriptionRequest{
		TenantId:    tenantID,
		TierId:      tierID,
		MandateId:   mandateID,
		Description: description,
	})
}

// ListMollieMandates lists available payment mandates for a tenant
func (c *GRPCClient) ListMollieMandates(ctx context.Context, tenantID string) (*purserpb.ListMollieMandatesResponse, error) {
	return c.mollie.ListMandates(ctx, &purserpb.ListMollieMandatesRequest{
		TenantId: tenantID,
	})
}

// CancelMollieSubscription cancels a Mollie subscription
func (c *GRPCClient) CancelMollieSubscription(ctx context.Context, tenantID, subscriptionID string) error {
	_, err := c.mollie.CancelMollieSubscription(ctx, &purserpb.CancelMollieSubscriptionRequest{
		TenantId:       tenantID,
		SubscriptionId: subscriptionID,
	})
	return err
}

// ============================================================================
// BILLING DETAILS OPERATIONS
// ============================================================================

// GetBillingDetails returns billing details for a tenant
func (c *GRPCClient) GetBillingDetails(ctx context.Context, tenantID string) (*purserpb.BillingDetails, error) {
	return c.subscription.GetBillingDetails(ctx, &purserpb.GetBillingDetailsRequest{
		TenantId: tenantID,
	})
}

// UpdateBillingDetails updates billing details for a tenant
func (c *GRPCClient) UpdateBillingDetails(ctx context.Context, req *purserpb.UpdateBillingDetailsRequest) (*purserpb.BillingDetails, error) {
	return c.subscription.UpdateBillingDetails(ctx, req)
}

// ============================================================================
// X402 PAYMENT OPERATIONS
// ============================================================================

// GetPaymentRequirements returns x402 payment requirements for a 402 response.
// Called by Gateway when returning HTTP 402 to include payment options.
func (c *GRPCClient) GetPaymentRequirements(ctx context.Context, tenantID, resource string) (*purserpb.PaymentRequirements, error) {
	return c.x402.GetPaymentRequirements(withServiceAuth(ctx), &purserpb.GetPaymentRequirementsRequest{
		TenantId: tenantID,
		Resource: resource,
		ClientIp: ctxkeys.GetClientIP(ctx),
	})
}

// VerifyX402Payment verifies an x402 payment payload without settling.
// Returns validity status, payer address, amount, and whether billing details are required.
func (c *GRPCClient) VerifyX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.VerifyX402PaymentResponse, error) {
	return c.x402.VerifyX402Payment(withServiceAuth(ctx), &purserpb.VerifyX402PaymentRequest{
		TenantId: tenantID,
		Payment:  payment,
		ClientIp: clientIP,
	})
}

// SettleX402Payment settles an x402 payment on-chain and credits the tenant's balance.
// Returns transaction hash, credited amount, and new balance.
func (c *GRPCClient) SettleX402Payment(ctx context.Context, tenantID string, payment *x402pb.X402PaymentPayload, clientIP string) (*purserpb.SettleX402PaymentResponse, error) {
	return c.x402.SettleX402Payment(withServiceAuth(ctx), &purserpb.SettleX402PaymentRequest{
		TenantId: tenantID,
		Payment:  payment,
		ClientIp: clientIP,
	})
}

// GetTenantX402Address returns the per-tenant x402 deposit address.
// Creates a new address on first call for a tenant.
func (c *GRPCClient) GetTenantX402Address(ctx context.Context, tenantID string) (*purserpb.GetTenantX402AddressResponse, error) {
	return c.x402.GetTenantX402Address(withServiceAuth(ctx), &purserpb.GetTenantX402AddressRequest{
		TenantId: tenantID,
	})
}

func (c *GRPCClient) ClaimX402MutationResult(ctx context.Context, req *purserpb.ClaimX402MutationResultRequest) (*purserpb.ClaimX402MutationResultResponse, error) {
	return c.x402.ClaimX402MutationResult(withServiceAuth(ctx), req)
}

func (c *GRPCClient) CompleteX402MutationResult(ctx context.Context, req *purserpb.CompleteX402MutationResultRequest) (*purserpb.CompleteX402MutationResultResponse, error) {
	return c.x402.CompleteX402MutationResult(withServiceAuth(ctx), req)
}

func (c *GRPCClient) GetCryptoReadiness(ctx context.Context) (*purserpb.CryptoReadinessResponse, error) {
	return c.cryptoSweep.GetCryptoReadiness(ctx, &emptypb.Empty{})
}

func (c *GRPCClient) RotateCryptoDepositKey(ctx context.Context, req *purserpb.RotateCryptoDepositKeyRequest) (*purserpb.RotateCryptoDepositKeyResponse, error) {
	return c.cryptoSweep.RotateCryptoDepositKey(ctx, req)
}

func (c *GRPCClient) PlanCryptoSweep(ctx context.Context, req *purserpb.PlanCryptoSweepRequest) (*purserpb.PlanCryptoSweepResponse, error) {
	return c.cryptoSweep.PlanCryptoSweep(ctx, req)
}

func (c *GRPCClient) BroadcastCryptoSweep(ctx context.Context, req *purserpb.BroadcastCryptoSweepRequest) (*purserpb.BroadcastCryptoSweepResponse, error) {
	return c.cryptoSweep.BroadcastCryptoSweep(ctx, req)
}

func (c *GRPCClient) ReconcileCryptoSweep(ctx context.Context, req *purserpb.ReconcileCryptoSweepRequest) (*purserpb.ReconcileCryptoSweepResponse, error) {
	return c.cryptoSweep.ReconcileCryptoSweep(ctx, req)
}

func (c *GRPCClient) ReleaseCryptoSweep(ctx context.Context, req *purserpb.ReleaseCryptoSweepRequest) (*purserpb.ReleaseCryptoSweepResponse, error) {
	return c.cryptoSweep.ReleaseCryptoSweep(ctx, req)
}

func (c *GRPCClient) ResolveX402MutationResult(ctx context.Context, req *purserpb.ResolveX402MutationResultRequest) (*purserpb.ResolveX402MutationResultResponse, error) {
	return c.cryptoSweep.ResolveX402MutationResult(ctx, req)
}

// AdminListBillingGrants reads active arrangements and optional retained grant history.
func (c *GRPCClient) AdminListBillingGrants(ctx context.Context, req *purserpb.AdminListBillingGrantsRequest) (*purserpb.AdminListBillingGrantsResponse, error) {
	return c.prepaid.AdminListBillingGrants(ctx, req)
}

func (c *GRPCClient) AdminListBillingTaxReviews(ctx context.Context, req *purserpb.AdminListBillingTaxReviewsRequest) (*purserpb.AdminListBillingTaxReviewsResponse, error) {
	return c.billing.AdminListBillingTaxReviews(ctx, req)
}
func (c *GRPCClient) AdminAcknowledgeBillingTaxReview(ctx context.Context, req *purserpb.AdminAcknowledgeBillingTaxReviewRequest) (*purserpb.AdminAcknowledgeBillingTaxReviewResponse, error) {
	return c.billing.AdminAcknowledgeBillingTaxReview(ctx, req)
}

func (c *GRPCClient) AdminFinancialAuditPage(ctx context.Context, req *purserpb.AdminFinancialAuditPageRequest) (*purserpb.AdminFinancialAuditPageResponse, error) {
	return c.billing.AdminFinancialAuditPage(ctx, req)
}

// AdminListCheckoutRecovery reads outstanding provider work for a platform operator.
func (c *GRPCClient) AdminListCheckoutRecovery(ctx context.Context, r *purserpb.AdminListCheckoutRecoveryRequest) (*purserpb.AdminListCheckoutRecoveryResponse, error) {
	return c.prepaid.AdminListCheckoutRecovery(ctx, r)
}

// AdminRecoverCheckout runs immediate, durable recovery of a tenant-owned attempt.
func (c *GRPCClient) AdminRecoverCheckout(ctx context.Context, r *purserpb.AdminRecoverCheckoutRequest) (*purserpb.AdminRecoverCheckoutResponse, error) {
	return c.prepaid.AdminRecoverCheckout(ctx, r)
}

// AdminResendFreeFallbackNotice previews or requeues an abandoned billing email.
func (c *GRPCClient) AdminResendFreeFallbackNotice(ctx context.Context, r *purserpb.AdminResendFreeFallbackNoticeRequest) (*purserpb.AdminResendFreeFallbackNoticeResponse, error) {
	return c.prepaid.AdminResendFreeFallbackNotice(ctx, r)
}

// AdminResendOperatorGrantNotice previews or requeues an abandoned grant ending or ended email.
func (c *GRPCClient) AdminResendOperatorGrantNotice(ctx context.Context, r *purserpb.AdminResendOperatorGrantNoticeRequest) (*purserpb.AdminResendOperatorGrantNoticeResponse, error) {
	return c.prepaid.AdminResendOperatorGrantNotice(ctx, r)
}

// AdminRetainDeliveredCheckout attests historical delivery without refunding.
func (c *GRPCClient) AdminRetainDeliveredCheckout(ctx context.Context, r *purserpb.AdminRecoverCheckoutRequest) (*purserpb.AdminRecoverCheckoutResponse, error) {
	return c.prepaid.AdminRetainDeliveredCheckout(ctx, r)
}

// AdminRecoverTierUpgrade inspects or requests recovery of one accepted upgrade.
func (c *GRPCClient) AdminRecoverTierUpgrade(ctx context.Context, r *purserpb.AdminRecoverTierUpgradeRequest) (*purserpb.AdminRecoverTierUpgradeResponse, error) {
	return c.prepaid.AdminRecoverTierUpgrade(ctx, r)
}

// AdminRecoverTierDowngrade previews or releases one tenant's held downgrade.
func (c *GRPCClient) AdminRecoverTierDowngrade(ctx context.Context, r *purserpb.AdminRecoverTierDowngradeRequest) (*purserpb.AdminRecoverTierDowngradeResponse, error) {
	return c.prepaid.AdminRecoverTierDowngrade(ctx, r)
}

func (c *GRPCClient) DiagnoseBilling(ctx context.Context, tenantID string) (*purserpb.DiagnoseBillingResponse, error) {
	return c.billing.DiagnoseBilling(ctx, &purserpb.DiagnoseBillingRequest{TenantId: tenantID})
}

func (c *GRPCClient) DiagnoseWallets(ctx context.Context) (*purserpb.DiagnoseWalletsResponse, error) {
	return c.billing.DiagnoseWallets(ctx, &purserpb.DiagnoseWalletsRequest{})
}

func (c *GRPCClient) DiagnoseX402(ctx context.Context, windowSeconds int64) (*purserpb.DiagnoseX402Response, error) {
	return c.billing.DiagnoseX402(ctx, &purserpb.DiagnoseX402Request{WindowSeconds: windowSeconds})
}

// AdminRetryProviderWebhook previews or requests an audited retry of blocked provider work.
func (c *GRPCClient) AdminRetryProviderWebhook(ctx context.Context, r *purserpb.AdminRetryProviderWebhookRequest) (*purserpb.AdminRetryProviderWebhookResponse, error) {
	return c.prepaid.AdminRetryProviderWebhook(ctx, r)
}

// EnablePrepaidUsage opts the tenant back into balance-funded usage.
func (c *GRPCClient) EnablePrepaidUsage(ctx context.Context, tenantID string) (*purserpb.EnablePrepaidUsageResponse, error) {
	return c.prepaid.EnablePrepaidUsage(ctx, &purserpb.EnablePrepaidUsageRequest{TenantId: tenantID})
}

// UpdateSubscriptionWithEntitlementReview requires the server's reviewed-map contract.
func (c *GRPCClient) UpdateSubscriptionWithEntitlementReview(ctx context.Context, req *purserpb.UpdateSubscriptionRequest) (*purserpb.TenantSubscription, error) {
	return c.subscription.UpdateSubscriptionWithEntitlementReview(ctx, req)
}

func (c *GRPCClient) GetMediaRecoveryStatus(ctx context.Context, tenant string) (*purserpb.MediaRecoveryStatus, error) {
	if c == nil || c.billing == nil {
		return nil, status.Error(codes.Unavailable, "billing recovery client not configured")
	}
	return c.billing.GetMediaRecoveryStatus(withServiceAuth(ctx), &purserpb.GetMediaRecoveryStatusRequest{TenantId: tenant})
}
func (c *GRPCClient) CommitMediaRecoveryExpiry(ctx context.Context, req *purserpb.CommitMediaRecoveryExpiryRequest) (*purserpb.MediaRecoveryStatus, error) {
	if c == nil || c.billing == nil {
		return nil, status.Error(codes.Unavailable, "billing recovery client not configured")
	}
	return c.billing.CommitMediaRecoveryExpiry(withServiceAuth(ctx), req)
}

func (c *GRPCClient) PreviewAdminAssignTier(ctx context.Context, req *purserpb.AdminAssignTierRequest) (*purserpb.AdminAssignmentQuote, error) {
	return c.prepaid.PreviewAdminAssignTier(ctx, req)
}
func (c *GRPCClient) AdminAssignTierWithReview(ctx context.Context, req *purserpb.AdminAssignTierReviewedRequest) (*purserpb.AdminAssignTierResponse, error) {
	return c.prepaid.AdminAssignTierWithReview(ctx, req)
}

func (c *GRPCClient) AdminRefundInvoice(ctx context.Context, req *purserpb.AdminRefundInvoiceRequest) (*purserpb.AdminRefundInvoiceResponse, error) {
	return c.prepaid.AdminRefundInvoice(ctx, req)
}

func (c *GRPCClient) GetAutomaticTopup(ctx context.Context, req *purserpb.GetAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error) {
	return c.prepaid.GetAutomaticTopup(ctx, req)
}

func (c *GRPCClient) SetAutomaticTopup(ctx context.Context, req *purserpb.SetAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error) {
	return c.prepaid.SetAutomaticTopup(ctx, req)
}

func (c *GRPCClient) AdminDisableAutomaticTopup(ctx context.Context, req *purserpb.AdminDisableAutomaticTopupRequest) (*purserpb.AutomaticTopupSettings, error) {
	return c.prepaid.AdminDisableAutomaticTopup(ctx, req)
}

func (c *GRPCClient) AdminResolveAutomaticTopup(ctx context.Context, req *purserpb.AdminResolveAutomaticTopupRequest) (*purserpb.AdminResolveAutomaticTopupResponse, error) {
	return c.prepaid.AdminResolveAutomaticTopup(ctx, req)
}

// GetTenantVerification returns a tenant's trust level.
func (c *GRPCClient) GetTenantVerification(ctx context.Context, req *purserpb.GetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	return c.prepaid.GetTenantVerification(ctx, req)
}

// StartCardVerification starts a no-charge Stripe card verification.
func (c *GRPCClient) StartCardVerification(ctx context.Context, req *purserpb.StartCardVerificationRequest) (*purserpb.StartCardVerificationResponse, error) {
	return c.prepaid.StartCardVerification(ctx, req)
}

// AdminSetTenantVerification verifies or unverifies a tenant by hand.
func (c *GRPCClient) AdminSetTenantVerification(ctx context.Context, req *purserpb.AdminSetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	return c.prepaid.AdminSetTenantVerification(ctx, req)
}

// AdminListTenantCardFingerprints returns the card fingerprints that verified
// a tenant, for operators blocking its identifiers.
func (c *GRPCClient) AdminListTenantCardFingerprints(ctx context.Context, req *purserpb.AdminListTenantCardFingerprintsRequest) (*purserpb.AdminListTenantCardFingerprintsResponse, error) {
	return c.prepaid.AdminListTenantCardFingerprints(ctx, req)
}

// AdminListTenantVerificationsWithoutEvidence lists the tenants verified by a
// paid tier without accepted evidence, for an operator's review.
func (c *GRPCClient) AdminListTenantVerificationsWithoutEvidence(ctx context.Context, req *purserpb.AdminListTenantVerificationsWithoutEvidenceRequest) (*purserpb.AdminListTenantVerificationsWithoutEvidenceResponse, error) {
	return c.prepaid.AdminListTenantVerificationsWithoutEvidence(ctx, req)
}

// AdminListPaidTenants answers which of the given tenants ever completed a
// payment. Requires a platform-operator JWT.
func (c *GRPCClient) AdminListPaidTenants(ctx context.Context, req *purserpb.AdminListPaidTenantsRequest) (*purserpb.AdminListPaidTenantsResponse, error) {
	return c.prepaid.AdminListPaidTenants(ctx, req)
}

func (c *GRPCClient) PreviewFreeCancellation(ctx context.Context, req *purserpb.ChangeBillingTierRequest) (*purserpb.FreeCancellationQuote, error) {
	return c.prepaid.PreviewFreeCancellation(ctx, req)
}

func (c *GRPCClient) ConfirmFreeCancellation(ctx context.Context, req *purserpb.ConfirmFreeCancellationRequest) (*purserpb.ChangeBillingTierResponse, error) {
	return c.prepaid.ConfirmFreeCancellation(ctx, req)
}

func (c *GRPCClient) AdminGetInvoiceRefund(ctx context.Context, req *purserpb.AdminGetInvoiceRefundRequest) (*purserpb.AdminRefundInvoiceResponse, error) {
	return c.prepaid.AdminGetInvoiceRefund(ctx, req)
}
