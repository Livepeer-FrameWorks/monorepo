package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/shopspring/decimal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// clusterCheckoutStripePrice returns the Stripe price a new monthly cluster
// subscription bills: the saved price while Stripe bills the current base
// price with it, otherwise a price found or created for that exact amount,
// which is checked against the base price and recorded on the cluster.
// Stripe subscriptions that already exist keep the price they were made with.
func (s *PurserServer) clusterCheckoutStripePrice(ctx context.Context, current *purserpb.ClusterPricing, currency string) (string, error) {
	clusterID := current.GetClusterId()
	basePrice := current.GetBasePrice()
	if basePrice == "" {
		basePrice = "0.00"
	}
	amount, err := decimal.NewFromString(basePrice)
	if err != nil {
		return "", status.Errorf(codes.FailedPrecondition, "cluster base price %q is not a number", basePrice)
	}
	amountCents := amount.Shift(2).Round(0).IntPart()
	savedPriceID := current.GetStripePriceIdMonthly()
	if savedPriceID != "" {
		saved, getErr := s.stripeClient.GetPrice(ctx, savedPriceID)
		if getErr != nil {
			s.logger.WithError(getErr).WithField("cluster_id", clusterID).Error("Failed to read the cluster's saved Stripe price")
			return "", status.Error(codes.Unavailable, "could not check the cluster's Stripe price; try again")
		}
		problem := clusterStripePriceMismatch(saved, basePrice, currency)
		if problem == "" {
			return savedPriceID, nil
		}
		s.logger.WithField("cluster_id", clusterID).WithField("stripe_price_id", savedPriceID).
			Warn("Saved cluster Stripe price no longer bills the base price: " + problem)
	}

	product, err := s.stripeClient.FindOrCreateClusterProduct(ctx, current.GetStripeProductId(), clusterID)
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Error("Failed to find or create the cluster's Stripe product")
		return "", status.Error(codes.Unavailable, "could not prepare the cluster's Stripe price; try again")
	}
	price, _, err := s.stripeClient.FindOrCreatePrice(ctx, product.ID, savedPriceID, amountCents, strings.ToLower(currency), "month")
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Error("Failed to find or create the cluster's Stripe price")
		return "", status.Error(codes.Unavailable, "could not prepare the cluster's Stripe price; try again")
	}
	if problem := clusterStripePriceMismatch(price, basePrice, currency); problem != "" {
		s.logger.WithField("cluster_id", clusterID).WithField("stripe_price_id", price.ID).
			Error("Stripe price found for the cluster does not bill the base price: " + problem)
		return "", status.Error(codes.FailedPrecondition, "the cluster's Stripe price does not match its pricing")
	}
	recorded, err := purserdb.New(s.db).RecordClusterStripeMonthlyPrice(ctx, purserdb.RecordClusterStripeMonthlyPriceParams{
		ProductID: sql.NullString{String: product.ID, Valid: true}, PriceID: sql.NullString{String: price.ID, Valid: true},
		ClusterID: clusterID, BasePrice: amount.StringFixed(2), Currency: strings.ToUpper(currency),
		ReadPriceID: sql.NullString{String: savedPriceID, Valid: savedPriceID != ""},
	})
	if err != nil || recorded == 0 {
		// The checkout still bills the verified price; the next checkout finds it again.
		s.logger.WithError(err).WithField("cluster_id", clusterID).WithField("stripe_price_id", price.ID).
			Warn("Did not record the cluster's Stripe price; the pricing changed or the write failed")
	}
	return price.ID, nil
}

// refuseLiveClusterSubscription refuses a checkout while the tenant still
// holds a subscription to the cluster.
func (s *PurserServer) refuseLiveClusterSubscription(ctx context.Context, tenantID, clusterID string) error {
	current, err := purserdb.New(s.db).GetLiveClusterSubscriptionStatus(ctx, purserdb.GetLiveClusterSubscriptionStatusParams{TenantID: tenantID, ClusterID: clusterID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return status.Errorf(codes.Internal, "read cluster subscription: %v", err)
	}
	return status.Errorf(codes.FailedPrecondition, "cluster subscription is already %s", current)
}
