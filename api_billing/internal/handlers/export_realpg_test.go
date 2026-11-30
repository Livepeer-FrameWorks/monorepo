//go:build schema_verify

package handlers

import (
	"context"
	"encoding/json"
)

// The grpc package imports this one, so the tests that use both are in handlers_test and reach what they need here.
var (
	StartPaymentDatabase = startProviderReservationDatabase
	StorePaymentRates    = storeRates
)

// WithoutQuartermaster leaves out the client that the payment emails use. NewService stores a nil client in an
// interface, which is then not nil.
func WithoutQuartermaster(s *Service) *Service {
	s.qmClient = nil
	return s
}

func (s *Service) processStripeWebhookPayload(ctx context.Context, payload StripeWebhookPayload, signature string, body []byte) (bool, string, int) {
	ok, message, status, cause := s.processStripeWebhookDetailed(ctx, payload, signature, body)
	return ok && cause == nil, message, status
}

// ProcessStripeEvent processes a Stripe event as the webhook inbox worker does after the signature check.
func ProcessStripeEvent(s *Service, body []byte) (bool, string, int) {
	var payload StripeWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, err.Error(), 400
	}
	return s.processStripeWebhookPayload(context.Background(), payload, "", body)
}

// ProcessMolliePayment processes a Mollie webhook as the webhook inbox worker does.
func ProcessMolliePayment(s *Service, paymentID string) (bool, string, int) {
	return s.processMollieWebhookPayload(context.Background(), paymentID, []byte("id="+paymentID))
}
