package handlers

import (
	"context"
	"errors"
	"fmt"

	"frameworks/api_billing/internal/verification"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// PurposeAccountVerification marks a card verification Checkout Session.
const PurposeAccountVerification CheckoutPurpose = "account_verification"

// setupCardReader reads the card a succeeded SetupIntent saved.
type setupCardReader func(ctx context.Context, setupIntentID string) (verification.Card, error)

// handleStripeVerificationCheckoutCompleted verifies the tenant with the card
// a completed card verification Checkout saved. A card that already verifies
// another free account is recorded as refused and leaves the tenant
// unverified; the verification page reads the refusal.
func (s *Service) handleStripeVerificationCheckoutCompleted(ctx context.Context, sessionID, tenantID, setupIntentID string, readCard setupCardReader) error {
	if tenantID == "" || setupIntentID == "" {
		return fmt.Errorf("verification checkout %s is missing tenant or setup intent", sessionID)
	}
	if readCard == nil {
		return errors.New("stripe client not configured for card verification")
	}
	card, err := readCard(ctx, setupIntentID)
	if err != nil {
		return err
	}
	outcome, err := s.verificationService().VerifyByCard(ctx, tenantID, card)
	if err != nil {
		return err
	}
	s.logger.WithFields(logging.Fields{
		"tenant_id":  tenantID,
		"session_id": sessionID,
		"verified":   outcome.Verified,
		"changed":    outcome.Changed,
		"refusal":    outcome.Refusal,
	}).Info("Processed card verification checkout")
	return nil
}

func (s *Service) stripeSetupCardReader() setupCardReader {
	if s.stripeClient == nil {
		return nil
	}
	return func(ctx context.Context, setupIntentID string) (verification.Card, error) {
		card, err := s.stripeClient.SetupIntentCard(ctx, setupIntentID)
		if err != nil {
			return verification.Card{}, err
		}
		return verification.Card{Fingerprint: card.Fingerprint, Brand: card.Brand, Last4: card.Last4, SetupIntentID: setupIntentID}, nil
	}
}

func (s *Service) verificationService() *verification.Service {
	if s.verification == nil {
		s.verification = verification.New(s.db, nil)
	}
	return s.verification
}

// SetCardBlocklist sets the platform blocklist card verification asks. Until
// it is set, every card verification fails and is retried.
func (s *Service) SetCardBlocklist(cards verification.Blocklist) {
	s.verification = verification.New(s.db, cards)
}

// Verification returns the tenant trust-level service.
func (s *Service) Verification() *verification.Service {
	return s.verificationService()
}
