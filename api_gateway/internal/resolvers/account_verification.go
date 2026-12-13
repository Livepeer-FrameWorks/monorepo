package resolvers

import (
	"context"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

// verificationRefusalMessages are the customer-facing texts of a refused card.
// A duplicate card never names the account it already verifies.
var verificationRefusalMessages = map[string]string{
	"duplicate_card":   "This card already verifies another free account. Upgrade this account or contact support.",
	"operator_hold":    "Verification for this account is on hold. Contact support.",
	"card_unavailable": "We could not read this card. Try another card, or top up any amount instead.",
}

func accountVerificationModel(out *purserpb.TenantVerification) *model.AccountVerification {
	result := &model.AccountVerification{
		Verified: out.GetVerified(), Method: out.GetMethod(), CardBrand: out.GetCardBrand(), CardLast4: out.GetCardLast4(),
		OnHold: out.GetOperatorHold(), LastRefusal: out.GetLastRefusal(), LastRefusalMessage: verificationRefusalMessages[out.GetLastRefusal()],
	}
	if out.GetVerifiedAt() != nil {
		at := out.GetVerifiedAt().AsTime()
		result.VerifiedAt = &at
	}
	if out.GetLastRefusalAt() != nil {
		at := out.GetLastRefusalAt().AsTime()
		result.LastRefusalAt = &at
	}
	return result
}

// DoAccountVerification returns the signed-in tenant's trust level.
func (r *Resolver) DoAccountVerification(ctx context.Context) (*model.AccountVerification, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	tenant := ctxkeys.GetTenantID(ctx)
	if tenant == "" {
		return nil, middleware.ErrTenantContextRequired
	}
	if middleware.IsDemoMode(ctx) {
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		return &model.AccountVerification{Verified: true, Method: "card", VerifiedAt: &at, CardBrand: "visa", CardLast4: "4242"}, nil
	}
	out, err := r.Clients.Purser.GetTenantVerification(ctx, &purserpb.GetTenantVerificationRequest{TenantId: tenant})
	if err != nil {
		return nil, err
	}
	return accountVerificationModel(out), nil
}

// DoStartCardVerification starts a no-charge Stripe card verification.
func (r *Resolver) DoStartCardVerification(ctx context.Context, successURL, cancelURL *string) (*model.CardVerificationCheckout, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	tenant := ctxkeys.GetTenantID(ctx)
	if tenant == "" {
		return nil, middleware.ErrTenantContextRequired
	}
	if middleware.IsDemoMode(ctx) {
		return nil, middleware.InvalidInput("card verification is unavailable in demo mode")
	}
	req := &purserpb.StartCardVerificationRequest{TenantId: tenant}
	if successURL != nil {
		req.SuccessUrl = *successURL
	}
	if cancelURL != nil {
		req.CancelUrl = *cancelURL
	}
	// One attempt: each call opens a new Checkout session.
	out, err := r.Clients.Purser.StartCardVerification(clients.WithSingleAttempt(ctx), req)
	if err != nil {
		return nil, err
	}
	return &model.CardVerificationCheckout{CheckoutURL: out.GetCheckoutUrl(), SessionID: out.GetSessionId()}, nil
}
