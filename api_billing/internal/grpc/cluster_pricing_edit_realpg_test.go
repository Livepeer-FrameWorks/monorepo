//go:build schema_verify

package grpc

import (
	"context"
	"testing"
	"time"

	"frameworks/api_billing/internal/pricing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSetClusterPricingKeepsOmittedFields_RealPG(t *testing.T) {
	db := startOperatorGrantDatabase(t)
	cluster := "keep-" + uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_pricing(cluster_id,pricing_model,base_price,currency,required_tier_level,allow_free_tier,default_quotas,stripe_product_id,stripe_price_id_monthly) VALUES($1,'monthly',20,'USD',3,true,'{"retention_days":7}','prod_1','price_20')`, cluster); err != nil {
		t.Fatal(err)
	}
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	tier := int32(4)
	if _, err := server.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: cluster, RequiredTierLevel: &tier}); err != nil {
		t.Fatal(err)
	}
	var model, base, currency, quotas, product, price string
	var level int32
	var allowFree bool
	if err := db.QueryRowContext(t.Context(), `SELECT pricing_model, base_price::text, currency, required_tier_level, allow_free_tier, default_quotas::text, stripe_product_id, stripe_price_id_monthly FROM purser.cluster_pricing WHERE cluster_id=$1`, cluster).
		Scan(&model, &base, &currency, &level, &allowFree, &quotas, &product, &price); err != nil {
		t.Fatal(err)
	}
	if model != "monthly" || base != "20.00" || currency != "USD" || level != 4 || !allowFree || quotas != `{"retention_days": 7}` || product != "prod_1" || price != "price_20" {
		t.Fatalf("tier-only edit reset other fields: model=%s base=%s currency=%s level=%d allow_free=%t quotas=%s product=%s price=%s", model, base, currency, level, allowFree, quotas, product, price)
	}
	if _, err := server.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: cluster, RequiredTierLevel: &tier}); err != nil {
		t.Fatal(err)
	}
	var versions int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM purser.cluster_pricing_history WHERE cluster_id=$1`, cluster).Scan(&versions); err != nil || versions != 2 {
		t.Fatalf("a repeated edit added a pricing version: versions=%d err=%v", versions, err)
	}
}

func TestPriceOnlyEditKeepsClusterCurrency_RealPG(t *testing.T) {
	db := startOperatorGrantDatabase(t)
	cluster := "currency-" + uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_pricing(cluster_id,pricing_model,base_price,currency) VALUES($1,'monthly',20,'USD')`, cluster); err != nil {
		t.Fatal(err)
	}
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	price := "15"
	got, err := server.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: cluster, BasePrice: &price})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCurrency() != "USD" || got.GetBasePrice() != "15.00" {
		t.Fatalf("price-only edit: currency=%s base=%s", got.GetCurrency(), got.GetBasePrice())
	}
}

func TestPriceOnlyEditDoesNotDebitUSDRatesAsEUR_RealPG(t *testing.T) {
	db := startOperatorGrantDatabase(t)
	cluster := "usd-rates-" + uuid.NewString()
	owner := uuid.NewString()
	rates := `{"delivered_minutes":{"unit_price":"0.0005","model":"all_usage"}}`
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_pricing(cluster_id,pricing_model,base_price,currency,metered_rates) VALUES($1,'metered',0,'USD',$2)`, cluster, rates); err != nil {
		t.Fatal(err)
	}
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	price := "1"
	if _, err := server.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: cluster, BasePrice: &price}); err != nil {
		t.Fatal(err)
	}
	eur := "EUR"
	if _, err := server.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: cluster, Currency: &eur}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("currency change over USD rates: %v, want FailedPrecondition", err)
	}
	qm := &commercialQuartermasterStub{cluster: &quartermasterpb.InfrastructureCluster{ClusterId: cluster, OwnerTenantId: &owner}}
	resolved, err := pricing.ResolveClusterPricing(context.Background(), pricing.ResolveInputs{
		DB: db, QM: qm, ConsumingTenantID: uuid.NewString(), ClusterID: cluster, AsOf: time.Now().Add(time.Second), TierCurrency: "EUR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Currency != "USD" {
		t.Fatalf("rating prices the USD rates in %s", resolved.Currency)
	}
	for _, rule := range resolved.MeteredRules {
		if rule.Currency != "USD" {
			t.Fatalf("rule %s is rated in %s", rule.Meter, rule.Currency)
		}
	}
}

func TestSetClusterPricingKeepsOmittedFields_RealYugabyte(t *testing.T) {
	TestSetClusterPricingKeepsOmittedFields_RealPG(t)
}

func TestPriceOnlyEditKeepsClusterCurrency_RealYugabyte(t *testing.T) {
	TestPriceOnlyEditKeepsClusterCurrency_RealPG(t)
}

func TestPriceOnlyEditDoesNotDebitUSDRatesAsEUR_RealYugabyte(t *testing.T) {
	TestPriceOnlyEditDoesNotDebitUSDRatesAsEUR_RealPG(t)
}
