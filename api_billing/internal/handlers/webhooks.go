package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/billingevents"
	"frameworks/api_billing/internal/database/purserdb"
	billingmollie "frameworks/api_billing/internal/mollie"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	internalv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/internalv1"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"frameworks/api_billing/internal/operator"
	"frameworks/api_billing/internal/subscriptions"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/models"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
)

// errMollieUnknownPayment is returned when Mollie reports the payment id does
// not exist. Treat it as a bad webhook id rather than a transient processing
// failure.
var errMollieUnknownPayment = errors.New("mollie payment not found")

// errWebhookMissingLocalReference signals that the provider event references
// a local row (invoice, payment, top-up) that does not exist yet. The caller
// translates this into a 'blocked' webhook_events row so the provider's retry
// drives reconciliation once the local row appears, instead of silently
// no-oping and marking the event processed.
var errWebhookMissingLocalReference = errors.New("webhook references local row that does not exist yet")

// errWebhookInProgress means another worker holds a fresh claim on the event.
// That worker can stop before it settles the event, so the inbox item waits
// until the event settles or the claim expires.
var errWebhookInProgress = fmt.Errorf("%w: another worker is processing this webhook event", ErrAwaitingProviderSettlement)

// Stripe webhook payload structure
// Flexible struct to handle multiple event types (payment_intent, subscription, invoice, checkout)
type StripeWebhookPayload struct {
	Created int64  `json:"created"`
	ID      string `json:"id"`
	Type    string `json:"type"`
	Data    struct {
		Object json.RawMessage `json:"object"` // Parsed per event type
	} `json:"data"`
}

// StripePaymentIntentObject for payment_intent events
type StripePaymentIntentObject struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	LatestCharge    string `json:"latest_charge"`
	AmountReceived  int64  `json:"amount_received"`
	Currency        string `json:"currency"`
	CustomerID      string `json:"customer"`
	PaymentMethodID string `json:"payment_method"`
	Metadata        struct {
		InvoiceID string `json:"invoice_id"`
		TopupID   string `json:"topup_id"`
		Purpose   string `json:"purpose"`
		AttemptID string `json:"automatic_topup_attempt_id"`
		TenantID  string `json:"tenant_id"`
	} `json:"metadata"`
	LastPaymentError struct {
		Code        string `json:"code"`
		DeclineCode string `json:"decline_code"`
	} `json:"last_payment_error"`
}

// stripePaymentFailureReason maps a PaymentIntent's last_payment_error to the
// coarse reason tenants see; unknown codes stay unspecified.
func stripePaymentFailureReason(code, declineCode string) publicv1.PaymentFailureReason {
	switch declineCode {
	case "insufficient_funds":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_INSUFFICIENT_FUNDS
	case "expired_card":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_EXPIRED_METHOD
	case "authentication_required":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_AUTHENTICATION_REQUIRED
	}
	switch code {
	case "expired_card":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_EXPIRED_METHOD
	case "authentication_required", "payment_intent_authentication_failure":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_AUTHENTICATION_REQUIRED
	case "processing_error":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_PROCESSING_ERROR
	case "card_declined":
		return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_DECLINED
	}
	return publicv1.PaymentFailureReason_PAYMENT_FAILURE_REASON_UNSPECIFIED
}

// StripeCheckoutSessionObject for checkout.session.completed events
type StripeCheckoutSessionObject struct {
	ID           string `json:"id"`
	CustomerID   string `json:"customer"`
	Subscription string `json:"subscription"`
	Mode         string `json:"mode"` // "subscription" or "payment"
	Metadata     struct {
		Purpose     string `json:"purpose"`
		ReferenceID string `json:"reference_id"`
		TenantID    string `json:"tenant_id"`
		TierID      string `json:"tier_id"`
		ClusterID   string `json:"cluster_id"`
	} `json:"metadata"`
}

// StripeSubscriptionObject for customer.subscription.* events
type StripeSubscriptionObject struct {
	ID                string `json:"id"`
	CustomerID        string `json:"customer"`
	Status            string `json:"status"` // active, past_due, canceled, trialing, etc.
	CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	// CancellationDetails.Reason separates cancellation_requested from payment_failed.
	CancellationDetails struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
	Items struct {
		Data []struct {
			ID                 string `json:"id"`
			CurrentPeriodStart int64  `json:"current_period_start"`
			CurrentPeriodEnd   int64  `json:"current_period_end"`
		} `json:"data"`
	} `json:"items"`
	Metadata struct {
		Purpose       string `json:"purpose"`
		ReferenceID   string `json:"reference_id"`
		TenantID      string `json:"tenant_id"`
		TierID        string `json:"tier_id"`
		ClusterID     string `json:"cluster_id"`
		ReservationID string `json:"checkout_reservation_id"`
	} `json:"metadata"`
}

// StripeInvoiceObject for invoice.* events
type StripeInvoiceObject struct {
	ID         string `json:"id"`
	CustomerID string `json:"customer"`
	// SubscriptionID is the legacy top-level linkage. The dahlia invoice
	// payload carries the subscription id under
	// parent.subscription_details.subscription instead; resolveSubscriptionID
	// reads that with this field as the fallback.
	SubscriptionID    string `json:"subscription"`
	Status            string `json:"status"` // paid, open, draft, uncollectible, void
	AmountDue         int64  `json:"amount_due"`
	AmountPaid        int64  `json:"amount_paid"`
	TotalExcludingTax *int64 `json:"total_excluding_tax"`
	Currency          string `json:"currency"`
	AttemptCount      int    `json:"attempt_count"`
	// Subscription invoices carry the billing period directly. Used by
	// the operator credit ledger writer to record the period the payment
	// covered.
	PeriodStart      int64  `json:"period_start"`
	PeriodEnd        int64  `json:"period_end"`
	HostedInvoiceURL string `json:"hosted_invoice_url"`
	Metadata         struct {
		TenantID string `json:"tenant_id"`
	} `json:"metadata"`
	Parent struct {
		SubscriptionDetails struct {
			Subscription string `json:"subscription"`
		} `json:"subscription_details"`
	} `json:"parent"`
}

// resolveSubscriptionID returns the Stripe subscription id that generated this
// invoice, preferring the dahlia location
// (parent.subscription_details.subscription) and falling back to the top-level
// subscription field used by older API versions.
func (o *StripeInvoiceObject) resolveSubscriptionID() string {
	if o.Parent.SubscriptionDetails.Subscription != "" {
		return o.Parent.SubscriptionDetails.Subscription
	}
	return o.SubscriptionID
}

// verifyStripeSignature verifies the Stripe webhook signature using HMAC-SHA256
func (s *Service) verifyStripeSignature(payload []byte, signature, secret string) bool {
	if signature == "" || secret == "" {
		return false
	}

	// Parse Stripe signature header format: t=timestamp,v1=signature,v1=signature
	elements := strings.Split(signature, ",")
	var timestamp string
	var signatures []string

	for _, element := range elements {
		parts := strings.SplitN(element, "=", 2)
		if len(parts) != 2 {
			continue
		}

		switch parts[0] {
		case "t":
			timestamp = parts[1]
		case "v1":
			signatures = append(signatures, parts[1])
		}
	}

	if timestamp == "" || len(signatures) == 0 {
		s.logger.Error("Invalid Stripe signature format: missing timestamp or signatures")
		return false
	}

	// Verify timestamp is within tolerance (5 minutes)
	timestampInt, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"timestamp": timestamp,
			"error":     err,
		}).Error("Failed to parse Stripe webhook timestamp")
		return false
	}

	now := time.Now().Unix()
	const toleranceSeconds int64 = 300 // 5 minutes tolerance
	drift := now - timestampInt
	if drift < 0 {
		drift = -drift
	}
	if drift > toleranceSeconds {
		s.logger.WithFields(logging.Fields{
			"timestamp":  timestampInt,
			"current":    now,
			"drift_secs": drift,
		}).Warn("Stripe webhook timestamp outside tolerance window")
		return false
	}

	// Create signed payload: timestamp + "." + payload
	signedPayload := timestamp + "." + string(payload)

	// Calculate expected signature using HMAC-SHA256
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signedPayload))
	expectedSignature := hex.EncodeToString(mac.Sum(nil))

	// Compare with provided signatures using constant-time comparison
	for _, providedSig := range signatures {
		if hmac.Equal([]byte(expectedSignature), []byte(providedSig)) {
			return true
		}
	}

	s.logger.WithFields(logging.Fields{
		"timestamp":   timestamp,
		"payload_len": len(payload),
	}).Warn("Stripe signature verification failed")

	return false
}

// sendPaymentStatusEmail sends email notification for payment status changes.
// The email states the amount the payment charged and, for a non-EUR payment,
// the EUR amount it applies to the invoice at its recorded ECB rate.
func (s *Service) sendPaymentStatusEmail(paymentID, invoiceID, provider, status string) {
	ctx := context.Background()
	details, err := purserdb.New(s.db).GetPaymentStatusEmailDetails(ctx, purserdb.GetPaymentStatusEmailDetailsParams{
		PaymentID: paymentID,
		InvoiceID: invoiceID,
	})

	if err != nil {
		s.logger.WithFields(logging.Fields{
			"error":      err.Error(),
			"invoice_id": invoiceID,
			"payment_id": paymentID,
		}).Error("Failed to get payment and subscription info for payment email notification")
		return
	}
	tenantID, amount, currency := details.TenantID, float64(details.AmountCents)/100, details.Currency
	paymentFX := NewEmailFX(currency, details.EurAmountCents, details.FxUnitsPerEur, details.FxReferenceDate)
	billingEmail, tenantName := details.BillingEmail.String, ""

	// Get tenant name from Quartermaster
	tenantInfo, err := s.getTenantInfo(tenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"error":      err.Error(),
			"invoice_id": invoiceID,
			"tenant_id":  tenantID,
		}).Error("Failed to get tenant info for payment email notification")
		return
	}
	tenantName = tenantInfo.Name

	if billingEmail == "" {
		s.logger.WithField("invoice_id", invoiceID).Warn("No tenant email found for payment notification")
		return
	}

	// Send appropriate email based on status
	switch status {
	case "confirmed":
		err = s.emailService.SendPaymentSuccessEmail(billingEmail, tenantName, invoiceID, amount, currency, provider, paymentFX)
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"tenant_email": emailpkg.RedactAddress(billingEmail),
				"invoice_id":   invoiceID,
				"provider":     provider,
			}).Error("Failed to send payment success email")
		}
	case "failed":
		err = s.emailService.SendPaymentFailedEmail(billingEmail, tenantName, invoiceID, amount, currency, provider, paymentFX)
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"tenant_email": emailpkg.RedactAddress(billingEmail),
				"invoice_id":   invoiceID,
				"provider":     provider,
			}).Error("Failed to send payment failed email")
		}
	}
}

// sendTenantActionRequiredEmail notifies the tenant that a payment needs their
// authentication and links the relevant hosted or in-app resolution page.
// paymentID names the Purser payment whose recorded FX is stated; Stripe
// subscription invoices have none and are EUR only.
func (s *Service) sendTenantActionRequiredEmail(tenantID, invoiceRef, paymentID string, amount float64, currency, actionURL string) {
	if tenantID == "" {
		return
	}
	paymentFX := EmailFX{}
	if paymentID != "" {
		recorded, fxErr := purserdb.New(s.db).GetPaymentEmailFX(context.Background(), paymentID)
		if fxErr != nil {
			s.logger.WithError(fxErr).WithField("payment_id", paymentID).Warn("Failed to load payment FX for SCA notification")
		} else {
			amount, currency = float64(recorded.AmountCents)/100, recorded.Currency
			paymentFX = NewEmailFX(recorded.Currency, recorded.EurAmountCents, recorded.FxUnitsPerEur, recorded.FxReferenceDate)
		}
	}
	billingEmail, err := purserdb.New(s.db).GetTenantBillingEmail(context.Background(), tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to get billing email for SCA notification")
		return
	}
	if !billingEmail.Valid || billingEmail.String == "" {
		s.logger.WithField("tenant_id", tenantID).Warn("No tenant email found for SCA notification")
		return
	}
	tenantName := ""
	if info, infoErr := s.getTenantInfo(tenantID); infoErr == nil && info != nil {
		tenantName = info.Name
	}
	if err := s.emailService.SendPaymentActionRequiredEmail(billingEmail.String, tenantName, invoiceRef, amount, strings.ToUpper(currency), actionURL, paymentFX); err != nil {
		s.logger.WithError(err).WithField("invoice_id", invoiceRef).Error("Failed to send payment action-required email")
	}
}

// sendTenantPaymentStatusEmail reports a Stripe subscription invoice payment.
// Stripe subscriptions exist only for EUR tenants, so no conversion is stated.
func (s *Service) sendTenantPaymentStatusEmail(tenantID, invoiceRef, provider, status string, amount float64, currency string) {
	if tenantID == "" {
		return
	}

	billingEmail, err := purserdb.New(s.db).GetTenantBillingEmail(context.Background(), tenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{
			"error":     err.Error(),
			"tenant_id": tenantID,
		}).Error("Failed to get billing email for tenant payment notification")
		return
	}
	if !billingEmail.Valid || billingEmail.String == "" {
		s.logger.WithField("tenant_id", tenantID).Warn("No tenant email found for payment notification")
		return
	}

	tenantName := ""
	tenantInfo, tenantErr := s.getTenantInfo(tenantID)
	if tenantErr == nil && tenantInfo != nil {
		tenantName = tenantInfo.Name
	}

	currency = strings.ToUpper(currency)
	switch status {
	case "confirmed":
		err = s.emailService.SendPaymentSuccessEmail(billingEmail.String, tenantName, invoiceRef, amount, currency, provider, EmailFX{})
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"tenant_email": emailpkg.RedactAddress(billingEmail.String),
				"invoice_id":   invoiceRef,
				"provider":     provider,
			}).Error("Failed to send payment success email")
		}
	case "failed":
		err = s.emailService.SendPaymentFailedEmail(billingEmail.String, tenantName, invoiceRef, amount, currency, provider, EmailFX{})
		if err != nil {
			s.logger.WithError(err).WithFields(logging.Fields{
				"tenant_email": emailpkg.RedactAddress(billingEmail.String),
				"invoice_id":   invoiceRef,
				"provider":     provider,
			}).Error("Failed to send payment failed email")
		}
	}
}

// ============================================================================
// GRPC WEBHOOK PROCESSING
// These functions are called by the gRPC server (ProcessWebhook) instead of
// the HTTP handlers. They receive raw body and headers from the Gateway.
// ============================================================================

// ProcessStripeWebhookGRPC verifies and durably accepts a Stripe webhook.
// Reconciliation is performed by the provider webhook inbox worker.
// Returns (success, error_message, http_status_code).
func (s *Service) ProcessStripeWebhookGRPC(body []byte, headers map[string]string) (bool, string, int) {
	// Verify Stripe signature
	signature := headerValue(headers, "Stripe-Signature")
	webhookSecret := appconfig.Runtime().StripeWebhookSecret

	if webhookSecret == "" {
		s.logger.Error("STRIPE_WEBHOOK_SECRET not configured; rejecting webhook")
		return false, "Webhook verification not configured", 503
	} else if !s.verifyStripeSignature(body, signature, webhookSecret) {
		s.logger.Warn("Invalid Stripe webhook signature")
		s.recordWebhookSignatureFailure("stripe")
		return false, "Invalid signature", 401
	}

	var payload StripeWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		s.logger.WithFields(logging.Fields{
			"error": err.Error(),
		}).Warn("Invalid Stripe webhook payload")
		return false, "Invalid payload", 400
	}
	if payload.ID == "" {
		return false, "Invalid payload", 400
	}

	s.logger.WithFields(logging.Fields{
		"event_id":   payload.ID,
		"event_type": payload.Type,
	}).Info("Received Stripe webhook via gRPC")

	return s.enqueueProviderWebhook(context.Background(), "stripe", payload.ID, headers, body)
}

func (s *Service) processStripeWebhookDetailed(ctx context.Context, payload StripeWebhookPayload, signature string, body []byte) (bool, string, int, error) {
	if payload.Created > 0 {
		ctx = subscriptions.WithProviderCompletion(ctx, time.Unix(payload.Created, 0))
	}
	claim, claimErr := s.claimWebhookEvent(ctx, "stripe", payload.ID, payload.Type, signature, body)
	if claimErr != nil {
		s.logger.WithError(claimErr).Error("Failed to claim Stripe webhook event")
		return false, "Failed to claim webhook", 500, claimErr
	}
	if !claim.claimed {
		s.logger.WithFields(logging.Fields{
			"event_id": payload.ID,
			"status":   claim.previous,
		}).Debug("Stripe webhook already claimed or terminal, skipping")
		if !claim.terminal {
			return false, "Webhook is already being processed", 503, errWebhookInProgress
		}
		return true, "", 200, nil
	}

	var err error
	switch {
	case payload.Type == "payment_intent.succeeded" || payload.Type == "payment_intent.payment_failed":
		err = s.handleStripePaymentIntentGRPC(payload)
	case payload.Type == "checkout.session.completed" || payload.Type == "checkout.session.async_payment_succeeded":
		// Both deliver a Checkout Session; async_payment_succeeded carries
		// payment_status=paid so the dispatcher settles what completed staged.
		err = s.DispatchStripeCheckoutCompleted(ctx, payload.Data.Object)
	case payload.Type == "checkout.session.async_payment_failed":
		err = s.handleStripeCheckoutAsyncPaymentFailed(payload)
	case payload.Type == "checkout.session.expired":
		err = s.handleStripeCheckoutExpired(payload)
	case strings.HasPrefix(payload.Type, "customer.subscription."):
		err = s.handleStripeSubscriptionEvent(payload)
	case payload.Type == "invoice.paid":
		err = s.handleStripeInvoicePaid(payload)
	case payload.Type == "invoice.finalized":
		err = s.importStripeTaxDocument(ctx, "provider_invoice", payload.Data.Object)
	case payload.Type == "credit_note.created" || payload.Type == "credit_note.updated" || payload.Type == "credit_note.voided":
		err = s.importStripeTaxDocument(ctx, "provider_credit_note", payload.Data.Object)
	case payload.Type == "invoice.payment_failed":
		err = s.handleStripeInvoiceFailed(payload)
	case payload.Type == "invoice.payment_action_required":
		err = s.handleStripeInvoicePaymentActionRequired(payload)
	case payload.Type == "charge.refunded":
		err = s.handleStripeChargeRefunded(ctx, payload)
	case payload.Type == "refund.created" || payload.Type == "refund.updated" || payload.Type == "refund.failed" || payload.Type == "charge.refund.updated":
		err = s.handleStripeRefundEvent(ctx, payload)
	case payload.Type == "charge.updated":
		err = s.handleStripeChargeUpdatedContext(ctx, payload)
	case strings.HasPrefix(payload.Type, "charge.dispute."):
		err = s.handleStripeChargeDispute(payload)
	default:
		s.logger.WithField("event_type", payload.Type).Debug("Ignoring unhandled Stripe event type")
	}

	if err != nil {
		blocked := errors.Is(err, errWebhookMissingLocalReference)
		if markErr := s.markWebhookFailed(ctx, "stripe", payload.ID, err.Error(), blocked, false); markErr != nil {
			s.logger.WithError(markErr).Warn("Failed to mark Stripe webhook failed")
		}
		s.logger.WithError(err).WithField("event_type", payload.Type).Error("Failed to process Stripe webhook")
		return false, "Failed to process webhook", 500, err
	}

	if markErr := s.markWebhookSucceeded(ctx, "stripe", payload.ID, ""); markErr != nil {
		s.logger.WithError(markErr).Error("Failed to mark Stripe webhook processed")
		return false, "Failed to record webhook completion", 500, markErr
	}
	return true, "", 200, nil
}

// webhookClaim is the outcome of attempting to claim a provider event for
// processing. claimed=true means this caller owns the work; on commit it must
// call markWebhookSucceeded or markWebhookFailed. claimed=false means the
// caller must not process the event: terminal=true says it is finished, and
// terminal=false says another worker claimed it and the caller must retry.
// The blocked state covers events that were durably accepted but cannot
// reconcile yet (out-of-order: provider sent us a payment-succeeded event
// before the matching invoice was created locally) and must be retried.
type webhookClaim struct {
	claimed  bool
	terminal bool // already processed/failed_terminal
	blocked  bool // failed_retryable or blocked, requires retry
	previous string
}

const webhookClaimLease = 2 * time.Minute

// claimWebhookEvent inserts a 'claimed' row for (provider, event_id), or
// atomically reclaims a previous retryable/blocked row. Fresh claimed rows are
// treated as in-flight so duplicate deliveries cannot run reconciliation
// concurrently; stale claimed rows are reclaimed after webhookClaimLease so a
// claim-then-crash does not suppress provider retries forever.
func (s *Service) claimWebhookEvent(ctx context.Context, provider, eventID, eventType, signatureHeader string, rawPayload []byte) (*webhookClaim, error) {
	if s.db == nil {
		return nil, fmt.Errorf("db not initialized")
	}
	if eventID == "" {
		return nil, fmt.Errorf("missing event_id for %s webhook", provider)
	}
	row, err := purserdb.New(s.db).ClaimWebhookEvent(ctx, purserdb.ClaimWebhookEventParams{
		Provider: provider, EventID: eventID,
		EventType:       sql.NullString{String: eventType, Valid: eventType != ""},
		SignatureHeader: signatureHeader, RawPayload: rawPayload,
		LeaseSeconds: int32(webhookClaimLease / time.Second),
	})
	if err != nil {
		return nil, fmt.Errorf("claim webhook event: %w", err)
	}
	status, acquired := row.Status, row.Acquired
	if acquired && status == "claimed" {
		return &webhookClaim{claimed: true, previous: status}, nil
	}
	switch status {
	case "processed", "failed_terminal":
		return &webhookClaim{terminal: true, previous: status}, nil
	case "claimed":
		return &webhookClaim{previous: status}, nil
	case "failed_retryable", "blocked":
		return &webhookClaim{blocked: status == "blocked", previous: status}, nil
	default:
		return &webhookClaim{previous: status}, nil
	}
}

// markWebhookSucceeded advances a claimed webhook event to 'processed'.
// Errors are returned so the gRPC handler can surface them to the Gateway;
// the previous silent log-and-swallow behavior allowed the same event to
// reprocess indefinitely without the operator noticing.
func (s *Service) markWebhookSucceeded(ctx context.Context, provider, eventID, providerObjectID string) error {
	if s.db == nil {
		return fmt.Errorf("db not initialized")
	}
	_, err := purserdb.New(s.db).MarkWebhookEventSucceeded(ctx, purserdb.MarkWebhookEventSucceededParams{
		ProviderObjectID: providerObjectID, Provider: provider, EventID: eventID,
	})
	if err != nil {
		return fmt.Errorf("mark webhook processed: %w", err)
	}
	return nil
}

// markWebhookFailed records a processing failure. blocked=true means the
// failure is a missing local reference that should clear on a future retry
// once the local invoice/payment row exists; blocked=false means a generic
// transient failure (DB error, downstream call timeout). terminal=true
// retires the event from further retries (signature mismatch caught after
// claim, malformed body that survived initial parse, etc.).
func (s *Service) markWebhookFailed(ctx context.Context, provider, eventID, _ string, blocked, terminal bool) error {
	if s.db == nil {
		return fmt.Errorf("db not initialized")
	}
	target := "failed_retryable"
	if terminal {
		target = "failed_terminal"
	} else if blocked {
		target = "blocked"
	}
	_, err := purserdb.New(s.db).MarkWebhookEventFailed(ctx, purserdb.MarkWebhookEventFailedParams{
		Status: target, LastError: sql.NullString{String: "provider callback " + target, Valid: true},
		Terminal: terminal, Provider: provider, EventID: eventID,
	})
	if err != nil {
		return fmt.Errorf("mark webhook failed: %w", err)
	}
	return nil
}

// handleStripePaymentIntentGRPC handles payment_intent events. A missing
// metadata.invoice_id is logged at debug rather than treated as failure
// because Stripe-initiated PaymentIntents (subscription base) do not flow
// through this code path. A successful PaymentIntent whose local
// billing_payments row is missing is surfaced as a blocked-retry instead of
// a silent no-op, so the next provider retry drives reconciliation once the
// local row exists. Settlement runs through the shared partial-payment-aware
// helper, never a direct invoice UPDATE.
func (s *Service) handleStripePaymentIntentGRPC(payload StripeWebhookPayload) error {
	var obj StripePaymentIntentObject
	if err := json.Unmarshal(payload.Data.Object, &obj); err != nil {
		return fmt.Errorf("failed to parse payment intent: %w", err)
	}

	if obj.Metadata.Purpose == "automatic_prepaid" {
		if payload.Type != "payment_intent.succeeded" {
			return nil
		}
		if obj.Status != "succeeded" {
			return fmt.Errorf("automatic payment event does not confirm capture")
		}
		return s.settleAutomaticTopup(context.Background(), automaticTopupReceipt{TenantID: obj.Metadata.TenantID, TopupID: obj.Metadata.TopupID, PaymentID: obj.ID, AttemptID: obj.Metadata.AttemptID, CustomerID: obj.CustomerID, PaymentMethodID: obj.PaymentMethodID, AmountMinor: obj.AmountReceived, Currency: obj.Currency})
	}
	invoiceID := obj.Metadata.InvoiceID
	if invoiceID == "" {
		s.logger.WithField("payment_intent_id", obj.ID).Debug("No invoice_id in payment intent metadata, skipping")
		return nil
	}

	ctx := context.Background()
	status := "confirmed"
	if payload.Type == "payment_intent.payment_failed" {
		status = "failed"
	}

	updated, err := s.updateInvoicePaymentStatus("stripe", obj.ID, invoiceID, status, stripePaymentIntentEventWriter(status), providerSettlementEvidence{
		TenantID: obj.Metadata.TenantID, AmountCents: obj.AmountReceived, Currency: obj.Currency,
		FailureReason: stripePaymentFailureReason(obj.LastPaymentError.Code, obj.LastPaymentError.DeclineCode),
	})
	if err != nil {
		return err
	}
	if !updated {
		s.logger.WithFields(logging.Fields{
			"payment_intent_id": obj.ID,
			"invoice_id":        invoiceID,
			"status":            status,
		}).Warn("Stripe webhook did not match a local invoice payment; blocking for retry")
		return fmt.Errorf("invoice %s has no pending card payment for %s: %w", invoiceID, obj.ID, errWebhookMissingLocalReference)
	}

	s.logger.WithFields(logging.Fields{
		"payment_intent_id": obj.ID,
		"invoice_id":        invoiceID,
		"status":            status,
	}).Info("Updated payment status from Stripe webhook")

	payment, paymentErr := purserdb.New(s.db).GetStripeInvoiceCardPayment(ctx, purserdb.GetStripeInvoiceCardPaymentParams{
		InvoiceID: invoiceID, TransactionID: sql.NullString{String: obj.ID, Valid: true},
	})
	if paymentErr == nil && payment.TenantID != "" {
		paymentID, tenantID := payment.PaymentID, payment.TenantID
		if mapErr := s.upsertProviderPaymentObject(ctx, providerPaymentObjectInput{
			provider:         "stripe",
			objectType:       "payment_intent",
			providerObjectID: obj.ID,
			tenantID:         tenantID,
			localRefType:     "payment",
			localRefID:       paymentID,
			metadata: map[string]any{
				"invoice_id": invoiceID,
			},
		}); mapErr != nil {
			s.logger.WithError(mapErr).WithField("payment_intent_id", obj.ID).Warn("Failed to record Stripe payment_intent mapping")
		}
		if obj.LatestCharge != "" {
			if mapErr := s.upsertProviderPaymentObject(ctx, providerPaymentObjectInput{
				provider:         "stripe",
				objectType:       "charge",
				providerObjectID: obj.LatestCharge,
				tenantID:         tenantID,
				localRefType:     "payment",
				localRefID:       paymentID,
				metadata: map[string]any{
					"invoice_id":        invoiceID,
					"payment_intent_id": obj.ID,
				},
			}); mapErr != nil {
				s.logger.WithError(mapErr).WithField("charge_id", obj.LatestCharge).Warn("Failed to record Stripe charge mapping")
			}
		}
	}

	return nil
}

// stripePaymentIntentEventWriter enqueues payment_succeeded/payment_failed for
// a Stripe PaymentIntent inside updateInvoicePaymentStatus's transaction. The
// amount is the stored payment amount because a failed PaymentIntent reports
// no amount_received.
func stripePaymentIntentEventWriter(status string) invoicePaymentEventWriter {
	return func(ctx context.Context, tx *sql.Tx, payment resolvedInvoicePayment) error {
		amount, err := decimal.NewFromString(payment.Amount)
		if err != nil {
			return fmt.Errorf("parse payment %s amount for billing event: %w", payment.PaymentID, err)
		}
		amountFloat, _ := amount.Float64()
		eventType := eventPaymentSucceeded
		if status == "failed" {
			eventType = eventPaymentFailed
		}
		return emitBillingEventsTx(ctx, tx, eventType, payment.TenantID, "payment", payment.PaymentID, &ipcpb.BillingEvent{
			PaymentId: payment.PaymentID,
			InvoiceId: payment.InvoiceID,
			Amount:    amountFloat,
			Currency:  payment.Currency,
			Provider:  "stripe",
			Status:    status,
		}, payment.Failed)
	}
}

// intPow10 returns 10^n for small n. Used to derive the integer divisor
// when rendering integer minor units into the BillingEvent presentation
// amount (proto-defined float64). The conversion lives at the wire boundary
// only; ledger math is integer cents throughout.
func intPow10(n int) int64 {
	out := int64(1)
	for range n {
		out *= 10
	}
	return out
}

// tenantForStripeCustomer returns the tenant of a Stripe customer, or
// metadataTenantID, which can be empty, when no tenant has that customer.
func (s *Service) tenantForStripeCustomer(ctx context.Context, customerID, metadataTenantID string) (string, error) {
	tenantID, err := purserdb.New(s.db).GetTenantByStripeCustomer(ctx, sql.NullString{String: customerID, Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		return metadataTenantID, nil
	}
	if err != nil {
		return "", fmt.Errorf("look up tenant by Stripe customer: %w", err)
	}
	return tenantID, nil
}

// handleStripeSubscriptionEvent handles customer.subscription.* events
func (s *Service) handleStripeSubscriptionEvent(payload StripeWebhookPayload) error {
	var obj StripeSubscriptionObject
	if err := json.Unmarshal(payload.Data.Object, &obj); err != nil {
		return fmt.Errorf("failed to parse subscription: %w", err)
	}

	ctx := context.Background()
	if payload.Created > 0 {
		ctx = subscriptions.WithProviderCompletion(ctx, time.Unix(payload.Created, 0))
	}
	ourStatus := MapStripeSubscriptionStatus(obj.Status, obj.CancelAtPeriodEnd)

	// Get period end from subscription items
	var periodStart *time.Time
	var periodEnd *time.Time
	if len(obj.Items.Data) > 0 {
		if obj.Items.Data[0].CurrentPeriodStart > 0 {
			t := time.Unix(obj.Items.Data[0].CurrentPeriodStart, 0).UTC()
			periodStart = &t
		}
		if obj.Items.Data[0].CurrentPeriodEnd > 0 {
			t := time.Unix(obj.Items.Data[0].CurrentPeriodEnd, 0).UTC()
			periodEnd = &t
		}
	}

	if obj.Metadata.ClusterID != "" || obj.Metadata.Purpose == "cluster_subscription" {
		if obj.Metadata.ReservationID != "" {
			if _, err := s.bindCheckoutReceipt(ctx, obj.Metadata.TenantID, obj.Metadata.ReservationID, "stripe", "", "", obj.ID); err != nil {
				return err
			}
		}
		if ourStatus == "active" {
			// Activation authority for an async cluster subscription: grant
			// access once Stripe collects the first payment.
			return s.activateClusterSubscriptionFromStripe(ctx, obj.Metadata.TenantID, obj.Metadata.ClusterID, obj.CustomerID, obj.ID, "")
		}
		if err := s.updateClusterSubscriptionFromStripe(obj, ourStatus, periodEnd); err != nil {
			return err
		}
		return nil
	}

	// Find tenant by Stripe subscription ID
	tenantID, err := purserdb.New(s.db).GetTenantByStripeSubscription(ctx, sql.NullString{String: obj.ID, Valid: true})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("look up tenant by Stripe subscription: %w", err)
	}
	knownSubscription := err == nil
	if !knownSubscription {
		// Stripe subscription metadata carries tenant_id for checkout-created
		// subscriptions before the local customer index has been populated.
		tenantID, err = s.tenantForStripeCustomer(ctx, obj.CustomerID, obj.Metadata.TenantID)
		if err != nil {
			return err
		}
		if tenantID == "" {
			s.logger.WithField("subscription_id", obj.ID).Warn("No tenant found for Stripe subscription")
			return nil
		}
	}

	if !knownSubscription && obj.Metadata.ReservationID == "" {
		id, err := purserdb.New(s.db).FindProviderCheckoutReservation(ctx, purserdb.FindProviderCheckoutReservationParams{TenantID: tenantID, Provider: "stripe", SubscriptionID: obj.ID})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		obj.Metadata.ReservationID = id
	}
	if obj.Metadata.ReservationID != "" && (obj.Status == "incomplete_expired" || obj.Status == "canceled") {
		if err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			if _, err := subscriptions.LockChange(ctx, tx, tenantID, subscriptions.PreservePricing); err != nil {
				return err
			}
			return s.clearStagedStripeCheckout(ctx, tx, tenantID, obj.ID, "")
		}); err != nil {
			return err
		}
	}
	expired, bindErr := s.bindCheckoutReceipt(ctx, tenantID, obj.Metadata.ReservationID, "stripe", "", "", obj.ID)
	if bindErr != nil {
		return bindErr
	}
	if expired {
		return nil
	}
	matched := true
	txErr := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		matched = true
		appliedStatus := ourStatus
		var localTier string
		queries := purserdb.New(tx)
		if ourStatus == "active" {
			// Activation authority for an async tenant subscription: apply the
			// purchased tier and clear staged checkout state once funds settle.
			activated, actErr := s.activateTenantSubscriptionFromStripe(ctx, tx, tenantID, obj.CustomerID, obj.ID, obj.Metadata.TierID, periodStart, periodEnd, obj.Metadata.ReservationID)
			if errors.Is(actErr, subscriptions.ErrCheckoutCompensationQueued) {
				matched = false
				return nil
			}
			if actErr != nil {
				return actErr
			}
			if activated.Rows == 0 {
				matched = false
				return nil
			}
			localTier = activated.TierID
			if intentErr := queries.MarkStripeSubscriptionIntentSucceeded(ctx, purserdb.MarkStripeSubscriptionIntentSucceededParams{TenantID: tenantID, SubscriptionID: obj.ID}); intentErr != nil {
				return fmt.Errorf("failed to mark subscription intent succeeded: %w", intentErr)
			}
		} else {
			toNullTime := func(value *time.Time) sql.NullTime {
				if value == nil {
					return sql.NullTime{}
				}
				return sql.NullTime{Time: value.UTC(), Valid: true}
			}
			statusResult, updateErr := subscriptions.TransitionProvider(ctx, tx, subscriptions.ProviderChange{TenantID: tenantID, Operation: subscriptions.StripeStatus, StripeCancellationReason: obj.CancellationDetails.Reason, StripeStatus: purserdb.UpdateTenantStripeSubscriptionStatusParams{
				SubscriptionID: obj.ID, StripeStatus: sql.NullString{String: obj.Status, Valid: obj.Status != ""}, Status: ourStatus,
				PeriodEnd: toNullTime(periodEnd), PeriodStart: toNullTime(periodStart), TenantID: tenantID,
			}})
			if updateErr != nil {
				return fmt.Errorf("failed to update subscription status: %w", updateErr)
			}
			if statusResult.Rows == 0 {
				matched = false
				return nil
			}
			appliedStatus, localTier = statusResult.Status, statusResult.TierID
			// A subscription that reached a terminal failure (incomplete_expired /
			// unpaid / canceled all map to "cancelled") without ever activating
			// leaves staged stripe_checkout state behind; clear it so a failed async
			// first payment does not strand a pending tier.
			if ourStatus == "cancelled" {
				if clearErr := s.clearStagedStripeCheckout(ctx, tx, tenantID, obj.ID, ""); clearErr != nil {
					return clearErr
				}
			}
		}

		// The event is keyed by the internal subscription id when one exists;
		// a tenant without a local subscription row falls back to the Stripe id.
		subscriptionID, lookupErr := queries.GetInternalSubscriptionID(ctx, tenantID)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("look up internal subscription id: %w", lookupErr)
		}
		if subscriptionID == "" {
			subscriptionID = obj.ID
		}
		updated, buildErr := billingevents.New(tenantID, subscriptionID, &internalv1.SubscriptionUpdated{
			SubscriptionId: subscriptionID, TierId: localTier, Status: appliedStatus,
			ChangedFields: []string{"status"},
		}, events.Actor{})
		if buildErr != nil {
			return buildErr
		}
		eventType := eventSubscriptionUpdated
		if appliedStatus == "cancelled" {
			eventType = eventSubscriptionCanceled
		}
		return emitBillingEventsTx(ctx, tx, eventType, tenantID, "subscription", subscriptionID, &ipcpb.BillingEvent{
			SubscriptionId: subscriptionID,
			Provider:       "stripe",
			Status:         appliedStatus,
		}, updated)
	})
	if txErr != nil {
		return txErr
	}

	if !matched {
		return nil
	}
	s.logger.WithFields(logging.Fields{
		"tenant_id":       tenantID,
		"subscription_id": obj.ID,
		"stripe_status":   obj.Status,
		"our_status":      ourStatus,
	}).Info("Updated subscription status from Stripe webhook")

	return nil
}

// handleStripeInvoicePaid handles invoice.paid events
func (s *Service) handleStripeInvoicePaid(payload StripeWebhookPayload) error {
	var obj StripeInvoiceObject
	if err := json.Unmarshal(payload.Data.Object, &obj); err != nil {
		return fmt.Errorf("failed to parse invoice: %w", err)
	}

	ctx := context.Background()
	tenantID, err := s.tenantForStripeCustomer(ctx, obj.CustomerID, obj.Metadata.TenantID)
	if err != nil {
		return err
	}
	if tenantID == "" {
		s.logger.WithField("customer_id", obj.CustomerID).Debug("No tenant found for Stripe customer, importing only the invoice.paid document")
		return s.importStripeTaxDocument(ctx, "provider_invoice", payload.Data.Object)
	}

	// If this invoice corresponds to a monthly cluster_subscription, write
	// the operator credit ledger row so marketplace revenue is tracked from
	// day one. Pre-launch with marketplace disabled the lookup returns no
	// rows and this is a no-op.
	if err := s.recordMonthlyClusterCredit(ctx, &obj); err != nil {
		return fmt.Errorf("record monthly cluster credit: %w", err)
	}

	// Activation authority for an async cluster subscription: a settled invoice
	// is proof of payment, so grant cluster access. Idempotent and a no-op when
	// the subscription is not a cluster subscription; converges with the
	// customer.subscription.updated path regardless of which lands first.
	if subID := obj.resolveSubscriptionID(); subID != "" {
		if err := s.activateClusterSubscriptionFromStripe(ctx, "", "", "", subID, ""); err != nil {
			return fmt.Errorf("activate cluster subscription from invoice.paid: %w", err)
		}
	}

	// Tenant-subscription invariant: provider-managed tenant_subscriptions
	// produce Purser invoices with base_amount = 0 (the base is represented
	// as an included_subscription line because the provider's recurring
	// charge owns it). So there is nothing for invoice.paid to reconcile on
	// the base; metered overage collection lives elsewhere.

	if err := s.importStripeTaxDocument(ctx, "provider_invoice", payload.Data.Object); err != nil {
		return err
	}

	// The steps above can fail and are safe to repeat. The dunning reset and
	// invoice_paid event are not, so they run last and commit with the event's
	// webhook row: a retry or a worker that lost its claim records nothing.
	if err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		settled, settleErr := purserdb.New(tx).CompleteClaimedWebhookEvent(ctx, purserdb.CompleteClaimedWebhookEventParams{
			Provider: "stripe", EventID: payload.ID,
		})
		if settleErr != nil {
			return fmt.Errorf("settle webhook event: %w", settleErr)
		}
		if settled == 0 {
			return nil
		}
		if resetErr := purserdb.New(tx).ResetTenantDunningAttempts(ctx, tenantID); resetErr != nil {
			return fmt.Errorf("reset dunning attempts: %w", resetErr)
		}
		return emitBillingEventTx(ctx, tx, eventInvoicePaid, tenantID, "invoice", obj.ID, &ipcpb.BillingEvent{
			InvoiceId: obj.ID,
			Amount:    float64(obj.AmountPaid) / 100.0,
			Currency:  obj.Currency,
			Provider:  "stripe",
			Status:    "paid",
		})
	}); err != nil {
		return err
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":   tenantID,
		"invoice_id":  obj.ID,
		"amount_paid": obj.AmountPaid,
	}).Info("Processed successful Stripe invoice payment")

	return nil
}

// recordMonthlyClusterCredit looks up whether the given Stripe invoice is
// for a cluster_subscription and, if so, writes an operator_credit_ledger
// accrual row. Marketplace launch reads this ledger to compute payouts.
func (s *Service) recordMonthlyClusterCredit(ctx context.Context, obj *StripeInvoiceObject) error {
	subscriptionID := obj.resolveSubscriptionID()
	if subscriptionID == "" || obj.AmountPaid <= 0 {
		return nil
	}
	// Resolve the cluster_subscription + owner from our books.
	var (
		clusterID         string
		consumingTenantID string
	)
	row, err := purserdb.New(s.db).GetClusterSubscriptionByStripeID(ctx, sql.NullString{String: subscriptionID, Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		return nil // not a cluster subscription
	}
	if err != nil {
		return fmt.Errorf("lookup cluster_subscription by stripe_subscription_id: %w", err)
	}
	clusterID, consumingTenantID = row.ClusterID, row.TenantID
	// Resolve the owner via Quartermaster (cluster_owner_tenant_id lives there).
	if s.qmClient == nil {
		return errors.New("quartermaster client not configured")
	}
	resp, err := s.qmClient.GetCluster(ctx, clusterID)
	if err != nil || resp == nil || resp.GetCluster() == nil {
		return fmt.Errorf("get cluster %s: %w", clusterID, err)
	}
	ownerStr := resp.GetCluster().GetOwnerTenantId()
	if ownerStr == "" || ownerStr == consumingTenantID {
		// platform-owned or self-hosted (consumer == owner): no operator
		// credit. Self-payment doesn't make sense as a payable.
		return nil
	}
	ownerUUID, err := uuid.Parse(ownerStr)
	if err != nil {
		return fmt.Errorf("parse cluster owner_tenant_id %q: %w", ownerStr, err)
	}

	periodStart := time.Unix(obj.PeriodStart, 0).UTC()
	periodEnd := time.Unix(obj.PeriodEnd, 0).UTC()
	if obj.PeriodStart == 0 || obj.PeriodEnd == 0 || !periodEnd.After(periodStart) {
		// Stripe normally sends these on subscription invoices. When the
		// payload omits them, receipt time keeps the row queryable by a
		// deterministic period.
		periodEnd = time.Now().UTC()
		periodStart = billing.PreviousMonthlyAnniversary(periodEnd)
	}

	return database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if _, err := subscriptions.LockChange(ctx, tx, consumingTenantID, subscriptions.PreservePricing); err != nil {
			return err
		}
		credit := obj.AmountPaid
		if obj.TotalExcludingTax != nil {
			credit = *obj.TotalExcludingTax
		}
		if err := operator.PersistStripeSubscriptionCredit(ctx, tx, obj.ID, ownerUUID, clusterID, strings.ToUpper(obj.Currency), credit, periodStart, periodEnd, "cluster_monthly"); err != nil {
			return err
		}
		return purserdb.New(tx).ApplyCompensatedStripeInvoiceCredit(ctx, purserdb.ApplyCompensatedStripeInvoiceCreditParams{TenantID: consumingTenantID, InvoiceID: obj.ID, Currency: strings.ToUpper(obj.Currency)})
	})
}

// stripeSubscriptionPaymentFailedEvent builds billing.payment_failed for a
// failed charge on a Stripe-managed subscription. Stripe raised the invoice,
// so no Purser payment or invoice exists and Purser records no EUR amount for
// it: the event names the Stripe invoice and carries the amount Stripe tried
// to collect, in the invoice's currency. Stripe's minor units match ISO 4217.
func stripeSubscriptionPaymentFailedEvent(tenantID string, obj *StripeInvoiceObject) (*events.Event, error) {
	return billingevents.New(tenantID, obj.ID, &publicv1.PaymentFailed{
		Amount:              &publicv1.Money{AmountMinor: obj.AmountDue, Currency: strings.ToUpper(obj.Currency)},
		Provider:            "stripe",
		ProviderReferenceId: obj.ID,
	}, events.Actor{})
}

// handleStripeInvoiceFailed handles invoice.payment_failed events
func (s *Service) handleStripeInvoiceFailed(payload StripeWebhookPayload) error {
	var obj StripeInvoiceObject
	if err := json.Unmarshal(payload.Data.Object, &obj); err != nil {
		return fmt.Errorf("failed to parse invoice: %w", err)
	}

	ctx := context.Background()
	tenantID, err := s.tenantForStripeCustomer(ctx, obj.CustomerID, obj.Metadata.TenantID)
	if err != nil {
		return err
	}
	if tenantID == "" {
		s.logger.WithField("customer_id", obj.CustomerID).Debug("No tenant found for Stripe customer, skipping invoice.payment_failed")
		return nil
	}

	// Each failed charge arrives as its own Stripe event. The event's webhook
	// row settles in the transaction that records the failure, so a
	// redelivery, or a claim taken over after the lease, finds it settled and
	// records nothing: the dunning increment and both events commit once per
	// failed charge.
	recorded := false
	if err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		recorded = false
		queries := purserdb.New(tx)
		settled, settleErr := queries.CompleteClaimedWebhookEvent(ctx, purserdb.CompleteClaimedWebhookEventParams{
			Provider: "stripe", EventID: payload.ID,
		})
		if settleErr != nil {
			return fmt.Errorf("settle webhook event: %w", settleErr)
		}
		if settled == 0 {
			return nil
		}
		if incrementErr := queries.IncrementTenantDunningAttempts(ctx, tenantID); incrementErr != nil {
			return fmt.Errorf("increment dunning attempts: %w", incrementErr)
		}
		domain, eventErr := stripeSubscriptionPaymentFailedEvent(tenantID, &obj)
		if eventErr != nil {
			return eventErr
		}
		if emitErr := emitBillingEventsTx(ctx, tx, eventInvoicePaymentFailed, tenantID, "invoice", obj.ID, &ipcpb.BillingEvent{
			InvoiceId: obj.ID,
			Amount:    float64(obj.AmountDue) / 100.0,
			Currency:  obj.Currency,
			Provider:  "stripe",
			Status:    "failed",
		}, domain); emitErr != nil {
			return emitErr
		}
		recorded = true
		return nil
	}); err != nil {
		return err
	}
	if !recorded {
		s.logger.WithFields(logging.Fields{
			"tenant_id":  tenantID,
			"invoice_id": obj.ID,
			"event_id":   payload.ID,
		}).Debug("Stripe invoice payment failure already recorded by another delivery")
		return nil
	}

	s.logger.WithFields(logging.Fields{
		"tenant_id":     tenantID,
		"invoice_id":    obj.ID,
		"attempt_count": obj.AttemptCount,
	}).Warn("Stripe invoice payment failed")

	go s.sendTenantPaymentStatusEmail(tenantID, obj.ID, "stripe", "failed", float64(obj.AmountDue)/100, obj.Currency)

	return nil
}

// stripeCheckoutSessionEvent is the slice of a Checkout Session that the
// async-failed and expired handlers need to route by purpose.
type stripeCheckoutSessionEvent struct {
	ID            string `json:"id"`
	PaymentIntent string `json:"payment_intent"`
	Subscription  string `json:"subscription"`
	Metadata      struct {
		Purpose     string `json:"purpose"`
		TenantID    string `json:"tenant_id"`
		ReferenceID string `json:"reference_id"`
		ClusterID   string `json:"cluster_id"`
	} `json:"metadata"`
}

// handleStripeCheckoutAsyncPaymentFailed records a failed payment attempt.
// Subscription purchases remain fenced until durable compensation confirms that
// their provider subscription and payable invoice have been closed.
func (s *Service) handleStripeCheckoutAsyncPaymentFailed(payload StripeWebhookPayload) error {
	var sess stripeCheckoutSessionEvent
	if err := json.Unmarshal(payload.Data.Object, &sess); err != nil {
		return fmt.Errorf("failed to parse checkout session: %w", err)
	}
	ctx := context.Background()
	switch CheckoutPurpose(sess.Metadata.Purpose) {
	case PurposeInvoice:
		if sess.Metadata.ReferenceID == "" {
			return nil
		}
		txID := sess.PaymentIntent
		if txID == "" {
			txID = sess.ID
		}
		if _, err := s.updateInvoicePaymentStatus("stripe", txID, sess.Metadata.ReferenceID, "failed", nil, providerSettlementEvidence{TenantID: sess.Metadata.TenantID}); err != nil {
			return err
		}
		s.logger.WithFields(logging.Fields{
			"session_id": sess.ID,
			"invoice_id": sess.Metadata.ReferenceID,
		}).Warn("Stripe async invoice payment failed")
		return nil
	case PurposePrepaid:
		return s.markPendingTopupTerminal(ctx, sess.Metadata.ReferenceID, "failed")
	case PurposeSubscription, PurposeSubscriptionSetup:
		return database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			if _, err := subscriptions.LockChange(ctx, tx, sess.Metadata.TenantID, subscriptions.PreservePricing); err != nil {
				return err
			}
			q := purserdb.New(tx)
			intentID, err := q.FindProviderCheckoutReservation(ctx, purserdb.FindProviderCheckoutReservationParams{TenantID: sess.Metadata.TenantID, Provider: "stripe", SessionID: sess.ID})
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := q.StartCheckoutCompensation(ctx, purserdb.StartCheckoutCompensationParams{TenantID: sess.Metadata.TenantID, IntentID: intentID}); err != nil {
				return err
			}
			return q.RequestCheckoutRecovery(ctx, purserdb.RequestCheckoutRecoveryParams{TenantID: sess.Metadata.TenantID, IntentID: intentID, Reason: "Stripe checkout payment attempt failed"})
		})
	default:
		s.logger.WithFields(logging.Fields{
			"session_id": sess.ID,
			"purpose":    sess.Metadata.Purpose,
		}).Info("Async payment failed for subscription checkout; awaiting subscription terminal event")
		return nil
	}
}

// handleStripeCheckoutExpired cleans up the staged state for a Checkout Session
// that expired without payment. One-time top-ups are marked expired; staged
// subscription/cluster checkout state is cleared so an abandoned upgrade does
// not strand a pending tier. Unpaid invoices are left payable (a new checkout
// can be created), but their abandoned payment must stop blocking repricing.
func (s *Service) handleStripeCheckoutExpired(payload StripeWebhookPayload) error {
	var sess stripeCheckoutSessionEvent
	if err := json.Unmarshal(payload.Data.Object, &sess); err != nil {
		return fmt.Errorf("failed to parse checkout session: %w", err)
	}
	ctx := context.Background()
	if err := s.expireStripeCheckoutIntent(ctx, sess.Metadata.TenantID, sess.ID); err != nil {
		return err
	}
	switch CheckoutPurpose(sess.Metadata.Purpose) {
	case PurposeInvoice:
		return s.expireStripeInvoiceCheckout(ctx, sess)
	case PurposePrepaid:
		return s.markPendingTopupTerminal(ctx, sess.Metadata.ReferenceID, "expired")
	case PurposeSubscription, PurposeSubscriptionSetup:
		return s.clearStagedStripeCheckout(ctx, s.db, sess.Metadata.TenantID, sess.Subscription, sess.ID)
	case PurposeClusterSubscription:
		return s.clearStagedClusterSubscription(ctx, sess.ID, sess.Subscription)
	default:
		s.logger.WithField("session_id", sess.ID).Debug("Checkout session expired; intent expired")
		return nil
	}
}

func (s *Service) expireStripeInvoiceCheckout(ctx context.Context, sess stripeCheckoutSessionEvent) error {
	if sess.Metadata.ReferenceID == "" || sess.Metadata.TenantID == "" {
		return errors.New("expired invoice checkout is missing invoice or tenant identity")
	}
	// Never fall back to the invoice's latest pending payment: it can belong to
	// a newer checkout than this delayed expiry notification.
	for _, txID := range []string{sess.ID, sess.PaymentIntent} {
		if txID == "" {
			continue
		}
		payment, err := purserdb.New(s.db).GetBillingPaymentByProviderTransaction(ctx, purserdb.GetBillingPaymentByProviderTransactionParams{
			TransactionID: optionalSQLString(txID), Method: "card",
		})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if payment.InvoiceID != sess.Metadata.ReferenceID || payment.TenantID != sess.Metadata.TenantID {
			return errors.New("expired invoice checkout payment identity mismatch")
		}
		if payment.Status != "pending" {
			return nil
		}
		_, err = s.updateInvoicePaymentStatus("stripe", txID, payment.InvoiceID, "failed", nil, providerSettlementEvidence{
			TenantID: payment.TenantID,
		})
		return err
	}
	return fmt.Errorf("expired checkout %s has no local payment: %w", sess.ID, errWebhookMissingLocalReference)
}

// handleStripeInvoicePaymentActionRequired notifies the customer that a
// recurring charge needs their authentication (SCA) and emails the hosted
// invoice page where they complete it. It never marks the invoice failed.
func (s *Service) handleStripeInvoicePaymentActionRequired(payload StripeWebhookPayload) error {
	var obj StripeInvoiceObject
	if err := json.Unmarshal(payload.Data.Object, &obj); err != nil {
		return fmt.Errorf("failed to parse invoice: %w", err)
	}
	ctx := context.Background()
	tenantID, err := s.tenantForStripeCustomer(ctx, obj.CustomerID, obj.Metadata.TenantID)
	if err != nil {
		return err
	}
	s.logger.WithFields(logging.Fields{
		"tenant_id":  tenantID,
		"invoice_id": obj.ID,
	}).Warn("Stripe invoice requires customer authentication (SCA); notifying customer")
	go s.sendTenantActionRequiredEmail(tenantID, obj.ID, "", float64(obj.AmountDue)/100, obj.Currency, obj.HostedInvoiceURL)
	return nil
}

func MapStripeSubscriptionStatus(status string, cancelAtPeriodEnd bool) string {
	switch status {
	case "active", "trialing":
		if cancelAtPeriodEnd {
			return "pending_cancellation"
		}
		return "active"
	case "past_due":
		return "past_due"
	case "canceled", "unpaid", "incomplete_expired":
		return "cancelled"
	case "incomplete", "paused":
		return "pending"
	default:
		return status
	}
}

func (s *Service) updateClusterSubscriptionFromStripe(obj StripeSubscriptionObject, ourStatus string, periodEnd *time.Time) error {
	ctx := context.Background()
	nullPeriodEnd := sql.NullTime{}
	if periodEnd != nil {
		nullPeriodEnd = sql.NullTime{Time: *periodEnd, Valid: true}
	}
	queries := purserdb.New(s.db)
	updated, err := queries.UpdateClusterStripeSubscriptionStatus(ctx, purserdb.UpdateClusterStripeSubscriptionStatusParams{
		StripeStatus: sql.NullString{String: obj.Status, Valid: obj.Status != ""}, Status: ourStatus,
		PeriodEnd: nullPeriodEnd, StripeSubscriptionID: sql.NullString{String: obj.ID, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("failed to update cluster subscription status: %w", err)
	}

	if updated == 0 && obj.Metadata.TenantID != "" && obj.Metadata.ClusterID != "" {
		_, err = queries.AttachAndUpdateClusterStripeSubscription(ctx, purserdb.AttachAndUpdateClusterStripeSubscriptionParams{
			StripeSubscriptionID: sql.NullString{String: obj.ID, Valid: true},
			StripeStatus:         sql.NullString{String: obj.Status, Valid: obj.Status != ""}, Status: ourStatus,
			PeriodEnd: nullPeriodEnd, TenantID: obj.Metadata.TenantID, ClusterID: obj.Metadata.ClusterID,
		})
		if err != nil {
			return fmt.Errorf("failed to update cluster subscription by tenant/cluster: %w", err)
		}
	}

	if ourStatus == "cancelled" && s.qmClient != nil {
		row, lookupErr := queries.GetClusterSubscriptionByStripeID(ctx, sql.NullString{String: obj.ID, Valid: true})
		err = lookupErr
		tenantID, clusterID := row.TenantID, row.ClusterID
		if err == nil && tenantID != "" && clusterID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.qmClient.RevokeMaterializedClusterAccess(ctx, &quartermasterpb.RevokeMaterializedClusterAccessRequest{
				TenantId: tenantID, ClusterId: clusterID,
				AccessSource:           clusterpeerpb.TenantClusterAccessSource_TENANT_CLUSTER_ACCESS_SOURCE_MARKETPLACE_SUBSCRIPTION,
				AuthorizationReference: "stripe:" + obj.ID,
			}); err != nil {
				return fmt.Errorf("failed to revoke cluster access: %w", err)
			}
		}
	}

	s.logger.WithFields(logging.Fields{
		"subscription_id": obj.ID,
		"cluster_id":      obj.Metadata.ClusterID,
		"stripe_status":   obj.Status,
		"our_status":      ourStatus,
	}).Info("Updated cluster subscription status from Stripe webhook")

	return nil
}

// ProcessMollieWebhookGRPC validates and durably accepts a Mollie webhook.
// Reconciliation is performed by the provider webhook inbox worker.
// Returns (success, error_message, http_status_code).
//
// Mollie webhooks are application/x-www-form-urlencoded with a single `id`
// parameter; the integrator fetches details via the API. JSON is accepted only
// when the caller explicitly sends application/json.
func (s *Service) ProcessMollieWebhookGRPC(body []byte, headers map[string]string) (bool, string, int) {
	if s.mollieClient == nil {
		s.logger.Warn("Mollie client not configured; rejecting webhook")
		return false, "Mollie not configured", 503
	}

	paymentID, err := parseMollieWebhookID(body, headerValue(headers, "Content-Type"))
	if err != nil {
		s.logger.WithError(err).Warn("Invalid Mollie webhook payload")
		return false, "Invalid payload", 400
	}
	if paymentID == "" {
		s.logger.Warn("Mollie webhook payload missing id")
		return false, "Invalid payload", 400
	}

	s.logger.WithField("payment_id", paymentID).Info("Received Mollie webhook via gRPC")
	return s.enqueueProviderWebhook(context.Background(), "mollie", paymentID+":"+uuid.NewString(), headers, body)
}

func (s *Service) processMollieWebhookPayload(ctx context.Context, paymentID string, body []byte) (bool, string, int) {
	ok, message, status, cause := s.processMollieWebhookDetailed(ctx, paymentID, body)
	if cause != nil {
		return false, message, status
	}
	return ok, message, status
}

func (s *Service) processMollieWebhookDetailed(ctx context.Context, paymentID string, body []byte) (bool, string, int, error) {
	// Mollie does not sign its webhook bodies, so the only safe pattern is
	// to fetch the payment authoritatively from the Mollie API and
	// reconcile on (mollie_payment_id, status). The synthesized event id
	// claim/lock pattern collapses concurrent deliveries for the same
	// payment-state transition; subsequent transitions get distinct event
	// ids and are processed in order.
	eventID, err := s.handleMolliePaymentWebhook(ctx, paymentID, body)
	if errors.Is(err, errMollieUnknownPayment) {
		s.logger.WithField("payment_id", paymentID).Warn("Mollie webhook references unknown payment id")
		return true, "", 200, nil
	}
	if bindErr := s.bindSettlementWebhookOwner(ctx, "mollie", paymentID); bindErr != nil {
		return false, "Failed to bind webhook owner", 500, bindErr
	}
	if err != nil {
		// eventID may be empty when the failure occurred before we could
		// derive a status (and therefore an event id); in that case the
		// next provider retry re-runs the lookup.
		if eventID != "" {
			blocked := errors.Is(err, errWebhookMissingLocalReference)
			if markErr := s.markWebhookFailed(ctx, "mollie", eventID, err.Error(), blocked, false); markErr != nil {
				s.logger.WithError(markErr).Warn("Failed to mark Mollie webhook failed")
			}
		}
		s.logger.WithError(err).Error("Failed to process Mollie webhook")
		return false, "Failed to process webhook", 500, err
	}

	if eventID != "" {
		if markErr := s.markWebhookSucceeded(ctx, "mollie", eventID, paymentID); markErr != nil {
			s.logger.WithError(markErr).Error("Failed to mark Mollie webhook processed")
			return false, "Failed to record webhook completion", 500, markErr
		}
	}

	return true, "", 200, nil
}

// parseMollieWebhookID extracts the `id` parameter from a Mollie webhook body.
// Real Mollie webhooks are application/x-www-form-urlencoded; JSON is only
// parsed when the content type says the body is JSON.
func parseMollieWebhookID(body []byte, contentType string) (string, error) {
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if mediaType == "application/json" {
		var payload MollieWebhookPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			return "", fmt.Errorf("invalid json: %w", err)
		}
		return payload.ID, nil
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return "", fmt.Errorf("invalid form body: %w", err)
	}
	return values.Get("id"), nil
}

func headerValue(headers map[string]string, key string) string {
	for headerKey, value := range headers {
		if strings.EqualFold(headerKey, key) {
			return value
		}
	}
	return ""
}

func (s *Service) recordWebhookSignatureFailure(provider string) {
	if s.metrics == nil || s.metrics.WebhookSignatureFailures == nil {
		return
	}
	s.metrics.WebhookSignatureFailures.WithLabelValues(provider).Inc()
}

func (s *Service) handleMolliePaymentWebhook(parentCtx context.Context, paymentID string, rawBody []byte) (string, error) {
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancel()

	payment, err := s.mollieClient.GetPayment(ctx, paymentID)
	if errors.Is(err, billingmollie.ErrPaymentNotFound) {
		return "", errMollieUnknownPayment
	}
	if err != nil {
		return "", err
	}

	if payment.PaidAt != nil {
		ctx = subscriptions.WithProviderCompletion(ctx, *payment.PaidAt)
	}
	status := strings.ToLower(payment.Status)
	if status == "" {
		return "", fmt.Errorf("missing Mollie payment status")
	}

	eventID := mollieEventIDForPayment(payment, status)
	claim, claimErr := s.claimWebhookEvent(ctx, "mollie", eventID, "payment", "", rawBody)
	if claimErr != nil {
		return eventID, claimErr
	}
	if !claim.claimed {
		if !claim.terminal {
			// Without an event ID the caller cannot settle the other worker's claim.
			return "", errWebhookInProgress
		}
		return eventID, nil
	}

	if _, scopeErr := uuid.Parse(mollieMetadataString(payment.Metadata, "checkout_reservation_id")); scopeErr == nil {
		if err = purserdb.New(s.db).WakeRefundSettlementOwner(ctx, purserdb.WakeRefundSettlementOwnerParams{Provider: "mollie", PaymentID: payment.ID}); err != nil {
			return eventID, err
		}
	}
	// Mollie reports refund/chargeback movement on the original payment
	// rather than firing a separate event. Apply the reversal ledger
	// movement before mapping the status, then still reconcile the payment
	// state in case this is the first local observation of the payment.
	if _, refundErr := s.applyMolliePaymentReversalsIfAny(ctx, payment); refundErr != nil {
		return eventID, refundErr
	}

	newStatus, ok := mapMolliePaymentStatus(status)
	if !ok {
		s.logger.WithFields(logging.Fields{
			"mollie_status": status,
			"payment_id":    payment.ID,
		}).Warn("Unknown Mollie payment status")
		return eventID, nil
	}

	tenantID := mollieMetadataString(payment.Metadata, "tenant_id")
	purpose := mollieMetadataString(payment.Metadata, "purpose")
	paymentType := mollieMetadataString(payment.Metadata, "payment_type")
	referenceID := mollieMetadataString(payment.Metadata, "reference_id")
	invoiceID := mollieMetadataString(payment.Metadata, "invoice_id")
	billingPaymentID := mollieMetadataString(payment.Metadata, "billing_payment_id")
	topupID := mollieMetadataString(payment.Metadata, "topup_id")
	if topupID == "" {
		topupID = referenceID
	}

	if paymentType == "first_payment" || string(payment.SequenceType) == "first" {
		if tenantID == "" {
			if newStatus != "confirmed" {
				return eventID, nil
			}
			return eventID, fmt.Errorf("missing tenant_id for Mollie first payment")
		}

		if newStatus == "confirmed" && payment.PaidAt == nil && mollieMetadataString(payment.Metadata, "checkout_reservation_id") != "" {
			return eventID, errors.New("paid Mollie checkout is missing its provider completion time")
		}

		if completionErr := s.recordMollieCheckoutCompletion(ctx, tenantID, mollieMetadataString(payment.Metadata, "checkout_reservation_id"), payment); completionErr != nil {
			return eventID, completionErr
		}
		expired, bindErr := s.bindCheckoutReceipt(ctx, tenantID, mollieMetadataString(payment.Metadata, "checkout_reservation_id"), "mollie", "", payment.ID, "")
		if bindErr != nil {
			return eventID, bindErr
		}
		if expired {
			return eventID, nil
		}
		if newStatus == "confirmed" || newStatus == "failed" {
			bound, bindingErr := purserdb.New(s.db).CheckoutReceiptBound(ctx, purserdb.CheckoutReceiptBoundParams{TenantID: tenantID, Provider: "mollie", PaymentID: payment.ID})
			if bindingErr != nil {
				return eventID, fmt.Errorf("read first-payment response binding: %w", bindingErr)
			}
			if !bound {
				return eventID, errors.New("first-payment response binding is pending; retry")
			}
		}
		if newStatus == "failed" {
			if resolveErr := purserdb.New(s.db).ResolveMollieFirstPaymentIntent(ctx, purserdb.ResolveMollieFirstPaymentIntentParams{
				Status: mollieFirstPaymentIntentStatus(status), TenantID: tenantID, ProviderPaymentID: optionalSQLString(payment.ID),
			}); resolveErr != nil {
				return eventID, fmt.Errorf("record Mollie first payment outcome: %w", resolveErr)
			}
		}
		if newStatus != "confirmed" {
			return eventID, nil
		}
		completed, completedErr := purserdb.New(s.db).CheckoutAlreadySettled(ctx, purserdb.CheckoutAlreadySettledParams{TenantID: tenantID, Provider: "mollie", PaymentID: payment.ID})
		if completedErr != nil {
			return eventID, fmt.Errorf("check first-payment outcome: %w", completedErr)
		}
		if completed {
			return eventID, nil
		}

		if payment.CustomerID == "" || payment.MandateID == "" {
			return eventID, fmt.Errorf("missing Mollie customer or mandate ID")
		}

		mandate, mandateErr := s.mollieClient.GetMandate(ctx, payment.CustomerID, payment.MandateID)
		if mandateErr != nil {
			return eventID, fmt.Errorf("failed to fetch Mollie mandate: %w", mandateErr)
		}
		info := s.mollieClient.ExtractMandateInfo(mandate, payment.CustomerID)
		// A first payment created outside EUR is a zero-amount mandate payment:
		// the mandate activates the tier and Purser charges the base fee on it.
		// One created in EUR paid the base fee ahead of a Mollie subscription.
		// The currency it was created in decides, not the tenant's current one.
		createdIn, currencyErr := s.mollieFirstPaymentCurrency(ctx, tenantID, payment)
		if currencyErr != nil {
			return eventID, currencyErr
		}

		if createdIn != billing.LedgerCurrency && info.Status == "valid" {
			receiptID := mollieMetadataString(payment.Metadata, "checkout_reservation_id")
			if receiptID == "" {
				var readErr error
				receiptID, readErr = purserdb.New(s.db).FindProviderCheckoutReservation(ctx, purserdb.FindProviderCheckoutReservationParams{TenantID: tenantID, Provider: "mollie", PaymentID: payment.ID})
				if readErr != nil {
					return eventID, readErr
				}
			}
			details, marshalErr := json.Marshal(info.Details)
			if marshalErr != nil {
				return eventID, marshalErr
			}
			mandateParams := &purserdb.UpsertMollieMandateParams{TenantID: tenantID, MollieCustomerID: info.MollieCustomerID, MollieMandateID: info.MollieMandateID, Status: info.Status, Method: info.Method, Details: details, CreatedAt: sql.NullTime{Time: info.CreatedAt, Valid: !info.CreatedAt.IsZero()}}
			if activateErr := s.activateAdvanceBilledTenantWithMandate(ctx, tenantID, mollieMetadataString(payment.Metadata, "tier_id"), "mollie", "", providerReceiptTime(ctx), receiptID, mandateParams); activateErr != nil {
				if errors.Is(activateErr, subscriptions.ErrCheckoutCompensationQueued) {
					return eventID, nil
				}
				return eventID, activateErr
			}
			return eventID, nil
		}

		if completionErr := s.completeMollieFirstPayment(ctx, tenantID, payment.ID, mollieMetadataString(payment.Metadata, "checkout_reservation_id"), info); completionErr != nil {
			if errors.Is(completionErr, subscriptions.ErrCheckoutCompensationQueued) {
				return eventID, nil
			}
			return eventID, completionErr
		}
		if invoiceErr := s.issueMollieNativeTaxInvoice(ctx, tenantID, payment); invoiceErr != nil {
			return eventID, invoiceErr
		}
		return eventID, nil
	}

	if purpose == "prepaid" {
		if newStatus != "confirmed" {
			return eventID, nil
		}
		if tenantID == "" || topupID == "" {
			return "", fmt.Errorf("missing tenant_id or topup_id for Mollie prepaid payment")
		}
		if payment.Amount == nil {
			return "", fmt.Errorf("missing Mollie payment amount")
		}
		amountCents, currency, err := mollieAmountToCents(payment.Amount.Value, payment.Amount.Currency)
		if err != nil {
			return "", err
		}
		// Mollie reconciliation fetches authoritative payment status before
		// reaching this branch, so the funds have settled.
		if err := s.handlePrepaidCheckoutCompleted(ctx, payment.ID, payment.ID, tenantID, topupID, amountCents, currency, ProviderMollie, true); err != nil {
			return "", err
		}
		if rewindErr := s.rewindMollieSettlementCursor(ctx, tenantID, payment); rewindErr != nil {
			return "", rewindErr
		}
		return eventID, nil
	}

	// Subscription installments: Mollie auto-creates a payment per period and
	// fires this webhook with payment.SubscriptionID set. We reconcile by
	// locating the local tenant_subscription, finding the matching invoice
	// for the period that contains payment.CreatedAt, inserting a pending
	// billing_payments row keyed by the Mollie payment id, then falling
	// through to updateInvoicePaymentStatus which will confirm it and flip
	// the invoice paid. metadata.invoice_id is set when the on-demand charge
	// helper (overage collection) creates the payment; in that case we skip
	// the subscription-period lookup.
	if payment.SubscriptionID != "" && invoiceID == "" {
		if tenantID == "" {
			var scanErr error
			tenantID, scanErr = purserdb.New(s.db).GetTenantByMollieSubscription(ctx, sql.NullString{String: payment.SubscriptionID, Valid: true})
			if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				s.logger.WithError(scanErr).WithField("mollie_subscription_id", payment.SubscriptionID).Warn("Failed to resolve tenant_id from subscription")
			}
		}
		if newStatus == "failed" && tenantID != "" {
			if graceErr := s.startGraceIfMollieSubscriptionEnded(ctx, tenantID, payment); graceErr != nil {
				return eventID, graceErr
			}
		}
		if mollieMetadataString(payment.Metadata, "frameworks_tax_profile") != "" {
			if outcomeErr := s.applyNativeMollieSubscriptionOutcome(ctx, tenantID, payment, newStatus); outcomeErr != nil {
				return eventID, outcomeErr
			}
			if newStatus == "confirmed" {
				if rewindErr := s.rewindMollieSettlementCursor(ctx, tenantID, payment); rewindErr != nil {
					return eventID, rewindErr
				}
			}
			return eventID, nil
		}
		resolvedInvoiceID, resolveErr := s.resolveMollieSubscriptionInvoice(ctx, payment.SubscriptionID, payment)
		if resolveErr != nil {
			return eventID, resolveErr
		}
		if resolvedInvoiceID == "" {
			// Out-of-order: Mollie fired the subscription-installment webhook
			// before the local invoice for the period was finalized. Persist
			// the observation so invoice finalization drains it; do not
			// silently no-op, do not return an error that retries forever.
			if obsErr := s.upsertMolliePaymentObservation(ctx, tenantID, payment, rawBody); obsErr != nil {
				return eventID, fmt.Errorf("persist mollie observation: %w", obsErr)
			}
			s.logger.WithFields(logging.Fields{
				"mollie_payment_id":      payment.ID,
				"mollie_subscription_id": payment.SubscriptionID,
				"tenant_id":              tenantID,
			}).Info("Mollie subscription payment observed before local invoice; awaiting finalize drain")
			return eventID, nil
		}
		invoiceID = resolvedInvoiceID
		if invoiceID != "" && payment.Amount != nil {
			amountCents, _, amtErr := mollieAmountToCents(payment.Amount.Value, payment.Amount.Currency)
			if amtErr == nil {
				if insertErr := s.insertMollieSubscriptionPayment(ctx, purserdb.New(s.db), tenantID, invoiceID, payment.ID, amountCents, payment.Amount.Currency); insertErr != nil {
					s.logger.WithError(insertErr).WithField("mollie_payment_id", payment.ID).Warn("Failed to insert subscription-installment billing_payment")
				}
			}
		}
		if sub, subErr := s.mollieClient.GetSubscription(ctx, payment.CustomerID, payment.SubscriptionID); subErr == nil && sub.NextPaymentDate != nil {
			if persistErr := purserdb.New(s.db).UpdateMollieNextPaymentDate(ctx, purserdb.UpdateMollieNextPaymentDateParams{
				TenantID: tenantID, NextPaymentDate: sub.NextPaymentDate.String(),
				MollieSubscriptionID: sql.NullString{String: payment.SubscriptionID, Valid: true},
			}); persistErr != nil {
				s.logger.WithError(persistErr).WithField("mollie_subscription_id", payment.SubscriptionID).Warn("Failed to persist next_payment_date")
			}
		}
	}

	if invoiceID == "" {
		invoiceID = referenceID
	}
	if billingPaymentID != "" {
		if _, attachErr := purserdb.New(s.db).AttachMollieBillingPayment(ctx, purserdb.AttachMollieBillingPaymentParams{
			TransactionID: sql.NullString{String: payment.ID, Valid: true}, PaymentID: billingPaymentID,
		}); attachErr != nil {
			return "", fmt.Errorf("attach Mollie payment id to billing payment: %w", attachErr)
		}
	}
	settlement := providerSettlementEvidence{TenantID: tenantID}
	if payment.Amount != nil {
		settlement.AmountCents, settlement.Currency, err = mollieAmountToCents(payment.Amount.Value, payment.Amount.Currency)
		if err != nil {
			return "", err
		}
	}
	var emitPaymentEvent invoicePaymentEventWriter
	if (newStatus == "confirmed" || newStatus == "failed") && payment.Amount != nil {
		emitPaymentEvent = molliePaymentEventWriter(payment.ID, newStatus, settlement)
	}
	if _, err := s.updateInvoicePaymentStatus("mollie", payment.ID, invoiceID, newStatus, emitPaymentEvent, settlement); err != nil {
		return "", err
	}
	if newStatus == "confirmed" && tenantID != "" {
		if rewindErr := s.rewindMollieSettlementCursor(ctx, tenantID, payment); rewindErr != nil {
			return "", rewindErr
		}
	}

	return eventID, nil
}

// startGraceIfMollieSubscriptionEnded starts the grace period when a failed
// installment finds Mollie stopped collecting. Mollie sends no webhook for a
// subscription's own status, so a failed payment is when this is learned.
func (s *Service) startGraceIfMollieSubscriptionEnded(ctx context.Context, tenantID string, payment *mollie.Payment) error {
	sub, err := s.mollieClient.GetSubscription(ctx, payment.CustomerID, payment.SubscriptionID)
	if err != nil {
		return fmt.Errorf("read Mollie subscription after failed payment: %w", err)
	}
	if sub.Status != mollie.SubscriptionStatusCanceled && sub.Status != mollie.SubscriptionStatusSuspended {
		return nil
	}
	_, err = subscriptions.StartMolliePaymentFailureGrace(ctx, s.db, tenantID, payment.SubscriptionID, time.Now())
	return err
}

// mollieFirstPaymentCurrency is the currency a Mollie first payment was
// created in: the currency recorded on its intent, or, for a payment no intent
// names, the currency Mollie reports it was charged in.
func (s *Service) mollieFirstPaymentCurrency(ctx context.Context, tenantID string, payment *mollie.Payment) (string, error) {
	currency, err := purserdb.New(s.db).GetMollieFirstPaymentIntentCurrency(ctx, purserdb.GetMollieFirstPaymentIntentCurrencyParams{
		TenantID: tenantID, ProviderPaymentID: sql.NullString{String: payment.ID, Valid: true},
	})
	if err == nil {
		return strings.ToUpper(strings.TrimSpace(currency)), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("load Mollie first payment intent: %w", err)
	}
	if payment.Amount == nil || strings.TrimSpace(payment.Amount.Currency) == "" {
		return "", fmt.Errorf("mollie first payment %s has no recorded or reported currency", payment.ID)
	}
	return strings.ToUpper(strings.TrimSpace(payment.Amount.Currency)), nil
}

// mollieFirstPaymentIntentStatus is the intent status for a Mollie first
// payment that ended without being paid.
func mollieFirstPaymentIntentStatus(mollieStatus string) string {
	switch mollieStatus {
	case "expired":
		return "expired"
	case "canceled", "cancelled":
		return "cancelled"
	default:
		return "terminal_failed"
	}
}

// molliePaymentEventWriter enqueues payment_succeeded/payment_failed for a
// Mollie payment inside updateInvoicePaymentStatus's transaction, using the
// provider-reported amount the settlement evidence was parsed from.
func molliePaymentEventWriter(molliePaymentID, newStatus string, settlement providerSettlementEvidence) invoicePaymentEventWriter {
	return func(ctx context.Context, tx *sql.Tx, payment resolvedInvoicePayment) error {
		eventType := eventPaymentSucceeded
		if newStatus == "failed" {
			eventType = eventPaymentFailed
		}
		return emitBillingEventsTx(ctx, tx, eventType, payment.TenantID, "payment", molliePaymentID, &ipcpb.BillingEvent{
			PaymentId: molliePaymentID,
			InvoiceId: payment.InvoiceID,
			Amount:    float64(settlement.AmountCents) / float64(intPow10(currencyMinorUnitExponent(settlement.Currency))),
			Currency:  settlement.Currency,
			Provider:  "mollie",
			Status:    newStatus,
		}, payment.Failed)
	}
}

func mollieEventID(resource, id, status string) string {
	return fmt.Sprintf("%s:%s:%s", resource, id, status)
}

func mollieEventIDForPayment(payment *mollie.Payment, status string) string {
	if payment == nil {
		return mollieEventID("payment", "", status)
	}
	parts := []string{"payment", payment.ID, status}
	if payment.AmountRefunded != nil && payment.AmountRefunded.Value != "" {
		parts = append(parts, "refunded", payment.AmountRefunded.Value, strings.ToUpper(payment.AmountRefunded.Currency))
	}
	if payment.AmountChargedBack != nil && payment.AmountChargedBack.Value != "" {
		parts = append(parts, "charged_back", payment.AmountChargedBack.Value, strings.ToUpper(payment.AmountChargedBack.Currency))
	}
	return strings.Join(parts, ":")
}

// upsertMolliePaymentObservation records an out-of-order Mollie subscription
// payment webhook when the local invoice has not been finalized yet. The
// drain at invoice finalization time looks rows up by (tenant_id,
// mollie_subscription_id) and attaches them to the new invoice. The unique
// index on mollie_payment_id collapses concurrent webhook retries to a
// single observation row.
// StripeChargeObject minimally describes a Stripe charge as it appears on
// charge.refunded and charge.dispute.* events. We only consume what the
// reversal pipeline needs.
type StripeChargeObject struct {
	ID             string `json:"id"`
	PaymentIntent  string `json:"payment_intent"`
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
	AmountCaptured int64  `json:"amount_captured"`
	Currency       string `json:"currency"`
	Status         string `json:"status"`
	Refunded       bool   `json:"refunded"`
	DisputeID      string `json:"dispute"`
	BalanceTxn     string `json:"balance_transaction"`
	// PaymentMethodDetails carries the card of a card charge.
	PaymentMethodDetails struct {
		Card *struct {
			Brand    string `json:"brand"`
			Last4    string `json:"last4"`
			ExpMonth int64  `json:"exp_month"`
			ExpYear  int64  `json:"exp_year"`
		} `json:"card"`
	} `json:"payment_method_details"`
	Refunds struct {
		Data []struct {
			ID       string `json:"id"`
			Amount   int64  `json:"amount"`
			Currency string `json:"currency"`
			Reason   string `json:"reason"`
			Status   string `json:"status"`
		} `json:"data"`
	} `json:"refunds"`
}

// StripeDisputeObject is the slim shape we consume from charge.dispute.*
// events. Funds-withdrawn / funds-reinstated transitions tweak the same
// payment_reversals row keyed on the dispute id.
type StripeDisputeObject struct {
	ID       string `json:"id"`
	Charge   string `json:"charge"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	Reason   string `json:"reason"`
	Status   string `json:"status"`
	// BalanceTransactions are the funds this dispute withdrew (negative) and
	// reinstated (positive), in the currency of the Stripe balance.
	BalanceTransactions []struct {
		Amount int64 `json:"amount"`
	} `json:"balance_transactions"`
}

// lostFunds reports a lost dispute whose withdrawals exceed what Stripe
// reinstated. Stripe also closes disputes as won and inquiries as
// warning_closed, and neither leaves the merchant without the money.
func (d *StripeDisputeObject) lostFunds() bool {
	var net int64
	for _, transaction := range d.BalanceTransactions {
		net += transaction.Amount
	}
	return d.Status == "lost" && net < 0
}

// handleStripeChargeRefunded books the succeeded refunds of a refunded
// charge. Charge objects stopped carrying their refunds list in Stripe API
// version 2022-11-15, so the refunds are read from the Refunds API; a list the
// payload still carries is booked when no Stripe client is configured, and for
// a refund the API does not list. Each refund is booked once under its own id,
// so replays and the refund.* events of the same refund move no more money.
func (s *Service) handleStripeChargeRefunded(ctx context.Context, payload StripeWebhookPayload) error {
	var charge StripeChargeObject
	if err := json.Unmarshal(payload.Data.Object, &charge); err != nil {
		return fmt.Errorf("failed to parse charge: %w", err)
	}
	if charge.PaymentIntent == "" {
		// Refund on a charge that was not created through a PaymentIntent.
		// All FrameWorks-side flows use PaymentIntents, so the absence
		// means this is not our charge; do not error.
		s.logger.WithField("charge_id", charge.ID).Debug("Ignoring Stripe charge.refunded without payment_intent")
		return nil
	}
	mapping, scanErr := purserdb.New(s.db).GetStripePaymentMappingByIntent(ctx, sql.NullString{String: charge.PaymentIntent, Valid: true})
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		s.logger.WithError(scanErr).WithField("payment_intent_id", charge.PaymentIntent).Debug("Stripe charge mapping payment lookup failed")
	}
	if scanErr == nil && mapping.TenantID != "" && mapping.PaymentID != "" {
		if mapErr := s.upsertProviderPaymentObject(ctx, providerPaymentObjectInput{
			provider:         "stripe",
			objectType:       "charge",
			providerObjectID: charge.ID,
			tenantID:         mapping.TenantID,
			localRefType:     "payment",
			localRefID:       mapping.PaymentID,
			metadata: map[string]any{
				"payment_intent_id": charge.PaymentIntent,
			},
		}); mapErr != nil {
			s.logger.WithError(mapErr).WithField("charge_id", charge.ID).Warn("Failed to record Stripe charge mapping")
		}
	}

	var refunds []StripeRefundObject
	listed := map[string]bool{}
	if s.stripeClient != nil && charge.ID != "" {
		apiRefunds, err := s.stripeClient.ListChargeRefunds(ctx, charge.ID)
		if err != nil {
			return err
		}
		for _, r := range apiRefunds {
			listed[r.ID] = true
			refunds = append(refunds, StripeRefundObject{ID: r.ID, Charge: charge.ID, PaymentIntent: r.PaymentIntentID,
				Amount: r.Amount, Currency: r.Currency, Status: r.Status, Reason: r.Reason})
		}
	}
	for _, r := range charge.Refunds.Data {
		if !listed[r.ID] {
			refunds = append(refunds, StripeRefundObject{ID: r.ID, Charge: charge.ID, Amount: r.Amount,
				Currency: r.Currency, Status: r.Status, Reason: r.Reason})
		}
	}
	for _, r := range refunds {
		if r.Status != "succeeded" {
			// Pending refunds have not moved money; refund.updated books them
			// once they succeed, and refund.failed handles a failure.
			continue
		}
		if r.PaymentIntent == "" {
			r.PaymentIntent = charge.PaymentIntent
		}
		if err := s.bookStripeRefund(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// bookStripeRefund applies a succeeded Stripe refund to the payment or top-up
// it returns, once per refund id. A refund that failed before it was booked
// left a failed row, so booking it moves no money.
func (s *Service) bookStripeRefund(ctx context.Context, r StripeRefundObject) error {
	if r.ID == "" || r.Amount <= 0 {
		return nil
	}
	applied, err := s.applyProviderReversal(ctx, providerReversalInput{
		provider:           "stripe",
		reversalType:       "refund",
		providerReversalID: r.ID,
		providerChargeID:   r.Charge,
		providerPaymentID:  r.PaymentIntent,
		amountCents:        r.Amount,
		currency:           strings.ToUpper(r.Currency),
		reason:             r.Reason,
	})
	if err != nil {
		return err
	}
	if !applied {
		s.logger.WithFields(logging.Fields{
			"refund_id":   r.ID,
			"payment_int": r.PaymentIntent,
		}).Debug("Refund notification requires no invoice or top-up reversal")
	}
	return nil
}

// StripeRefundObject is the slim shape consumed from refund.* and
// charge.refund.updated events.
type StripeRefundObject struct {
	ID            string `json:"id"`
	Charge        string `json:"charge"`
	PaymentIntent string `json:"payment_intent"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	FailureReason string `json:"failure_reason"`
}

// handleStripeRefundEvent handles refund.created, refund.updated,
// refund.failed and charge.refund.updated. A succeeded refund is booked once
// under its id. A failed or canceled refund returns the money to the merchant
// balance, so whatever the refund booked is undone once and the reversal ends
// failed and flagged, with a refund_failed operator anomaly. Stripe does not
// order its events: a refund that fails before Purser booked it records a
// failed row, so its succeeded delivery moves no money. Pending refunds carry
// nothing to apply yet.
func (s *Service) handleStripeRefundEvent(ctx context.Context, payload StripeWebhookPayload) error {
	var refund StripeRefundObject
	if err := json.Unmarshal(payload.Data.Object, &refund); err != nil {
		return fmt.Errorf("failed to parse refund: %w", err)
	}
	failed := refund.Status == "failed" || refund.Status == "canceled"
	if !failed && refund.Status != "succeeded" {
		return nil
	}
	if refund.ID == "" {
		return fmt.Errorf("%s refund has no id", refund.Status)
	}
	if refund.PaymentIntent == "" && refund.Charge != "" {
		mapped, err := purserdb.New(s.db).GetStripePaymentIntentForCharge(ctx, refund.Charge)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("look up the charge of refund %s: %w", refund.ID, err)
		}
		refund.PaymentIntent = mapped
	}
	if refund.PaymentIntent == "" {
		// Every FrameWorks charge is created through a PaymentIntent, as in
		// handleStripeChargeRefunded; a refund of anything else is not ours.
		s.logger.WithFields(logging.Fields{"refund_id": refund.ID, "status": refund.Status}).Debug("Ignoring Stripe refund without a FrameWorks payment")
		return nil
	}
	if !failed {
		return s.bookStripeRefund(ctx, refund)
	}
	reason := refund.FailureReason
	if reason == "" {
		reason = refund.Status
	}
	return s.returnProviderReversal(ctx, providerReversalInput{
		provider:           "stripe",
		reversalType:       "refund",
		providerReversalID: refund.ID,
		providerChargeID:   refund.Charge,
		providerPaymentID:  refund.PaymentIntent,
		amountCents:        refund.Amount,
		currency:           refund.Currency,
		reason:             reason,
	}, refundFailed)
}

// handleStripeChargeDispute applies dispute money movement to the reversal
// ledger. charge.dispute.funds_withdrawn is the cash-out event; we treat the
// creation event as informational, the funds_withdrawn as the reversal,
// and funds_reinstated as a won dispute that undoes the reversal once and
// flags it for operators. Stripe does not order its events, so a closed event
// that shows lost funds also applies the reversal, once per dispute.
func (s *Service) handleStripeChargeDispute(payload StripeWebhookPayload) error {
	var dispute StripeDisputeObject
	if err := json.Unmarshal(payload.Data.Object, &dispute); err != nil {
		return fmt.Errorf("failed to parse dispute: %w", err)
	}
	if dispute.Charge == "" {
		return nil
	}
	ctx := context.Background()
	// Look up the original Stripe charge to find the payment_intent (and
	// thus our local billing_payments row). The dispute event itself does
	// not always carry payment_intent directly; provider_payment_objects
	// would be used if populated, otherwise we fall back to the charge id.
	providerPaymentID, scanErr := purserdb.New(s.db).GetStripePaymentIntentForCharge(ctx, dispute.Charge)
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		s.logger.WithError(scanErr).WithField("charge_id", dispute.Charge).Debug("provider_payment_objects lookup failed for dispute")
	}
	if providerPaymentID == "" {
		return fmt.Errorf("dispute %s references unmapped charge %s: %w", dispute.ID, dispute.Charge, errWebhookMissingLocalReference)
	}

	switch payload.Type {
	case "charge.dispute.created":
		// Informational: persist a pending reversal row but do not move
		// money until funds_withdrawn.
		err := purserdb.New(s.db).InsertPendingStripeDispute(ctx, purserdb.InsertPendingStripeDisputeParams{
			DisputeID: dispute.ID, ChargeID: sql.NullString{String: dispute.Charge, Valid: true},
			AmountCents: dispute.Amount, Currency: strings.ToUpper(dispute.Currency),
			Reason:          sql.NullString{String: dispute.Reason, Valid: dispute.Reason != ""},
			PaymentIntentID: sql.NullString{String: providerPaymentID, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("record dispute creation: %w", err)
		}
		return nil
	case "charge.dispute.funds_withdrawn", "charge.dispute.closed":
		if payload.Type == "charge.dispute.closed" && !dispute.lostFunds() {
			s.logger.WithFields(logging.Fields{
				"dispute_id": dispute.ID,
				"status":     dispute.Status,
			}).Info("Closed Stripe dispute shows no lost funds; no reversal applied")
			return nil
		}
		applied, applyErr := s.applyProviderReversal(ctx, providerReversalInput{
			provider:           "stripe",
			reversalType:       "dispute",
			providerReversalID: dispute.ID,
			providerChargeID:   dispute.Charge,
			providerPaymentID:  providerPaymentID,
			amountCents:        dispute.Amount,
			currency:           strings.ToUpper(dispute.Currency),
			reason:             dispute.Reason,
		})
		if applyErr != nil {
			return applyErr
		}
		_ = applied
		return nil
	case "charge.dispute.funds_reinstated":
		if err := purserdb.New(s.db).WakeRefundSettlementOwner(ctx, purserdb.WakeRefundSettlementOwnerParams{Provider: "stripe", PaymentID: providerPaymentID}); err != nil {
			return err
		}
		return s.reinstateProviderReversal(ctx, providerReversalInput{
			provider:           "stripe",
			reversalType:       "dispute",
			providerReversalID: dispute.ID,
			providerChargeID:   dispute.Charge,
			providerPaymentID:  providerPaymentID,
			amountCents:        dispute.Amount,
			currency:           dispute.Currency,
			reason:             dispute.Reason,
		})
	default:
		return nil
	}
}

// providerReversalInput is the normalized input the central reversal helper
// accepts. Stripe refund, Stripe dispute funds_withdrawn, Mollie refund, and
// Mollie chargeback all map onto this shape.
type providerReversalInput struct {
	provider           string
	reversalType       string
	providerReversalID string
	providerChargeID   string
	providerPaymentID  string // Stripe PaymentIntent id or Mollie payment id
	amountCents        int64
	// mollieTotal means amountCents is everything Mollie has returned of this
	// reversalType on the payment. Only the part not recorded yet is applied.
	mollieTotal bool
	currency    string
	reason      string
}

// applyProviderReversal writes the reversal ledger row, credits the
// originating billing_payments.reversed_amount_cents, and reopens the
// invoice if net confirmed payments are now below the invoice amount.
// Returns (applied, error) — applied=false means we found an existing
// terminal reversal row (replay) or a Mollie total that is fully recorded.
func (s *Service) applyProviderReversal(parentCtx context.Context, in providerReversalInput) (bool, error) {
	if in.providerReversalID == "" || in.amountCents <= 0 {
		return false, fmt.Errorf("invalid provider reversal input")
	}
	// Providers report ISO currency codes in either case; the reversal
	// ledger stores the uppercase form.
	in.currency = strings.ToUpper(strings.TrimSpace(in.currency))
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancel()

	applied := false
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		applied = false
		queries := purserdb.New(tx)
		target, err := lockReversalTarget(ctx, queries, in)
		if errors.Is(err, errReversalOwnedBySettlement) {
			return nil
		}
		if err != nil {
			return err
		}
		paymentID, invoiceID, tenantID := target.paymentID, target.invoiceID, target.tenantID
		pendingTopupID, topup, paymentFX := target.pendingTopupID, target.topup, target.paymentFX

		// The payment or top-up row lock keeps the recorded total current until
		// this transaction ends. reversal is a copy, so every attempt starts from
		// Mollie's total.
		reversal := in
		if in.mollieTotal {
			recordedCents, recordedErr := queries.GetMollieAppliedReversalCents(ctx, purserdb.GetMollieAppliedReversalCentsParams{
				TenantID: tenantID, ReversalType: in.reversalType,
				PaymentID: optionalSQLString(paymentID), PendingTopupID: pendingTopupID,
			})
			if recordedErr != nil {
				return fmt.Errorf("load recorded Mollie %s total of %s: %w", in.reversalType, in.providerPaymentID, recordedErr)
			}
			if in.amountCents <= recordedCents {
				return nil
			}
			reversal.amountCents = in.amountCents - recordedCents
		}

		prior, err := queries.GetPriorReversalTotals(ctx, purserdb.GetPriorReversalTotalsParams{
			Provider: in.provider, ProviderReversalID: in.providerReversalID,
			PaymentID: optionalSQLString(paymentID), PendingTopupID: pendingTopupID,
		})
		if err != nil {
			return fmt.Errorf("load earlier reversals of %s: %w", in.providerPaymentID, err)
		}
		// The payment or top-up row stores how much of it is reversed now; a won
		// dispute takes its amount back out. A reversal never takes more than
		// the rest of the payment: the part that fits is recorded and the
		// reversal is flagged for operators, as is any reversal of a payment a
		// won dispute returned before.
		var flagReasons []string
		if remaining := max(paymentFX.OriginalMinor-target.reversedCents, 0); reversal.amountCents > remaining {
			s.logger.WithFields(logging.Fields{
				"tenant_id":            tenantID,
				"provider_reversal_id": in.providerReversalID,
				"provider_amount":      reversal.amountCents,
				"recorded_amount":      remaining,
				"currency":             in.currency,
			}).Warn("Provider reversal exceeds what remains of the payment; recording the remainder for operator review")
			reversal.amountCents = remaining
			flagReasons = append(flagReasons, "exceeds_payment")
		}
		if prior.Reinstated {
			flagReasons = append(flagReasons, "after_won_dispute")
		}
		// The reversal takes the reversed share of the EUR amount the payment
		// recorded, at the payment's rate, so refunds that together return the
		// whole payment return exactly the EUR it credited or settled, whatever
		// the rate is today. Rows reversed by hand before the stored total
		// counted them can make the ledger sum disagree with it; the earlier
		// parts are bounded so the recorded part always fits.
		priorOriginal := min(prior.OriginalCents, paymentFX.OriginalMinor-reversal.amountCents)
		reversalFX, err := paymentFX.Part(reversal.amountCents, priorOriginal, min(prior.EurCents, paymentFX.EURMinor))
		if err != nil {
			return fmt.Errorf("apportion reversal %s: %w", in.providerReversalID, err)
		}

		// Idempotent reversal-ledger insert. A pending dispute observation may
		// transition to succeeded when the money-moving provider event arrives;
		// already-succeeded rows return no id and are treated as replays.
		reversalID, err := queries.UpsertSucceededPaymentReversal(ctx, purserdb.UpsertSucceededPaymentReversalParams{
			TenantID: tenantID, PaymentID: optionalSQLString(paymentID), PendingTopupID: pendingTopupID,
			InvoiceID: optionalSQLString(invoiceID), Provider: in.provider, ReversalType: in.reversalType,
			ProviderReversalID: in.providerReversalID, ProviderChargeID: optionalSQLString(in.providerChargeID),
			AmountCents: reversal.amountCents, Currency: in.currency, Reason: optionalSQLString(in.reason),
			EurAmountCents: reversalFX.EURMinor, FxUnitsPerEur: reversalFX.UnitsText(),
			FxSource: reversalFX.Source, FxReferenceDate: reversalFX.ReferenceDate,
		})
		if errors.Is(err, sql.ErrNoRows) {
			// Replay: row already existed, nothing more to do.
			return nil
		}
		if err != nil {
			return fmt.Errorf("insert reversal: %w", err)
		}

		if len(flagReasons) > 0 {
			if err := queries.MarkPaymentReversalForReview(ctx, reversalID); err != nil {
				return fmt.Errorf("flag reversal for operator review: %w", err)
			}
			for _, reason := range flagReasons {
				s.countFlaggedReversal(reason)
			}
		}
		if reversal.amountCents == 0 {
			applied = true
			return nil
		}

		// Apply money movement based on which side the reversal hits.
		if paymentID != "" && invoiceID != "" {
			if err := applyInvoicePaymentReversalTx(ctx, tx, paymentID, invoiceID, reversal.amountCents, in.currency); err != nil {
				return err
			}
			// Operator credit clawback: marketplace cluster lines on this
			// invoice need a reverses_ledger_id row pointing at the original
			// accrual. The clawback runs in the same transaction as the
			// invoice-side reversal so the ledger never disagrees with the
			// invoice state.
			if err := applyOperatorCreditClawbackTx(ctx, tx, invoiceID, reversalID, reversalFX.EURMinor); err != nil {
				return err
			}
		}
		if pendingTopupID.Valid && tenantID != "" {
			if err := s.applyPrepaidTopupReversalTx(ctx, tx, topup, reversalID, reversal, reversalFX.EURMinor); err != nil {
				return err
			}
		}

		applied = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// applyInvoicePaymentReversalTx credits reversed_amount_cents on the
// originating billing_payments row, denormalizes the invoice's
// reversed_paid_cents, and reopens the invoice (status pending,
// reopened_at = NOW(), paid_at preserved) if net confirmed payments now
// fall below the invoice amount.
func applyInvoicePaymentReversalTx(ctx context.Context, tx *sql.Tx, paymentID, invoiceID string, amountCents int64, currency string) error {
	queries := purserdb.New(tx)
	if err := queries.AddBillingPaymentReversedAmount(ctx, purserdb.AddBillingPaymentReversedAmountParams{
		AmountCents: amountCents, PaymentID: paymentID,
	}); err != nil {
		return fmt.Errorf("credit reversed_amount_cents: %w", err)
	}
	if err := queries.AddBillingInvoiceReversedAmount(ctx, purserdb.AddBillingInvoiceReversedAmountParams{
		AmountCents: amountCents, InvoiceID: invoiceID,
	}); err != nil {
		return fmt.Errorf("credit invoice reversed_paid_cents: %w", err)
	}
	// Reopen if net confirmed payments now fall below the invoice amount.
	// paid_at is preserved as the first-paid timestamp; reopened_at records
	// the most recent transition out of paid.
	_, err := queries.ReopenUnderpaidBillingInvoice(ctx, purserdb.ReopenUnderpaidBillingInvoiceParams{
		InvoiceID: invoiceID, Currency: currency,
	})
	if err != nil {
		return fmt.Errorf("reopen invoice on reversal: %w", err)
	}
	return nil
}

// applyOperatorCreditClawbackTx writes one clawback per reversal/accrual pair,
// prorated by the reversed EUR amount over the EUR invoice total, a ratio of at
// most 1. The link table makes replay idempotent while preserving every ledger
// row that affects payout reporting.
func applyOperatorCreditClawbackTx(ctx context.Context, tx *sql.Tx, invoiceID, reversalID string, reversedCents int64) error {
	if invoiceID == "" || reversedCents <= 0 {
		return nil
	}
	// Read invoice total in cents (NUMERIC(10,2) → bigint via × 100).
	queries := purserdb.New(tx)
	invoiceCents, err := queries.GetBillingInvoiceAmountCents(ctx, invoiceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read invoice amount for clawback: %w", err)
	}
	if invoiceCents <= 0 {
		return nil
	}
	reversedCents = min(reversedCents, invoiceCents)
	accruals, err := queries.ListOperatorAccrualsForInvoice(ctx, invoiceID)
	if err != nil {
		return fmt.Errorf("list operator accruals: %w", err)
	}
	if len(accruals) == 0 {
		return nil
	}
	// Proration factor: reversedCents / invoiceCents. We compute each
	// clawback in cents by (accrual.x * reversedCents / invoiceCents)
	// using integer math so totals stay exact for typical refunds.
	var linkedClawbackID string
	for _, accrual := range accruals {
		clawGross := (accrual.GrossCents * reversedCents) / invoiceCents
		clawFee := (accrual.PlatformFeeCents * reversedCents) / invoiceCents
		clawPayable := (accrual.PayableCents * reversedCents) / invoiceCents
		if clawGross == 0 && clawFee == 0 && clawPayable == 0 {
			continue
		}
		clawbackID, err := queries.UpsertOperatorCreditClawback(ctx, purserdb.UpsertOperatorCreditClawbackParams{
			PaymentReversalID: reversalID, AccrualLedgerID: accrual.ID,
			GrossCents: clawGross, FeeCents: clawFee, PayableCents: clawPayable,
		})
		if err != nil {
			return fmt.Errorf("insert clawback for accrual %s: %w", accrual.ID, err)
		}
		if linkedClawbackID == "" {
			linkedClawbackID = clawbackID
		}
		// Mark the original accrual clawed_back if the signed clawback fully
		// covers the signed payable amount; otherwise leave at its current state.
		if absCents(clawPayable) >= absCents(accrual.PayableCents) {
			if err := queries.MarkOperatorAccrualClawedBack(ctx, accrual.ID); err != nil {
				return fmt.Errorf("mark accrual clawed_back: %w", err)
			}
		}
	}
	if linkedClawbackID != "" {
		if err := queries.LinkPaymentReversalToOperatorCredit(ctx, purserdb.LinkPaymentReversalToOperatorCreditParams{
			OperatorCreditLedgerID: linkedClawbackID, PaymentReversalID: reversalID,
		}); err != nil {
			return fmt.Errorf("link reversal to clawback ledger row: %w", err)
		}
	}
	return nil
}

func absCents(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// applyPrepaidTopupReversalTx applies a refund or chargeback of a prepaid
// top-up. Balance movement follows the top-up's credit transaction: an
// uncredited top-up (held for review, awaiting settlement) records the refunded
// amount and, once the full amount is returned, closes its review holds without
// touching any balance. A credited top-up is debited debitEURCents, the
// reversed share of the EUR the top-up credited, from the EUR balance; a debit
// that would drop the balance below zero or a completed status without a
// credit transaction flags the reversal for operator review.
func (s *Service) applyPrepaidTopupReversalTx(ctx context.Context, tx *sql.Tx, topup purserdb.GetPendingTopupForReversalRow, reversalID string, in providerReversalInput, debitEURCents int64) error {
	queries := purserdb.New(tx)
	reversalUUID, err := uuid.Parse(reversalID)
	if err != nil {
		return fmt.Errorf("parse reversal id: %w", err)
	}
	fields := logging.Fields{
		"tenant_id":    topup.TenantID,
		"topup_id":     topup.TopupID,
		"reversal_id":  reversalID,
		"amount_cents": in.amountCents,
		"currency":     in.currency,
	}
	flagForReview := func(message string) error {
		if markErr := queries.MarkPaymentReversalForReview(ctx, reversalUUID.String()); markErr != nil {
			return fmt.Errorf("flag reversal for operator review: %w", markErr)
		}
		s.logger.WithFields(fields).Warn(message)
		return nil
	}

	refunded, err := queries.AddPendingTopupRefundedAmount(ctx, purserdb.AddPendingTopupRefundedAmountParams{
		AmountCents: in.amountCents, TopupID: topup.TopupID,
	})
	if err != nil {
		return fmt.Errorf("credit pending_topups refunded_amount_cents: %w", err)
	}

	credited, err := queries.GetPendingTopupCreditState(ctx, purserdb.GetPendingTopupCreditStateParams{
		TenantID: topup.TenantID, TopupID: topup.TopupID,
	})
	if err != nil {
		return fmt.Errorf("read top-up credit state: %w", err)
	}
	if credited != (topup.Status == "completed") {
		fields["topup_status"] = topup.Status
		fields["credited"] = credited
		if err = flagForReview("Top-up status disagrees with its credit transaction; reversal flagged for operator review"); err != nil {
			return err
		}
	}

	if !credited {
		if refunded.RefundedAmountCents >= refunded.AmountCents {
			if _, err = queries.ResolvePendingTopupReviewHolds(ctx, purserdb.ResolvePendingTopupReviewHoldsParams{
				TenantID: topup.TenantID, TopupID: topup.TopupID,
				EvidenceRef: sql.NullString{String: "payment_reversal:" + in.providerReversalID, Valid: true},
			}); err != nil {
				return fmt.Errorf("resolve top-up review holds: %w", err)
			}
		}
		return nil
	}

	if topup.NetEurCents.Valid {
		if !topup.TaxDocumentID.Valid {
			return fmt.Errorf("credited taxed advance has no source invoice")
		}
		// A provider that returned an earlier reversal of this top-up had the
		// advance issued again; the credit goes to the newest advance invoice
		// with room for it, so the original is never credited twice.
		source := topup.TaxDocumentID.UUID.String()
		newest, sourceErr := queries.GetPrepaidAdvanceCreditSource(ctx, purserdb.GetPrepaidAdvanceCreditSourceParams{TenantID: topup.TenantID, OriginalInvoiceID: source, TopupID: topup.TopupID, AmountCents: in.amountCents})
		switch {
		case sourceErr == nil:
			source = newest
		case !errors.Is(sourceErr, sql.ErrNoRows):
			return fmt.Errorf("find the advance invoice to credit: %w", sourceErr)
		}
		note, noteErr := queries.InsertPrepaidAdvanceRefundCreditNote(ctx, purserdb.InsertPrepaidAdvanceRefundCreditNoteParams{TenantID: topup.TenantID, InvoiceID: source, ReversalID: reversalID, AmountCents: in.amountCents, Currency: in.currency, ProviderReversalID: in.providerReversalID})
		if noteErr != nil {
			return fmt.Errorf("issue original-tax advance refund credit note: %w", noteErr)
		}
		debitEURCents = note.NetEurCents
		revoked, revokeErr := queries.RevokePrepaidAdvanceFundingLot(ctx, purserdb.RevokePrepaidAdvanceFundingLotParams{TenantID: topup.TenantID, InvoiceID: source, NetEurCents: note.NetEurCents, VatEurCents: note.VatEurCents})
		if revokeErr != nil {
			return revokeErr
		}
		if revoked != 1 {
			return fmt.Errorf("refunded taxed advance has no unique funding lot")
		}
	}
	fields["debit_eur_cents"] = debitEURCents
	currentBalance, err := queries.GetX402CurrentBalance(ctx, purserdb.GetX402CurrentBalanceParams{
		TenantID: topup.TenantID, Currency: billing.LedgerCurrency,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read prepaid balance: %w", err)
	}
	willGoNegative := currentBalance < debitEURCents

	// Idempotent on (tenant_id, reference_type, reference_id) where
	// reference_id is the reversal row id.
	if err = queries.InsertPrepaidTopupReversalTransaction(ctx, purserdb.InsertPrepaidTopupReversalTransactionParams{
		TenantID: topup.TenantID, AmountCents: debitEURCents, Currency: billing.LedgerCurrency,
		Description: sql.NullString{String: fmt.Sprintf("Refund/chargeback %s", in.reason), Valid: true},
		ReversalID:  reversalUUID.String(), Reason: optionalSQLString(in.reason),
	}); err != nil {
		return fmt.Errorf("insert reversal balance_transaction: %w", err)
	}

	debited, err := queries.SubtractPrepaidBalance(ctx, purserdb.SubtractPrepaidBalanceParams{
		AmountCents: debitEURCents, TenantID: topup.TenantID, Currency: billing.LedgerCurrency,
	})
	if err != nil {
		return fmt.Errorf("debit prepaid balance: %w", err)
	}
	if debited != 1 {
		return fmt.Errorf("debit prepaid balance: credited top-up %s has no %s balance row", topup.TopupID, billing.LedgerCurrency)
	}

	if willGoNegative {
		return flagForReview("Prepaid balance reversal would go negative; flagged for operator review")
	}
	return nil
}

func optionalSQLString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

type providerPaymentObjectInput struct {
	provider         string
	objectType       string
	providerObjectID string
	tenantID         string
	localRefType     string
	localRefID       string
	intentID         string
	metadata         map[string]any
}

func (s *Service) upsertProviderPaymentObject(ctx context.Context, in providerPaymentObjectInput) error {
	if s.db == nil {
		return fmt.Errorf("db not initialized")
	}
	if in.provider == "" || in.objectType == "" || in.providerObjectID == "" {
		return fmt.Errorf("missing provider object identity")
	}
	metadata := []byte(`{}`)
	if in.metadata != nil {
		b, err := json.Marshal(in.metadata)
		if err != nil {
			return fmt.Errorf("marshal provider object metadata: %w", err)
		}
		metadata = b
	}
	validUUID := func(value string) sql.NullString {
		if _, err := uuid.Parse(value); err != nil {
			return sql.NullString{}
		}
		return sql.NullString{String: value, Valid: true}
	}
	err := purserdb.New(s.db).UpsertProviderPaymentObject(ctx, purserdb.UpsertProviderPaymentObjectParams{
		Provider: in.provider, ObjectType: in.objectType, ProviderObjectID: in.providerObjectID,
		TenantID: validUUID(in.tenantID), LocalReferenceType: optionalSQLString(in.localRefType),
		LocalReferenceID: validUUID(in.localRefID), IntentID: validUUID(in.intentID), Metadata: metadata,
	})
	if err != nil {
		return fmt.Errorf("upsert provider payment object: %w", err)
	}
	return nil
}

// applyMolliePaymentReversalsIfAny reconciles Mollie's cumulative refunded /
// charged-back totals. applyProviderReversal applies only the part of a total
// that is not recorded yet.
func (s *Service) applyMolliePaymentReversalsIfAny(ctx context.Context, payment *mollie.Payment) (bool, error) {
	if payment == nil {
		return false, nil
	}
	applied := false
	if s.mollieClient != nil && payment.Links.Refunds != nil {
		didApply, err := s.applyMollieRefunds(ctx, payment)
		if err != nil {
			return applied, err
		}
		applied = didApply
	} else if payment.AmountRefunded != nil {
		cents, _, err := mollieAmountToCents(payment.AmountRefunded.Value, payment.AmountRefunded.Currency)
		if err != nil {
			return applied, err
		}
		if cents > 0 {
			didApply, applyErr := s.applyProviderReversal(ctx, providerReversalInput{
				provider:           "mollie",
				reversalType:       "refund",
				providerReversalID: fmt.Sprintf("mollie-refund:%s:%d", payment.ID, cents),
				providerChargeID:   payment.ID,
				providerPaymentID:  payment.ID,
				amountCents:        cents,
				mollieTotal:        true,
				currency:           strings.ToUpper(payment.AmountRefunded.Currency),
				reason:             "refund",
			})
			if applyErr != nil {
				return applied, applyErr
			}
			if didApply {
				applied = true
			}
		}
	}
	if payment.AmountChargedBack != nil {
		cents, _, err := mollieAmountToCents(payment.AmountChargedBack.Value, payment.AmountChargedBack.Currency)
		if err != nil {
			return applied, err
		}
		if cents > 0 {
			didApply, applyErr := s.applyProviderReversal(ctx, providerReversalInput{
				provider:           "mollie",
				reversalType:       "chargeback",
				providerReversalID: fmt.Sprintf("mollie-chargeback:%s:%d", payment.ID, cents),
				providerChargeID:   payment.ID,
				providerPaymentID:  payment.ID,
				amountCents:        cents,
				mollieTotal:        true,
				currency:           strings.ToUpper(payment.AmountChargedBack.Currency),
				reason:             "chargeback",
			})
			if applyErr != nil {
				return applied, applyErr
			}
			if didApply {
				applied = true
			}
		}
	}
	return applied, nil
}

// applyMollieRefunds reconciles a payment's refunds from Mollie's refund list,
// where each refund has its own ID and status. A failed or canceled refund
// never paid the customer: it is returned like a failed Stripe refund, undoing
// what it booked and opening a refund_failed anomaly. The other refunds, oldest
// first, are recorded under their own IDs, each applying the part of the
// running total of live refunds not recorded yet, so a refund an operator
// recorded earlier, or one counted in an earlier total, is not applied twice.
// Failures are returned first, so the recorded total drops before the live
// refunds are compared with it.
func (s *Service) applyMollieRefunds(ctx context.Context, payment *mollie.Payment) (bool, error) {
	refunds, err := s.mollieClient.ListPaymentRefunds(ctx, payment.ID)
	if err != nil {
		return false, err
	}
	failed := func(status string) bool { return status == "failed" || status == "canceled" }
	for _, refund := range refunds {
		if !failed(refund.Status) || refund.AmountMinor <= 0 {
			continue
		}
		if err := s.returnProviderReversal(ctx, providerReversalInput{
			provider: "mollie", reversalType: "refund", providerReversalID: refund.ID,
			providerChargeID: payment.ID, providerPaymentID: payment.ID,
			amountCents: refund.AmountMinor, currency: refund.Currency, reason: refund.Status,
		}, refundFailed); err != nil {
			return false, err
		}
	}
	applied := false
	var running int64
	for _, refund := range refunds {
		if failed(refund.Status) || refund.AmountMinor <= 0 {
			continue
		}
		running += refund.AmountMinor
		didApply, applyErr := s.applyProviderReversal(ctx, providerReversalInput{
			provider: "mollie", reversalType: "refund", providerReversalID: refund.ID,
			providerChargeID: payment.ID, providerPaymentID: payment.ID,
			amountCents: running, mollieTotal: true, currency: refund.Currency, reason: "refund",
		})
		if applyErr != nil {
			return applied, applyErr
		}
		applied = applied || didApply
	}
	return applied, nil
}

func (s *Service) upsertMolliePaymentObservation(ctx context.Context, tenantID string, payment *mollie.Payment, rawBody []byte) error {
	if tenantID == "" {
		return fmt.Errorf("missing tenant_id for Mollie payment observation")
	}
	if payment == nil || payment.ID == "" {
		return fmt.Errorf("missing Mollie payment for observation")
	}
	if payment.Amount == nil {
		return fmt.Errorf("missing Mollie payment amount for observation")
	}
	amountCents, _, err := mollieAmountToCents(payment.Amount.Value, payment.Amount.Currency)
	if err != nil {
		return err
	}
	var paidAt *time.Time
	if payment.PaidAt != nil {
		t := *payment.PaidAt
		paidAt = &t
	}
	paidAtValue := sql.NullTime{}
	if paidAt != nil {
		paidAtValue = sql.NullTime{Time: *paidAt, Valid: true}
	}
	return purserdb.New(s.db).UpsertMolliePaymentObservation(ctx, purserdb.UpsertMolliePaymentObservationParams{
		TenantID: tenantID, MolliePaymentID: payment.ID,
		MollieSubscriptionID: optionalSQLString(payment.SubscriptionID), MollieMandateID: optionalSQLString(payment.MandateID),
		SequenceType: optionalSQLString(string(payment.SequenceType)), Status: strings.ToLower(payment.Status),
		AmountCents: amountCents, Currency: payment.Amount.Currency, PaidAt: paidAtValue, RawPayload: rawBody,
	})
}

// drainMolliePaymentObservationsForInvoice attaches any unresolved Mollie
// subscription payment observations that belong to the given invoice's
// tenant and subscription, inserting billing_payments rows and routing them
// through the partial-payment-aware settlement helper. Called after invoice
// finalization commits so the newly-finalized invoice can consume observations
// the webhook handler parked earlier.
func (s *Service) drainMolliePaymentObservationsForInvoice(ctx context.Context, invoiceID string) error {
	if s.db == nil || invoiceID == "" {
		return nil
	}
	queries := purserdb.New(s.db)
	invoice, err := queries.GetMollieObservationDrainInvoice(ctx, invoiceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup invoice for observation drain: %w", err)
	}
	if invoice.MollieSubscriptionID == "" {
		return nil
	}

	observations, err := queries.ListMolliePaymentObservationsForInvoice(ctx, purserdb.ListMolliePaymentObservationsForInvoiceParams{
		TenantID: invoice.TenantID, MollieSubscriptionID: optionalSQLString(invoice.MollieSubscriptionID),
		PeriodStart: invoice.PeriodStart, PeriodEnd: invoice.PeriodEnd,
	})
	if err != nil {
		return fmt.Errorf("list mollie observations: %w", err)
	}

	for _, observation := range observations {
		mapped, ok := mapMolliePaymentStatus(observation.Status)
		if !ok {
			continue
		}
		if observation.Currency != invoice.Currency {
			// Currency mismatch: refuse to settle against this invoice.
			// The observation stays unresolved for operator review rather
			// than being silently dropped.
			s.logger.WithFields(logging.Fields{
				"mollie_payment_id": observation.MolliePaymentID,
				"invoice_id":        invoiceID,
				"observed_currency": observation.Currency,
				"invoice_currency":  invoice.Currency,
			}).Warn("Mollie observation currency does not match invoice; leaving unresolved")
			continue
		}
		if insertErr := s.insertMollieSubscriptionPayment(ctx, queries, invoice.TenantID, invoiceID, observation.MolliePaymentID, observation.AmountCents, observation.Currency); insertErr != nil {
			return fmt.Errorf("insert drained mollie payment %s: %w", observation.MolliePaymentID, insertErr)
		}
		if _, settleErr := s.updateInvoicePaymentStatus("mollie", observation.MolliePaymentID, invoiceID, mapped, nil, providerSettlementEvidence{
			TenantID: invoice.TenantID, AmountCents: observation.AmountCents, Currency: observation.Currency,
		}); settleErr != nil {
			return fmt.Errorf("settle drained mollie payment %s: %w", observation.MolliePaymentID, settleErr)
		}
		if resErr := queries.ResolveMolliePaymentObservation(ctx, purserdb.ResolveMolliePaymentObservationParams{
			InvoiceID: invoiceID, MolliePaymentID: observation.MolliePaymentID,
		}); resErr != nil {
			return fmt.Errorf("mark mollie observation resolved %s: %w", observation.MolliePaymentID, resErr)
		}
	}
	return nil
}

// insertMollieSubscriptionPayment records a subscription installment against
// its invoice with its share of the invoice's EUR amount.
func (s *Service) insertMollieSubscriptionPayment(ctx context.Context, queries *purserdb.Queries, tenantID, invoiceID, molliePaymentID string, amountCents int64, currency string) error {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	record, err := InvoicePaymentFX(ctx, s.db, tenantID, invoiceID, currency, amountCents)
	if err != nil {
		return err
	}
	return queries.InsertMollieSubscriptionPayment(ctx, purserdb.InsertMollieSubscriptionPaymentParams{
		InvoiceID: invoiceID, Amount: centsToDecimalString(amountCents, currency), Currency: currency,
		TransactionID:       optionalSQLString(molliePaymentID),
		OriginalAmountCents: record.OriginalMinor, EurAmountCents: record.EURMinor,
		FxUnitsPerEur: record.UnitsText(), FxSource: record.Source, FxReferenceDate: record.ReferenceDate,
	})
}

// resolveMollieSubscriptionInvoice finds the local invoice that the given
// Mollie subscription installment payment should reconcile against. It
// matches by tenant + period containing payment.CreatedAt. Only payable
// invoices are returned; draft/manual_review invoices must not consume a real
// payment webhook before they can be finalized.
func (s *Service) resolveMollieSubscriptionInvoice(ctx context.Context, mollieSubscriptionID string, payment *mollie.Payment) (string, error) {
	if payment == nil || payment.CreatedAt == nil {
		return "", nil
	}
	invoiceID, err := purserdb.New(s.db).ResolveMollieSubscriptionInvoice(ctx, purserdb.ResolveMollieSubscriptionInvoiceParams{
		MollieSubscriptionID: optionalSQLString(mollieSubscriptionID), PaymentCreatedAt: *payment.CreatedAt,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup subscription invoice: %w", err)
	}
	return invoiceID, nil
}

func mollieMetadataString(meta any, key string) string {
	switch m := meta.(type) {
	case map[string]any:
		if val, ok := m[key]; ok {
			return fmt.Sprint(val)
		}
	case map[string]string:
		if val, ok := m[key]; ok {
			return val
		}
	case string:
		var parsed map[string]any
		if err := json.Unmarshal([]byte(m), &parsed); err == nil {
			if val, ok := parsed[key]; ok {
				return fmt.Sprint(val)
			}
		}
	}
	return ""
}

// mollieAmountToCents converts a Mollie amount string (e.g. "9.95") to integer
// minor units using exact decimal parsing. Float intermediates are not used
// because they round at fractional cents. The exponent comes from the
// currency: Mollie's two-decimal currencies (EUR, USD, GBP, etc.) use ×100;
// zero-decimal currencies (JPY, ISK) use ×1; three-decimal (BHD, KWD, OMR)
// use ×1000.
func mollieAmountToCents(value, currency string) (int64, string, error) {
	if value == "" || currency == "" {
		return 0, "", fmt.Errorf("missing Mollie amount")
	}
	exponent := currencyMinorUnitExponent(currency)
	d, err := decimal.NewFromString(value)
	if err != nil {
		return 0, "", fmt.Errorf("invalid Mollie amount %q: %w", value, err)
	}
	scaled := d.Shift(int32(exponent))
	if !scaled.Equal(scaled.Truncate(0)) {
		return 0, "", fmt.Errorf("mollie amount %q has more precision than %s allows", value, currency)
	}
	cents := scaled.IntPart()
	return cents, currency, nil
}

// currencyMinorUnitExponent returns the number of decimal places used by the
// currency's minor unit. Stripe and Mollie agree on these exponents.
func currencyMinorUnitExponent(currency string) int {
	return CurrencyMinorUnitExponent(currency)
}

// CurrencyMinorUnitExponent returns the ISO-4217 exponent used by the card
// providers supported by Purser.
func CurrencyMinorUnitExponent(currency string) int {
	switch strings.ToUpper(currency) {
	case "JPY", "ISK", "KRW", "VND", "CLP", "PYG", "RWF", "UGX", "XAF", "XOF":
		return 0
	case "BHD", "KWD", "OMR", "JOD", "TND":
		return 3
	default:
		return 2
	}
}

// centsToDecimalString renders integer minor units as a fixed-point decimal
// string ("995" with exponent 2 -> "9.95") for binding to NUMERIC columns.
// Avoids any float intermediate so values round-trip exactly.
func centsToDecimalString(cents int64, currency string) string {
	exponent := currencyMinorUnitExponent(currency)
	return decimal.New(cents, int32(-exponent)).StringFixed(int32(exponent))
}

func mapMolliePaymentStatus(status string) (string, bool) {
	switch status {
	case "paid":
		return "confirmed", true
	case "failed", "canceled", "cancelled", "expired":
		return "failed", true
	case "pending", "open":
		return "pending", true
	default:
		return "", false
	}
}

type providerSettlementEvidence struct {
	TenantID    string
	AmountCents int64
	Currency    string
	// FailureReason classifies a failed payment for billing.payment_failed.
	FailureReason publicv1.PaymentFailureReason
}

// paymentFailedEvent builds billing.payment_failed for a payment this
// transaction moved to failed, carrying the EUR amount the payment stored.
func paymentFailedEvent(ctx context.Context, queries *purserdb.Queries, tenantID, paymentID, invoiceID string, reason publicv1.PaymentFailureReason) (*events.Event, error) {
	eurCents, err := queries.GetPaymentEventAmount(ctx, purserdb.GetPaymentEventAmountParams{
		PaymentID: paymentID, TenantID: tenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("load payment %s amount for payment_failed: %w", paymentID, err)
	}
	return billingevents.New(tenantID, paymentID, &publicv1.PaymentFailed{
		PaymentId: paymentID, InvoiceId: invoiceID, Amount: billingevents.EUR(eurCents), Reason: reason,
	}, events.Actor{})
}

// resolvedInvoicePayment is the billing_payments row updateInvoicePaymentStatus
// matched, as seen inside its transaction.
type resolvedInvoicePayment struct {
	PaymentID string
	InvoiceID string
	TenantID  string
	Amount    string
	Currency  string
	// Failed is billing.payment_failed when this update moved the payment
	// from pending to failed; the legacy payment_failed row shares its ID.
	// It is nil on redelivered and non-failing updates.
	Failed *events.Event
}

// invoicePaymentEventWriter enqueues the billing event for a payment status
// update through tx, before updateInvoicePaymentStatus commits. An error
// rolls the status update back.
type invoicePaymentEventWriter func(ctx context.Context, tx *sql.Tx, payment resolvedInvoicePayment) error

// updateInvoicePaymentStatus applies a provider payment status to the matching
// billing payment and settles its invoice when covered. emitEvent, when
// non-nil, runs on every path that commits and reports updated=true.
func (s *Service) updateInvoicePaymentStatus(provider, txID, invoiceID, newStatus string, emitEvent invoicePaymentEventWriter, evidence providerSettlementEvidence) (bool, error) {
	ctx := context.Background()
	method := invoicePaymentMethodForProvider(provider)

	webhookInvoiceID := invoiceID
	var paymentID string
	updated, sendStatusEmail := false, false
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		invoiceID = webhookInvoiceID
		paymentID = ""
		updated, sendStatusEmail = false, false

		queries := purserdb.New(tx)
		payment, err := queries.GetBillingPaymentByProviderTransaction(ctx, purserdb.GetBillingPaymentByProviderTransactionParams{
			TransactionID: optionalSQLString(txID), Method: method,
		})
		paymentID = payment.PaymentID
		foundInvoiceID := payment.InvoiceID
		paymentTenantID, paymentAmount, paymentCurrency := payment.TenantID, payment.Amount, payment.Currency
		if errors.Is(err, sql.ErrNoRows) {
			if newStatus == "confirmed" {
				return errTxReadOnlyExit
			}
			if invoiceID == "" {
				return errTxReadOnlyExit
			}
			pendingPayment, pendingErr := queries.GetPendingBillingPaymentForInvoice(ctx, purserdb.GetPendingBillingPaymentForInvoiceParams{
				InvoiceID: invoiceID, Method: method,
			})
			err = pendingErr
			if errors.Is(err, sql.ErrNoRows) {
				return errTxReadOnlyExit
			}
			paymentID, foundInvoiceID = pendingPayment.PaymentID, pendingPayment.InvoiceID
			paymentTenantID, paymentAmount, paymentCurrency = pendingPayment.TenantID, pendingPayment.Amount, pendingPayment.Currency
		}
		if err != nil {
			return fmt.Errorf("failed to lookup payment: %w", err)
		}
		if invoiceID == "" {
			invoiceID = foundInvoiceID
		} else if foundInvoiceID != "" && foundInvoiceID != invoiceID {
			return fmt.Errorf("provider payment %s is linked to invoice %s, not webhook invoice %s", txID, foundInvoiceID, invoiceID)
		}
		if evidence.TenantID != "" && evidence.TenantID != paymentTenantID {
			return fmt.Errorf("provider payment %s tenant mismatch", txID)
		}
		writeEvent := func(transitioned bool) error {
			var failed *events.Event
			if transitioned && newStatus == "failed" {
				var buildErr error
				if failed, buildErr = paymentFailedEvent(ctx, queries, paymentTenantID, paymentID, invoiceID, evidence.FailureReason); buildErr != nil {
					return buildErr
				}
			}
			if emitEvent == nil {
				return billingevents.Enqueue(ctx, tx, failed)
			}
			return emitEvent(ctx, tx, resolvedInvoicePayment{
				PaymentID: paymentID, InvoiceID: invoiceID, TenantID: paymentTenantID,
				Amount: paymentAmount, Currency: paymentCurrency, Failed: failed,
			})
		}
		// Settlement below asks an aggregate question — do confirmed payments now
		// cover the invoice? — over sibling rows that concurrent webhook handlers
		// are confirming in their own transactions. At READ COMMITTED, and with no
		// row lock (the UPDATE's subselect guard means a non-covering sum matches
		// zero rows and locks nothing), two confirmations that overlap each see the
		// other still pending, each concludes the invoice is not covered, and an
		// invoice the customer paid in full is left unpaid with nothing scheduled to
		// look again. This is the same lock the payment-creation path already takes
		// for the same invoice, so creation and settlement serialize together.
		if invoiceID != "" {
			if lockErr := queries.LockInvoicePaymentCreation(ctx, invoiceID); lockErr != nil {
				return fmt.Errorf("lock invoice %s for settlement: %w", invoiceID, lockErr)
			}
		}
		// A confirmation can commit while this handler waits for the invoice lock.
		// Re-read under the payment lock before deciding a terminal transition.
		paymentStatus, err := queries.LockBillingPaymentStatus(ctx, purserdb.LockBillingPaymentStatusParams{
			PaymentID: paymentID, TenantID: paymentTenantID,
		})
		if err != nil {
			return fmt.Errorf("lock payment %s for settlement: %w", paymentID, err)
		}
		if newStatus == "confirmed" {
			if evidence.AmountCents <= 0 || strings.TrimSpace(evidence.Currency) == "" {
				return fmt.Errorf("provider payment %s is missing settlement amount or currency", txID)
			}
			if !strings.EqualFold(paymentCurrency, evidence.Currency) {
				return fmt.Errorf("provider payment %s currency mismatch: stored %s, received %s", txID, paymentCurrency, evidence.Currency)
			}
			expected, parseErr := decimal.NewFromString(paymentAmount)
			if parseErr != nil {
				return fmt.Errorf("parse stored payment amount: %w", parseErr)
			}
			received := decimal.New(evidence.AmountCents, int32(-currencyMinorUnitExponent(evidence.Currency)))
			if !expected.Equal(received) {
				return fmt.Errorf("provider payment %s amount mismatch: stored %s, received %s", txID, expected, received)
			}
		}
		if paymentStatus == newStatus {
			// A redelivered webhook for an already-confirmed payment is the one
			// event that can rescue an invoice whose settlement was lost, so it
			// re-runs the recompute rather than returning early. The recompute is
			// idempotent: the UPDATE only matches an invoice still pending or
			// overdue, and operator credits are only written when it changes a row.
			if newStatus == "confirmed" && invoiceID != "" {
				if settleErr := s.settleInvoiceIfCovered(ctx, tx, queries, invoiceID, time.Now()); settleErr != nil {
					return settleErr
				}
			}
			if err = writeEvent(false); err != nil {
				return err
			}
			updated = true
			return nil
		}
		// A payment Purser failed can still take the money at the provider, for example a slow debit failed after a
		// day. Its confirmation is recorded; what the invoice no longer needs is held for review below.
		lateConfirmation := paymentStatus == "failed" && newStatus == "confirmed"
		if paymentStatus != "pending" && !lateConfirmation {
			return fmt.Errorf("provider payment %s cannot transition from %s to %s", txID, paymentStatus, newStatus)
		}
		var dueCents int64
		var dueCurrency string
		if newStatus == "confirmed" && invoiceID != "" {
			due, dueErr := queries.GetPayableInvoiceBalance(ctx, purserdb.GetPayableInvoiceBalanceParams{InvoiceID: invoiceID, TenantID: paymentTenantID})
			switch {
			case errors.Is(dueErr, sql.ErrNoRows):
			case dueErr != nil:
				return fmt.Errorf("read invoice %s balance before confirmation: %w", invoiceID, dueErr)
			default:
				dueCents, dueCurrency = max(due.TotalCents-due.NetPaidCents, 0), due.Currency
			}
		}

		now := time.Now()
		confirmedAt := sql.NullTime{}
		if newStatus == "confirmed" {
			confirmedAt = sql.NullTime{Time: now, Valid: true}
		}

		err = queries.UpdateBillingPaymentProviderStatus(ctx, purserdb.UpdateBillingPaymentProviderStatusParams{
			Status: newStatus, ConfirmedAt: confirmedAt,
			TransactionID: optionalSQLString(txID), PaymentID: paymentID,
			SupplierSnapshot: DocumentSupplierSnapshot(),
		})
		if err != nil {
			return fmt.Errorf("failed to update payment status: %w", err)
		}
		attemptStatus := newStatus
		switch newStatus {
		case "confirmed":
			attemptStatus = "succeeded"
		case "failed":
			attemptStatus = "failed"
		}
		if err = queries.UpdateBillingPaymentAttemptProviderStatus(ctx, purserdb.UpdateBillingPaymentAttemptProviderStatusParams{
			Status: attemptStatus, ProviderPaymentID: txID, PaymentID: paymentID, Provider: provider,
		}); err != nil {
			return fmt.Errorf("failed to update payment attempt status: %w", err)
		}
		if newStatus == "confirmed" && (provider == "stripe" || provider == "mollie") {
			if err = queries.InsertPendingProviderSettlement(ctx, purserdb.InsertPendingProviderSettlementParams{
				TenantID: paymentTenantID, Provider: provider, ProviderPaymentID: txID,
				PaymentID:         sql.NullString{String: paymentID, Valid: true},
				ChargeAmountCents: evidence.AmountCents, ChargeCurrency: strings.ToUpper(evidence.Currency),
			}); err != nil {
				return fmt.Errorf("record pending provider settlement: %w", err)
			}
		}

		if invoiceID == "" {
			if err = writeEvent(true); err != nil {
				return err
			}
			updated = true
			return nil
		}

		if newStatus == "confirmed" {
			if settleErr := s.settleInvoiceIfCovered(ctx, tx, queries, invoiceID, now); settleErr != nil {
				return settleErr
			}
			if reviewErr := holdCardPaymentExcessTx(ctx, queries, provider, paymentTenantID, invoiceID, paymentID, txID, evidence, dueCents, dueCurrency, lateConfirmation); reviewErr != nil {
				return reviewErr
			}
		}

		if err = writeEvent(true); err != nil {
			return err
		}
		updated = true
		sendStatusEmail = newStatus == "confirmed" || newStatus == "failed"
		return nil
	})
	if errors.Is(err, errTxReadOnlyExit) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if sendStatusEmail {
		s.sendPaymentStatusEmail(paymentID, invoiceID, provider, newStatus)
	}
	return updated, nil
}

// holdCardPaymentExcessTx opens an operator review for the part of a confirmed card payment that its invoice did not
// need when it was confirmed: all of it on an invoice that was no longer payable, and the rest beyond the amount due on
// one that was. The payment stays confirmed, because the provider took the money; nothing is refunded or credited
// until an operator decides. A payment in another currency than the invoice's is not compared.
func holdCardPaymentExcessTx(ctx context.Context, queries *purserdb.Queries, provider, tenantID, invoiceID, paymentID, providerPaymentID string, evidence providerSettlementEvidence, dueCents int64, dueCurrency string, lateConfirmation bool) error {
	if dueCurrency != "" && !strings.EqualFold(dueCurrency, evidence.Currency) {
		return nil
	}
	received := evidence.AmountCents
	if exponent := currencyMinorUnitExponent(evidence.Currency); exponent != 2 {
		received = decimal.New(evidence.AmountCents, int32(-exponent)).Shift(2).IntPart()
	}
	excess := received - dueCents
	if excess <= 0 {
		return nil
	}
	detail := "A confirmed card payment exceeds what its invoice owed; refund or credit the excess"
	if lateConfirmation {
		detail = "A card payment confirmed after Purser had failed it exceeds what its invoice owed; refund or credit the excess"
	}
	evidenceJSON, err := json.Marshal(map[string]any{
		"invoice_id": invoiceID, "provider_payment_id": providerPaymentID, "received_cents": received,
		"due_cents": dueCents, "late_confirmation": lateConfirmation,
	})
	if err != nil {
		return err
	}
	if err := queries.RecordCardPaymentExcessReview(ctx, purserdb.RecordCardPaymentExcessReviewParams{
		TenantID: tenantID, Provider: provider, PaymentID: paymentID, ExcessCents: excess,
		Currency: evidence.Currency, Detail: detail, EvidenceJson: evidenceJSON,
	}); err != nil {
		return fmt.Errorf("hold excess of payment %s for review: %w", paymentID, err)
	}
	return nil
}

func invoicePaymentMethodForProvider(provider string) string {
	switch provider {
	case "stripe", "mollie":
		return "card"
	default:
		return provider
	}
}

// getTenantInfo calls Quartermaster to get tenant information using gRPC
func (s *Service) getTenantInfo(tenantID string) (*models.Tenant, error) {
	if s.qmClient == nil {
		return nil, fmt.Errorf("quartermaster client not initialized")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	response, err := s.qmClient.GetTenant(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to get tenant from Quartermaster: %w", err)
	}

	if response.GetError() != "" {
		return nil, fmt.Errorf("quartermaster error: %s", response.GetError())
	}

	pbTenant := response.GetTenant()
	if pbTenant == nil {
		return nil, fmt.Errorf("tenant not found")
	}

	// Convert proto Tenant to models.Tenant
	tenant := &models.Tenant{
		ID:   pbTenant.GetId(),
		Name: pbTenant.GetName(),
	}

	return tenant, nil
}

// settleInvoiceIfCovered flips an invoice to paid once net confirmed payments in
// its own currency cover the amount, and accrues operator credits when it does.
// Settlement is partial-payment-aware and same-currency only; paid_at records
// the first time the invoice reached fully-paid and is preserved if a later
// refund reopens it.
//
// The caller must already hold the invoice's advisory lock: this reads an
// aggregate over sibling payment rows, and a concurrent confirmation that has
// not committed would otherwise make it conclude the invoice is short.
func (s *Service) settleInvoiceIfCovered(ctx context.Context, tx *sql.Tx, queries *purserdb.Queries, invoiceID string, now time.Time) error {
	if _, err := SettleCoveredInvoiceTx(ctx, tx, queries, invoiceID, now); err != nil {
		s.logger.WithError(err).WithField("invoice_id", invoiceID).Error("Failed to settle invoice")
		return err
	}
	return nil
}

// SettleCoveredInvoiceTx marks a pending or overdue invoice paid when its
// confirmed payments cover its presentment amount, then persists its operator
// credits and billing.invoice_paid. It reports whether the invoice was marked.
func SettleCoveredInvoiceTx(ctx context.Context, tx *sql.Tx, queries *purserdb.Queries, invoiceID string, now time.Time) (bool, error) {
	rowsAffected, err := queries.MarkFullySettledBillingInvoicePaid(ctx, purserdb.MarkFullySettledBillingInvoicePaidParams{
		PaidAt: sql.NullTime{Time: now, Valid: true}, InvoiceID: invoiceID,
	})
	if err != nil {
		return false, fmt.Errorf("failed to update invoice status: %w", err)
	}
	if rowsAffected == 0 {
		return false, nil
	}
	if creditErr := operator.ComputeAndPersistCredits(ctx, tx, invoiceID, "paid"); creditErr != nil {
		return false, fmt.Errorf("persist operator credits: %w", creditErr)
	}
	return true, enqueueInvoicePaidTx(ctx, tx, invoiceID, nil)
}

// enqueueInvoicePaidTx writes billing.invoice_paid for an invoice this
// transaction marked paid, with the invoice's ledger total. legacy, when the
// fact also has a legacy invoice_paid row, is written with the same event ID.
func enqueueInvoicePaidTx(ctx context.Context, tx *sql.Tx, invoiceID string, legacy *legacyBillingEvent) error {
	invoice, err := purserdb.New(tx).GetInvoiceEventState(ctx, invoiceID)
	if err != nil {
		return fmt.Errorf("load invoice %s for invoice_paid: %w", invoiceID, err)
	}
	amount, err := billingevents.EURFromDecimal(invoice.Amount)
	if err != nil {
		return err
	}
	paid, err := billingevents.New(invoice.TenantID, invoiceID, &publicv1.InvoicePaid{
		InvoiceId: invoiceID, AmountPaid: amount,
	}, events.Actor{})
	if err != nil {
		return err
	}
	if legacy == nil {
		return billingevents.Enqueue(ctx, tx, paid)
	}
	return emitBillingEventsTx(ctx, tx, legacy.eventType, invoice.TenantID, legacy.resourceType, legacy.resourceID, legacy.payload, paid)
}
