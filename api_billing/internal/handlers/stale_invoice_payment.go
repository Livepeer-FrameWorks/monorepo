package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/stripe/stripe-go/v85"
)

// ResolveStaleInvoiceCardPayment asks the provider about a card payment that has been pending for a day before a new
// payment can replace it. A slow bank debit can stay pending for days and still take the money, so the payment fails
// only when the provider says it ended; one the provider confirmed is recorded as paid. A provider object that could
// still be paid only after the customer acts is cancelled first, so it never can be. Any other payment stays pending.
func (s *Service) ResolveStaleInvoiceCardPayment(ctx context.Context, tenantID, invoiceID, providerPaymentID string) error {
	switch {
	case strings.HasPrefix(providerPaymentID, "cs_"):
		return s.resolveStaleStripeCheckout(ctx, tenantID, invoiceID, providerPaymentID)
	case strings.HasPrefix(providerPaymentID, "pi_"):
		return s.resolveStaleStripePaymentIntent(ctx, tenantID, invoiceID, providerPaymentID)
	case strings.HasPrefix(providerPaymentID, "tr_"):
		return s.resolveStaleMolliePayment(ctx, providerPaymentID)
	default:
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID, "invoice_id": invoiceID, "provider_payment_id": providerPaymentID,
		}).Warn("Stale card payment has no provider object Purser can check; it stays pending")
		return nil
	}
}

func (s *Service) resolveStaleStripeCheckout(ctx context.Context, tenantID, invoiceID, sessionID string) error {
	if s.stripeClient == nil {
		return errors.New("stripe is not configured")
	}
	sess, err := s.stripeClient.ReservedCheckout(ctx, "", "", sessionID)
	if err != nil {
		return fmt.Errorf("read Stripe checkout %s: %w", sessionID, err)
	}
	if err := requireStaleProviderOwner(sess.Metadata, tenantID, invoiceID); err != nil {
		return fmt.Errorf("stripe checkout %s: %w", sessionID, err)
	}
	intentID := ""
	if sess.PaymentIntent != nil {
		intentID = sess.PaymentIntent.ID
	}
	switch sess.Status {
	case stripe.CheckoutSessionStatusOpen:
		// Stripe refuses to expire a session that completed meanwhile; the next attempt reads it again.
		if err := s.stripeClient.ExpireCheckoutSession(ctx, sessionID); err != nil {
			return err
		}
		fallthrough
	case stripe.CheckoutSessionStatusExpired:
		event := stripeCheckoutSessionEvent{ID: sessionID, PaymentIntent: intentID}
		event.Metadata.TenantID, event.Metadata.ReferenceID = tenantID, invoiceID
		return s.expireStripeInvoiceCheckout(ctx, event)
	case stripe.CheckoutSessionStatusComplete:
		settled := sess.PaymentStatus == stripe.CheckoutSessionPaymentStatusPaid
		if err := s.handleInvoiceCheckoutCompleted(ctx, sessionID, intentID, tenantID, invoiceID, sess.AmountTotal, string(sess.Currency), settled); err != nil {
			return err
		}
		if settled || intentID == "" {
			return nil
		}
		// The checkout completed with a debit that settles later; its PaymentIntent decides.
		return s.resolveStaleStripePaymentIntent(ctx, tenantID, invoiceID, intentID)
	default:
		return nil
	}
}

func (s *Service) resolveStaleStripePaymentIntent(ctx context.Context, tenantID, invoiceID, intentID string) error {
	if s.stripeClient == nil {
		return errors.New("stripe is not configured")
	}
	intent, err := s.stripeClient.GetPaymentIntent(ctx, intentID)
	if err != nil {
		return fmt.Errorf("read Stripe payment %s: %w", intentID, err)
	}
	if err = requireStaleProviderOwner(intent.Metadata, tenantID, invoiceID); err != nil {
		return fmt.Errorf("stripe payment %s: %w", intentID, err)
	}
	switch intent.Status {
	case stripe.PaymentIntentStatusRequiresAction, stripe.PaymentIntentStatusRequiresConfirmation:
		// Stripe refuses to cancel one that the customer completed meanwhile; the next attempt reads it again.
		if intent, err = s.stripeClient.CancelPaymentIntent(ctx, intentID); err != nil {
			return fmt.Errorf("cancel Stripe payment %s: %w", intentID, err)
		}
		if intent.Status != stripe.PaymentIntentStatusCanceled {
			return fmt.Errorf("stripe payment %s is %s after cancellation", intentID, intent.Status)
		}
	}
	evidence := providerSettlementEvidence{TenantID: tenantID}
	switch intent.Status {
	case stripe.PaymentIntentStatusSucceeded:
		evidence.AmountCents, evidence.Currency = intent.AmountReceived, string(intent.Currency)
		_, err = s.updateInvoicePaymentStatus("stripe", intentID, invoiceID, "confirmed", stripePaymentIntentEventWriter("confirmed"), evidence)
		return err
	case stripe.PaymentIntentStatusCanceled, stripe.PaymentIntentStatusRequiresPaymentMethod:
		// A PaymentIntent that needs a payment method takes money only when Purser confirms it again.
		if intent.LastPaymentError != nil {
			evidence.FailureReason = stripePaymentFailureReason(string(intent.LastPaymentError.Code), string(intent.LastPaymentError.DeclineCode))
		}
		_, err = s.updateInvoicePaymentStatus("stripe", intentID, invoiceID, "failed", stripePaymentIntentEventWriter("failed"), evidence)
		return err
	default:
		// processing and requires_capture can still take the money.
		return nil
	}
}

func (s *Service) resolveStaleMolliePayment(ctx context.Context, paymentID string) error {
	if s.mollieClient == nil {
		return errors.New("mollie is not configured")
	}
	payment, err := s.mollieClient.GetPayment(ctx, paymentID)
	if err != nil {
		return err
	}
	if _, open := map[string]bool{"open": true, "pending": true, "authorized": true}[strings.ToLower(payment.Status)]; open {
		if !payment.IsCancelable {
			return nil
		}
		if err := s.mollieClient.CancelPayment(ctx, paymentID); err != nil {
			return err
		}
	}
	// The webhook path reads the payment again and applies what Mollie reports.
	if ok, message, _, cause := s.processMollieWebhookDetailed(ctx, paymentID, []byte("id="+paymentID)); !ok {
		if cause != nil {
			return cause
		}
		return fmt.Errorf("apply Mollie payment %s: %s", paymentID, message)
	}
	return nil
}

// requireStaleProviderOwner refuses a provider object whose metadata names another tenant or invoice.
func requireStaleProviderOwner(metadata map[string]string, tenantID, invoiceID string) error {
	if owner := metadata["tenant_id"]; owner != "" && owner != tenantID {
		return errors.New("provider object belongs to another tenant")
	}
	for _, key := range []string{"invoice_id", "reference_id"} {
		if reference := metadata[key]; reference != "" && reference != invoiceID {
			return errors.New("provider object belongs to another invoice")
		}
	}
	return nil
}
