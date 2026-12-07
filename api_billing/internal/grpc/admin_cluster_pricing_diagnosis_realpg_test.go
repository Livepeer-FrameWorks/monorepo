//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
)

func TestAdminDiagnoseClusterPricingCountsCurrencyChanges_RealPG(t *testing.T) {
	db := startOperatorGrantDatabase(t)
	cluster := "diagnose-" + uuid.NewString()
	other := "diagnose-other-" + uuid.NewString()
	for _, statement := range []string{
		`INSERT INTO purser.cluster_pricing(cluster_id,pricing_model,base_price,currency,metered_rates) VALUES($1,'metered',0,'USD','{"delivered_minutes":{"unit_price":"0.0005","model":"all_usage"}}')`,
		// A price-only edit that relabelled the same rates as euros.
		`UPDATE purser.cluster_pricing SET currency='EUR', updated_at=NOW() WHERE cluster_id=$1`,
		`UPDATE purser.cluster_pricing SET base_price=5, updated_at=NOW() WHERE cluster_id=$1`,
		// A currency change that came with new rates.
		`UPDATE purser.cluster_pricing SET currency='USD', metered_rates='{"delivered_minutes":{"unit_price":"0.0006","model":"all_usage"}}', updated_at=NOW() WHERE cluster_id=$1`,
	} {
		if _, err := db.ExecContext(t.Context(), statement, cluster); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.cluster_pricing(cluster_id,pricing_model,base_price,currency,stripe_price_id_monthly) VALUES($1,'monthly',20,'EUR','price_saved')`, other); err != nil {
		t.Fatal(err)
	}
	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	resp, err := server.AdminDiagnoseClusterPricing(operator, &purserpb.AdminDiagnoseClusterPricingRequest{ClusterId: cluster})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetClusters()) != 1 {
		t.Fatalf("cluster filter returned %+v", resp.GetClusters())
	}
	got := resp.GetClusters()[0]
	if got.GetCurrency() != "USD" || got.GetBasePrice() != "5.00" || got.GetCurrencyChanges() != 2 || got.GetCurrencyChangesKeepingRates() != 1 {
		t.Fatalf("diagnosis %+v", got)
	}
	if rates := got.GetRates(); len(rates) != 1 || rates[0].GetCurrency() != "USD" || rates[0].GetUnitPrice() != "0.0006" {
		t.Fatalf("rates %+v", rates)
	}
	resp, err = server.AdminDiagnoseClusterPricing(operator, &purserpb.AdminDiagnoseClusterPricingRequest{ClusterId: other})
	if err != nil || len(resp.GetClusters()) != 1 {
		t.Fatalf("second cluster: %+v %v", resp, err)
	}
	if saved := resp.GetClusters()[0]; !saved.GetHasStripePriceId() || saved.GetStripePriceCheck() != "not_checked" || saved.GetCurrencyChanges() != 0 {
		t.Fatalf("saved price without a Stripe client: %+v", saved)
	}
}

func TestAdminDiagnoseClusterPricingCountsCurrencyChanges_RealYugabyte(t *testing.T) {
	TestAdminDiagnoseClusterPricingCountsCurrencyChanges_RealPG(t)
}
