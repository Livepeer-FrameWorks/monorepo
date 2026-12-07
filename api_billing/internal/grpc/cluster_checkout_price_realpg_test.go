//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"testing"

	billingstripe "frameworks/api_billing/internal/stripe"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	stripeapi "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type checkoutPriceRecorder struct {
	clusterPriceStripeClient
	checkoutPrices []string
}

func (c *checkoutPriceRecorder) CreateCheckoutSession(ctx context.Context, params billingstripe.CheckoutSessionParams) (*stripeapi.CheckoutSession, error) {
	c.checkoutPrices = append(c.checkoutPrices, params.PriceID)
	return c.clusterPriceStripeClient.CreateCheckoutSession(ctx, params)
}

func seedMonthlyClusterCheckout(t *testing.T, db *sql.DB) (tenant, cluster string, qm *commercialQuartermasterStub) {
	t.Helper()
	tenant, _, _ = seedGrantRace(t, db)
	seedRPCTaxBuyer(t, db, tenant)
	owner := uuid.NewString()
	cluster = "monthly-" + uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_owners(tenant_id,status,payout_eligible) VALUES($1,'approved',true)`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_pricing(cluster_id,pricing_model,base_price,currency,stripe_product_id,stripe_price_id_monthly) VALUES($1,'monthly',20,'EUR','prod_cluster','price_20')`, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE purser.tenant_subscriptions SET presentment_currency='EUR',payment_method='stripe' WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	return tenant, cluster, &commercialQuartermasterStub{cluster: &quartermasterpb.InfrastructureCluster{ClusterId: cluster, OwnerTenantId: &owner}}
}

func newCheckoutPriceRecorder() *checkoutPriceRecorder {
	return &checkoutPriceRecorder{clusterPriceStripeClient: clusterPriceStripeClient{
		fakeStripeBillingClient: fakeStripeBillingClient{customer: &stripeapi.Customer{ID: "customer"}, session: &stripeapi.CheckoutSession{ID: "checkout", URL: "https://example.com/checkout"}},
		prices:                  map[string]*stripeapi.Price{"price_20": monthlyStripePrice("price_20", 2000, stripeapi.CurrencyEUR)},
	}}
}

func TestClusterCheckoutUsesCurrentBasePrice_RealPG(t *testing.T) {
	configureRPCTaxSupplier(t)
	db := startOperatorGrantDatabase(t)
	tenant, cluster, qm := seedMonthlyClusterCheckout(t, db)
	provider := newCheckoutPriceRecorder()
	server := &PurserServer{db: db, logger: logging.NewLogger(), quartermasterClient: qm, stripeClient: provider}
	price := "15"
	if _, err := server.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: cluster, BasePrice: &price}); err != nil {
		t.Fatal(err)
	}
	success, cancel := "https://example.com/ok", "https://example.com/cancel"
	if _, err := server.CreateClusterSubscription(t.Context(), &purserpb.CreateClusterSubscriptionRequest{TenantId: tenant, ClusterId: cluster, SuccessUrl: &success, CancelUrl: &cancel}); err != nil {
		t.Fatal(err)
	}
	if len(provider.checkoutPrices) != 1 || provider.prices[provider.checkoutPrices[0]].UnitAmount != 1500 {
		t.Fatalf("checkout billed %v after the price became 15.00", provider.checkoutPrices)
	}
	var recorded string
	if err := db.QueryRowContext(t.Context(), `SELECT stripe_price_id_monthly FROM purser.cluster_pricing WHERE cluster_id=$1`, cluster).Scan(&recorded); err != nil || recorded != provider.checkoutPrices[0] {
		t.Fatalf("cluster records Stripe price %q (%v), checkout billed %q", recorded, err, provider.checkoutPrices[0])
	}
}

func TestActiveClusterSubscriptionRefusesSecondCheckout_RealPG(t *testing.T) {
	configureRPCTaxSupplier(t)
	db := startOperatorGrantDatabase(t)
	tenant, cluster, qm := seedMonthlyClusterCheckout(t, db)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_subscriptions(tenant_id,cluster_id,status,stripe_subscription_id,stripe_subscription_status) VALUES($1,$2,'active','sub_existing','active')`, tenant, cluster); err != nil {
		t.Fatal(err)
	}
	provider := newCheckoutPriceRecorder()
	server := &PurserServer{db: db, logger: logging.NewLogger(), quartermasterClient: qm, stripeClient: provider}
	success, cancel := "https://example.com/ok", "https://example.com/cancel"
	_, err := server.CreateClusterSubscription(t.Context(), &purserpb.CreateClusterSubscriptionRequest{TenantId: tenant, ClusterId: cluster, SuccessUrl: &success, CancelUrl: &cancel})
	if status.Code(err) != codes.FailedPrecondition || len(provider.checkoutPrices) != 0 {
		t.Fatalf("second checkout for an active subscription: %v, sessions %v", err, provider.checkoutPrices)
	}
	var subscription, state string
	if err := db.QueryRowContext(t.Context(), `SELECT stripe_subscription_id, status FROM purser.cluster_subscriptions WHERE tenant_id=$1 AND cluster_id=$2`, tenant, cluster).Scan(&subscription, &state); err != nil || subscription != "sub_existing" || state != "active" {
		t.Fatalf("existing subscription changed: %s %s %v", subscription, state, err)
	}
}

func TestClusterCheckoutUsesCurrentBasePrice_RealYugabyte(t *testing.T) {
	TestClusterCheckoutUsesCurrentBasePrice_RealPG(t)
}

func TestActiveClusterSubscriptionRefusesSecondCheckout_RealYugabyte(t *testing.T) {
	TestActiveClusterSubscriptionRefusesSecondCheckout_RealPG(t)
}
