package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// clusterPriceStripeClient keeps the Stripe prices of one product in memory.
type clusterPriceStripeClient struct {
	fakeStripeBillingClient
	prices         map[string]*stripelib.Price
	createdProduct string
	findOrCreate   []string
}

func monthlyStripePrice(id string, cents int64, currency stripelib.Currency) *stripelib.Price {
	return &stripelib.Price{ID: id, UnitAmount: cents, Currency: currency, Active: true, Recurring: &stripelib.PriceRecurring{Interval: stripelib.PriceRecurringIntervalMonth}}
}

func (c *clusterPriceStripeClient) GetPrice(_ context.Context, priceID string) (*stripelib.Price, error) {
	if p, ok := c.prices[priceID]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("no such price %s", priceID)
}

func (c *clusterPriceStripeClient) FindOrCreateClusterProduct(_ context.Context, knownProductID, clusterID string) (*stripelib.Product, error) {
	if knownProductID != "" {
		return &stripelib.Product{ID: knownProductID, Active: true}, nil
	}
	c.createdProduct = "prod_" + clusterID
	return &stripelib.Product{ID: c.createdProduct, Active: true}, nil
}

func (c *clusterPriceStripeClient) FindOrCreatePrice(_ context.Context, productID, replacedPriceID string, amountCents int64, currency, interval string) (*stripelib.Price, bool, error) {
	c.findOrCreate = append(c.findOrCreate, fmt.Sprintf("%s:%s:%d:%s:%s", productID, replacedPriceID, amountCents, currency, interval))
	for _, p := range c.prices {
		if p.UnitAmount == amountCents && string(p.Currency) == currency {
			return p, false, nil
		}
	}
	p := monthlyStripePrice(fmt.Sprintf("price_%d_%s", amountCents, currency), amountCents, stripelib.Currency(currency))
	c.prices[p.ID] = p
	return p, true, nil
}

func TestClusterCheckoutUsesSavedPriceOnlyWhileItBillsTheBasePrice(t *testing.T) {
	stripeClient := &clusterPriceStripeClient{prices: map[string]*stripelib.Price{"price_20": monthlyStripePrice("price_20", 2000, stripelib.CurrencyEUR)}}
	s, mock := newReadServer(t, true)
	s.stripeClient = stripeClient

	current := &purserpb.ClusterPricing{ClusterId: "cluster-1", BasePrice: "20.00", Currency: "EUR", StripeProductId: strPtr("prod_1"), StripePriceIdMonthly: strPtr("price_20")}
	priceID, err := s.clusterCheckoutStripePrice(context.Background(), current, "EUR")
	if err != nil || priceID != "price_20" || len(stripeClient.findOrCreate) != 0 {
		t.Fatalf("matching saved price: %s %v %v", priceID, err, stripeClient.findOrCreate)
	}

	// Edited from 20 to 15 by an older Purser that kept the saved price ID.
	stale := &purserpb.ClusterPricing{ClusterId: "cluster-1", BasePrice: "15.00", Currency: "eur", StripeProductId: strPtr("prod_1"), StripePriceIdMonthly: strPtr("price_20")}
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("prod_1", "price_1500_eur", "cluster-1", "15.00", "EUR", "price_20").
		WillReturnResult(sqlmock.NewResult(0, 1))
	priceID, err = s.clusterCheckoutStripePrice(context.Background(), stale, "EUR")
	if err != nil || priceID != "price_1500_eur" {
		t.Fatalf("stale saved price: checkout bills %s (%v)", priceID, err)
	}
	if got := stripeClient.findOrCreate; len(got) != 1 || got[0] != "prod_1:price_20:1500:eur:month" {
		t.Fatalf("FindOrCreatePrice calls %v", got)
	}

	// The edit cleared the saved price ID and the cluster has no product yet.
	cleared := &purserpb.ClusterPricing{ClusterId: "cluster-2", BasePrice: "15.00", Currency: "EUR"}
	mock.ExpectExec(`UPDATE purser\.cluster_pricing`).
		WithArgs("prod_cluster-2", "price_1500_eur", "cluster-2", "15.00", "EUR", nil).
		WillReturnResult(sqlmock.NewResult(0, 0))
	priceID, err = s.clusterCheckoutStripePrice(context.Background(), cleared, "EUR")
	if err != nil || priceID != "price_1500_eur" || stripeClient.createdProduct != "prod_cluster-2" {
		t.Fatalf("cleared price: %s %v product %s", priceID, err, stripeClient.createdProduct)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestClusterCheckoutRefusesAPriceStripeDoesNotBillAsAsked(t *testing.T) {
	stripeClient := &clusterPriceStripeClient{prices: map[string]*stripelib.Price{
		// FindOrCreatePrice matches on amount and currency only; a weekly
		// price with the same amount must not be billed as monthly.
		"price_weekly": {ID: "price_weekly", UnitAmount: 1500, Currency: stripelib.CurrencyEUR, Active: true, Recurring: &stripelib.PriceRecurring{Interval: "week"}},
	}}
	s, _ := newReadServer(t, true)
	s.stripeClient = stripeClient
	_, err := s.clusterCheckoutStripePrice(context.Background(), &purserpb.ClusterPricing{ClusterId: "cluster-1", BasePrice: "15.00", Currency: "EUR", StripeProductId: strPtr("prod_1")}, "EUR")
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unverified price: %v", err)
	}
}

func TestActiveClusterSubscriptionRefusesSecondCheckout(t *testing.T) {
	s, mock := newReadServer(t, true)
	mock.ExpectQuery(`-- name: GetLiveClusterSubscriptionStatus`).
		WithArgs("tenant-1", "cluster-1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("active"))
	mock.ExpectQuery(`-- name: GetLiveClusterSubscriptionStatus`).
		WithArgs("tenant-1", "cluster-2").
		WillReturnError(sql.ErrNoRows)
	if err := s.refuseLiveClusterSubscription(context.Background(), "tenant-1", "cluster-1"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("active subscription: %v", err)
	}
	if err := s.refuseLiveClusterSubscription(context.Background(), "tenant-1", "cluster-2"); err != nil {
		t.Fatalf("no subscription: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
