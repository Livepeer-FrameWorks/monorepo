package bootstrap

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

var bootstrapPricingColumns = []string{
	"pricing_model", "base_price", "currency", "required_tier_level", "allow_free_tier", "metered_rates", "default_quotas",
}

const storedUSDRates = `{"delivered_minutes": {"model": "all_usage", "unit_price": "0.0005"}}`

// manifestPricing is a cluster_pricing entry as the CLI renders it from a
// cluster manifest: the manifest carries no price, currency or rates.
func manifestPricing(model string) ClusterPricing {
	return ClusterPricing{ClusterID: "owned-cluster", PricingModel: model, RequiredTierLevel: i32p(2), AllowFreeTier: bp(false), DefaultQuotas: map[string]any{}}
}

func TestReconcileClusterPricingKeepsOwnerPriceCurrencyAndRates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).
		WithArgs("owned-cluster").
		WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns).AddRow("metered", "25.00", "USD", int32(2), false, []byte(storedUSDRates), []byte(`{}`)))

	res, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{manifestPricing("metered")})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Noop) != 1 {
		t.Fatalf("a manifest without price, currency or rates changed the owner's pricing: %+v", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileClusterPricingUpdateLeavesUnsetPriceCurrencyAndRates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).
		WithArgs("owned-cluster").
		WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns).AddRow("monthly", "25.00", "USD", int32(3), false, []byte(`{}`), []byte(`{}`)))
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("monthly", nil, nil, int64(2), false, nil, "{}", "owned-cluster").
		WillReturnResult(sqlmock.NewResult(0, 1))

	res, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{manifestPricing("monthly")})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Updated) != 1 {
		t.Fatalf("expected the tier level update: %+v", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the update wrote price, currency or rates the manifest does not set: %v", err)
	}
}

func TestReconcileClusterPricingWritesPriceAndCurrencyTheManifestSets(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).
		WithArgs("owned-cluster").
		WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns).AddRow("monthly", "25.00", "EUR", int32(2), false, []byte(`{}`), []byte(`{}`)))
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("monthly", "19.99", "USD", int64(2), false, nil, "{}", "owned-cluster").
		WillReturnResult(sqlmock.NewResult(0, 1))

	cp := manifestPricing("monthly")
	cp.BasePrice, cp.Currency = "19.99", "USD"
	if _, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{cp}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileClusterPricingRefusesCurrencyChangeOverStoredRates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).
		WithArgs("owned-cluster").
		WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns).AddRow("metered", "0.00", "USD", int32(2), false, []byte(storedUSDRates), []byte(`{}`)))

	cp := manifestPricing("metered")
	cp.Currency = "EUR"
	if _, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{cp}); err == nil {
		t.Fatal("manifest relabelled stored USD rates as EUR")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileClusterPricingRefusesNewMeteredClusterWithoutRates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).WithArgs("owned-cluster").WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns))
	if _, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{manifestPricing("metered")}); err == nil {
		t.Fatal("created a metered cluster without rates")
	}
}

// bareManifestPricing sets only the cluster and its model.
func bareManifestPricing(model string) ClusterPricing {
	return ClusterPricing{ClusterID: "owned-cluster", PricingModel: model}
}

func TestReconcileClusterPricingKeepsOwnerAccessAndQuotaFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).
		WithArgs("owned-cluster").
		WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns).AddRow("monthly", "25.00", "EUR", int32(3), true, []byte(`{}`), []byte(`{"retention_days": 7}`)))

	res, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{bareManifestPricing("monthly")})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Noop) != 1 {
		t.Fatalf("a manifest without tier level, free-tier access or quotas changed them: %+v", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileClusterPricingUpdateLeavesUnsetAccessAndQuotaFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).
		WithArgs("owned-cluster").
		WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns).AddRow("tier_inherit", "25.00", "EUR", int32(3), true, []byte(`{}`), []byte(`{"retention_days": 7}`)))
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("monthly", nil, nil, nil, nil, nil, nil, "owned-cluster").
		WillReturnResult(sqlmock.NewResult(0, 1))

	res, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{bareManifestPricing("monthly")})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Updated) != 1 {
		t.Fatalf("expected the model update: %+v", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the update wrote tier level, free-tier access or quotas the manifest does not set: %v", err)
	}
}

func TestReconcileClusterPricingInsertUsesDefaultsForUnsetFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`FROM purser\.cluster_pricing`).WithArgs("owned-cluster").WillReturnRows(sqlmock.NewRows(bootstrapPricingColumns))
	mock.ExpectExec(`INSERT INTO purser\.cluster_pricing`).
		WithArgs("owned-cluster", "monthly", "0.00", "EUR", int64(0), false, []byte(`{}`), []byte(`{}`)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := ReconcileClusterPricing(context.Background(), db, []ClusterPricing{bareManifestPricing("monthly")}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCheckLeavesOmittedRatesToTheStoredRow(t *testing.T) {
	if err := Check(PurserSection{ClusterPricing: []ClusterPricing{manifestPricing("metered")}}, nil); err != nil {
		t.Fatalf("check refused a manifest that leaves rates to the owner: %v", err)
	}
}
