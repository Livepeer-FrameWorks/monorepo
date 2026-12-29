package handlers

import (
	"context"
	"database/sql"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"frameworks/api_billing/internal/mollie"
	billingstripe "frameworks/api_billing/internal/stripe"
	"frameworks/api_billing/internal/verification"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"
)

// PurserMetrics holds all Prometheus metrics for Purser. DB connection-pool
// stats are registered separately via RegisterDBStats. invoice_operations_total
// was dropped because the invoice UPSERT branches on a status column rather
// than going through distinct create/finalize/void/reissue entry points.
type PurserMetrics struct {
	ProviderWebhookInboxFailures     *prometheus.GaugeVec
	ProviderWebhookInboxReadFailures *prometheus.CounterVec
	TierDowngradesHeld               *prometheus.GaugeVec
	TierDowngradesHeldReadFailures   *prometheus.CounterVec
	// PaymentReversalsNeedingReview counts reversals flagged for operators.
	PaymentReversalsNeedingReview *prometheus.GaugeVec
	// PaymentReversalsFlagged counts reversals as they are flagged; labels: reason.
	PaymentReversalsFlagged   *prometheus.CounterVec
	BillingCalculations       *prometheus.CounterVec
	UsageRecords              *prometheus.CounterVec
	UsageQuarantine           *prometheus.CounterVec // labels: usage_type, reason
	WebhookSignatureFailures  *prometheus.CounterVec
	CryptoScannerBlocks       *prometheus.GaugeVec
	CryptoScannerCaughtUp     *prometheus.GaugeVec // labels: network; unix time the cursor last reached the finalized head, read from its row
	CryptoScannerErrors       *prometheus.CounterVec
	CryptoDepositReorgs       *prometheus.CounterVec
	CryptoUnsweptBaseUnits    *prometheus.GaugeVec
	CryptoOldestUnswept       *prometheus.GaugeVec
	CryptoFailedSweepItems    *prometheus.GaugeVec
	CryptoRelayerBalanceETH   *prometheus.GaugeVec
	X402QuoteConversion       *prometheus.GaugeVec
	X402SettlementLatency     *prometheus.GaugeVec
	CryptoPendingDeposits     *prometheus.GaugeVec
	CryptoAccountingAnomalies *prometheus.GaugeVec
	CryptoAnomalyOldest       *prometheus.GaugeVec
	CryptoInvoiceReview       *prometheus.GaugeVec
	CryptoLedgerReversals     *prometheus.GaugeVec
	FXRateReferenceAge        *prometheus.GaugeVec // labels: currency
}

// Service owns the dependencies for the Stripe/Mollie webhook and checkout
// flows. It replaces the package-level globals so the webhook handlers can be
// constructed and tested in isolation (no global mutation, parallel-safe).
type Service struct {
	db                         *sql.DB
	logger                     logging.Logger
	metrics                    *PurserMetrics
	emailService               *EmailService
	qmClient                   quartermasterCommercialClient
	mollieClient               *mollie.Client
	stripeClient               *billingstripe.Client
	decklogClient              *decklogclient.BatchedClient
	convergeTenantEntitlements func(context.Context, string) error
	freeTierEligibility        func(context.Context, string, FreeTierLimits) (bool, error)
	// chargeAdvanceBaseFee is the JobManager's advance base-fee charge, set by
	// NewJobManager, used when a payment-method setup activates a tier.
	chargeAdvanceBaseFee func(context.Context, string) error
	// chargeTierUpgradeInvoice starts collection after the upgrade and its credit commit.
	chargeTierUpgradeInvoice   func(context.Context, string, string, time.Time) error
	stopSuspendedTenantStreams func(context.Context, string) error
	sendSuspensionNotice       func(context.Context, string) error
	// recoverHeldDowngrade is the JobManager's one-tenant period close and
	// downgrade applier, set by NewJobManager.
	recoverHeldDowngrade func(context.Context, string) error
	// verification records card verifications from completed Checkout sessions.
	verification *verification.Service
	// tenants tells whether an operator suspended a tenant. Without it no
	// automatic top-up starts.
	tenants *tenantstate.Guard
}

// SetTenantStates wires the operator-suspension check of automatic top-ups.
// It is set during startup before background jobs run.
func (s *Service) SetTenantStates(tenants *tenantstate.Guard) {
	s.tenants = tenants
}

// SetTenantEntitlementConverger wires the post-commit repair used by webhook
// top-ups. The callback is set during startup before payment webhooks are
// served and remains stable for the process lifetime.
func (s *Service) SetTenantEntitlementConverger(converger func(context.Context, string) error) {
	s.convergeTenantEntitlements = converger
}

// SetFreeTierEligibilityReader uses Commodore's verified identity and owning-cell resource proof.
// An absent reader or an older Commodore response cannot enable Free service.
func (s *Service) SetFreeTierEligibilityReader(reader func(context.Context, string, FreeTierLimits) (bool, error)) {
	s.freeTierEligibility = reader
}

type quartermasterCommercialClient interface {
	GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
	GetTenant(ctx context.Context, tenantID string) (*quartermasterpb.GetTenantResponse, error)
	MaterializeClusterAccess(ctx context.Context, req *quartermasterpb.MaterializeClusterAccessRequest) error
	RevokeMaterializedClusterAccess(ctx context.Context, req *quartermasterpb.RevokeMaterializedClusterAccessRequest) error
}

// NewService builds the webhook/checkout handler service from its
// dependencies. emailService is derived from the logger, mirroring the prior
// Init() behavior.
func NewService(database *sql.DB, log logging.Logger, purserMetrics *PurserMetrics, quartermasterClient *qmclient.GRPCClient, mollieSvc *mollie.Client, stripeSvc *billingstripe.Client, decklogSvc *decklogclient.BatchedClient) *Service {
	return &Service{
		db:            database,
		logger:        log,
		metrics:       purserMetrics,
		emailService:  NewEmailService(log),
		qmClient:      quartermasterClient,
		mollieClient:  mollieSvc,
		stripeClient:  stripeSvc,
		decklogClient: decklogSvc,
		verification:  verification.New(database, nil),
	}
}
