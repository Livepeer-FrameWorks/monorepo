package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/shopspring/decimal"
	stripelib "github.com/stripe/stripe-go/v85"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultClusterPricingDiagnosisLimit = 500

// AdminDiagnoseClusterPricing reports every cluster's pricing, whether its
// saved Stripe monthly price still bills the base price, and the currency
// changes its pricing history holds. Stripe is only read.
func (s *PurserServer) AdminDiagnoseClusterPricing(ctx context.Context, req *purserpb.AdminDiagnoseClusterPricingRequest) (*purserpb.AdminDiagnoseClusterPricingResponse, error) {
	clusterID := strings.TrimSpace(req.GetClusterId())
	limit := req.GetLimit()
	if limit < 0 {
		return nil, status.Error(codes.InvalidArgument, "limit must not be negative")
	}
	if limit == 0 {
		limit = defaultClusterPricingDiagnosisLimit
	}
	rows, err := purserdb.New(s.db).ListClusterPricingDiagnoses(ctx, purserdb.ListClusterPricingDiagnosesParams{
		FilterCluster: clusterID != "", ClusterID: clusterID, ResultLimit: limit + 1,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list cluster pricing: %v", err)
	}
	resp := &purserpb.AdminDiagnoseClusterPricingResponse{}
	if len(rows) > int(limit) {
		rows, resp.Truncated = rows[:limit], true
	}
	for _, row := range rows {
		diagnosis, convertErr := clusterPricingDiagnosis(row)
		if convertErr != nil {
			return nil, status.Errorf(codes.Internal, "cluster %s: %v", row.ClusterID, convertErr)
		}
		s.checkSavedClusterStripePrice(ctx, diagnosis)
		resp.Clusters = append(resp.Clusters, diagnosis)
	}
	s.logger.WithFields(logging.Fields{
		"operator":   middleware.GetUserID(ctx),
		"cluster_id": clusterID,
		"clusters":   len(resp.GetClusters()),
		"truncated":  resp.GetTruncated(),
	}).Info("Diagnosed cluster pricing")
	return resp, nil
}

func clusterPricingDiagnosis(row purserdb.ListClusterPricingDiagnosesRow) (*purserpb.ClusterPricingDiagnosis, error) {
	out := &purserpb.ClusterPricingDiagnosis{
		ClusterId:                   row.ClusterID,
		PricingModel:                row.PricingModel,
		Currency:                    row.Currency,
		BasePrice:                   row.BasePrice,
		HasStripePriceId:            row.StripePriceIDMonthly != "",
		StripePriceId:               row.StripePriceIDMonthly,
		StripePriceCheck:            "not_checked",
		CurrencyChanges:             row.CurrencyChanges,
		CurrencyChangesKeepingRates: row.CurrencyChangesKeepingRates,
	}
	var rates map[string]any
	if len(row.MeteredRates) > 0 {
		if err := json.Unmarshal(row.MeteredRates, &rates); err != nil {
			return nil, fmt.Errorf("metered_rates: %w", err)
		}
	}
	meters := make([]string, 0, len(rates))
	for meter := range rates {
		meters = append(meters, meter)
	}
	sort.Strings(meters)
	for _, meter := range meters {
		rate := &purserpb.ClusterPricingRateDiagnosis{Meter: meter, Currency: row.Currency}
		if fields, ok := rates[meter].(map[string]any); ok {
			switch price := fields["unit_price"].(type) {
			case string:
				rate.UnitPrice = price
			case float64:
				rate.UnitPrice = strconv.FormatFloat(price, 'f', -1, 64)
			}
		}
		out.Rates = append(out.Rates, rate)
	}
	return out, nil
}

func (s *PurserServer) checkSavedClusterStripePrice(ctx context.Context, d *purserpb.ClusterPricingDiagnosis) {
	if !d.GetHasStripePriceId() {
		d.StripeCheckDetail = "no saved Stripe monthly price"
		return
	}
	if s.stripeClient == nil {
		d.StripeCheckDetail = "Stripe is not configured on this Purser"
		return
	}
	price, err := s.stripeClient.GetPrice(ctx, d.GetStripePriceId())
	if err != nil {
		d.StripePriceCheck = "lookup_failed"
		d.StripeCheckDetail = err.Error()
		return
	}
	d.StripeUnitAmountCents = price.UnitAmount
	d.StripeCurrency = strings.ToUpper(string(price.Currency))
	if problem := clusterStripePriceMismatch(price, d.GetBasePrice(), d.GetCurrency()); problem != "" {
		d.StripePriceCheck = "mismatch"
		d.StripeCheckDetail = problem
		return
	}
	d.StripePriceCheck = "match"
}

// clusterStripePriceMismatch names why a Stripe price does not bill basePrice
// in currency every month, or returns "" when it does.
func clusterStripePriceMismatch(price *stripelib.Price, basePrice, currency string) string {
	amount := decimal.Zero
	if basePrice != "" {
		parsed, err := decimal.NewFromString(basePrice)
		if err != nil {
			return fmt.Sprintf("base price %q is not a number", basePrice)
		}
		amount = parsed
	}
	cents := amount.Shift(2).Round(0).IntPart()
	switch {
	case price == nil:
		return "Stripe returned no price"
	case !strings.EqualFold(string(price.Currency), currency):
		return fmt.Sprintf("Stripe price is in %s, cluster pricing in %s", strings.ToUpper(string(price.Currency)), currency)
	case price.UnitAmount != cents:
		return fmt.Sprintf("Stripe price bills %d cents, base price is %d cents", price.UnitAmount, cents)
	case price.Recurring == nil || price.Recurring.Interval != stripelib.PriceRecurringIntervalMonth:
		return "Stripe price is not billed monthly"
	case !price.Active:
		return "Stripe price is inactive"
	}
	return ""
}
