package grpc

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	stripelib "github.com/stripe/stripe-go/v85"
)

type priceLookupStripeClient struct {
	fakeStripeBillingClient
	prices map[string]*stripelib.Price
	asked  []string
}

func (c *priceLookupStripeClient) GetPrice(_ context.Context, priceID string) (*stripelib.Price, error) {
	c.asked = append(c.asked, priceID)
	if p, ok := c.prices[priceID]; ok {
		return p, nil
	}
	return nil, errors.New("no such price")
}

func TestAdminDiagnoseClusterPricingComparesSavedStripePrice(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	columns := []string{"cluster_id", "pricing_model", "base_price", "currency", "metered_rates", "stripe_price_id_monthly", "currency_changes", "currency_changes_keeping_rates"}
	mock.ExpectQuery(`-- name: ListClusterPricingDiagnoses`).WithArgs(false, "", int32(501)).WillReturnRows(sqlmock.NewRows(columns).
		AddRow("a-match", "monthly", "20.00", "EUR", []byte(`{}`), "price_20_eur", 0, 0).
		AddRow("b-stale", "monthly", "15.00", "EUR", []byte(`{}`), "price_20_eur", 0, 0).
		AddRow("c-currency", "monthly", "20.00", "USD", []byte(`{}`), "price_20_eur", 1, 0).
		AddRow("d-metered", "metered", "0.00", "USD", []byte(`{"delivered_minutes":{"unit_price":"0.0005","model":"all_usage"}}`), "", 2, 1).
		AddRow("e-missing", "monthly", "20.00", "EUR", []byte(`{}`), "price_gone", 0, 0))
	stripeClient := &priceLookupStripeClient{prices: map[string]*stripelib.Price{
		"price_20_eur": {ID: "price_20_eur", UnitAmount: 2000, Currency: stripelib.CurrencyEUR, Active: true, Recurring: &stripelib.PriceRecurring{Interval: stripelib.PriceRecurringIntervalMonth}},
	}}
	operator := context.WithValue(context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "operator"), ctxkeys.KeyPlatformOperator, true)
	server := &PurserServer{db: db, logger: logging.NewLogger(), stripeClient: stripeClient}
	resp, err := server.AdminDiagnoseClusterPricing(operator, &purserpb.AdminDiagnoseClusterPricingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	byID := map[string]*purserpb.ClusterPricingDiagnosis{}
	for _, c := range resp.GetClusters() {
		byID[c.GetClusterId()] = c
	}
	for id, want := range map[string]string{"a-match": "match", "b-stale": "mismatch", "c-currency": "mismatch", "d-metered": "not_checked", "e-missing": "lookup_failed"} {
		if got := byID[id].GetStripePriceCheck(); got != want {
			t.Errorf("%s: stripe price check %q, want %q (%+v)", id, got, want, byID[id])
		}
	}
	if stale := byID["b-stale"]; stale.GetStripeUnitAmountCents() != 2000 || stale.GetStripeCurrency() != "EUR" || !stale.GetHasStripePriceId() {
		t.Errorf("stale price lacks Stripe's amount: %+v", stale)
	}
	metered := byID["d-metered"]
	if metered.GetHasStripePriceId() || metered.GetCurrencyChanges() != 2 || metered.GetCurrencyChangesKeepingRates() != 1 {
		t.Errorf("metered cluster: %+v", metered)
	}
	if rates := metered.GetRates(); len(rates) != 1 || rates[0].GetMeter() != "delivered_minutes" || rates[0].GetUnitPrice() != "0.0005" || rates[0].GetCurrency() != "USD" {
		t.Errorf("metered rates: %+v", rates)
	}
	if len(stripeClient.asked) != 4 {
		t.Errorf("Stripe asked for %v, want one read per saved price ID", stripeClient.asked)
	}
}

func TestAdminDiagnoseClusterPricingWithoutStripeReportsUnchecked(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`-- name: ListClusterPricingDiagnoses`).WithArgs(true, "only", int32(2)).WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "pricing_model", "base_price", "currency", "metered_rates", "stripe_price_id_monthly", "currency_changes", "currency_changes_keeping_rates"}).
		AddRow("only", "monthly", "20.00", "EUR", []byte(`{}`), "price_20_eur", 0, 0).
		AddRow("next", "monthly", "20.00", "EUR", []byte(`{}`), "", 0, 0))
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	resp, err := server.AdminDiagnoseClusterPricing(context.Background(), &purserpb.AdminDiagnoseClusterPricingRequest{ClusterId: " only ", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetTruncated() || len(resp.GetClusters()) != 1 || resp.GetClusters()[0].GetStripePriceCheck() != "not_checked" || resp.GetClusters()[0].GetStripeCheckDetail() == "" {
		t.Fatalf("response %+v", resp)
	}
}
