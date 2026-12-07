package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

var lockedClusterPricingColumns = []string{
	"pricing_model", "base_price", "currency", "metered_rates", "required_tier_level", "allow_free_tier",
	"default_quotas", "stripe_product_id", "stripe_price_id_monthly", "stripe_meter_event_name",
}

const usdDeliveredMinutes = `{"delivered_minutes": {"model": "all_usage", "unit_price": "0.0005"}}`

func expectClusterPricingReread(mock sqlmock.Sqlmock, clusterID string) {
	now := time.Now()
	mock.ExpectQuery(`FROM purser\.cluster_pricing\s+WHERE cluster_id = \$1`).
		WithArgs(clusterID).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "cluster_id", "pricing_model", "stripe_product_id", "stripe_price_id_monthly",
			"stripe_meter_event_name", "base_price", "currency", "metered_rates",
			"required_tier_level", "allow_free_tier", "default_quotas", "created_at", "updated_at",
		}).AddRow("cp-1", clusterID, "monthly", nil, nil, nil, "", "EUR", []byte(`{}`), int32(0), false, []byte(`{}`), now, now))
}

func serviceCallContext() context.Context {
	return context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
}

func TestSetClusterPricingPriceOnlyEditKeepsOmittedFieldsAndCurrency(t *testing.T) {
	s, mock := newReadServer(t, true)
	quotas := []byte(`{"retention_days": 7}`)
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.cluster_pricing\s+WHERE cluster_id = \$1\s+FOR UPDATE`).
		WithArgs("cluster-a").
		WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
			AddRow("monthly", "20.00", "USD", []byte(`{}`), int32(3), true, quotas, "prod_1", "price_20", "meter_1"))
	// The saved Stripe price billed 20.00; a new price clears it so checkout
	// finds or creates one for 15.00.
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("monthly", "15.00", "USD", int64(3), true, []byte(`{}`), quotas, "prod_1", nil, "meter_1", "cluster-a").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectClusterPricingReread(mock, "cluster-a")

	price := "15"
	if _, err := s.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-a", BasePrice: &price}); err != nil {
		t.Fatalf("SetClusterPricing: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("price-only edit did not keep the stored fields: %v", err)
	}
}

func TestSetClusterPricingPriceOnlyEditKeepsUSDRates(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).
		WithArgs("cluster-us").
		WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
			AddRow("metered", "0.00", "USD", []byte(usdDeliveredMinutes), int32(0), false, []byte(`{}`), nil, nil, nil))
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("metered", "1.00", "USD", int64(0), false, []byte(usdDeliveredMinutes), []byte(`{}`), nil, nil, nil, "cluster-us").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectClusterPricingReread(mock, "cluster-us")

	price := "1"
	if _, err := s.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-us", BasePrice: &price}); err != nil {
		t.Fatalf("SetClusterPricing: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("price-only edit relabelled USD rates: %v", err)
	}
}

func TestSetClusterPricingRefusesCurrencyChangeOverStoredRates(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).
		WithArgs("cluster-us").
		WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
			AddRow("metered", "0.00", "USD", []byte(usdDeliveredMinutes), int32(0), false, []byte(`{}`), nil, nil, nil))
	mock.ExpectRollback()

	currency := "EUR"
	_, err := s.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-us", Currency: &currency})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("currency change over stored rates: %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetClusterPricingAcceptsCurrencyChangeWithNewRates(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).
		WithArgs("cluster-us").
		WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
			AddRow("metered", "0.00", "USD", []byte(usdDeliveredMinutes), int32(0), false, []byte(`{}`), nil, nil, nil))
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("metered", "0.00", "EUR", int64(0), false, []byte(`{"delivered_minutes":{"model":"all_usage","unit_price":"0.0004"}}`), []byte(`{}`), nil, nil, nil, "cluster-us").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectClusterPricingReread(mock, "cluster-us")

	rates, err := structpb.NewStruct(map[string]any{"delivered_minutes": map[string]any{"model": "all_usage", "unit_price": "0.0004"}})
	if err != nil {
		t.Fatal(err)
	}
	currency := "eur"
	if _, err := s.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-us", Currency: &currency, MeteredRates: rates}); err != nil {
		t.Fatalf("currency change with new rates: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetClusterPricingSavedStripePriceFollowsPriceAndCurrency(t *testing.T) {
	for _, tc := range []struct {
		name      string
		req       *purserpb.SetClusterPricingRequest
		wantPrice any
		wantBase  string
		wantCurr  string
		wantTier  int64
	}{
		{name: "currency change", req: &purserpb.SetClusterPricingRequest{ClusterId: "cluster-1", Currency: strPtr("USD")}, wantPrice: nil, wantBase: "20.00", wantCurr: "USD"},
		{name: "operator sets the new price ID with the price", req: &purserpb.SetClusterPricingRequest{ClusterId: "cluster-1", BasePrice: strPtr("15"), StripePriceIdMonthly: strPtr("price_15")}, wantPrice: "price_15", wantBase: "15.00", wantCurr: "EUR"},
		{name: "unrelated edit keeps the saved price", req: &purserpb.SetClusterPricingRequest{ClusterId: "cluster-1", RequiredTierLevel: int32Ptr(2)}, wantPrice: "price_20", wantBase: "20.00", wantCurr: "EUR", wantTier: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock := newReadServer(t, true)
			mock.ExpectBegin()
			mock.ExpectQuery(`FOR UPDATE`).
				WithArgs("cluster-1").
				WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
					AddRow("monthly", "20.00", "EUR", []byte(`{}`), int32(0), false, []byte(`{}`), "prod_1", "price_20", nil))
			mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
				WithArgs("monthly", tc.wantBase, tc.wantCurr, tc.wantTier, false, []byte(`{}`), []byte(`{}`), "prod_1", tc.wantPrice, nil, "cluster-1").
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			expectClusterPricingReread(mock, "cluster-1")
			if _, err := s.SetClusterPricing(serviceCallContext(), tc.req); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func strPtr(s string) *string { return &s }
func int32Ptr(v int32) *int32 { return &v }

func TestSetClusterPricingRepeatedEditWritesNothing(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).
		WithArgs("cluster-a").
		WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
			AddRow("monthly", "15.00", "EUR", []byte(`{}`), int32(0), false, []byte(`{}`), nil, nil, nil))
	mock.ExpectCommit()
	expectClusterPricingReread(mock, "cluster-a")

	price := "15.00"
	if _, err := s.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-a", PricingModel: "monthly", BasePrice: &price}); err != nil {
		t.Fatalf("SetClusterPricing: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("an edit that changes nothing wrote a pricing version: %v", err)
	}
}

func TestSetClusterPricingFirstEditInsertsDefaults(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs("cluster-new").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(`INSERT INTO purser\.cluster_pricing`).
		WithArgs("cluster-new", "free_unmetered", nil, "EUR", int64(0), false, []byte(`{}`), []byte(`{}`), nil, nil, nil).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectClusterPricingReread(mock, "cluster-new")

	if _, err := s.SetClusterPricing(serviceCallContext(), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-new", PricingModel: "free_unmetered"}); err != nil {
		t.Fatalf("SetClusterPricing: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetClusterPricingStripeIDsAreOperatorOnly(t *testing.T) {
	owner := "tenant-1"
	priceID := "price_owner_chosen"
	s, mock := newReadServer(t, true)
	s.quartermasterClient = &commercialQuartermasterStub{cluster: &quartermasterpb.InfrastructureCluster{ClusterId: "cluster-1", OwnerTenantId: &owner}}
	_, err := s.SetClusterPricing(billingActorContext("jwt", owner, "owner"), &purserpb.SetClusterPricingRequest{ClusterId: "cluster-1", StripePriceIdMonthly: &priceID})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cluster owner set a Stripe price ID: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).
		WithArgs("cluster-1").
		WillReturnRows(sqlmock.NewRows(lockedClusterPricingColumns).
			AddRow("monthly", "20.00", "EUR", []byte(`{}`), int32(0), false, []byte(`{}`), "prod_1", "price_old", nil))
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("monthly", "20.00", "EUR", int64(0), false, []byte(`{}`), []byte(`{}`), "prod_1", "price_owner_chosen", nil, "cluster-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectClusterPricingReread(mock, "cluster-1")
	operator := context.WithValue(billingActorContext("jwt", "ops-tenant", "member"), ctxkeys.KeyPlatformOperator, true)
	if _, err := s.SetClusterPricing(operator, &purserpb.SetClusterPricingRequest{ClusterId: "cluster-1", StripePriceIdMonthly: &priceID}); err != nil {
		t.Fatalf("operator Stripe price ID edit: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
