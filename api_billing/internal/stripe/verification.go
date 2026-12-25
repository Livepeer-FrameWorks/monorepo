package stripe

import (
	"context"
	"fmt"

	"github.com/stripe/stripe-go/v85"
	checkoutsession "github.com/stripe/stripe-go/v85/checkout/session"
	"github.com/stripe/stripe-go/v85/setupintent"
)

// PurposeAccountVerification marks a setup-mode Checkout Session that saves a
// card to verify a free account. It charges nothing.
const PurposeAccountVerification = "account_verification"

// verificationSubmitMessage is shown beside Stripe's confirmation button.
const verificationSubmitMessage = "No charge is made. Saving a card verifies your FrameWorks account and turns on public playback, restreaming, video imports from a URL and the full free tier. We only charge if you upgrade or choose pay-as-you-go. One free account per card."

// VerificationCheckoutParams describes a card verification Checkout Session.
type VerificationCheckoutParams struct {
	CustomerID     string
	TenantID       string
	SuccessURL     string
	CancelURL      string
	IdempotencyKey string
}

// CreateVerificationCheckoutSession creates a setup-mode Checkout Session that
// saves a card without charging it.
func (c *Client) CreateVerificationCheckoutSession(ctx context.Context, params VerificationCheckoutParams) (*stripe.CheckoutSession, error) {
	if params.CustomerID == "" || params.TenantID == "" || params.IdempotencyKey == "" {
		return nil, fmt.Errorf("verification checkout requires a customer, tenant and idempotency key")
	}
	metadata := map[string]string{
		"tenant_id": params.TenantID,
		"purpose":   PurposeAccountVerification,
	}
	sessionParams := &stripe.CheckoutSessionParams{
		Customer:           stripe.String(params.CustomerID),
		Mode:               stripe.String(string(stripe.CheckoutSessionModeSetup)),
		Currency:           stripe.String("eur"),
		SuccessURL:         stripe.String(params.SuccessURL),
		CancelURL:          stripe.String(params.CancelURL),
		Metadata:           metadata,
		PaymentMethodTypes: []*string{stripe.String("card")},
		SetupIntentData:    &stripe.CheckoutSessionSetupIntentDataParams{Metadata: metadata},
		CustomText: &stripe.CheckoutSessionCustomTextParams{
			Submit: &stripe.CheckoutSessionCustomTextSubmitParams{Message: stripe.String(verificationSubmitMessage)},
		},
	}
	sessionParams.Context = ctx
	sessionParams.SetIdempotencyKey(params.IdempotencyKey)
	sess, err := checkoutsession.New(sessionParams)
	if err != nil {
		return nil, fmt.Errorf("create verification checkout session: %w", err)
	}
	return sess, nil
}

// SetupCard is the card a succeeded SetupIntent saved.
type SetupCard struct {
	PaymentMethodID string
	Fingerprint     string
	Brand           string
	Last4           string
}

// SetupIntentCard reads the card a succeeded SetupIntent saved, including the
// fingerprint Stripe gives every copy of the same card number.
func (c *Client) SetupIntentCard(ctx context.Context, setupIntentID string) (*SetupCard, error) {
	if setupIntentID == "" {
		return nil, fmt.Errorf("setup intent id is required")
	}
	params := &stripe.SetupIntentParams{}
	params.Context = ctx
	params.AddExpand("payment_method")
	intent, err := setupintent.Get(setupIntentID, params)
	if err != nil {
		return nil, fmt.Errorf("get Stripe setup intent: %w", err)
	}
	if intent.Status != stripe.SetupIntentStatusSucceeded || intent.PaymentMethod == nil {
		return nil, fmt.Errorf("setup intent %s has not saved a payment method (status %s)", setupIntentID, intent.Status)
	}
	card := &SetupCard{PaymentMethodID: intent.PaymentMethod.ID}
	if intent.PaymentMethod.Card != nil {
		card.Fingerprint = intent.PaymentMethod.Card.Fingerprint
		card.Brand = string(intent.PaymentMethod.Card.Brand)
		card.Last4 = intent.PaymentMethod.Card.Last4
	}
	return card, nil
}
