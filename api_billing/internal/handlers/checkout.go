package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"
	billingstripe "frameworks/api_billing/internal/stripe"
	"frameworks/api_billing/internal/subscriptions"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stripe/stripe-go/v85"
	"github.com/stripe/stripe-go/v85/checkout/session"
)

// CheckoutPurpose identifies the reason for creating a checkout session.
// Used in webhook handling to dispatch to the correct handler.
type CheckoutPurpose string

const (
	// PurposeSubscription is for tier subscription payments
	PurposeSubscription CheckoutPurpose = "subscription"
	// PurposeSubscriptionSetup is for saving a card that Purser charges the
	// tier base fee to off-session, without a provider subscription
	PurposeSubscriptionSetup CheckoutPurpose = billingstripe.PurposeSubscriptionSetup
	// PurposeClusterSubscription is for paid cluster subscriptions
	PurposeClusterSubscription CheckoutPurpose = "cluster_subscription"
	// PurposeInvoice is for paying an existing invoice
	PurposeInvoice CheckoutPurpose = "invoice"
	// PurposePrepaid is for prepaid balance top-ups
	PurposePrepaid CheckoutPurpose = "prepaid"
)

// CheckoutProvider identifies the payment provider
type CheckoutProvider string

const (
	ProviderStripe CheckoutProvider = "stripe"
	ProviderMollie CheckoutProvider = "mollie"
)

// CheckoutRequest contains all parameters needed to create a checkout session
type CheckoutRequest struct {
	Purpose     CheckoutPurpose
	Provider    CheckoutProvider
	TenantID    string
	ReferenceID string // tier_id, invoice_id, or topup_id depending on purpose
	AmountCents int64
	Currency    string
	SuccessURL  string
	CancelURL   string
	Description string // Line item description

	// Optional billing details (for prepaid top-ups)
	BillingEmail     string
	BillingName      string
	BillingCompany   string
	BillingVATNumber string
	IdempotencyKey   string
}

// CheckoutResult contains the response from creating a checkout session
type CheckoutResult struct {
	CheckoutURL string
	SessionID   string    // Provider's session/payment ID
	ExpiresAt   time.Time // When the checkout session expires
}

// CheckoutService provides unified checkout creation across providers
type CheckoutService struct {
	db     *sql.DB
	logger logging.Logger
}

// NewCheckoutService creates a new checkout service
func NewCheckoutService(database *sql.DB, log logging.Logger) *CheckoutService {
	return &CheckoutService{
		db:     database,
		logger: log,
	}
}

// CreateCheckout creates a checkout session with the appropriate provider
func (s *CheckoutService) CreateCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutResult, error) {
	switch req.Provider {
	case ProviderStripe:
		return s.createStripeCheckout(ctx, req)
	case ProviderMollie:
		return s.createMollieCheckout(ctx, req)
	default:
		return nil, fmt.Errorf("unsupported payment provider: %s", req.Provider)
	}
}

// createStripeCheckout creates a Stripe Checkout Session
func (s *CheckoutService) createStripeCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutResult, error) {
	stripe.Key = appconfig.Runtime().StripeSecretKey
	if stripe.Key == "" {
		return nil, fmt.Errorf("STRIPE_SECRET_KEY not configured")
	}

	// Determine checkout mode based on purpose
	mode := stripe.CheckoutSessionModePayment
	if req.Purpose == PurposeSubscription {
		mode = stripe.CheckoutSessionModeSubscription
	}

	// Build metadata - this is critical for webhook dispatch
	metadata := map[string]string{
		"purpose":      string(req.Purpose),
		"tenant_id":    req.TenantID,
		"reference_id": req.ReferenceID,
	}

	// Build line items
	var lineItems []*stripe.CheckoutSessionLineItemParams
	if req.Purpose == PurposeSubscription {
		// For subscriptions, we need a price ID from the tier
		// The reference_id should be the Stripe price ID
		lineItems = []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(req.ReferenceID),
				Quantity: stripe.Int64(1),
			},
		}
	} else {
		// For invoice/prepaid, use inline price data
		lineItems = []*stripe.CheckoutSessionLineItemParams{
			{
				PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
					Currency: stripe.String(req.Currency),
					ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{
						Name:        stripe.String(req.Description),
						Description: stripe.String(fmt.Sprintf("Tenant: %s", req.TenantID)),
					},
					UnitAmount: stripe.Int64(req.AmountCents),
				},
				Quantity: stripe.Int64(1),
			},
		}
	}

	// Create checkout session
	params := &stripe.CheckoutSessionParams{
		Mode:               stripe.String(string(mode)),
		SuccessURL:         stripe.String(req.SuccessURL),
		CancelURL:          stripe.String(req.CancelURL),
		LineItems:          lineItems,
		Metadata:           metadata,
		PaymentMethodTypes: billingstripe.PaymentMethodTypesForCurrency(req.Currency),
	}
	params.Context = ctx
	if req.IdempotencyKey != "" {
		params.SetIdempotencyKey(req.IdempotencyKey)
	}

	// Pre-fill customer email if provided
	if req.BillingEmail != "" {
		params.CustomerEmail = stripe.String(req.BillingEmail)
	}

	sess, err := session.New(params)
	if err != nil {
		return nil, fmt.Errorf("failed to create Stripe checkout session: %w", err)
	}

	// Stripe sessions expire after 24 hours by default
	expiresAt := time.Now().Add(24 * time.Hour)
	if sess.ExpiresAt > 0 {
		expiresAt = time.Unix(sess.ExpiresAt, 0)
	}

	s.logger.WithFields(logging.Fields{
		"purpose":      req.Purpose,
		"tenant_id":    req.TenantID,
		"reference_id": req.ReferenceID,
		"session_id":   sess.ID,
		"checkout_url": sess.URL,
	}).Info("Created Stripe checkout session")

	return &CheckoutResult{
		CheckoutURL: sess.URL,
		SessionID:   sess.ID,
		ExpiresAt:   expiresAt,
	}, nil
}

// createMollieCheckout creates a Mollie payment
func (s *CheckoutService) createMollieCheckout(ctx context.Context, req CheckoutRequest) (*CheckoutResult, error) {
	rt := appconfig.Runtime()
	mollieKey := rt.MollieAPIKey
	if mollieKey == "" {
		return nil, fmt.Errorf("MOLLIE_API_KEY not configured")
	}

	// Build metadata for webhook dispatch
	metadata := map[string]string{
		"purpose":      string(req.Purpose),
		"tenant_id":    req.TenantID,
		"reference_id": req.ReferenceID,
	}

	amountStr := minorUnitsDecimalString(req.AmountCents, req.Currency)

	webhookURL := ""
	webhookBase := rt.GatewayPublicBaseURL()
	if webhookBase != "" {
		webhookURL = webhookBase + "/webhooks/billing/mollie"
	}

	// Build Mollie payment request
	mollieReq := map[string]interface{}{
		"amount": map[string]string{
			"currency": req.Currency,
			"value":    amountStr,
		},
		"description": req.Description,
		"redirectUrl": req.SuccessURL,
		"cancelUrl":   req.CancelURL,
		"webhookUrl":  webhookURL,
		"metadata":    metadata,
	}

	// Make Mollie API call
	body, err := json.Marshal(mollieReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Mollie request: %w", err)
	}

	// Use the existing Mollie HTTP client pattern
	resp, err := makeMollieAPICall(ctx, "POST", "https://api.mollie.com/v2/payments", body, mollieKey, req.IdempotencyKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create Mollie payment: %w", err)
	}

	s.logger.WithFields(logging.Fields{
		"purpose":      req.Purpose,
		"tenant_id":    req.TenantID,
		"reference_id": req.ReferenceID,
		"payment_id":   resp.ID,
		"checkout_url": resp.CheckoutURL,
	}).Info("Created Mollie payment")

	// Mollie payments expire based on method, default to 12 hours
	expiresAt := time.Now().Add(12 * time.Hour)
	if !resp.ExpiresAt.IsZero() {
		expiresAt = resp.ExpiresAt
	}

	return &CheckoutResult{
		CheckoutURL: resp.CheckoutURL,
		SessionID:   resp.ID,
		ExpiresAt:   expiresAt,
	}, nil
}

func minorUnitsDecimalString(amount int64, currency string) string {
	exponent := CurrencyMinorUnitExponent(currency)
	return decimal.NewFromInt(amount).Shift(int32(-exponent)).StringFixed(int32(exponent))
}

// MolliePaymentResponse contains the response from creating a Mollie payment
type MolliePaymentResponse struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	CheckoutURL string    `json:"_links,omitempty"`
	ExpiresAt   time.Time `json:"expiresAt,omitempty"`
}

// makeMollieAPICall makes an authenticated request to Mollie API
func makeMollieAPICall(ctx context.Context, method, url string, body []byte, apiKey, idempotencyKey string) (*MolliePaymentResponse, error) {
	var reqBody *string
	if body != nil {
		s := string(body)
		reqBody = &s
	}

	client := &httpClient{}
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"Content-Type":  "application/json",
	}
	if idempotencyKey != "" {
		headers["Idempotency-Key"] = idempotencyKey
	}
	resp, err := client.doRequest(ctx, method, url, reqBody, headers)
	if err != nil {
		return nil, err
	}

	var result struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		ExpiresAt string `json:"expiresAt"`
		Links     struct {
			Checkout struct {
				Href string `json:"href"`
			} `json:"checkout"`
		} `json:"_links"`
	}
	if err := json.Unmarshal([]byte(resp), &result); err != nil {
		return nil, fmt.Errorf("failed to parse Mollie response: %w", err)
	}

	var expiresAt time.Time
	if result.ExpiresAt != "" {
		expiresAt, _ = time.Parse(time.RFC3339, result.ExpiresAt)
	}

	return &MolliePaymentResponse{
		ID:          result.ID,
		Status:      result.Status,
		CheckoutURL: result.Links.Checkout.Href,
		ExpiresAt:   expiresAt,
	}, nil
}

// httpClient is a simple HTTP client wrapper for Mollie
type httpClient struct{}

func (c *httpClient) doRequest(ctx context.Context, method, url string, body *string, headers map[string]string) (string, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(*body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return "", err
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("mollie API error (status %d): %s", resp.StatusCode, string(respBody))
	}

	return string(respBody), nil
}

// ============================================================================
// WEBHOOK DISPATCH BY PURPOSE
// These functions are called from the main webhook handlers to route
// checkout.session.completed events to the appropriate handler.
// ============================================================================

// DispatchStripeCheckoutCompleted routes a completed checkout session to the
// appropriate handler based on the purpose in metadata.
func (s *Service) DispatchStripeCheckoutCompleted(ctx context.Context, sessionData []byte) error {
	var sess struct {
		ID            string `json:"id"`
		CustomerID    string `json:"customer"`
		Subscription  string `json:"subscription"`
		PaymentIntent string `json:"payment_intent"`
		SetupIntent   string `json:"setup_intent"`
		PaymentStatus string `json:"payment_status"`
		Mode          string `json:"mode"`
		Metadata      struct {
			Purpose       string `json:"purpose"`
			TenantID      string `json:"tenant_id"`
			ReferenceID   string `json:"reference_id"`
			TierID        string `json:"tier_id"`
			ClusterID     string `json:"cluster_id"`
			ReservationID string `json:"checkout_reservation_id"`
		} `json:"metadata"`
		AmountTotal int64  `json:"amount_total"`
		Currency    string `json:"currency"`
	}
	if err := json.Unmarshal(sessionData, &sess); err != nil {
		return fmt.Errorf("failed to parse checkout session: %w", err)
	}

	// Card verification saves a card and charges nothing, so it has no
	// checkout reservation or receipt to bind.
	if CheckoutPurpose(sess.Metadata.Purpose) == PurposeAccountVerification {
		return s.handleStripeVerificationCheckoutCompleted(ctx, sess.ID, sess.Metadata.TenantID, sess.SetupIntent, s.stripeSetupCardReader())
	}

	if sess.Metadata.ReservationID == "" && sess.Metadata.TenantID != "" && (CheckoutPurpose(sess.Metadata.Purpose) == PurposeSubscription || CheckoutPurpose(sess.Metadata.Purpose) == PurposeSubscriptionSetup) {
		id, err := purserdb.New(s.db).FindProviderCheckoutReservation(ctx, purserdb.FindProviderCheckoutReservationParams{TenantID: sess.Metadata.TenantID, Provider: "stripe", SessionID: sess.ID, SubscriptionID: sess.Subscription})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		sess.Metadata.ReservationID = id
	}
	expired, bindErr := s.bindCheckoutReceipt(ctx, sess.Metadata.TenantID, sess.Metadata.ReservationID, "stripe", sess.ID, "", sess.Subscription)
	if bindErr != nil {
		return bindErr
	}
	if expired {
		return nil
	}
	purpose := CheckoutPurpose(sess.Metadata.Purpose)

	if purpose == "" {
		s.logger.WithField("session_id", sess.ID).Warn("Stripe checkout session missing purpose metadata, ignoring")
		return nil
	}

	s.logger.WithFields(logging.Fields{
		"session_id":   sess.ID,
		"purpose":      purpose,
		"tenant_id":    sess.Metadata.TenantID,
		"reference_id": sess.Metadata.ReferenceID,
	}).Info("Dispatching Stripe checkout.session.completed")

	switch purpose {
	case PurposeSubscriptionSetup:
		tierID := sess.Metadata.TierID
		if tierID == "" {
			tierID = sess.Metadata.ReferenceID
		}
		return s.handleStripeSetupCheckoutCompleted(ctx, sess.ID, sess.Metadata.TenantID, tierID, sess.CustomerID, sess.SetupIntent, sess.Metadata.ReservationID)
	case PurposeSubscription:
		return s.handleSubscriptionCheckoutCompleted(
			ctx,
			sess.ID,
			sess.Metadata.TenantID,
			sess.Metadata.ReferenceID,
			sess.CustomerID,
			sess.Subscription,
			stripeSubscriptionProvisionable(sess.PaymentStatus), sess.Metadata.ReservationID,
		)
	case PurposeInvoice:
		return s.handleInvoiceCheckoutCompleted(
			ctx,
			sess.ID,
			sess.PaymentIntent,
			sess.Metadata.TenantID,
			sess.Metadata.ReferenceID,
			sess.AmountTotal,
			sess.Currency,
			stripeCheckoutPaid(sess.PaymentStatus),
		)
	case PurposePrepaid:
		return s.handlePrepaidCheckoutCompleted(
			ctx,
			sess.ID,
			sess.PaymentIntent,
			sess.Metadata.TenantID,
			sess.Metadata.ReferenceID,
			sess.AmountTotal,
			sess.Currency,
			ProviderStripe,
			stripeCheckoutPaid(sess.PaymentStatus),
		)
	case PurposeClusterSubscription:
		clusterID := sess.Metadata.ClusterID
		if clusterID == "" {
			clusterID = sess.Metadata.ReferenceID
		}
		return s.handleClusterSubscriptionCheckoutCompleted(
			ctx,
			sess.ID,
			sess.Metadata.TenantID,
			clusterID,
			sess.CustomerID,
			sess.Subscription,
			stripeSubscriptionProvisionable(sess.PaymentStatus),
		)
	default:
		s.logger.WithField("purpose", purpose).Warn("Unknown checkout purpose, ignoring")
		return nil
	}
}

// stripeCheckoutPaid reports whether a Checkout Session has actually collected
// funds. Asynchronous methods (SEPA Direct Debit, iDEAL, Bancontact) report
// payment_status="unpaid" at checkout.session.completed and settle later via
// checkout.session.async_payment_succeeded; granting value before then would
// credit money that has not arrived.
func stripeCheckoutPaid(paymentStatus string) bool {
	return paymentStatus == "paid"
}

// stripeSubscriptionProvisionable reports whether a subscription checkout may
// activate immediately. Trials and fully-discounted subscriptions report
// "no_payment_required"; async first payments report "unpaid" and activate
// later via customer.subscription.updated / invoice.paid.
func stripeSubscriptionProvisionable(paymentStatus string) bool {
	return paymentStatus == "paid" || paymentStatus == "no_payment_required"
}

// handleSubscriptionCheckoutCompleted activates a tenant tier subscription from
// a Stripe checkout. When the first payment settles asynchronously
// (settled=false at checkout.session.completed) it stages the provider linkage
// and stays non-active; activation then arrives via customer.subscription.updated.
func (s *Service) handleSubscriptionCheckoutCompleted(ctx context.Context, sessionID, tenantID, tierID, customerID, subscriptionID string, settled bool, receiptID string) error {
	if tenantID == "" {
		s.logger.WithField("session_id", sessionID).Warn("No tenant_id in subscription checkout metadata")
		return nil
	}

	completed, completedErr := purserdb.New(s.db).CheckoutAlreadySettled(ctx, purserdb.CheckoutAlreadySettledParams{TenantID: tenantID, Provider: "stripe", SessionID: sessionID, PaymentID: ""})
	if completedErr != nil {
		return fmt.Errorf("check checkout outcome: %w", completedErr)
	}
	if completed {
		return nil
	}
	bound, bindingErr := purserdb.New(s.db).CheckoutReceiptBound(ctx, purserdb.CheckoutReceiptBoundParams{TenantID: tenantID, Provider: "stripe", SessionID: sessionID})
	if bindingErr != nil {
		return fmt.Errorf("read checkout response binding: %w", bindingErr)
	}
	if !bound {
		return errors.New("checkout response binding is pending; retry")
	}

	if !settled {
		err := s.stageTenantSubscriptionPending(ctx, sessionID, tenantID, tierID, customerID, subscriptionID, receiptID)
		if errors.Is(err, subscriptions.ErrCheckoutCompensationQueued) {
			return nil
		}
		return err
	}

	result, err := subscriptions.TransitionProvider(ctx, s.db, subscriptions.ProviderChange{TenantID: tenantID, Operation: subscriptions.StripeCheckout, ReceiptIntentID: receiptID, Stripe: purserdb.ActivateTenantSubscriptionFromStripeParams{CustomerID: customerID, SubscriptionID: subscriptionID, TierID: tierID}})
	rows := result.Rows
	if errors.Is(err, subscriptions.ErrCheckoutCompensationQueued) {
		return nil
	}
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("no tenant_subscriptions row for tenant %s; cannot activate Stripe subscription %s", tenantID, subscriptionID)
	}
	if err := purserdb.New(s.db).MarkStripeIntentSucceededBySession(ctx, purserdb.MarkStripeIntentSucceededBySessionParams{
		SubscriptionID: subscriptionID, SessionID: sessionID, TenantID: tenantID,
	}); err != nil {
		return fmt.Errorf("failed to mark subscription checkout intent succeeded: %w", err)
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":       tenantID,
		"tier_id":         tierID,
		"customer_id":     customerID,
		"subscription_id": subscriptionID,
	}).Info("Activated subscription from Stripe checkout")

	return nil
}

// activateTenantSubscriptionFromStripe applies the full activation effect for a
// tenant tier subscription: sets the row active, applies the purchased tier
// (preferring the explicit tier, then the staged stripe_checkout pending tier),
// sets payment_method=stripe, and clears the staged pending fields only while
// they still describe this checkout so a newer checkout or downgrade is not
// erased by an older delivery. customer/subscription ids and period bounds are
// COALESCEd so an event that omits them cannot wipe known values. Idempotent;
// returns the tenant rows updated and the resulting local tier. Shared by the
// checkout.session.completed and customer.subscription.updated paths.
func (s *Service) activateTenantSubscriptionFromStripe(ctx context.Context, exec purserdb.DBTX, tenantID, customerID, subscriptionID, tierID string, periodStart, periodEnd *time.Time, receiptID string) (subscriptions.ProviderResult, error) {
	toNullTime := func(value *time.Time) sql.NullTime {
		if value == nil {
			return sql.NullTime{}
		}
		return sql.NullTime{Time: value.UTC(), Valid: true}
	}
	result, err := subscriptions.TransitionProvider(ctx, exec, subscriptions.ProviderChange{TenantID: tenantID, Operation: subscriptions.StripeRenewal, ReceiptIntentID: receiptID, Stripe: purserdb.ActivateTenantSubscriptionFromStripeParams{CustomerID: customerID, SubscriptionID: subscriptionID, TierID: tierID, PeriodEnd: toNullTime(periodEnd), PeriodStart: toNullTime(periodStart)}})
	if err == nil && result.Rows == 0 && s.logger != nil {
		s.logger.WithField("tenant_id", tenantID).Warn("Skipping Stripe renewal: local subscription is missing")
	}
	if err == nil {
		err = result.Refusal
	}
	return result, err
}

// stageTenantSubscriptionPending binds the prospective provider subscription under
// the same lock as activation and grant changes. Its receipt carries the new
// subscription; an established subscription retains its identity and status.
func (s *Service) stageTenantSubscriptionPending(ctx context.Context, sessionID, tenantID, tierID, customerID, subscriptionID, receiptID string) error {
	_, err := subscriptions.TransitionProvider(ctx, s.db, subscriptions.ProviderChange{TenantID: tenantID, Operation: subscriptions.StripePending, ReceiptIntentID: receiptID, CheckoutSessionID: sessionID, Stripe: purserdb.ActivateTenantSubscriptionFromStripeParams{CustomerID: customerID, SubscriptionID: subscriptionID, TierID: tierID}})
	return err
}

// handleClusterSubscriptionCheckoutCompleted handles paid cluster subscription
// activation. An async first payment (settled=false) stages the row without
// granting access; activation arrives via customer.subscription.updated /
// invoice.paid once Stripe collects the funds.
func (s *Service) handleClusterSubscriptionCheckoutCompleted(ctx context.Context, sessionID, tenantID, clusterID, customerID, subscriptionID string, settled bool) error {
	if tenantID == "" || clusterID == "" {
		s.logger.WithFields(logging.Fields{
			"session_id": sessionID,
			"tenant_id":  tenantID,
			"cluster_id": clusterID,
		}).Warn("Missing tenant_id or cluster_id in cluster subscription checkout metadata")
		return nil
	}

	if !settled {
		return s.stageClusterSubscriptionPending(ctx, sessionID, tenantID, clusterID, customerID, subscriptionID)
	}
	return s.activateClusterSubscriptionFromStripe(ctx, tenantID, clusterID, customerID, subscriptionID, sessionID)
}

// activateClusterSubscriptionFromStripe is the single idempotent authority that
// marks a cluster subscription active and grants cluster access. It is called
// from checkout.session.completed (paid), customer.subscription.updated
// (active), and invoice.paid; whichever lands first activates and the rest are
// no-ops. When tenant/cluster are unknown (invoice.paid carries only the
// subscription id) it resolves them from the existing row, and returns nil when
// the subscription is not a cluster subscription.
func (s *Service) activateClusterSubscriptionFromStripe(ctx context.Context, tenantID, clusterID, customerID, subscriptionID, sessionID string) error {
	if tenantID == "" || clusterID == "" {
		if subscriptionID == "" {
			return nil
		}
		resolved, err := purserdb.New(s.db).ResolveClusterSubscriptionByStripeID(ctx, subscriptionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // not a cluster subscription
		}
		if err != nil {
			return fmt.Errorf("resolve cluster subscription %s: %w", subscriptionID, err)
		}
		tenantID, clusterID = resolved.TenantID, resolved.ClusterID
		if customerID == "" {
			customerID = resolved.StripeCustomerID
		}
	}

	return s.transitionStripeClusterSubscription(ctx, tenantID, clusterID, customerID, subscriptionID, sessionID, true)
}

// stageClusterSubscriptionPending retains the provider identity until async settlement.
func (s *Service) stageClusterSubscriptionPending(ctx context.Context, sessionID, tenantID, clusterID, customerID, subscriptionID string) error {
	return s.transitionStripeClusterSubscription(ctx, tenantID, clusterID, customerID, subscriptionID, sessionID, false)
}

// errClusterGrantNeeded ends an activation that has no cluster access yet.
var errClusterGrantNeeded = errors.New("cluster access must be granted before activation")

// clusterGrantAttempts bounds how often an activation follows a changing
// subscription. After it the callback is delivered again.
const clusterGrantAttempts = 3

func (s *Service) grantStripeClusterAccess(ctx context.Context, tenantID, clusterID, subscriptionID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.qmClient.MaterializeClusterAccess(ctx, &quartermasterpb.MaterializeClusterAccessRequest{
		TenantId: tenantID, ClusterId: clusterID,
		AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
		AuthorizationReference: "stripe:" + subscriptionID,
	}); err != nil {
		return fmt.Errorf("grant cluster access: %w", err)
	}
	return nil
}

// transitionStripeClusterSubscription serializes both cluster callback paths with
// permanent account closure. Late provider identities become cancellation work;
// they cannot restore access or reopen the tenant's final billing document.
//
// Quartermaster is asked for access between two transactions, so the tenant's
// billing does not wait for it. The grant is repeatable and comes before the
// activation: a callback that fails or dies in between is delivered again. When
// the checkout turns out to be withdrawn or the account closed, the access it
// may have been given is taken back.
func (s *Service) transitionStripeClusterSubscription(ctx context.Context, tenantID, clusterID, customerID, subscriptionID, sessionID string, active bool) error {
	var (
		changed, revoke bool
		// grantedAt is the status access was granted for, "" before a grant.
		// A subscription without a row has the status "none" here.
		grantedAt, status string
	)
	transition := func(tx *sql.Tx) error {
		changed, revoke = false, false
		locked, err := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing)
		if err != nil {
			return err
		}
		if locked.AccountClosed {
			revoke = active
			return queueClosedTenantStripeSubscription(ctx, tx, tenantID, customerID, subscriptionID)
		}
		q := purserdb.New(tx)
		if !active {
			if stageErr := q.UpsertPendingStripeClusterSubscription(ctx, purserdb.UpsertPendingStripeClusterSubscriptionParams{
				TenantID: tenantID, ClusterID: clusterID, CustomerID: customerID,
				SubscriptionID: subscriptionID, SessionID: sessionID,
			}); stageErr != nil {
				return fmt.Errorf("stage pending cluster subscription: %w", stageErr)
			}
			if sessionID != "" && subscriptionID != "" {
				if linkErr := q.LinkStripeIntentSubscription(ctx, purserdb.LinkStripeIntentSubscriptionParams{TenantID: tenantID, SessionID: sessionID, SubscriptionID: subscriptionID}); linkErr != nil {
					return fmt.Errorf("link pending cluster subscription: %w", linkErr)
				}
			}
			changed = true
			return nil
		}
		currentStatus, err := q.GetClusterSubscriptionStatus(ctx, purserdb.GetClusterSubscriptionStatusParams{TenantID: tenantID, ClusterID: clusterID})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup cluster subscription status: %w", err)
		}
		if currentStatus == "cancelled" {
			withdrawn, withdrawnErr := q.IsWithdrawnClusterCheckout(ctx, purserdb.IsWithdrawnClusterCheckoutParams{
				TenantID: tenantID, ClusterID: clusterID, SessionID: sessionID, SubscriptionID: subscriptionID,
			})
			if withdrawnErr != nil {
				return fmt.Errorf("check withdrawn cluster checkout: %w", withdrawnErr)
			}
			if withdrawn {
				revoke = true
				s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "cluster_id": clusterID, "subscription_id": subscriptionID}).
					Warn("Ignored activation of a cluster checkout the customer withdrew")
				return nil
			}
		}
		status = currentStatus
		if status == "" {
			status = "none"
		}
		// A status that changed since the grant may have ended that access.
		if currentStatus != "active" && s.qmClient != nil && grantedAt != status {
			return errClusterGrantNeeded
		}
		if err := q.UpsertActiveStripeClusterSubscription(ctx, purserdb.UpsertActiveStripeClusterSubscriptionParams{
			TenantID: tenantID, ClusterID: clusterID, CustomerID: customerID,
			SubscriptionID: subscriptionID, SessionID: sessionID,
		}); err != nil {
			return fmt.Errorf("activate cluster subscription: %w", err)
		}
		if err := q.MarkStripeClusterIntentSucceeded(ctx, purserdb.MarkStripeClusterIntentSucceededParams{TenantID: tenantID, SubscriptionID: subscriptionID, SessionID: sessionID}); err != nil {
			return fmt.Errorf("complete cluster checkout intent: %w", err)
		}
		changed = currentStatus != "active"
		return nil
	}
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, transition)
	for grants := 0; errors.Is(err, errClusterGrantNeeded) && grants < clusterGrantAttempts; grants++ {
		if grantErr := s.grantStripeClusterAccess(ctx, tenantID, clusterID, subscriptionID); grantErr != nil {
			return grantErr
		}
		grantedAt = status
		err = database.WithRetryablePostgresTx(ctx, s.db, nil, transition)
	}
	if err == nil && revoke && s.qmClient != nil {
		revokeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if revokeErr := s.qmClient.RevokeMaterializedClusterAccess(revokeCtx, &quartermasterpb.RevokeMaterializedClusterAccessRequest{
			TenantId: tenantID, ClusterId: clusterID,
			AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
			AuthorizationReference: "stripe:" + subscriptionID,
		}); revokeErr != nil {
			return fmt.Errorf("revoke cluster access: %w", revokeErr)
		}
	}
	if err == nil && changed {
		s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "cluster_id": clusterID, "subscription_id": subscriptionID, "active": active}).Info("Recorded Stripe cluster subscription")
	}
	return err
}

// clearStagedStripeCheckout undoes the staged checkout state for a tenant
// subscription whose Stripe checkout failed or expired before activating: it
// expires the still-open provider intent and clears the staged pending tier
// fields, guarded by pending_reason so an active subscription's tier is never
// touched. Idempotent.
func (s *Service) clearStagedStripeCheckout(ctx context.Context, exec purserdb.DBTX, tenantID, subscriptionID string, sessionID string) error {
	if subscriptionID != "" {
		if err := purserdb.New(exec).ExpireStripeIntentBySubscription(ctx, purserdb.ExpireStripeIntentBySubscriptionParams{TenantID: tenantID, SubscriptionID: subscriptionID}); err != nil {
			return fmt.Errorf("expire staged stripe intent for %s: %w", subscriptionID, err)
		}
	}
	if err := purserdb.New(exec).ClearTenantStripeCheckoutPending(ctx, purserdb.ClearTenantStripeCheckoutPendingParams{TenantID: tenantID, SubscriptionID: subscriptionID, SessionID: sessionID}); err != nil {
		return fmt.Errorf("clear staged stripe checkout for tenant %s: %w", tenantID, err)
	}
	return nil
}

// markPendingTopupTerminal moves a still-pending top-up to a terminal status
// (failed or expired). Guarded on status='pending' so a completed top-up that
// already credited the balance is never reverted. Idempotent.
func (s *Service) markPendingTopupTerminal(ctx context.Context, topupID, status string) error {
	if topupID == "" {
		return nil
	}
	if err := purserdb.New(s.db).MarkPendingTopupTerminal(ctx, purserdb.MarkPendingTopupTerminalParams{Status: status, TopupID: topupID}); err != nil {
		return fmt.Errorf("mark pending top-up %s as %s: %w", topupID, status, err)
	}
	return nil
}

// expireStripeCheckoutIntent marks a still-open provider intent expired when its
// Checkout Session expires. Guarded so terminal intents are left untouched.
func (s *Service) expireStripeCheckoutIntent(ctx context.Context, tenantID, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	if err := purserdb.New(s.db).ExpireStripeIntentBySession(ctx, purserdb.ExpireStripeIntentBySessionParams{TenantID: tenantID, SessionID: sessionID}); err != nil {
		return fmt.Errorf("expire stripe checkout intent %s: %w", sessionID, err)
	}
	return nil
}

// clearStagedClusterSubscription cancels a cluster_subscriptions row that was
// staged pending_payment for a Stripe checkout that expired or failed before
// activating. Guarded on status='pending_payment' so an active subscription is
// never touched. Matched by the checkout session id (always set at staging) or
// the subscription id when one was created. Idempotent.
func (s *Service) clearStagedClusterSubscription(ctx context.Context, sessionID, subscriptionID string) error {
	if sessionID == "" && subscriptionID == "" {
		return nil
	}
	if err := purserdb.New(s.db).ClearStagedStripeClusterSubscription(ctx, purserdb.ClearStagedStripeClusterSubscriptionParams{
		SessionID: sessionID, SubscriptionID: subscriptionID,
	}); err != nil {
		return fmt.Errorf("clear staged cluster subscription: %w", err)
	}
	return nil
}

// handleInvoiceCheckoutCompleted handles invoice payment completion. The
// payment_intent is always attached to the pending billing_payment so a later
// async settlement can match it, but the invoice is confirmed only once funds
// have actually settled (settled=true); async methods confirm via
// checkout.session.async_payment_succeeded.
func (s *Service) handleInvoiceCheckoutCompleted(ctx context.Context, sessionID, paymentIntentID, tenantID, invoiceID string, amountCents int64, currency string, settled bool) error {
	if invoiceID == "" || tenantID == "" {
		s.logger.WithField("session_id", sessionID).Debug("No invoice_id in checkout metadata, skipping")
		return fmt.Errorf("invoice checkout is missing tenant or invoice identity")
	}
	txID := sessionID
	if paymentIntentID != "" {
		txID = paymentIntentID
		rows, err := purserdb.New(s.db).AttachStripeIntentToInvoicePayment(ctx, purserdb.AttachStripeIntentToInvoicePaymentParams{
			PaymentIntentID: paymentIntentID, InvoiceID: invoiceID, TenantID: tenantID, SessionID: sessionID,
		})
		if err != nil {
			return fmt.Errorf("attach stripe payment_intent to invoice payment: %w", err)
		}
		if rows != 1 && !settled {
			return fmt.Errorf("invoice checkout identity did not match exactly one pending payment")
		}
	}
	if !settled {
		s.logger.WithFields(logging.Fields{
			"session_id": sessionID,
			"tenant_id":  tenantID,
			"invoice_id": invoiceID,
		}).Info("Invoice checkout pending async settlement; awaiting async_payment_succeeded")
		return nil
	}
	updated, err := s.updateInvoicePaymentStatus("stripe", txID, invoiceID, "confirmed", nil, providerSettlementEvidence{
		TenantID: tenantID, AmountCents: amountCents, Currency: currency,
	})
	if err != nil {
		return err
	}
	if !updated {
		s.logger.WithFields(logging.Fields{
			"session_id": sessionID,
			"tenant_id":  tenantID,
			"invoice_id": invoiceID,
		}).Warn("Stripe checkout did not match a pending invoice payment")
		return nil
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":  tenantID,
		"invoice_id": invoiceID,
	}).Info("Marked invoice as paid from Stripe checkout")

	return nil
}

// handlePrepaidCheckoutCompleted handles prepaid balance top-up completion. The
// provider payment id is attached to the pending_topup regardless, but the
// balance is credited only once funds have settled (settled=true); async
// methods credit via checkout.session.async_payment_succeeded.
func (s *Service) handlePrepaidCheckoutCompleted(ctx context.Context, sessionID, providerPaymentID, tenantID, topupID string, amountCents int64, currency string, provider CheckoutProvider, settled bool) error {
	return s.completePrepaidCheckout(ctx, sessionID, providerPaymentID, tenantID, topupID, amountCents, currency, provider, settled, nil)
}

// completePrepaidCheckout is handlePrepaidCheckoutCompleted with within run in
// the same transaction once a settled payment has been applied to the top-up:
// credited, held for review, left uncredited after a refund, or found already
// processed by an earlier delivery. A failure of within rolls the whole
// application back.
func (s *Service) completePrepaidCheckout(ctx context.Context, sessionID, providerPaymentID, tenantID, topupID string, amountCents int64, currency string, provider CheckoutProvider, settled bool, within func(*purserdb.Queries) error) error {
	if topupID == "" || tenantID == "" {
		s.logger.WithFields(logging.Fields{
			"session_id": sessionID,
			"topup_id":   topupID,
			"tenant_id":  tenantID,
		}).Warn("Missing topup_id or tenant_id in prepaid checkout metadata")
		return nil
	}

	now := time.Now()
	var (
		alreadyProcessedStatus string
		awaitingSettlement     bool
		fullyRefundedCents     int64
		partiallyRefundedCents int64
		heldCurrency           string
		currentBalance         int64
		creditCents            int64
		txID                   uuid.UUID
		topupFX                *fx.Record
	)

	runWithin := func(queries *purserdb.Queries) error {
		if within == nil {
			return nil
		}
		return within(queries)
	}
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		alreadyProcessedStatus, awaitingSettlement = "", false
		fullyRefundedCents, partiallyRefundedCents, heldCurrency = 0, 0, ""
		currentBalance, creditCents, txID, topupFX = 0, 0, uuid.Nil, nil

		// Lock the pending_topup row so concurrent webhook deliveries serialize
		// on the idempotency check below.
		queries := purserdb.New(tx)
		topup, err := queries.LockPendingTopupForCheckout(ctx, topupID)
		if err != nil {
			return fmt.Errorf("failed to find pending topup: %w", err)
		}
		if topup.TenantID != tenantID {
			s.logger.WithFields(logging.Fields{
				"topup_id":         topupID,
				"tenant_id":        tenantID,
				"stored_tenant_id": topup.TenantID,
			}).Warn("Pending top-up tenant mismatch")
			return fmt.Errorf("pending top-up tenant mismatch")
		}
		if topup.Provider != string(provider) {
			return fmt.Errorf("pending top-up provider mismatch: stored %s, received %s", topup.Provider, provider)
		}
		if topup.AmountCents != amountCents || amountCents <= 0 {
			return fmt.Errorf("pending top-up amount mismatch: stored %d, received %d", topup.AmountCents, amountCents)
		}
		if !strings.EqualFold(topup.Currency, currency) || strings.TrimSpace(currency) == "" {
			return fmt.Errorf("pending top-up currency mismatch: stored %s, received %s", topup.Currency, currency)
		}
		// Providers report currency in their own casing (Stripe sends "eur"). The
		// provider evidence rows below record the stored top-up currency as its
		// uppercase ISO code; the credit itself always goes to the EUR ledger row.
		currency = strings.ToUpper(topup.Currency)
		if strings.TrimSpace(sessionID) == "" {
			return fmt.Errorf("pending top-up provider session is missing")
		}
		if topup.CheckoutID.Valid && topup.CheckoutID.String != sessionID {
			return fmt.Errorf("pending top-up checkout identity mismatch")
		}
		if topup.ProviderPaymentID.Valid && topup.ProviderPaymentID.String != providerPaymentID {
			return fmt.Errorf("pending top-up payment identity mismatch")
		}
		if settled && strings.TrimSpace(providerPaymentID) == "" {
			return fmt.Errorf("settled pending top-up provider payment identity is missing")
		}

		if topup.Status != "pending" {
			alreadyProcessedStatus = topup.Status
			if within != nil && settled {
				return within(queries)
			}
			return errTxReadOnlyExit
		}

		attached, attachErr := queries.AttachProviderPaymentToPendingTopup(ctx, purserdb.AttachProviderPaymentToPendingTopupParams{
			ProviderPaymentID: providerPaymentID, SessionID: sessionID, TopupID: topupID,
			TenantID: tenantID, Provider: string(provider), AmountCents: amountCents, Currency: currency,
		})
		if attachErr != nil {
			return fmt.Errorf("failed to attach provider payment to topup: %w", attachErr)
		}
		if attached != 1 {
			return fmt.Errorf("pending top-up evidence changed before provider payment attachment")
		}

		// Async methods complete the Checkout Session before funds settle; persist
		// the linkage but do not credit until async_payment_succeeded arrives.
		if !settled {
			awaitingSettlement = true
			return nil
		}

		// A refund or chargeback recorded before the credit (for example a Mollie
		// payment first observed with refunds on it) was not debited from any
		// balance, so the top-up is not credited: a fully returned payment stays
		// uncredited, a partially returned one is held for operator review.
		if topup.RefundedAmountCents >= topup.AmountCents {
			fullyRefundedCents = topup.RefundedAmountCents
			return runWithin(queries)
		}
		topupFX, err = storedFXRecord(topup.OriginalAmountCents, topup.OriginalCurrency, topup.EurAmountCents, topup.FxUnitsPerEur, topup.FxSource, topup.FxReferenceDate)
		if err != nil {
			return fmt.Errorf("read pending top-up FX fields: %w", err)
		}
		if topupFX == nil && strings.EqualFold(strings.TrimSpace(topup.Currency), billing.LedgerCurrency) {
			identity, identityErr := fx.RecordToEUR(topup.AmountCents, fx.Identity(now))
			if identityErr != nil {
				return identityErr
			}
			topupFX = &identity
		}
		reviewFX := func(params *purserdb.HoldPendingTopupForOperatorReviewParams) {
			if topupFX == nil {
				return
			}
			params.EurAmountCents = sql.NullInt64{Int64: topupFX.EURMinor, Valid: true}
			params.FxUnitsPerEur = sql.NullString{String: topupFX.UnitsText(), Valid: true}
			params.FxSource = sql.NullString{String: topupFX.Source, Valid: true}
			params.FxReferenceDate = sql.NullTime{Time: topupFX.ReferenceDate, Valid: true}
		}

		if topup.RefundedAmountCents > 0 {
			hold := purserdb.HoldPendingTopupForOperatorReviewParams{
				TenantID: tenantID, TopupID: topupID, Provider: string(provider),
				ReviewKey:         "refunded_before_credit_review:" + topupID,
				ProviderPaymentID: providerPaymentID, AmountCents: amountCents,
				Currency:    strings.ToUpper(topup.Currency),
				Reason:      sql.NullString{String: "refunded_before_credit", Valid: true},
				EvidenceRef: sql.NullString{String: sessionID, Valid: sessionID != ""},
			}
			reviewFX(&hold)
			if err = queries.HoldPendingTopupForOperatorReview(ctx, hold); err != nil {
				return fmt.Errorf("hold partially refunded top-up for review: %w", err)
			}
			partiallyRefundedCents = topup.RefundedAmountCents
			return runWithin(queries)
		}

		// The EUR ledger is credited the EUR amount locked when the top-up was
		// created. A top-up in another currency written before FX fields existed has
		// no locked EUR amount and is held for operator review without credit.
		if topupFX == nil {
			hold := purserdb.HoldPendingTopupForOperatorReviewParams{
				TenantID: tenantID, TopupID: topupID, Provider: string(provider),
				ReviewKey:         "ledger_currency_review:" + topupID,
				ProviderPaymentID: providerPaymentID, AmountCents: amountCents,
				Currency:    strings.ToUpper(topup.Currency),
				Reason:      sql.NullString{String: "non_ledger_currency", Valid: true},
				EvidenceRef: sql.NullString{String: sessionID, Valid: sessionID != ""},
			}
			if err = queries.HoldPendingTopupForOperatorReview(ctx, hold); err != nil {
				return fmt.Errorf("hold non-ledger-currency top-up for review: %w", err)
			}
			heldCurrency = topup.Currency
			return runWithin(queries)
		}

		// 2. Credit prepaid balance. Providers report lowercase ISO codes, so the
		// row is addressed by the canonical ledger currency.
		creditCents = topupFX.EURMinor
		var retainedTax *invoiceTaxAssessment
		if topup.NetEurCents.Valid {
			var assessed invoiceTaxAssessment
			if err = json.Unmarshal(topup.TaxAssessment, &assessed); err != nil {
				return fmt.Errorf("decode retained top-up tax: %w", err)
			}
			if assessed.Advance == nil || assessed.Net != topup.NetEurCents.Int64 || assessed.Gross != topupFX.EURMinor || assessed.Advance.GrossOriginal != amountCents {
				return fmt.Errorf("settled top-up differs from retained gross/net quote")
			}
			creditCents = assessed.Net
			retainedTax = &assessed
		}

		standing, err := LockPrepaidStandingTx(ctx, tx, tenantID)
		if err != nil {
			return fmt.Errorf("lock subscription before credit: %w", err)
		}
		if err = queries.EnsurePrepaidBalanceRow(ctx, purserdb.EnsurePrepaidBalanceRowParams{TenantID: tenantID, Currency: billing.LedgerCurrency}); err != nil {
			return fmt.Errorf("failed to ensure prepaid balance: %w", err)
		}
		currentBalance, err = queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
			AmountCents: creditCents, TenantID: tenantID, Currency: billing.LedgerCurrency,
		})
		if err != nil {
			return fmt.Errorf("failed to update prepaid balance: %w", err)
		}

		// 3. Create balance transaction. reference_type='topup' activates the
		//    partial unique index at purser.sql:idx_balance_transactions_idempotency
		//    so replayed webhooks cannot double-credit.
		description := fmt.Sprintf("Card top-up via %s", provider)
		if topupFX.OriginalCurrency != billing.LedgerCurrency {
			description = fmt.Sprintf("Card top-up via %s: %s %s at the ECB %s rate of %s per EUR", provider,
				centsToDecimalString(topupFX.OriginalMinor, topupFX.OriginalCurrency), topupFX.OriginalCurrency,
				topupFX.ReferenceDate.Format(time.DateOnly), topupFX.UnitsText())
		}
		if err = queries.InsertPendingProviderSettlement(ctx, purserdb.InsertPendingProviderSettlementParams{
			TenantID: tenantID, Provider: string(provider), ProviderPaymentID: providerPaymentID,
			PendingTopupID:    sql.NullString{String: topupID, Valid: true},
			ChargeAmountCents: amountCents, ChargeCurrency: strings.ToUpper(currency),
		}); err != nil {
			return fmt.Errorf("record pending provider settlement: %w", err)
		}
		txID = uuid.New()
		err = queries.InsertBalanceTransaction(ctx, purserdb.InsertBalanceTransactionParams{
			ID: txID, TenantID: tenantID, AmountCents: creditCents, BalanceAfterCents: currentBalance,
			TransactionType: "topup",
			Description:     sql.NullString{String: description, Valid: true},
			ReferenceID:     sql.NullString{String: topupID, Valid: true},
			ReferenceType:   sql.NullString{String: "topup", Valid: true},
			ActorKind:       sql.NullString{String: "webhook", Valid: true},
			Reason:          sql.NullString{String: fmt.Sprintf("%s checkout completed", provider), Valid: true},
			EvidenceRef:     sql.NullString{String: sessionID, Valid: true},
			CreatedAt:       sql.NullTime{Time: now, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("failed to create balance transaction: %w", err)
		}

		if retainedTax != nil {
			invoiceID, _, issueErr := issueFundedAdvanceInvoiceTx(ctx, tx, tenantID, "prepaid_topup", topupID, providerPaymentID, *retainedTax, *topupFX, now, currentBalance-creditCents, txID.String())
			if issueErr != nil {
				return issueErr
			}
			if _, err = queries.LinkPendingTopupTaxDocument(ctx, purserdb.LinkPendingTopupTaxDocumentParams{TenantID: tenantID, TopupID: topupID, InvoiceID: invoiceID}); err != nil {
				return err
			}
		}

		// 4. Update pending_topup to completed
		err = queries.CompletePendingTopup(ctx, purserdb.CompletePendingTopupParams{
			CompletedAt: sql.NullTime{Time: now, Valid: true}, BalanceTransactionID: txID.String(), TopupID: topupID,
		})
		if err != nil {
			return fmt.Errorf("failed to update pending topup: %w", err)
		}
		if err = queries.CompletePendingTopupProviderIntent(ctx, purserdb.CompletePendingTopupProviderIntentParams{
			ProviderPaymentID: providerPaymentID, SessionID: sessionID,
			CompletedAt: sql.NullTime{Time: now, Valid: true}, TopupID: topupID,
		}); err != nil {
			return fmt.Errorf("failed to update topup provider intent: %w", err)
		}

		// Keep the status atomic with the credit. A retry replays both.
		if _, err = standing.SettleTx(ctx, tx); err != nil {
			return fmt.Errorf("set subscription status from balance: %w", err)
		}

		credited, err := topupCreditedEvent(tenantID, topupID, creditCents, billing.LedgerCurrency)
		if err != nil {
			return err
		}
		if err := emitBillingEventsTx(ctx, tx, eventTopupCredited, tenantID, "topup", topupID, &ipcpb.BillingEvent{
			TopupId:  topupID,
			Amount:   float64(creditCents) / 100.0,
			Currency: billing.LedgerCurrency,
			Provider: string(provider),
			Status:   "credited",
		}, credited); err != nil {
			return err
		}

		return runWithin(queries)
	})
	if err != nil && !errors.Is(err, errTxReadOnlyExit) {
		return err
	}
	if alreadyProcessedStatus != "" {
		s.logger.WithFields(logging.Fields{"topup_id": topupID, "status": alreadyProcessedStatus}).Info("Top-up already processed, skipping")
		if alreadyProcessedStatus == "completed" && s.convergeTenantEntitlements != nil {
			if convergeErr := s.convergeTenantEntitlements(ctx, tenantID); convergeErr != nil {
				return fmt.Errorf("converge tenant entitlements after completed top-up: %w", convergeErr)
			}
		}
		return nil
	}
	if awaitingSettlement {
		s.logger.WithFields(logging.Fields{"topup_id": topupID, "tenant_id": tenantID}).Info("Prepaid top-up pending async settlement; awaiting async_payment_succeeded")
		return nil
	}
	if fullyRefundedCents > 0 {
		s.logger.WithFields(logging.Fields{"topup_id": topupID, "tenant_id": tenantID, "refunded_amount_cents": fullyRefundedCents}).Warn("Settled top-up was fully refunded before credit; not credited")
		return nil
	}
	if partiallyRefundedCents > 0 {
		s.logger.WithFields(logging.Fields{"topup_id": topupID, "tenant_id": tenantID, "amount_cents": amountCents, "refunded_amount_cents": partiallyRefundedCents}).Error("Settled top-up was partially refunded before credit; held for operator review without credit")
		return nil
	}
	if heldCurrency != "" {
		s.logger.WithFields(logging.Fields{"topup_id": topupID, "tenant_id": tenantID, "currency": heldCurrency, "ledger_currency": billing.LedgerCurrency, "amount_cents": amountCents}).Error("Settled top-up is not in the ledger currency; held for operator review without credit")
		return nil
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":      tenantID,
		"topup_id":       topupID,
		"amount_cents":   amountCents,
		"currency":       topupFX.OriginalCurrency,
		"credit_cents":   creditCents,
		"new_balance":    currentBalance,
		"provider":       provider,
		"transaction_id": txID,
	}).Info("Credited prepaid balance from card top-up")

	if s.convergeTenantEntitlements != nil {
		if err := s.convergeTenantEntitlements(ctx, tenantID); err != nil {
			return fmt.Errorf("converge tenant entitlements after top-up: %w", err)
		}
	}

	return nil
}
