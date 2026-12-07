//go:build schema_verify

package bootstrap

import (
	"context"
	"testing"
)

func TestBootstrapKeepsOwnerEditedPrice_RealPG(t *testing.T) {
	db := startBootstrapPricingRealPG(t)
	ctx := context.Background()
	desired := manifestPricing("monthly")
	if res, err := ReconcileClusterPricing(ctx, db, []ClusterPricing{desired}); err != nil || len(res.Created) != 1 {
		t.Fatalf("create = %+v, %v", res, err)
	}
	// The owner sets a price, a currency and rates through SetClusterPricing.
	if _, err := db.ExecContext(ctx, `UPDATE purser.cluster_pricing SET base_price=25, currency='USD', metered_rates='{"delivered_minutes":{"unit_price":"0.0005","model":"all_usage"}}' WHERE cluster_id=$1`, desired.ClusterID); err != nil {
		t.Fatal(err)
	}
	if res, err := ReconcileClusterPricing(ctx, db, []ClusterPricing{desired}); err != nil || len(res.Noop) != 1 {
		t.Fatalf("release-time replay = %+v, %v", res, err)
	}
	desired.RequiredTierLevel = i32p(3)
	if res, err := ReconcileClusterPricing(ctx, db, []ClusterPricing{desired}); err != nil || len(res.Updated) != 1 {
		t.Fatalf("tier change = %+v, %v", res, err)
	}
	var basePrice, currency, rates string
	var tier int32
	if err := db.QueryRowContext(ctx, `SELECT base_price::text, currency, metered_rates->'delivered_minutes'->>'unit_price', required_tier_level FROM purser.cluster_pricing WHERE cluster_id=$1`, desired.ClusterID).
		Scan(&basePrice, &currency, &rates, &tier); err != nil {
		t.Fatal(err)
	}
	if basePrice != "25.00" || currency != "USD" || rates != "0.0005" || tier != 3 {
		t.Fatalf("after reconcile: price %s %s rate %s tier %d; the owner's price, currency and rates must stay", basePrice, currency, rates, tier)
	}
}
