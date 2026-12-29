//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"frameworks/api_billing/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Reaching a payment provider panics: an unknown tier is refused before it.
type unreachableStripe struct{ stripeBillingClient }
type unreachableMollie struct{ mollieBillingClient }

// A caller learns the same about an ID that PostgreSQL cannot read as about one that names nothing.
func TestPurserMalformedIDsAnswerLikeUnknownOnes_RealPG(t *testing.T) {
	appconfigtest.Set(t, "STRIPE_SECRET_KEY", "sk_test_fixture")
	appconfigtest.Set(t, "STRIPE_WEBHOOK_SECRET", "whsec_fixture")
	appconfigtest.Set(t, "WEBAPP_PUBLIC_URL", "https://example.com")
	db := new(methodaccess.RejectedValues).Open(t, "purser")
	currentTier, defaultPrepaid := uuid.NewString(), uuid.NewString()
	postpaid, prepaid := uuid.NewString(), uuid.NewString()
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO purser.billing_tiers (id, tier_name, display_name, base_price, currency, tier_level, is_default_prepaid, metering_enabled)
			VALUES ($1, 'unknown-ids-tier', 'Tier', 79, 'EUR', 2, false, false), ($2, 'unknown-ids-payg', 'Prepaid', 0, 'EUR', 0, true, false)`, []any{currentTier, defaultPrepaid}},
		{`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model, billing_customer_type, billing_name, billing_email, billing_address, presentment_currency)
			SELECT tenant, tier, 'active', model, 'consumer', 'Fixture Buyer', 'billing@example.com', '{"street":"1 Main Street","city":"Amsterdam","postal_code":"1011AA","country":"NL"}'::jsonb, 'EUR'
			FROM (VALUES ($1::uuid, $2::uuid, 'postpaid'), ($3::uuid, $4::uuid, 'prepaid')) AS seed(tenant, tier, model)`, []any{postpaid, currentTier, prepaid, defaultPrepaid}},
	} {
		if _, err := db.ExecContext(t.Context(), seed.query, seed.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	server := &PurserServer{db: db, logger: logging.NewLogger(), stripeClient: unreachableStripe{}, mollieClient: unreachableMollie{}}

	for _, call := range []struct {
		name string
		want codes.Code
		do   func(ctx context.Context, id string) error
	}{
		{"CreateCheckoutSession tier_id", codes.FailedPrecondition, func(ctx context.Context, id string) error {
			_, err := server.CreateCheckoutSession(ctx, &purserpb.CreateStripeCheckoutRequest{TenantId: postpaid, TierId: id, SuccessUrl: "https://example.com/ok", CancelUrl: "https://example.com/no"})
			return err
		}},
		{"CreateFirstPayment tier_id", codes.FailedPrecondition, func(ctx context.Context, id string) error {
			_, err := server.CreateFirstPayment(ctx, &purserpb.CreateMollieFirstPaymentRequest{TenantId: postpaid, TierId: id, Method: "ideal", RedirectUrl: "https://example.com/ok"})
			return err
		}},
		{"createMollieSubscription tier_id", codes.FailedPrecondition, func(ctx context.Context, id string) error {
			_, err := server.createMollieSubscription(ctx, &purserpb.CreateMollieSubscriptionRequest{TenantId: postpaid, TierId: id, MandateId: "mdt_fixture"})
			return err
		}},
		{"ChangeBillingTier tier_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.ChangeBillingTier(ctx, &purserpb.ChangeBillingTierRequest{TenantId: postpaid, TierId: id})
			return err
		}},
		{"PromoteToPaid tier_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.PromoteToPaid(ctx, &purserpb.PromoteToPaidRequest{TenantId: prepaid, TierId: id})
			return err
		}},
		{"CreateSubscription tier_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.CreateSubscription(ctx, &purserpb.CreateSubscriptionRequest{TenantId: uuid.NewString(), TierId: id, BillingEmail: "billing@example.com"})
			return err
		}},
		{"UpdateSubscription tier_id", codes.FailedPrecondition, func(ctx context.Context, id string) error {
			_, err := server.UpdateSubscription(ctx, &purserpb.UpdateSubscriptionRequest{TenantId: postpaid, TierId: &id})
			return err
		}},
		{"GetBillingTier tier_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.GetBillingTier(ctx, &purserpb.GetBillingTierRequest{TierId: id})
			return err
		}},
		{"GetInvoice invoice_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.GetInvoice(ctx, &purserpb.GetInvoiceRequest{InvoiceId: id})
			return err
		}},
		{"CreatePayment invoice_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.CreatePayment(ctx, &purserpb.PaymentRequest{InvoiceId: id, Method: "card"})
			return err
		}},
		{"GetPayment payment_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.GetPayment(ctx, &purserpb.GetPaymentRequest{PaymentId: id})
			return err
		}},
		{"ListPayments invoice_id", codes.OK, func(ctx context.Context, id string) error {
			_, err := server.ListPayments(ctx, &purserpb.ListPaymentsRequest{InvoiceId: &id})
			return err
		}},
		{"GetCryptoTopup topup_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.GetCryptoTopup(ctx, &purserpb.GetCryptoTopupRequest{TopupId: id})
			return err
		}},
		{"GetPendingTopup topup_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.GetPendingTopup(ctx, &purserpb.GetPendingTopupRequest{Lookup: &purserpb.GetPendingTopupRequest_TopupId{TopupId: id}})
			return err
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, postpaid)
			ctx = context.WithValue(ctx, ctxkeys.KeyUserID, uuid.NewString())
			unknown := status.Convert(call.do(ctx, uuid.NewString()))
			if unknown.Code() != call.want {
				t.Fatalf("unknown ID answered %s %q, want %s", unknown.Code(), unknown.Message(), call.want)
			}
			for _, id := range []string{"bogus", "urn:uuid:" + uuid.NewString()} {
				if got := status.Convert(call.do(ctx, id)); got.Code() != unknown.Code() || got.Message() != unknown.Message() {
					t.Errorf("%q answered %s %q, an unknown ID %s %q", id, got.Code(), got.Message(), unknown.Code(), unknown.Message())
				}
			}
		})
	}
}
