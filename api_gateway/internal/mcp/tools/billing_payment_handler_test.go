package tools

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/mcp/preflight"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/resolvers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/x402"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func v2PaymentSignature() string {
	document := []byte(`{"x402Version":2,"accepted":{"scheme":"exact","network":"eip155:8453","asset":"0xAsset","amount":"5000000","payTo":"0xToAddress","maxTimeoutSeconds":60,"extra":{"frameworks":{"quoteId":"quote-123"}}},"payload":{"signature":"0xabc123","authorization":{"from":"0xFromAddress","to":"0xToAddress","value":"5000000","validAfter":"0","validBefore":"9999999999","nonce":"0x01"}},"resource":{"url":"https://api.example.com/graphql"}}`)
	return base64.StdEncoding.EncodeToString(document)
}

func toolsCtx(tenant string) context.Context {
	return context.WithValue(context.Background(), ctxkeys.KeyTenantID, tenant)
}

func billingOwnerToolsCtx(tenant string) context.Context {
	ctx := toolsCtx(tenant)
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "billing-owner")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	ctx = context.WithValue(ctx, ctxkeys.KeyUser, &middleware.UserContext{
		UserID: "billing-owner", TenantID: tenant, Role: "owner",
	})
	return ctx
}

func purserTools(p *clientstest.FakePurser) (*clientstest.FakePurser, *preflight.Checker) {
	sc := clientstest.Clients(clientstest.WithPurser(p))
	return p, preflight.NewChecker(sc, clientstest.DiscardLogger())
}

// ---- topup_balance ----

// Missing auth surfaces as a Go (jsonrpc) error, NOT a tool-level IsError result.
func TestHandleTopupBalance_AuthRequired(t *testing.T) {
	p, checker := purserTools(&clientstest.FakePurser{})
	sc := clientstest.Clients(clientstest.WithPurser(p))
	_, _, err := handleTopupBalance(context.Background(), TopupBalanceInput{AmountCents: 100}, sc, checker, clientstest.DiscardLogger())
	if err == nil {
		t.Fatal("missing tenant must return a jsonrpc auth error")
	}
	if p.Calls != 0 {
		t.Fatalf("auth gate must short-circuit before Purser, got %d calls", p.Calls)
	}
}

// Input validation rejects before any backend call: these are tool errors (IsError).
func TestHandleTopupBalance_Validation(t *testing.T) {
	cases := []struct {
		name string
		in   TopupBalanceInput
		want string
	}{
		{"non_positive", TopupBalanceInput{AmountCents: 0}, "amount must be positive"},
		{"lpt_rejected", TopupBalanceInput{AmountCents: 100, Asset: "LPT"}, "LPT"},
		{"unknown_asset", TopupBalanceInput{AmountCents: 100, Asset: "DOGE"}, "Invalid asset"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &clientstest.FakePurser{} // CreateCryptoTopup unstubbed → must not be reached
			sc := clientstest.Clients(clientstest.WithPurser(p))
			checker := preflight.NewChecker(sc, clientstest.DiscardLogger())
			res, _, err := handleTopupBalance(toolsCtx("t1"), tc.in, sc, checker, clientstest.DiscardLogger())
			if err != nil {
				t.Fatalf("validation failure should be a tool error, not a Go error: %v", err)
			}
			if res == nil || !res.IsError {
				t.Fatalf("expected IsError result for %s", tc.name)
			}
			if !strings.Contains(extractToolText(res), tc.want) {
				t.Errorf("message %q should mention %q", extractToolText(res), tc.want)
			}
			if p.Calls != 0 {
				t.Fatalf("validation must not reach Purser, got %d calls", p.Calls)
			}
		})
	}
}

// Happy path: blank asset defaults to USDC and the proto enum + amount are forwarded.
func TestHandleTopupBalance_DefaultsToUSDC(t *testing.T) {
	var gotReq *purserpb.CreateCryptoTopupRequest
	p := &clientstest.FakePurser{
		CreateCryptoTopupFn: func(_ context.Context, req *purserpb.CreateCryptoTopupRequest) (*purserpb.CreateCryptoTopupResponse, error) {
			gotReq = req
			return &purserpb.CreateCryptoTopupResponse{
				TopupId: "tp1", DepositAddress: "0xabc", AssetSymbol: "USDC",
				ExpectedAmountCents: req.ExpectedAmountCents, ExpiresAt: timestamppb.New(time.Unix(1000, 0)),
				Fx: &purserpb.FxConversion{
					OriginalAmountCents: req.ExpectedAmountCents, OriginalCurrency: "GBP", EurAmountCents: 2895,
					UnitsPerEur: "0.8636", Source: "ecb", ReferenceDate: "2026-09-16",
				},
			}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	checker := preflight.NewChecker(sc, clientstest.DiscardLogger())
	res, out, err := handleTopupBalance(toolsCtx("t1"), TopupBalanceInput{AmountCents: 2500}, sc, checker, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("expected success, got err=%v isErr=%v (%s)", err, res.IsError, extractToolText(res))
	}
	if gotReq.Asset != purserpb.CryptoAsset_CRYPTO_ASSET_USDC {
		t.Errorf("blank asset should default to USDC enum, got %v", gotReq.Asset)
	}
	if gotReq.ExpectedAmountCents != 2500 || gotReq.TenantId != "t1" {
		t.Errorf("amount/tenant not forwarded: %+v", gotReq)
	}
	r, ok := out.(TopupResult)
	if !ok || r.TopupID != "tp1" {
		t.Fatalf("unexpected result: %T %+v", out, out)
	}
	if r.Currency != "GBP" || r.Conversion == nil || r.Conversion.EURAmountCents != 2895 || r.Conversion.ReferenceDate != "2026-09-16" {
		t.Errorf("presentment amount and EUR credit not stated: %+v", r)
	}
	if !strings.Contains(r.Message, "25.00 GBP = 28.95 EUR at 0.8636 GBP per EUR (ECB reference date 2026-09-16)") {
		t.Errorf("message does not state the EUR credit and rate: %q", r.Message)
	}
}

func TestHandleCheckTopup_CompletedStatesEURCreditAndRate(t *testing.T) {
	sc := clientstest.Clients(clientstest.WithPurser(&clientstest.FakePurser{
		GetCryptoTopupFn: func(_ context.Context, id string) (*purserpb.CryptoTopup, error) {
			return &purserpb.CryptoTopup{
				Id: id, Status: "completed", CreditedAmountCents: 4273, CreditedAmountCurrency: "EUR", TxHash: "0xtx",
				Fx: &purserpb.FxConversion{OriginalAmountCents: 5000, OriginalCurrency: "USD", EurAmountCents: 4273, UnitsPerEur: "1.1702", Source: "ecb", ReferenceDate: "2026-09-15"},
			}, nil
		},
	}))
	_, out, err := handleCheckTopup(toolsCtx("t1"), CheckTopupInput{TopupID: "tp1"}, sc, clientstest.DiscardLogger())
	if err != nil {
		t.Fatal(err)
	}
	r := out.(CheckTopupResult)
	if r.Conversion == nil || r.Conversion.OriginalAmountCents != 5000 || r.Conversion.UnitsPerEUR != "1.1702" {
		t.Fatalf("conversion = %+v", r.Conversion)
	}
	want := "Payment confirmed! 42.73 EUR credited to your balance (tx: 0xtx). Locked quote: 50.00 USD = 42.73 EUR at 1.1702 USD per EUR (ECB reference date 2026-09-15)."
	if r.Message != want {
		t.Fatalf("message = %q, want %q", r.Message, want)
	}
}

func TestHandleTopupBalance_ETHEnum(t *testing.T) {
	var gotReq *purserpb.CreateCryptoTopupRequest
	p := &clientstest.FakePurser{
		CreateCryptoTopupFn: func(_ context.Context, req *purserpb.CreateCryptoTopupRequest) (*purserpb.CreateCryptoTopupResponse, error) {
			gotReq = req
			return &purserpb.CreateCryptoTopupResponse{TopupId: "tp2", ExpiresAt: timestamppb.New(time.Unix(1000, 0))}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	checker := preflight.NewChecker(sc, clientstest.DiscardLogger())
	if _, _, err := handleTopupBalance(toolsCtx("t1"), TopupBalanceInput{AmountCents: 100, Asset: "eth"}, sc, checker, clientstest.DiscardLogger()); err != nil {
		t.Fatal(err)
	}
	if gotReq.Asset != purserpb.CryptoAsset_CRYPTO_ASSET_ETH {
		t.Errorf("asset 'eth' should map to ETH enum (case-insensitive), got %v", gotReq.Asset)
	}
}

func TestHandleStartPostpaidSetupStripe(t *testing.T) {
	var gotTenant, gotTier string
	p := &clientstest.FakePurser{
		GetBillingDetailsFn: func(context.Context, string) (*purserpb.BillingDetails, error) {
			return &purserpb.BillingDetails{IsComplete: true}, nil
		},
		GetBillingStatusFn: func(context.Context, string) (*purserpb.BillingStatusResponse, error) {
			return &purserpb.BillingStatusResponse{SetupProviders: []string{"stripe"}}, nil
		},
		CreateStripeCheckoutSessionFn: func(_ context.Context, tenantID, tierID, period, successURL, cancelURL string) (*purserpb.CreateStripeCheckoutResponse, error) {
			gotTenant, gotTier = tenantID, tierID
			if period != "monthly" || successURL == "" || cancelURL == "" {
				t.Fatalf("unexpected Stripe args: %q %q %q", period, successURL, cancelURL)
			}
			return &purserpb.CreateStripeCheckoutResponse{SessionId: "cs_1", CheckoutUrl: "https://checkout.stripe.test/cs_1"}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	checker := preflight.NewChecker(sc, clientstest.DiscardLogger())
	res, out, err := handleStartPostpaidSetup(toolsCtx("tenant-1"), StartPostpaidSetupInput{
		Provider: "stripe", TierID: "tier-1", SuccessURL: "https://app.test/ok", CancelURL: "https://app.test/no",
	}, sc, checker, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("expected success, got err=%v result=%s", err, extractToolText(res))
	}
	result, ok := out.(PostpaidSetupResult)
	if !ok || result.SetupID != "cs_1" || result.Status != "action_required" {
		t.Fatalf("result = %T %+v", out, out)
	}
	if gotTenant != "tenant-1" || gotTier != "tier-1" {
		t.Fatalf("tenant/tier = %s/%s", gotTenant, gotTier)
	}
}

func TestHandleCompleteMolliePostpaidSetup(t *testing.T) {
	p := &clientstest.FakePurser{
		GetBillingDetailsFn: func(context.Context, string) (*purserpb.BillingDetails, error) {
			return &purserpb.BillingDetails{IsComplete: true}, nil
		},
		CreateMollieSubscriptionFn: func(_ context.Context, tenantID, tierID, mandateID, description string) (*purserpb.CreateMollieSubscriptionResponse, error) {
			if tenantID != "tenant-1" || tierID != "tier-1" || mandateID != "" || description == "" {
				t.Fatalf("unexpected Mollie args: %s %s %s %s", tenantID, tierID, mandateID, description)
			}
			return &purserpb.CreateMollieSubscriptionResponse{SubscriptionId: "sub_1", Status: "active"}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	checker := preflight.NewChecker(sc, clientstest.DiscardLogger())
	res, out, err := handleCompleteMolliePostpaidSetup(toolsCtx("tenant-1"), CompleteMolliePostpaidSetupInput{TierID: "tier-1"}, sc, checker, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("expected success, got err=%v result=%s", err, extractToolText(res))
	}
	result, ok := out.(PostpaidSetupResult)
	if !ok || result.SetupID != "sub_1" || result.Status != "confirmed" {
		t.Fatalf("result = %T %+v", out, out)
	}
}

// ---- check_topup ----

func TestHandleCheckTopup_StatusMessages(t *testing.T) {
	cases := []struct {
		status        string
		wantConfirmed bool
		wantInMsg     string
	}{
		{"completed", true, "confirmed"},
		{"confirming", false, "confirmations"},
		{"pending", false, "not yet received"},
		{"expired", false, "expired"},
		{"weird", false, "weird"},
	}
	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			sc := clientstest.Clients(clientstest.WithPurser(&clientstest.FakePurser{
				GetCryptoTopupFn: func(_ context.Context, id string) (*purserpb.CryptoTopup, error) {
					return &purserpb.CryptoTopup{Id: id, Status: tc.status, CreditedAmountCents: 500, TxHash: "0xtx"}, nil
				},
			}))
			res, out, err := handleCheckTopup(toolsCtx("t1"), CheckTopupInput{TopupID: "tp1"}, sc, clientstest.DiscardLogger())
			if err != nil || res.IsError {
				t.Fatalf("status %s: err=%v isErr=%v", tc.status, err, res.IsError)
			}
			r, ok := out.(CheckTopupResult)
			if !ok {
				t.Fatalf("unexpected result type %T", out)
			}
			if r.Confirmed != tc.wantConfirmed {
				t.Errorf("status %s: Confirmed=%v want %v", tc.status, r.Confirmed, tc.wantConfirmed)
			}
			if !strings.Contains(strings.ToLower(r.Message), strings.ToLower(tc.wantInMsg)) {
				t.Errorf("status %s: message %q should mention %q", tc.status, r.Message, tc.wantInMsg)
			}
		})
	}
}

func TestHandleCheckTopup_Guards(t *testing.T) {
	// No auth → jsonrpc error.
	sc := clientstest.Clients(clientstest.WithPurser(&clientstest.FakePurser{}))
	if _, _, err := handleCheckTopup(context.Background(), CheckTopupInput{TopupID: "x"}, sc, clientstest.DiscardLogger()); err == nil {
		t.Fatal("missing tenant should error")
	}
	// Empty topup_id → tool error, no backend call.
	p := &clientstest.FakePurser{}
	sc = clientstest.Clients(clientstest.WithPurser(p))
	res, _, err := handleCheckTopup(toolsCtx("t1"), CheckTopupInput{TopupID: ""}, sc, clientstest.DiscardLogger())
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("empty topup_id should be a tool error, got err=%v res=%v", err, res)
	}
	if p.Calls != 0 {
		t.Fatalf("must not reach Purser without a topup_id, got %d calls", p.Calls)
	}
}

// ---- get_payment_options (tenant-bound; auth required) ----

func TestHandleGetPaymentOptions(t *testing.T) {
	sc := clientstest.Clients(clientstest.WithPurser(&clientstest.FakePurser{
		GetPaymentRequirementsFn: func(_ context.Context, tenantID, resource string) (*purserpb.PaymentRequirements, error) {
			if tenantID != "t1" {
				t.Errorf("payment options tenant = %q, want t1", tenantID)
			}
			return &purserpb.PaymentRequirements{
				X402Version: 1,
				Accepts: []*purserpb.PaymentRequirement{
					{Network: "base", Asset: "0xusdc", PayTo: "0xpay"},
				},
			}, nil
		},
	}))
	res, out, err := handleGetPaymentOptions(toolsCtx("t1"), GetPaymentOptionsInput{}, sc, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("expected success, got err=%v isErr=%v", err, res.IsError)
	}
	r, ok := out.(GetPaymentOptionsResult)
	if !ok || len(r.Options) != 1 {
		t.Fatalf("unexpected result: %T %+v", out, out)
	}
	if r.Options[0].DisplayName != "Base (Coinbase L2)" {
		t.Errorf("network display name not humanized: %q", r.Options[0].DisplayName)
	}
}

func TestHandleSubmitPayment_PreservesStableTerminalCode(t *testing.T) {
	p := &clientstest.FakePurser{
		VerifyX402PaymentFn: func(_ context.Context, tenantID string, _ *x402pb.X402PaymentPayload, _ string) (*purserpb.VerifyX402PaymentResponse, error) {
			return &purserpb.VerifyX402PaymentResponse{Valid: tenantID == "t1"}, nil
		},
		SettleX402PaymentFn: func(_ context.Context, _ string, _ *x402pb.X402PaymentPayload, _ string) (*purserpb.SettleX402PaymentResponse, error) {
			return &purserpb.SettleX402PaymentResponse{
				Success: false, Error: "authorization already used", ErrorCode: "AUTHORIZATION_USED",
			}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	res, out, err := handleSubmitPayment(billingOwnerToolsCtx("t1"), SubmitPaymentInput{Payment: v2PaymentSignature()}, sc, clientstest.DiscardLogger())
	if err != nil || res == nil || res.IsError {
		t.Fatalf("terminal settlement must be a machine-readable tool result: err=%v result=%v", err, res)
	}
	result, ok := out.(SubmitPaymentResult)
	if !ok {
		t.Fatalf("result type = %T, want SubmitPaymentResult", out)
	}
	if result.Success || result.SettlementStatus != "failed" || result.ErrorCode != "AUTHORIZATION_USED" {
		t.Fatalf("unexpected terminal settlement result: %+v", result)
	}
	if result.Message != "authorization already used" {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestHandleSubmitPayment_ReturnsStructuredSettlementPending(t *testing.T) {
	p := &clientstest.FakePurser{
		VerifyX402PaymentFn: func(_ context.Context, _ string, _ *x402pb.X402PaymentPayload, _ string) (*purserpb.VerifyX402PaymentResponse, error) {
			return &purserpb.VerifyX402PaymentResponse{Valid: true}, nil
		},
		SettleX402PaymentFn: func(_ context.Context, _ string, _ *x402pb.X402PaymentPayload, _ string) (*purserpb.SettleX402PaymentResponse, error) {
			return &purserpb.SettleX402PaymentResponse{
				Success: false, Error: "awaiting canonical receipt", ErrorCode: "SETTLEMENT_PENDING",
				TxHash: "0xabc", Network: "eip155:8453",
			}, nil
		},
	}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	res, out, err := handleSubmitPayment(billingOwnerToolsCtx("t1"), SubmitPaymentInput{Payment: v2PaymentSignature()}, sc, clientstest.DiscardLogger())
	if err != nil || res == nil || res.IsError {
		t.Fatalf("pending settlement must be a machine-readable tool result: err=%v result=%v", err, res)
	}
	result, ok := out.(SubmitPaymentResult)
	if !ok || result.Success || result.SettlementStatus != "pending" || result.ErrorCode != "SETTLEMENT_PENDING" ||
		result.TxHash != "0xabc" || result.Network != "eip155:8453" {
		t.Fatalf("unexpected pending settlement result: %T %+v", out, out)
	}
}

func TestHandleSubmitPaymentMemberMayFundViewerResource(t *testing.T) {
	verified := false
	p := &clientstest.FakePurser{VerifyX402PaymentFn: func(_ context.Context, _ string, _ *x402pb.X402PaymentPayload, _ string) (*purserpb.VerifyX402PaymentResponse, error) {
		verified = true
		return &purserpb.VerifyX402PaymentResponse{Valid: true}, nil
	}, SettleX402PaymentFn: func(_ context.Context, _ string, _ *x402pb.X402PaymentPayload, _ string) (*purserpb.SettleX402PaymentResponse, error) {
		return &purserpb.SettleX402PaymentResponse{Success: true}, nil
	}}
	commodore := &clientstest.FakeCommodore{ResolveArtifactPlaybackIDFn: func(_ context.Context, _ string) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
		return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: true, TenantId: "t1"}, nil
	}}
	sc := clientstest.Clients(clientstest.WithPurser(p), clientstest.WithCommodore(commodore))
	ctx := toolsCtx("t1")
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "member")
	ctx = context.WithValue(ctx, ctxkeys.KeyUser, &middleware.UserContext{UserID: "member", TenantID: "t1", Role: "member"})
	res, out, err := handleSubmitPayment(ctx, SubmitPaymentInput{
		Payment: v2PaymentSignature(), Resource: "viewer://playback-id",
	}, sc, clientstest.DiscardLogger())
	if err != nil || res == nil || res.IsError {
		t.Fatalf("authorization denial must be a structured result: err=%v result=%v", err, res)
	}
	result, ok := out.(SubmitPaymentResult)
	if !ok || !result.Success || !verified {
		t.Fatalf("member viewer payment was not settled: verified=%v result=%T %+v", verified, out, out)
	}
}

func TestHandleGetPaymentOptions_AuthRequired(t *testing.T) {
	p := &clientstest.FakePurser{}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	res, _, err := handleGetPaymentOptions(context.Background(), GetPaymentOptionsInput{}, sc, clientstest.DiscardLogger())
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("missing auth should be a tool error, got err=%v res=%v", err, res)
	}
	if !strings.Contains(extractToolText(res), "authentication required") {
		t.Fatalf("unexpected auth error: %q", extractToolText(res))
	}
	if p.Calls != 0 {
		t.Fatalf("auth gate must short-circuit before Purser, got %d calls", p.Calls)
	}
}

// An in-band Purser error string is surfaced as a tool error.
func TestHandleGetPaymentOptions_InBandError(t *testing.T) {
	sc := clientstest.Clients(clientstest.WithPurser(&clientstest.FakePurser{
		GetPaymentRequirementsFn: func(context.Context, string, string) (*purserpb.PaymentRequirements, error) {
			return &purserpb.PaymentRequirements{Error: "x402 disabled"}, nil
		},
	}))
	res, _, err := handleGetPaymentOptions(toolsCtx("t1"), GetPaymentOptionsInput{}, sc, clientstest.DiscardLogger())
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("in-band error should be a tool error, got err=%v res=%v", err, res)
	}
	if !strings.Contains(extractToolText(res), "x402 disabled") {
		t.Errorf("error text not surfaced: %q", extractToolText(res))
	}
}

// networkDisplayName humanizes known chains and passes through unknowns.
func TestNetworkDisplayName(t *testing.T) {
	cases := map[string]string{
		"base":         "Base (Coinbase L2)",
		"BASE-SEPOLIA": "Base Sepolia (Testnet)",
		"arbitrum":     "Arbitrum One",
		"ethereum":     "Ethereum Mainnet",
		"solana":       "solana", // unknown → passthrough
	}
	for in, want := range cases {
		if got := networkDisplayName(in); got != want {
			t.Errorf("networkDisplayName(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---- update_billing_details ----

func TestHandleUpdateBillingDetails(t *testing.T) {
	// No auth.
	scNoAuth := clientstest.Clients(clientstest.WithPurser(&clientstest.FakePurser{}))
	if _, _, err := handleUpdateBillingDetails(context.Background(), UpdateBillingDetailsInput{}, scNoAuth, clientstest.DiscardLogger()); err == nil {
		t.Fatal("missing tenant should error")
	}

	// Missing required address fields → tool error before backend.
	p := &clientstest.FakePurser{}
	sc := clientstest.Clients(clientstest.WithPurser(p))
	res, _, err := handleUpdateBillingDetails(toolsCtx("t1"), UpdateBillingDetailsInput{Line1: "x"}, sc, clientstest.DiscardLogger())
	if err != nil || !res.IsError {
		t.Fatalf("incomplete address should be a tool error, got err=%v res=%v", err, res)
	}
	if p.Calls != 0 {
		t.Fatalf("must not reach Purser with incomplete address, got %d calls", p.Calls)
	}

	// Invalid country code → tool error.
	res, _, err = handleUpdateBillingDetails(toolsCtx("t1"), UpdateBillingDetailsInput{
		Line1: "1 Main", City: "Berlin", PostalCode: "10115", Country: "ZZ",
	}, sc, clientstest.DiscardLogger())
	if err != nil || !res.IsError {
		t.Fatalf("invalid country should be a tool error, got err=%v res=%v", err, res)
	}

	// Happy path: country normalized and Line2 folded into a multi-line street.
	var gotReq *purserpb.UpdateBillingDetailsRequest
	pOK := &clientstest.FakePurser{
		UpdateBillingDetailsFn: func(_ context.Context, req *purserpb.UpdateBillingDetailsRequest) (*purserpb.BillingDetails, error) {
			gotReq = req
			return &purserpb.BillingDetails{TenantId: req.TenantId, IsComplete: true}, nil
		},
	}
	scOK := clientstest.Clients(clientstest.WithPurser(pOK))
	res, _, err = handleUpdateBillingDetails(toolsCtx("tenant-9"), UpdateBillingDetailsInput{
		Name: "Example GmbH", Email: "billing@example.com", Line1: "1 Main", Line2: "Apt 4", City: "Berlin", PostalCode: "10115", Country: "de",
	}, scOK, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("expected success, got err=%v isErr=%v (%s)", err, res.IsError, extractToolText(res))
	}
	if gotReq.Address == nil || gotReq.Address.Country != "DE" {
		t.Errorf("country not normalized to ISO upper, got %+v", gotReq.Address)
	}
	if gotReq.Address.Street != "1 Main\nApt 4" {
		t.Errorf("Line2 should fold into street, got %q", gotReq.Address.Street)
	}
}

// ---- toolErrorWithResolution helper ----

func TestToolErrorWithResolution(t *testing.T) {
	res, meta, err := toolErrorWithResolution(preflight.Blocker{
		Message:    "Top up required",
		Resolution: "Call topup_balance",
		Tool:       "topup_balance",
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected IsError result, got err=%v res=%v", err, res)
	}
	text := extractToolText(res)
	if !strings.Contains(text, "Top up required") || !strings.Contains(text, "Call topup_balance") || !strings.Contains(text, "topup_balance") {
		t.Errorf("resolution text incomplete: %q", text)
	}
	if _, ok := meta.(preflight.Blocker); !ok {
		t.Errorf("blocker should be returned as structured meta, got %T", meta)
	}
}

// ---- change_billing_tier ----

// The tool runs the changeBillingTier mutation: a scheduled downgrade comes
// back with its pending tier and date, and a typed refusal keeps its code.
func TestHandleChangeBillingTier(t *testing.T) {
	effective := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &clientstest.FakePurser{
		ChangeBillingTierFn: func(_ context.Context, req *purserpb.ChangeBillingTierRequest) (*purserpb.ChangeBillingTierResponse, error) {
			if req.GetTenantId() != "t1" || req.GetTierId() != "tier-dev" || req.GetRequestId() == "" {
				t.Fatalf("ChangeBillingTier(%v), want t1, tier-dev and a request ID", req)
			}
			return &purserpb.ChangeBillingTierResponse{Success: true, Message: "Downgrade scheduled", PendingTierId: "tier-dev", EffectiveAt: timestamppb.New(effective)}, nil
		},
		GetBillingTierFn: func(_ context.Context, tierID string) (*purserpb.BillingTier, error) {
			return &purserpb.BillingTier{Id: tierID, DisplayName: "Developer"}, nil
		},
	}
	resolver := &resolvers.Resolver{Clients: clientstest.Clients(clientstest.WithPurser(p)), Logger: clientstest.DiscardLogger()}
	res, out, err := handleChangeBillingTier(billingOwnerToolsCtx("t1"), ChangeBillingTierInput{TierID: " tier-dev "}, resolver, clientstest.DiscardLogger())
	if err != nil || res.IsError {
		t.Fatalf("change_billing_tier = %+v, %v", res, err)
	}
	got, ok := out.(ChangeBillingTierResult)
	if !ok || !got.Success || got.PendingTierID != "tier-dev" || got.PendingTierName != "Developer" || got.EffectiveAt != "2026-12-01T00:00:00Z" {
		t.Fatalf("result = %+v", out)
	}

	refusing := &clientstest.FakePurser{
		ChangeBillingTierFn: func(context.Context, *purserpb.ChangeBillingTierRequest) (*purserpb.ChangeBillingTierResponse, error) {
			st, stErr := status.New(codes.FailedPrecondition, "plan arranged").WithDetails(&errdetails.ErrorInfo{
				Reason: "OUTSTANDING_GRANT", Domain: "billing.frameworks.network", Metadata: map[string]string{"public_message": "Your plan is arranged by FrameWorks."},
			})
			if stErr != nil {
				t.Fatal(stErr)
			}
			return nil, st.Err()
		},
	}
	resolver = &resolvers.Resolver{Clients: clientstest.Clients(clientstest.WithPurser(refusing)), Logger: clientstest.DiscardLogger()}
	res, _, err = handleChangeBillingTier(billingOwnerToolsCtx("t1"), ChangeBillingTierInput{TierID: "tier-pro"}, resolver, clientstest.DiscardLogger())
	if err != nil || !res.IsError || !strings.Contains(extractToolText(res), "Your plan is arranged by FrameWorks. (code: OUTSTANDING_GRANT)") {
		t.Fatalf("refusal = %+v, %v", res, err)
	}

	if _, _, err = handleChangeBillingTier(context.Background(), ChangeBillingTierInput{TierID: "tier-pro"}, resolver, clientstest.DiscardLogger()); err == nil {
		t.Fatal("missing tenant must return a jsonrpc auth error")
	}
}

func TestEnablePrepaidUsageOwnTenantAndTypedPendingResult(t *testing.T) {
	p := &clientstest.FakePurser{EnablePrepaidUsageFn: func(_ context.Context, tenant string) (*purserpb.EnablePrepaidUsageResponse, error) {
		if tenant != "own-tenant" {
			t.Fatalf("unexpected funding target %q", tenant)
		}
		return &purserpb.EnablePrepaidUsageResponse{Activated: true, TierName: "payg", BillingModel: "prepaid"}, nil
	}}
	r := &resolvers.Resolver{Clients: clientstest.Clients(clientstest.WithPurser(p)), Logger: clientstest.DiscardLogger()}
	if _, _, authErr := handleEnablePrepaidUsage(context.Background(), r); authErr == nil {
		t.Fatal("unauthenticated funding request accepted")
	}
	result, output, err := handleEnablePrepaidUsage(billingOwnerToolsCtx("own-tenant"), r)
	if err != nil || result.IsError || output.(map[string]any)["activated"] != true {
		t.Fatalf("funding result=%+v output=%+v error=%v", result, output, err)
	}
	p.EnablePrepaidUsageFn = func(context.Context, string) (*purserpb.EnablePrepaidUsageResponse, error) {
		st, detailErr := status.New(codes.FailedPrecondition, "database private host").WithDetails(&errdetails.ErrorInfo{Domain: "billing.frameworks.network", Reason: "PREPAID_ACTIVATION_PENDING", Metadata: map[string]string{"public_message": "Your PAYG choice is saved. Refresh billing."}})
		if detailErr != nil {
			t.Fatal(detailErr)
		}
		return nil, st.Err()
	}
	result, _, err = handleEnablePrepaidUsage(billingOwnerToolsCtx("own-tenant"), r)
	if err != nil || !result.IsError || result.StructuredContent.(map[string]any)["code"] != "PREPAID_ACTIVATION_PENDING" || strings.Contains(extractToolText(result), "private") {
		t.Fatalf("unsafe funding refusal=%+v err=%v", result, err)
	}
}

func TestHandlePayInvoicePassesOnThePaymentRefusal(t *testing.T) {
	for reason, message := range map[string]string{
		"PAYMENT_PROCESSING": "A payment for this invoice is already being processed. Please don't pay again.",
		"PAYMENT_RECEIVED":   "This payment has already been received. Please don't pay again.",
		"PAYMENT_ENDED":      "This payment can't continue. If you may already have paid, don't pay again. Contact support to check first.",
	} {
		t.Run(reason, func(t *testing.T) {
			refusal, err := status.New(codes.FailedPrecondition, message).WithDetails(&errdetails.ErrorInfo{
				Domain: "billing.frameworks.network", Reason: reason, Metadata: map[string]string{"public_message": message},
			})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			p, checker := purserTools(&clientstest.FakePurser{
				GetBillingDetailsFn: func(context.Context, string) (*purserpb.BillingDetails, error) {
					return &purserpb.BillingDetails{IsComplete: true}, nil
				},
				CreatePaymentFn: func(context.Context, *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
					calls++
					return nil, refusal.Err()
				},
			})
			result, _, err := handlePayInvoice(toolsCtx("t1"), PayInvoiceInput{InvoiceID: "invoice-1", Method: "card"},
				clientstest.Clients(clientstest.WithPurser(p)), checker, clientstest.DiscardLogger())
			if want := message + " (code: " + reason + ")"; err != nil || !result.IsError || extractToolText(result) != want || calls != 1 {
				t.Fatalf("pay_invoice = %q, %v after %d calls, want %q after one", extractToolText(result), err, calls, want)
			}
		})
	}
}

// An agent acts on this text. Only an answer that rules out a payment may read as one that can be sent again.
func TestHandlePayInvoiceErrors(t *testing.T) {
	const (
		secret      = "pq: secret detail at 10.0.0.1"
		unconfirmed = "We couldn't confirm the payment. Don't pay again or retry until its status has been checked. " +
			"A payment shown as failed in billing://payments may still have gone through."
		earlier = " If an earlier request may have started a payment, check its status before you pay again."
	)
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"unavailable":          {status.Error(codes.Unavailable, secret), unconfirmed},
		"deadline exceeded":    {status.Error(codes.DeadlineExceeded, secret), unconfirmed},
		"canceled":             {status.Error(codes.Canceled, secret), unconfirmed},
		"unknown":              {status.Error(codes.Unknown, secret), unconfirmed},
		"aborted":              {status.Error(codes.Aborted, secret), unconfirmed},
		"resource exhausted":   {status.Error(codes.ResourceExhausted, secret), unconfirmed},
		"already exists":       {status.Error(codes.AlreadyExists, secret), unconfirmed},
		"internal":             {status.Error(codes.Internal, secret), unconfirmed},
		"data loss":            {status.Error(codes.DataLoss, secret), unconfirmed},
		"plain error":          {errors.New(secret), unconfirmed},
		"plain deadline error": {context.DeadlineExceeded, unconfirmed},
		"invalid argument": {status.Error(codes.InvalidArgument, secret),
			"The payment request isn't valid, or its method isn't available." + earlier},
		"not found": {status.Error(codes.NotFound, secret),
			"The invoice wasn't found, or it can't be paid." + earlier},
		"permission denied": {status.Error(codes.PermissionDenied, secret),
			"You don't have permission to pay this invoice." + earlier},
		"unauthenticated": {status.Error(codes.Unauthenticated, secret),
			"This request isn't signed in." + earlier},
		"failed precondition": {status.Error(codes.FailedPrecondition, secret),
			"This invoice can't be paid in its current state." + earlier},
	} {
		for _, method := range []string{"card", "crypto_usdc"} {
			t.Run(name+"/"+method, func(t *testing.T) {
				calls := 0
				p, checker := purserTools(&clientstest.FakePurser{
					GetBillingDetailsFn: func(context.Context, string) (*purserpb.BillingDetails, error) {
						return &purserpb.BillingDetails{IsComplete: true}, nil
					},
					CreatePaymentFn: func(context.Context, *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
						calls++
						return nil, tc.err
					},
				})
				logger, logs := logtest.NewNullLogger()
				result, _, err := handlePayInvoice(toolsCtx("t1"), PayInvoiceInput{InvoiceID: "invoice-1", Method: method},
					clientstest.Clients(clientstest.WithPurser(p)), checker, logger)
				if err != nil || !result.IsError || extractToolText(result) != tc.want || calls != 1 {
					t.Errorf("pay_invoice = %q, %v after %d calls, want %q after one", extractToolText(result), err, calls, tc.want)
				}
				if entry := logs.LastEntry(); entry == nil || !errors.Is(entry.Data["error"].(error), tc.err) || entry.Data["invoice_id"] != "invoice-1" || len(entry.Data) != 2 {
					t.Errorf("log entry = %+v, want the full error with only the invoice", entry)
				}
			})
		}
	}
}

func TestHandlePayInvoiceBillingDetailsErrorComesBeforeThePayment(t *testing.T) {
	p, checker := purserTools(&clientstest.FakePurser{
		GetBillingDetailsFn: func(context.Context, string) (*purserpb.BillingDetails, error) {
			return nil, status.Error(codes.Unavailable, "pq: secret detail")
		},
		CreatePaymentFn: func(context.Context, *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
			t.Error("a payment was requested without billing details")
			return nil, errors.New("unexpected")
		},
	})
	result, _, err := handlePayInvoice(toolsCtx("t1"), PayInvoiceInput{InvoiceID: "invoice-1", Method: "card"},
		clientstest.Clients(clientstest.WithPurser(p)), checker, clientstest.DiscardLogger())
	text := extractToolText(result)
	if err != nil || !result.IsError || !strings.Contains(text, "update_billing_details") ||
		strings.Contains(text, "secret") || strings.Contains(text, "confirm the payment") {
		t.Fatalf("pay_invoice = %q, %v, want the missing billing details", text, err)
	}
}

func TestHandlePayInvoiceReturnsTheCheckout(t *testing.T) {
	p, checker := purserTools(&clientstest.FakePurser{
		GetBillingDetailsFn: func(context.Context, string) (*purserpb.BillingDetails, error) {
			return &purserpb.BillingDetails{IsComplete: true}, nil
		},
		CreatePaymentFn: func(context.Context, *purserpb.PaymentRequest) (*purserpb.PaymentResponse, error) {
			return &purserpb.PaymentResponse{Id: "payment-1", Status: "pending", PaymentUrl: "https://checkout.example/1"}, nil
		},
	})
	result, output, err := handlePayInvoice(toolsCtx("t1"), PayInvoiceInput{InvoiceID: "invoice-1", Method: "card"},
		clientstest.Clients(clientstest.WithPurser(p)), checker, clientstest.DiscardLogger())
	if payment, ok := output.(PayInvoiceResult); err != nil || result.IsError || !ok || payment.PaymentURL != "https://checkout.example/1" || payment.PaymentID != "payment-1" {
		t.Fatalf("pay_invoice = %+v, %+v, %v", result, output, err)
	}
}
