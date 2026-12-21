package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/shopspring/decimal"
	"github.com/stripe/stripe-go/v85"
	"github.com/stripe/stripe-go/v85/billingportal/session"
	checkoutsession "github.com/stripe/stripe-go/v85/checkout/session"
	"github.com/stripe/stripe-go/v85/customer"
	"github.com/stripe/stripe-go/v85/paymentintent"
	stripeprice "github.com/stripe/stripe-go/v85/price"
	stripeproduct "github.com/stripe/stripe-go/v85/product"
	"github.com/stripe/stripe-go/v85/subscription"
)

// Client wraps Stripe API operations for subscription management.
// All subscription-related operations flow through Stripe Checkout or Billing Portal.
type Client struct {
	secretKey     string
	webhookSecret string
	logger        logging.Logger
}

// Config for creating a new Stripe client
type Config struct {
	SecretKey     string // STRIPE_SECRET_KEY
	WebhookSecret string // STRIPE_WEBHOOK_SECRET
	Logger        logging.Logger
}

// NewClient creates a new Stripe client
func NewClient(config Config) *Client {
	// Set the global API key for the stripe-go library
	stripe.Key = config.SecretKey

	return &Client{
		secretKey:     config.SecretKey,
		webhookSecret: config.WebhookSecret,
		logger:        config.Logger,
	}
}

// CustomerInfo represents tenant data for Stripe customer creation
type CustomerInfo struct {
	TenantID       string
	Email          string
	Name           string
	Metadata       map[string]string
	IdempotencyKey string
}

// CreateOrGetCustomer finds existing customer by tenant ID or creates a new one
func (c *Client) CreateOrGetCustomer(ctx context.Context, info CustomerInfo) (*stripe.Customer, error) {
	// Search for existing customer by tenant_id metadata
	params := &stripe.CustomerSearchParams{}
	params.Query = fmt.Sprintf("metadata['tenant_id']:'%s'", info.TenantID)
	iter := customer.Search(params)

	for iter.Next() {
		cust := iter.Customer()
		c.logger.WithField("customer_id", cust.ID).Debug("Found existing Stripe customer")
		return cust, nil
	}
	if err := iter.Err(); err != nil {
		c.logger.WithError(err).Warn("Error searching for Stripe customer, will create new")
	}

	// Create new customer
	createParams := &stripe.CustomerParams{
		Name: stripe.String(info.Name),
		Metadata: map[string]string{
			"tenant_id": info.TenantID,
		},
	}
	if info.Email != "" {
		createParams.Email = stripe.String(info.Email)
	}
	maps.Copy(createParams.Metadata, info.Metadata)
	idempotencyKey := info.IdempotencyKey
	if idempotencyKey == "" && info.TenantID != "" {
		idempotencyKey = "stripe-customer:" + info.TenantID
	}
	if idempotencyKey != "" {
		createParams.SetIdempotencyKey(idempotencyKey)
	}

	cust, err := customer.New(createParams)
	if err != nil {
		return nil, fmt.Errorf("failed to create Stripe customer: %w", err)
	}

	c.logger.WithFields(map[string]any{
		"customer_id": cust.ID,
		"tenant_id":   info.TenantID,
	}).Info("Created new Stripe customer")

	return cust, nil
}

// PaymentMethodTypesForCurrency returns the explicit Checkout payment-method
// allowlist for the given currency. Card is always offered; SEPA Direct Debit,
// iDEAL, and Bancontact are EUR-only at Stripe, so they are included only for
// EUR. Pinning the list in code (rather than relying on the dashboard) keeps
// settlement deterministic, and gating by currency prevents a non-EUR (e.g. USD)
// checkout from offering a method Stripe would reject. The same list applies to
// both one-time and subscription Checkout: iDEAL/Bancontact subscribers are
// collected as a SEPA Direct Debit mandate per Stripe's recurring support.
func PaymentMethodTypesForCurrency(currency string) []*string {
	methods := []*string{stripe.String("card")}
	if strings.EqualFold(currency, "EUR") {
		methods = append(methods,
			stripe.String("sepa_debit"),
			stripe.String("ideal"),
			stripe.String("bancontact"),
		)
	}
	return methods
}

// CheckoutSessionParams for creating a checkout session
type CheckoutSessionParams struct {
	TaxProfile        *TaxProfile
	TaxRateID         string
	CustomerID        string // Stripe customer ID
	TenantID          string // For metadata
	TierID            string // For metadata
	Purpose           string // subscription, cluster_subscription, etc.
	ReferenceID       string // tier_id, cluster_id, etc.
	ClusterID         string // For cluster subscriptions
	PriceID           string // Stripe Price ID (monthly or yearly)
	Currency          string // Price currency; gates the EU payment-method allowlist
	SuccessURL        string
	CancelURL         string
	TrialDays         int64 // Optional trial period
	IdempotencyKey    string
	ReservationID     string
	ExpiresAt         time.Time
	ExistingSessionID string
	ReplayBefore      time.Time
	ResumeOnly        bool
}

// CreateCheckoutSession creates a Stripe Checkout Session for subscription
func (c *Client) CreateCheckoutSession(ctx context.Context, params CheckoutSessionParams) (*stripe.CheckoutSession, error) {
	if params.ResumeOnly || params.ExistingSessionID != "" {
		sess, err := c.ReservedCheckout(ctx, params.CustomerID, params.ReservationID, params.ExistingSessionID)
		if err != nil {
			return nil, err
		}
		if sess == nil {
			if time.Now().Before(params.ReplayBefore) {
				params.ResumeOnly = false
				params.ExistingSessionID = ""
				return c.CreateCheckoutSession(ctx, params)
			}
			return nil, fmt.Errorf("checkout response is unbound; inspect admin billing recovery list before retrying")
		}
		return sess, nil
	}

	if params.IdempotencyKey == "" {
		return nil, fmt.Errorf("CreateCheckoutSession requires a deterministic IdempotencyKey")
	}
	if params.TaxProfile == nil || params.TaxRateID == "" {
		return nil, fmt.Errorf("assessed customer profile and exclusive tax rate required for new subscription checkout")
	}
	rateID := params.TaxRateID
	metadata := map[string]string{
		"checkout_reservation_id": params.ReservationID,
		"tenant_id":               params.TenantID,
		"frameworks_tax_profile":  params.TaxProfile.Fingerprint(),
	}
	if params.Purpose != "" {
		metadata["purpose"] = params.Purpose
	}
	if params.ReferenceID != "" {
		metadata["reference_id"] = params.ReferenceID
	}
	if params.TierID != "" {
		metadata["tier_id"] = params.TierID
	}
	if params.ClusterID != "" {
		metadata["cluster_id"] = params.ClusterID
	}

	sessionParams := &stripe.CheckoutSessionParams{
		Customer:     stripe.String(params.CustomerID),
		Mode:         stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		AutomaticTax: &stripe.CheckoutSessionAutomaticTaxParams{Enabled: stripe.Bool(false)},
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(params.PriceID),
				Quantity: stripe.Int64(1),
			},
		},
		SuccessURL:         stripe.String(params.SuccessURL),
		CancelURL:          stripe.String(params.CancelURL),
		Metadata:           metadata,
		PaymentMethodTypes: PaymentMethodTypesForCurrency(params.Currency),
	}

	if !params.ExpiresAt.IsZero() {
		sessionParams.ExpiresAt = stripe.Int64(params.ExpiresAt.Unix())
	}
	sessionParams.Context = ctx
	// Ensure subscription metadata is set on the created Stripe subscription.
	subscriptionData := &stripe.CheckoutSessionSubscriptionDataParams{
		Metadata:        metadata,
		DefaultTaxRates: []*string{stripe.String(rateID)},
	}
	if params.TrialDays > 0 {
		subscriptionData.TrialPeriodDays = stripe.Int64(params.TrialDays)
	}
	sessionParams.SubscriptionData = subscriptionData
	sessionParams.SetIdempotencyKey(params.IdempotencyKey)

	sess, err := checkoutsession.New(sessionParams)
	if err != nil {
		return nil, fmt.Errorf("failed to create checkout session: %w", err)
	}

	c.logger.WithFields(map[string]any{
		"session_id": sess.ID,
		"tenant_id":  params.TenantID,
		"price_id":   params.PriceID,
	}).Info("Created Stripe checkout session")

	return sess, nil
}

// OffSessionChargeParams describes a Purser-owned off-session charge for
// metered overage on a finalized invoice. PaymentMethodID is the explicit
// saved card resolved from the subscription or customer before collection.
// IdempotencyKey must be deterministic on (invoice, attempt).
type OffSessionChargeParams struct {
	CustomerID       string
	PaymentMethodID  string
	TenantID         string
	InvoiceID        string
	BillingPaymentID string
	AmountCents      int64
	Currency         string
	IdempotencyKey   string
	Description      string
}

// OffSessionChargeResult is the slim shape callers consume. SCARequired
// distinguishes the "needs customer action" outcome from generic
// success/failure so the caller can park the local intent and notify the
// customer instead of retrying. NextAction.HostedURL holds Stripe's
// authentication URL when set.
type OffSessionChargeResult struct {
	PaymentIntentID string
	Status          string
	SCARequired     bool
	NextActionURL   string
	FailureCode     string
	FailureMessage  string
	AmountReceived  int64
}

// ResolveDefaultPaymentMethod returns the subscription-level default when a
// subscription is given and has one, otherwise the customer's invoice default.
// A customer without a subscription is collected through the default a
// setup-mode checkout saved. Collection callers use the returned id explicitly
// so provider behavior cannot select a card implicitly.
func (c *Client) ResolveDefaultPaymentMethod(ctx context.Context, customerID, subscriptionID string) (string, error) {
	if customerID == "" {
		return "", fmt.Errorf("stripe customer id is required")
	}
	if subscriptionID != "" {
		subParams := &stripe.SubscriptionParams{}
		subParams.Context = ctx
		sub, err := subscription.Get(subscriptionID, subParams)
		if err != nil {
			return "", fmt.Errorf("get Stripe subscription: %w", err)
		}
		if sub.DefaultPaymentMethod != nil && sub.DefaultPaymentMethod.ID != "" {
			return sub.DefaultPaymentMethod.ID, nil
		}
	}

	customerParams := &stripe.CustomerParams{}
	customerParams.Context = ctx
	cust, err := customer.Get(customerID, customerParams)
	if err != nil {
		return "", fmt.Errorf("get Stripe customer: %w", err)
	}
	if cust.InvoiceSettings != nil && cust.InvoiceSettings.DefaultPaymentMethod != nil {
		return cust.InvoiceSettings.DefaultPaymentMethod.ID, nil
	}
	return "", nil
}

// ChargeOffSession creates a Stripe PaymentIntent for the customer's saved
// payment method and confirms it off-session. Success means Stripe captured
// the charge synchronously; the corresponding payment_intent.succeeded
// webhook still flows through the partial-payment-aware settlement so
// retries and out-of-order events stay consistent. SCA-required is
// surfaced as SCARequired=true so the caller does NOT mark the attempt
// failed — the customer must complete authentication via NextActionURL.
func (c *Client) ChargeOffSession(ctx context.Context, params OffSessionChargeParams) (*OffSessionChargeResult, error) {
	if params.IdempotencyKey == "" {
		return nil, fmt.Errorf("ChargeOffSession requires a deterministic IdempotencyKey")
	}
	if params.CustomerID == "" {
		return nil, fmt.Errorf("ChargeOffSession requires a Stripe customer id")
	}
	if params.PaymentMethodID == "" {
		return nil, fmt.Errorf("ChargeOffSession requires an explicit Stripe payment method id")
	}
	if params.AmountCents <= 0 {
		return nil, fmt.Errorf("ChargeOffSession amount must be positive, got %d", params.AmountCents)
	}
	if params.Currency == "" {
		return nil, fmt.Errorf("ChargeOffSession requires a currency")
	}

	piParams := &stripe.PaymentIntentParams{
		Amount:     stripe.Int64(params.AmountCents),
		Currency:   stripe.String(strings.ToLower(params.Currency)),
		Customer:   stripe.String(params.CustomerID),
		Confirm:    stripe.Bool(true),
		OffSession: stripe.Bool(true),
	}
	piParams.PaymentMethod = stripe.String(params.PaymentMethodID)
	if params.Description != "" {
		piParams.Description = stripe.String(params.Description)
	}
	piParams.Metadata = map[string]string{
		"tenant_id":          params.TenantID,
		"invoice_id":         params.InvoiceID,
		"billing_payment_id": params.BillingPaymentID,
		"purpose":            "overage",
	}
	piParams.IdempotencyKey = stripe.String(params.IdempotencyKey)

	pi, err := paymentintent.New(piParams)
	if err != nil {
		// Stripe surfaces SCA-required as an API error with
		// code="authentication_required". Treat that distinctly.
		var apiErr *stripe.Error
		if errors.As(err, &apiErr) {
			if apiErr.Code == stripe.ErrorCodeAuthenticationRequired {
				return &OffSessionChargeResult{
					PaymentIntentID: extractStripePaymentIntentID(apiErr),
					Status:          "requires_action",
					SCARequired:     true,
					FailureCode:     string(apiErr.Code),
					FailureMessage:  apiErr.Msg,
				}, nil
			}
			// Generic API errors (card_declined, expired_card, etc.)
			// become failed attempts the caller can retry with backoff.
			return &OffSessionChargeResult{
				PaymentIntentID: extractStripePaymentIntentID(apiErr),
				Status:          "failed",
				FailureCode:     string(apiErr.Code),
				FailureMessage:  apiErr.Msg,
			}, nil
		}
		return nil, fmt.Errorf("failed to create off-session PaymentIntent: %w", err)
	}

	result := &OffSessionChargeResult{
		PaymentIntentID: pi.ID,
		Status:          string(pi.Status),
		AmountReceived:  pi.AmountReceived,
	}
	if pi.Status == stripe.PaymentIntentStatusRequiresAction {
		result.SCARequired = true
		if pi.NextAction != nil && pi.NextAction.RedirectToURL != nil {
			result.NextActionURL = pi.NextAction.RedirectToURL.URL
		}
	}
	c.logger.WithFields(map[string]any{
		"payment_intent_id": pi.ID,
		"status":            pi.Status,
		"customer_id":       params.CustomerID,
		"invoice_id":        params.InvoiceID,
	}).Info("Created Stripe off-session PaymentIntent")
	return result, nil
}

// extractStripePaymentIntentID pulls the PaymentIntent id from a Stripe
// API error when present. Stripe attaches the partially-created intent
// id to authentication_required errors so the customer reauthorization
// flow can resume against the same intent.
func extractStripePaymentIntentID(err *stripe.Error) string {
	if err == nil || err.PaymentIntent == nil {
		return ""
	}
	return err.PaymentIntent.ID
}

// ExpireCheckoutSession expires an open Checkout Session so it cannot be paid.
func (c *Client) ExpireCheckoutSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	params := &stripe.CheckoutSessionExpireParams{}
	params.Context = ctx
	if _, err := checkoutsession.Expire(sessionID, params); err != nil {
		return fmt.Errorf("failed to expire checkout session: %w", err)
	}
	c.logger.WithField("session_id", sessionID).Info("Expired Stripe checkout session")
	return nil
}

// CreateBillingPortalSession creates a session for customers to manage their subscription
func (c *Client) CreateBillingPortalSession(ctx context.Context, customerID, returnURL string) (*stripe.BillingPortalSession, error) {
	params := &stripe.BillingPortalSessionParams{
		Customer:  stripe.String(customerID),
		ReturnURL: stripe.String(returnURL),
	}

	sess, err := session.New(params)
	if err != nil {
		return nil, fmt.Errorf("failed to create billing portal session: %w", err)
	}

	return sess, nil
}

// GetSubscription retrieves a subscription by ID
func (c *Client) GetSubscription(ctx context.Context, subscriptionID string) (*stripe.Subscription, error) {
	params := &stripe.SubscriptionParams{}
	params.Context = ctx
	sub, err := subscription.Get(subscriptionID, params)
	if err != nil {
		return nil, fmt.Errorf("failed to get subscription: %w", err)
	}
	return sub, nil
}

// CancelSubscription cancels a subscription at period end
func (c *Client) CancelSubscription(ctx context.Context, subscriptionID string) (*stripe.Subscription, error) {
	params := &stripe.SubscriptionParams{
		CancelAtPeriodEnd: stripe.Bool(true),
	}

	sub, err := subscription.Update(subscriptionID, params)
	if err != nil {
		return nil, fmt.Errorf("failed to cancel subscription: %w", err)
	}

	c.logger.WithField("subscription_id", subscriptionID).Info("Subscription scheduled for cancellation")
	return sub, nil
}

// CancelSubscriptionImmediately cancels a subscription immediately
func (c *Client) CancelSubscriptionImmediately(ctx context.Context, subscriptionID string) (*stripe.Subscription, error) {
	params := &stripe.SubscriptionCancelParams{Prorate: stripe.Bool(false), InvoiceNow: stripe.Bool(false)}
	params.Context = ctx
	sub, err := subscription.Cancel(subscriptionID, params)
	if err != nil {
		return nil, fmt.Errorf("failed to cancel subscription immediately: %w", err)
	}

	c.logger.WithField("subscription_id", subscriptionID).Info("Subscription cancelled immediately")
	return sub, nil
}

// SubscriptionInfo contains extracted subscription details for database updates
type SubscriptionInfo struct {
	StripeCustomerID     string
	StripeSubscriptionID string
	Status               string // active, past_due, canceled, trialing, etc.
	CurrentPeriodStart   time.Time
	CurrentPeriodEnd     time.Time
	CancelAtPeriodEnd    bool
	TenantID             string // From metadata
	TierID               string // From metadata
}

// ExtractSubscriptionInfo extracts relevant fields from a Stripe subscription
func (c *Client) ExtractSubscriptionInfo(sub *stripe.Subscription) SubscriptionInfo {
	info := SubscriptionInfo{
		StripeCustomerID:     sub.Customer.ID,
		StripeSubscriptionID: sub.ID,
		Status:               string(sub.Status),
		CancelAtPeriodEnd:    sub.CancelAtPeriodEnd,
	}

	// CurrentPeriodEnd is on SubscriptionItem in v82
	if sub.Items != nil && len(sub.Items.Data) > 0 {
		if sub.Items.Data[0].CurrentPeriodStart > 0 {
			info.CurrentPeriodStart = time.Unix(sub.Items.Data[0].CurrentPeriodStart, 0).UTC()
		}
		if sub.Items.Data[0].CurrentPeriodEnd > 0 {
			info.CurrentPeriodEnd = time.Unix(sub.Items.Data[0].CurrentPeriodEnd, 0).UTC()
		}
	}

	if sub.Metadata != nil {
		info.TenantID = sub.Metadata["tenant_id"]
		info.TierID = sub.Metadata["tier_id"]
	}

	return info
}

// FindOrCreateProduct returns the tier's Stripe product, creating one only
// when none is found. knownProductID is the product the tier row records; it
// is used when it still exists, is active and names this tier. Otherwise the
// product is searched by tier_name metadata. Stripe's search is eventually
// consistent and can miss a product created moments ago, so the recorded ID
// is what keeps a second sync from creating a duplicate.
func (c *Client) FindOrCreateProduct(ctx context.Context, knownProductID, tierName, displayName, description string) (*stripe.Product, error) {
	if knownProductID != "" {
		prod, err := stripeproduct.Get(knownProductID, nil)
		var apiErr *stripe.Error
		switch {
		case err == nil:
			if prod.Active && prod.Metadata["tier_name"] == tierName {
				return c.syncProductCopy(ctx, prod, displayName, description)
			}
		case errors.As(err, &apiErr) && apiErr.HTTPStatusCode == http.StatusNotFound:
		default:
			return nil, fmt.Errorf("retrieve recorded Stripe product %s: %w", knownProductID, err)
		}
	}
	params := &stripe.ProductSearchParams{}
	params.Query = fmt.Sprintf("metadata['tier_name']:'%s'", tierName)
	iter := stripeproduct.Search(params)

	for iter.Next() {
		prod := iter.Product()
		c.logger.WithFields(map[string]any{
			"product_id": prod.ID,
			"tier_name":  tierName,
		}).Debug("Found existing Stripe product")
		return c.syncProductCopy(ctx, prod, displayName, description)
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("failed to search Stripe products: %w", err)
	}

	createParams := &stripe.ProductParams{
		Name:        stripe.String(displayName),
		Description: stripe.String(description),
		Metadata: map[string]string{
			"tier_name": tierName,
		},
	}
	createParams.SetIdempotencyKey(catalogCreateIdempotencyKey("tier-product", knownProductID, tierName, displayName, description))
	prod, err := stripeproduct.New(createParams)
	if err != nil {
		return nil, fmt.Errorf("failed to create Stripe product: %w", err)
	}

	c.logger.WithFields(map[string]any{
		"product_id": prod.ID,
		"tier_name":  tierName,
	}).Info("Created Stripe product")

	return prod, nil
}

// FindOrCreateClusterProduct returns the Stripe product a marketplace
// cluster's monthly prices belong to, creating it only when none is found.
// knownProductID is the product the cluster's pricing records, or empty.
func (c *Client) FindOrCreateClusterProduct(ctx context.Context, knownProductID, clusterID string) (*stripe.Product, error) {
	if knownProductID != "" {
		prod, err := stripeproduct.Get(knownProductID, nil)
		var apiErr *stripe.Error
		switch {
		case err == nil:
			if prod.Active {
				return prod, nil
			}
		case errors.As(err, &apiErr) && apiErr.HTTPStatusCode == http.StatusNotFound:
		default:
			return nil, fmt.Errorf("retrieve recorded Stripe product %s: %w", knownProductID, err)
		}
	}
	params := &stripe.ProductSearchParams{}
	params.Query = fmt.Sprintf("metadata['cluster_id']:'%s'", strings.ReplaceAll(clusterID, "'", `\'`))
	params.Context = ctx
	iter := stripeproduct.Search(params)
	for iter.Next() {
		if prod := iter.Product(); prod.Active {
			return prod, nil
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("failed to search Stripe products: %w", err)
	}
	createParams := &stripe.ProductParams{
		Name:     stripe.String("Cluster " + clusterID),
		Metadata: map[string]string{"cluster_id": clusterID},
	}
	createParams.Context = ctx
	createParams.SetIdempotencyKey(catalogCreateIdempotencyKey("cluster-product", knownProductID, clusterID))
	prod, err := stripeproduct.New(createParams)
	if err != nil {
		return nil, fmt.Errorf("failed to create Stripe product: %w", err)
	}
	c.logger.WithFields(map[string]any{"product_id": prod.ID, "cluster_id": clusterID}).Info("Created Stripe product for cluster")
	return prod, nil
}

// syncProductCopy updates an existing product's name and description to the
// catalog's. Prices are immutable in Stripe and stay with FindOrCreatePrice.
func (c *Client) syncProductCopy(ctx context.Context, prod *stripe.Product, displayName, description string) (*stripe.Product, error) {
	if prod.Name == displayName && prod.Description == description {
		return prod, nil
	}
	params := &stripe.ProductParams{Name: stripe.String(displayName), Description: stripe.String(description)}
	params.Context = ctx
	updated, err := stripeproduct.Update(prod.ID, params)
	if err != nil {
		return nil, fmt.Errorf("update Stripe product %s name and description: %w", prod.ID, err)
	}
	c.logger.WithFields(map[string]any{
		"product_id": prod.ID,
		"tier_name":  prod.Metadata["tier_name"],
	}).Info("Updated Stripe product name and description from the tier catalog")
	return updated, nil
}

// catalogCreateIdempotencyKey names one catalog object creation for Stripe.
// Replicas that sync the same tier at once both miss the other's new object
// in Stripe's eventually consistent search and list, and send the same create
// with the same key, so Stripe creates the object once and answers both with
// it. The key covers every field of the created object, so a changed field
// creates a new object. It also covers the object the tier row records and
// the create replaces: Stripe keeps a key for 24 hours and replays the first
// response for it, so a tier that returns to an earlier amount within that
// time, after the earlier price was deactivated, still gets a new price.
func catalogCreateIdempotencyKey(kind string, fields ...string) string {
	h := sha256.New()
	for _, field := range fields {
		_, _ = fmt.Fprintf(h, "%d:%s;", len(field), field)
	}
	return "frameworks-" + kind + "-" + hex.EncodeToString(h.Sum(nil))
}

// FindOrCreatePrice finds an existing recurring price on a product matching the amount/currency/interval,
// or creates a new one. replacedPriceID is the price the tier row records, or empty. created reports a
// price this call created, which includes one Stripe returned for a replayed create.
func (c *Client) FindOrCreatePrice(ctx context.Context, productID, replacedPriceID string, amountCents int64, currency, interval string) (price *stripe.Price, created bool, err error) {
	listParams := &stripe.PriceListParams{
		Product:  stripe.String(productID),
		Active:   stripe.Bool(true),
		Currency: stripe.String(strings.ToLower(currency)),
		Recurring: &stripe.PriceListRecurringParams{
			Interval: stripe.String(interval),
		},
	}
	iter := stripeprice.List(listParams)

	for iter.Next() {
		p := iter.Price()
		if p.UnitAmount == amountCents {
			c.logger.WithFields(map[string]any{
				"price_id":   p.ID,
				"product_id": productID,
			}).Debug("Found existing Stripe price")
			return p, false, nil
		}
	}
	if err := iter.Err(); err != nil {
		return nil, false, fmt.Errorf("failed to list Stripe prices: %w", err)
	}

	createParams := &stripe.PriceParams{
		TaxBehavior: stripe.String("exclusive"),
		Product:     stripe.String(productID),
		Currency:    stripe.String(strings.ToLower(currency)),
		UnitAmount:  stripe.Int64(amountCents),
		Recurring: &stripe.PriceRecurringParams{
			Interval: stripe.String(interval),
		},
	}
	createParams.SetIdempotencyKey(catalogCreateIdempotencyKey("tier-price", productID, replacedPriceID, strconv.FormatInt(amountCents, 10), strings.ToLower(currency), interval))
	p, err := stripeprice.New(createParams)
	if err != nil {
		return nil, false, fmt.Errorf("failed to create Stripe price: %w", err)
	}

	c.logger.WithFields(map[string]any{
		"price_id":     p.ID,
		"product_id":   productID,
		"amount_cents": amountCents,
		"currency":     currency,
		"interval":     interval,
	}).Info("Created Stripe price")

	return p, true, nil
}

// SyncTier ensures a Stripe product and monthly price exist for the given tier.
// Returns the Stripe product ID and monthly price ID, and whether this call
// created the price. Idempotent. knownProductID and knownPriceID are the
// product and monthly price the tier row already records, or empty.
func (c *Client) SyncTier(ctx context.Context, knownProductID, knownPriceID, tierName, displayName, description string, basePrice decimal.Decimal, currency string) (productID, monthlyPriceID string, createdPrice bool, err error) {
	prod, err := c.FindOrCreateProduct(ctx, knownProductID, tierName, displayName, description)
	if err != nil {
		return "", "", false, err
	}

	amountCents := basePrice.Mul(decimal.NewFromInt(100)).Round(0).IntPart()
	p, created, err := c.FindOrCreatePrice(ctx, prod.ID, knownPriceID, amountCents, currency, "month")
	if err != nil {
		return prod.ID, "", false, err
	}

	return prod.ID, p.ID, created, nil
}

// GetPrice reads one Stripe price. It changes nothing in Stripe.
func (c *Client) GetPrice(ctx context.Context, priceID string) (*stripe.Price, error) {
	params := &stripe.PriceParams{}
	params.Context = ctx
	p, err := stripeprice.Get(priceID, params)
	if err != nil {
		return nil, fmt.Errorf("retrieve Stripe price %s: %w", priceID, err)
	}
	return p, nil
}

// DeactivatePrice marks a Stripe price as inactive. Stripe prices are immutable,
// so when a tier's base_price changes we create a new price and deactivate the
// previous one. Existing subscriptions on the old price keep billing at the old
// rate; new subscriptions can only use the active price.
func (c *Client) DeactivatePrice(ctx context.Context, priceID string) error {
	if priceID == "" {
		return nil
	}
	_, err := stripeprice.Update(priceID, &stripe.PriceParams{
		Active: stripe.Bool(false),
	})
	if err != nil {
		return fmt.Errorf("deactivate price %s: %w", priceID, err)
	}
	c.logger.WithField("price_id", priceID).Info("Deactivated stale Stripe price")
	return nil
}

// CredentialFingerprint scopes durable request replay without storing the API key.
func (c *Client) CredentialFingerprint() string {
	mac := hmac.New(sha256.New, []byte(c.secretKey))
	mac.Write([]byte("frameworks/checkout-credential/v1"))
	return fmt.Sprintf("%x", mac.Sum(nil))
}
