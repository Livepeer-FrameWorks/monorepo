package grpc

import (
	"encoding/json"
	"reflect"
	"testing"

	"frameworks/api_billing/internal/handlers"
	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

func TestCompleteCryptoProfileOnlyRequestsMissingCustomerType(t *testing.T) {
	r := handlers.CryptoDocumentRequirement{
		NeedsFullDocument: true, RequiresCustomerType: true, RequiresCompleteProfile: true,
		Profile: handlers.CryptoBillingProfile{Name: "Customer", Email: "payer@example.test",
			Address: json.RawMessage(`{"street":"Main 1","city":"Amsterdam","postal_code":"1000AA","country":"NL"}`)},
	}
	if fields := cryptoBillingProfileRequiredFields(r); !reflect.DeepEqual(fields, []string{"customer_type"}) {
		t.Fatalf("complete profile must only request missing customer_type, got %v", fields)
	}
}

func TestCryptoBillingProfileRequiredErrorCarriesStableDetails(t *testing.T) {
	err := cryptoBillingProfileRequiredError(handlers.CryptoDocumentRequirement{NeedsFullDocument: true})
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition {
		t.Fatalf("status = (%v, %v)", st, ok)
	}
	for _, detail := range st.Details() {
		if info, isInfo := detail.(*errdetails.ErrorInfo); isInfo {
			if info.GetReason() != "BILLING_PROFILE_REQUIRED" {
				t.Fatalf("reason = %q", info.GetReason())
			}
			if info.GetMetadata()["required_fields"] != "name,email,street,city,postal_code,country" {
				t.Fatalf("required_fields = %q", info.GetMetadata()["required_fields"])
			}
			return
		}
	}
	t.Fatal("missing ErrorInfo detail")
}

// newGuardServer builds a PurserServer backed by a sqlmock with NO expectations.
// These tests only exercise request-validation guards that must return before
// any DB access; if a guard fails to short-circuit and a query fires, the
// unexpected query surfaces as an error and the assertion below catches it.
func newGuardServer(t *testing.T) *PurserServer {
	t.Helper()
	mockDB, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	return &PurserServer{db: mockDB, logger: logging.NewLogger()}
}

// newProfileGuardServer answers the tenant presentment-currency lookup that
// top-up guards run before validating amounts.
func newProfileGuardServer(t *testing.T, tenantID, presentmentCurrency string) *PurserServer {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	expectCollectionProfile(mock, tenantID, presentmentCurrency)
	return &PurserServer{db: mockDB, logger: logging.NewLogger()}
}

// TestMethodInputGuards asserts the InvalidArgument validation guards at the top
// of large gRPC methods. An explicit service-auth context bypasses tenant scope,
// so the empty-required-field guards are reached directly.
func TestMethodInputGuards(t *testing.T) {
	ctx := serviceTestContext()

	cases := []struct {
		name string
		call func(s *PurserServer) error
		want codes.Code
	}{
		// Prepaid balance mutations.
		{"TopupBalance empty tenant", func(s *PurserServer) error {
			_, err := s.TopupBalance(ctx, &purserpb.TopupBalanceRequest{AmountCents: 100})
			return err
		}, codes.InvalidArgument},
		{"TopupBalance non-positive amount", func(s *PurserServer) error {
			_, err := s.TopupBalance(ctx, &purserpb.TopupBalanceRequest{TenantId: "t1", AmountCents: 0})
			return err
		}, codes.InvalidArgument},
		{"DeductBalance empty tenant", func(s *PurserServer) error {
			_, err := s.DeductBalance(ctx, &purserpb.DeductBalanceRequest{AmountCents: 100})
			return err
		}, codes.InvalidArgument},
		{"DeductBalance non-positive amount", func(s *PurserServer) error {
			_, err := s.DeductBalance(ctx, &purserpb.DeductBalanceRequest{TenantId: "t1", AmountCents: -1})
			return err
		}, codes.InvalidArgument},
		{"AdjustBalance empty tenant", func(s *PurserServer) error {
			_, err := s.AdjustBalance(ctx, &purserpb.AdjustBalanceRequest{Description: "x"})
			return err
		}, codes.InvalidArgument},
		{"AdjustBalance empty description", func(s *PurserServer) error {
			_, err := s.AdjustBalance(ctx, &purserpb.AdjustBalanceRequest{TenantId: "t1"})
			return err
		}, codes.InvalidArgument},
		// A balance call without a reference would apply twice when re-sent.
		{"TopupBalance without reference", func(s *PurserServer) error {
			_, err := s.TopupBalance(ctx, &purserpb.TopupBalanceRequest{TenantId: "t1", AmountCents: 100, Description: "x"})
			return err
		}, codes.InvalidArgument},
		{"DeductBalance without reference type", func(s *PurserServer) error {
			id := "11111111-1111-1111-1111-111111111111"
			_, err := s.DeductBalance(ctx, &purserpb.DeductBalanceRequest{TenantId: "t1", AmountCents: 100, Description: "x", ReferenceId: &id})
			return err
		}, codes.InvalidArgument},
		{"AdjustBalance without reference", func(s *PurserServer) error {
			_, err := s.AdjustBalance(ctx, &purserpb.AdjustBalanceRequest{TenantId: "t1", AmountCents: -100, Description: "x"})
			return err
		}, codes.InvalidArgument},
		{"AdjustBalance reference that is not a UUID", func(s *PurserServer) error {
			id, kind := "invoice-7", "operator_adjustment"
			_, err := s.AdjustBalance(ctx, &purserpb.AdjustBalanceRequest{TenantId: "t1", AmountCents: -100, Description: "x", ReferenceId: &id, ReferenceType: &kind})
			return err
		}, codes.InvalidArgument},

		// Prepaid reads.
		{"GetPrepaidBalance empty tenant", func(s *PurserServer) error {
			_, err := s.GetPrepaidBalance(ctx, &purserpb.GetPrepaidBalanceRequest{})
			return err
		}, codes.InvalidArgument},
		{"ListBalanceTransactions empty tenant", func(s *PurserServer) error {
			_, err := s.ListBalanceTransactions(ctx, &purserpb.ListBalanceTransactionsRequest{})
			return err
		}, codes.InvalidArgument},

		// Card top-up: every required-field branch.
		{"CreateCardTopup empty tenant", func(s *PurserServer) error {
			_, err := s.CreateCardTopup(ctx, &purserpb.CreateCardTopupRequest{AmountCents: 100})
			return err
		}, codes.InvalidArgument},
		{"CreateCardTopup non-positive amount", func(s *PurserServer) error {
			_, err := s.CreateCardTopup(ctx, &purserpb.CreateCardTopupRequest{TenantId: "t1", AmountCents: 0})
			return err
		}, codes.InvalidArgument},
		{"CreateCardTopup missing urls", func(s *PurserServer) error {
			_, err := s.CreateCardTopup(ctx, &purserpb.CreateCardTopupRequest{TenantId: "t1", AmountCents: 100})
			return err
		}, codes.InvalidArgument},
		{"CreateCardTopup bad provider", func(s *PurserServer) error {
			_, err := s.CreateCardTopup(ctx, &purserpb.CreateCardTopupRequest{
				TenantId: "t1", AmountCents: 100, SuccessUrl: "https://x/ok", CancelUrl: "https://x/no", Provider: "paypal",
			})
			return err
		}, codes.InvalidArgument},
		{"CreateCardTopup below provider minimum", func(*PurserServer) error {
			s := newProfileGuardServer(t, "t1", "EUR")
			_, err := s.CreateCardTopup(ctx, &purserpb.CreateCardTopupRequest{
				TenantId: "t1", AmountCents: 499, SuccessUrl: "https://x/ok", CancelUrl: "https://x/no", Provider: "stripe",
			})
			return err
		}, codes.InvalidArgument},

		// Crypto top-up.
		{"CreateCryptoTopup empty tenant", func(s *PurserServer) error {
			_, err := s.CreateCryptoTopup(ctx, &purserpb.CreateCryptoTopupRequest{ExpectedAmountCents: 100})
			return err
		}, codes.InvalidArgument},
		{"CreateCryptoTopup non-positive amount", func(s *PurserServer) error {
			_, err := s.CreateCryptoTopup(ctx, &purserpb.CreateCryptoTopupRequest{TenantId: "t1", ExpectedAmountCents: 0})
			return err
		}, codes.InvalidArgument},
		{"GetCryptoTopup empty id", func(s *PurserServer) error {
			_, err := s.GetCryptoTopup(ctx, &purserpb.GetCryptoTopupRequest{})
			return err
		}, codes.InvalidArgument},
		{"GetPendingTopup no selector", func(s *PurserServer) error {
			_, err := s.GetPendingTopup(ctx, &purserpb.GetPendingTopupRequest{})
			return err
		}, codes.InvalidArgument},

		// Cluster pricing / access / subscription.
		{"GetClusterPricing empty cluster", func(s *PurserServer) error {
			_, err := s.GetClusterPricing(ctx, &purserpb.GetClusterPricingRequest{})
			return err
		}, codes.InvalidArgument},
		{"SetClusterPricing empty cluster", func(s *PurserServer) error {
			_, err := s.SetClusterPricing(ctx, &purserpb.SetClusterPricingRequest{})
			return err
		}, codes.InvalidArgument},
		{"SetClusterPricing invalid model", func(s *PurserServer) error {
			_, err := s.SetClusterPricing(ctx, &purserpb.SetClusterPricingRequest{ClusterId: "c1", PricingModel: "bogus"})
			return err
		}, codes.InvalidArgument},
		{"CheckClusterAccess missing ids", func(s *PurserServer) error {
			_, err := s.CheckClusterAccess(ctx, &purserpb.CheckClusterAccessRequest{TenantId: "t1"})
			return err
		}, codes.InvalidArgument},
		{"CreateClusterSubscription missing ids", func(s *PurserServer) error {
			_, err := s.CreateClusterSubscription(ctx, &purserpb.CreateClusterSubscriptionRequest{ClusterId: "c1"})
			return err
		}, codes.InvalidArgument},

		// Payments / limits.
		{"CreatePayment missing invoice/method", func(s *PurserServer) error {
			_, err := s.CreatePayment(ctx, &purserpb.PaymentRequest{})
			return err
		}, codes.InvalidArgument},
		{"CheckUserLimit empty tenant", func(s *PurserServer) error {
			_, err := s.CheckUserLimit(ctx, &purserpb.CheckUserLimitRequest{})
			return err
		}, codes.InvalidArgument},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newGuardServer(t)
			err := c.call(s)
			if err == nil {
				t.Fatalf("expected error with code %s, got nil", c.want)
			}
			if got := status.Code(err); got != c.want {
				t.Fatalf("code = %s, want %s (err: %v)", got, c.want, err)
			}
		})
	}
}
