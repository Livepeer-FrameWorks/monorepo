package resolvers

import (
	"context"
	"testing"

	"frameworks/api_gateway/internal/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type verificationPurser struct {
	purser.Interface
	state   *purserpb.TenantVerification
	started *purserpb.StartCardVerificationRequest
}

func (p *verificationPurser) GetTenantVerification(_ context.Context, req *purserpb.GetTenantVerificationRequest) (*purserpb.TenantVerification, error) {
	if req.GetIncludeHistory() {
		panic("a tenant read asked for the operator audit history")
	}
	return p.state, nil
}

func (p *verificationPurser) StartCardVerification(_ context.Context, req *purserpb.StartCardVerificationRequest) (*purserpb.StartCardVerificationResponse, error) {
	p.started = req
	return &purserpb.StartCardVerificationResponse{CheckoutUrl: "https://checkout.stripe.com/c/pay/cs_1", SessionId: "cs_1"}, nil
}

func verificationCtx() context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyTenantID, "tenant-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	return context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
}

// A card that already verifies another free account is reported with the
// support text, and never the account it belongs to.
func TestAccountVerificationPresentsDuplicateCardRefusal(t *testing.T) {
	fake := &verificationPurser{state: &purserpb.TenantVerification{TenantId: "tenant-1", LastRefusal: "duplicate_card"}}
	r := &Resolver{Clients: &clients.ServiceClients{Purser: fake}, Logger: logging.NewLogger()}
	got, err := r.DoAccountVerification(verificationCtx())
	if err != nil {
		t.Fatal(err)
	}
	if got.Verified || got.LastRefusal != "duplicate_card" ||
		got.LastRefusalMessage != "This card already verifies another free account. Upgrade this account or contact support." {
		t.Fatalf("verification = %+v", got)
	}
}

// Card verification starts for the caller's own tenant with the requested
// return paths.
func TestStartCardVerificationUsesCallerTenant(t *testing.T) {
	fake := &verificationPurser{}
	r := &Resolver{Clients: &clients.ServiceClients{Purser: fake}, Logger: logging.NewLogger()}
	success := "/account/verify?card=success"
	got, err := r.DoStartCardVerification(verificationCtx(), &success, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.CheckoutURL == "" || fake.started.GetTenantId() != "tenant-1" || fake.started.GetSuccessUrl() != success {
		t.Fatalf("checkout = %+v request = %+v", got, fake.started)
	}
}

// An API token without billing:write cannot start a card verification.
func TestStartCardVerificationRequiresBillingWrite(t *testing.T) {
	fake := &verificationPurser{}
	r := &Resolver{Clients: &clients.ServiceClients{Purser: fake}, Logger: logging.NewLogger()}
	ctx := context.WithValue(verificationCtx(), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"billing:read"})
	if _, err := r.DoStartCardVerification(ctx, nil, nil); err == nil || fake.started != nil {
		t.Fatalf("billing:read token started a verification: err=%v", err)
	}
}
