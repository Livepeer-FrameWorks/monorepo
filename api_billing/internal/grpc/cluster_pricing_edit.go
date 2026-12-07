package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/pricing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/shopspring/decimal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	clusterPricingModels   = []string{"free_unmetered", "metered", "monthly", "tier_inherit", "custom"}
	clusterPricingCurrency = regexp.MustCompile(`^[A-Z]{3}$`)
)

// clusterPricingRow is one purser.cluster_pricing row as SetClusterPricing
// reads and writes it. NULL columns stay NULL unless an edit sets them.
type clusterPricingRow struct {
	PricingModel         string
	BasePrice            sql.NullString
	Currency             sql.NullString
	MeteredRates         json.RawMessage
	RequiredTierLevel    sql.NullInt32
	AllowFreeTier        sql.NullBool
	DefaultQuotas        json.RawMessage
	StripeProductID      sql.NullString
	StripePriceIDMonthly sql.NullString
	StripeMeterEventName sql.NullString
}

func newClusterPricingRow() clusterPricingRow {
	return clusterPricingRow{
		PricingModel:      "tier_inherit",
		Currency:          sql.NullString{String: "EUR", Valid: true},
		MeteredRates:      json.RawMessage(`{}`),
		RequiredTierLevel: sql.NullInt32{Valid: true},
		AllowFreeTier:     sql.NullBool{Valid: true},
		DefaultQuotas:     json.RawMessage(`{}`),
	}
}

// SetClusterPricing edits a cluster's pricing. The stored row is read under
// lock and only the fields present in the request change; a currency change
// over stored metered rates is refused unless the request brings the rates in
// the new currency. A new price or currency clears the saved Stripe monthly
// price, which bills the old amount. Only platform operators and services may
// set the Stripe IDs. An edit that changes nothing writes nothing, so a
// replayed transaction adds no pricing version.
func (s *PurserServer) SetClusterPricing(ctx context.Context, req *purserpb.SetClusterPricingRequest) (*purserpb.ClusterPricing, error) {
	clusterID := req.GetClusterId()
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id required")
	}
	if model := req.GetPricingModel(); model != "" && !slices.Contains(clusterPricingModels, model) {
		return nil, status.Errorf(codes.InvalidArgument, "invalid pricing_model: %s", model)
	}
	if req.StripeProductId != nil || req.StripePriceIdMonthly != nil || req.StripeMeterEventName != nil {
		if !middleware.IsServiceCall(ctx) && !ctxkeys.IsPlatformOperator(ctx) {
			return nil, status.Error(codes.PermissionDenied, "only platform operators may set cluster Stripe IDs")
		}
	}
	if err := s.authorizeClusterPricingMutation(ctx, clusterID); err != nil {
		return nil, err
	}

	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := purserdb.New(tx)
		current, exists, err := lockClusterPricing(ctx, q, clusterID)
		if err != nil {
			return err
		}
		merged, err := mergeClusterPricingEdit(current, exists, req)
		if err != nil {
			return err
		}
		if !exists {
			inserted, insertErr := q.InsertClusterPricingConfig(ctx, purserdb.InsertClusterPricingConfigParams{
				ClusterID: clusterID, PricingModel: merged.PricingModel, BasePrice: merged.BasePrice,
				Currency: merged.Currency, RequiredTierLevel: merged.RequiredTierLevel, AllowFreeTier: merged.AllowFreeTier,
				MeteredRates: merged.MeteredRates, DefaultQuotas: merged.DefaultQuotas,
				StripeProductID: merged.StripeProductID, StripePriceIDMonthly: merged.StripePriceIDMonthly,
				StripeMeterEventName: merged.StripeMeterEventName,
			})
			if insertErr != nil {
				return status.Errorf(codes.Internal, "failed to set cluster pricing: %v", insertErr)
			}
			if inserted == 1 {
				return nil
			}
			// Another edit added the row first: merge into it instead.
			if current, exists, err = lockClusterPricing(ctx, q, clusterID); err != nil {
				return err
			}
			if !exists {
				return status.Error(codes.Aborted, "cluster pricing changed during the edit; retry")
			}
			if merged, err = mergeClusterPricingEdit(current, true, req); err != nil {
				return err
			}
		}
		if clusterPricingRowsEqual(current, merged) {
			return nil
		}
		if updateErr := q.UpdateClusterPricingConfig(ctx, purserdb.UpdateClusterPricingConfigParams{
			ClusterID: clusterID, PricingModel: merged.PricingModel, BasePrice: merged.BasePrice,
			Currency: merged.Currency, RequiredTierLevel: merged.RequiredTierLevel, AllowFreeTier: merged.AllowFreeTier,
			MeteredRates: merged.MeteredRates, DefaultQuotas: merged.DefaultQuotas,
			StripeProductID: merged.StripeProductID, StripePriceIDMonthly: merged.StripePriceIDMonthly,
			StripeMeterEventName: merged.StripeMeterEventName,
		}); updateErr != nil {
			return status.Errorf(codes.Internal, "failed to set cluster pricing: %v", updateErr)
		}
		return nil
	})
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "failed to set cluster pricing: %v", err)
	}
	return s.GetClusterPricing(ctx, &purserpb.GetClusterPricingRequest{ClusterId: clusterID})
}

func lockClusterPricing(ctx context.Context, q *purserdb.Queries, clusterID string) (clusterPricingRow, bool, error) {
	row, err := q.GetClusterPricingForUpdate(ctx, clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		return newClusterPricingRow(), false, nil
	}
	if err != nil {
		return clusterPricingRow{}, false, status.Errorf(codes.Internal, "failed to read existing cluster pricing: %v", err)
	}
	return clusterPricingRow{
		PricingModel:         row.PricingModel,
		BasePrice:            sql.NullString{String: row.BasePrice, Valid: row.BasePrice != ""},
		Currency:             row.Currency,
		MeteredRates:         row.MeteredRates,
		RequiredTierLevel:    row.RequiredTierLevel,
		AllowFreeTier:        row.AllowFreeTier,
		DefaultQuotas:        row.DefaultQuotas,
		StripeProductID:      row.StripeProductID,
		StripePriceIDMonthly: row.StripePriceIDMonthly,
		StripeMeterEventName: row.StripeMeterEventName,
	}, true, nil
}

// mergeClusterPricingEdit applies the fields present in req to current.
func mergeClusterPricingEdit(current clusterPricingRow, exists bool, req *purserpb.SetClusterPricingRequest) (clusterPricingRow, error) {
	merged := current
	modelProvided := req.GetPricingModel() != ""
	if modelProvided {
		merged.PricingModel = req.GetPricingModel()
	}
	if !slices.Contains(clusterPricingModels, merged.PricingModel) {
		return merged, status.Errorf(codes.FailedPrecondition, "existing cluster pricing has invalid pricing_model: %s", merged.PricingModel)
	}
	if req.BasePrice != nil {
		parsed, err := decimal.NewFromString(strings.TrimSpace(*req.BasePrice))
		if err != nil {
			return merged, status.Errorf(codes.InvalidArgument, "invalid base_price: %v", err)
		}
		if parsed.IsNegative() {
			return merged, status.Error(codes.InvalidArgument, "base_price must not be negative")
		}
		merged.BasePrice = sql.NullString{String: parsed.Round(2).StringFixed(2), Valid: true}
	}
	if req.Currency != nil {
		currency := strings.ToUpper(strings.TrimSpace(*req.Currency))
		if !clusterPricingCurrency.MatchString(currency) {
			return merged, status.Errorf(codes.InvalidArgument, "invalid currency: %q", *req.Currency)
		}
		merged.Currency = sql.NullString{String: currency, Valid: true}
	}
	if req.RequiredTierLevel != nil {
		merged.RequiredTierLevel = sql.NullInt32{Int32: *req.RequiredTierLevel, Valid: true}
	}
	if req.AllowFreeTier != nil {
		merged.AllowFreeTier = sql.NullBool{Bool: *req.AllowFreeTier, Valid: true}
	}
	if req.DefaultQuotas != nil {
		quotas, err := json.Marshal(req.DefaultQuotas.AsMap())
		if err != nil {
			return merged, status.Errorf(codes.InvalidArgument, "default_quotas: %v", err)
		}
		merged.DefaultQuotas = quotas
	}
	if req.StripeProductId != nil {
		merged.StripeProductID = sqlNullString(req.StripeProductId)
	}
	switch {
	case req.StripePriceIdMonthly != nil:
		merged.StripePriceIDMonthly = sqlNullString(req.StripePriceIdMonthly)
	case merged.BasePrice != current.BasePrice || merged.Currency != current.Currency:
		// The saved Stripe price bills the old amount; checkout finds or
		// creates one for the new price.
		merged.StripePriceIDMonthly = sql.NullString{}
	}
	if req.StripeMeterEventName != nil {
		merged.StripeMeterEventName = sqlNullString(req.StripeMeterEventName)
	}

	// Stored rates stay with a metered or custom model and with an edit that
	// leaves the model alone; a move to another model drops them.
	var rates map[string]any
	switch {
	case req.MeteredRates != nil:
		rates = req.MeteredRates.AsMap()
		encoded, err := json.Marshal(rates)
		if err != nil {
			return merged, status.Errorf(codes.InvalidArgument, "metered_rates: %v", err)
		}
		merged.MeteredRates = encoded
	case exists && (!modelProvided || merged.PricingModel == "metered" || merged.PricingModel == "custom"):
		if len(current.MeteredRates) > 0 {
			if err := json.Unmarshal(current.MeteredRates, &rates); err != nil {
				return merged, status.Errorf(codes.FailedPrecondition, "existing metered_rates invalid JSON: %v", err)
			}
		}
	default:
		merged.MeteredRates = json.RawMessage(`{}`)
	}
	if rates == nil {
		rates = map[string]any{}
	}
	if err := pricing.ValidateMeteredRates(rates, pricing.Model(merged.PricingModel)); err != nil {
		return merged, status.Errorf(codes.InvalidArgument, "metered_rates: %v", err)
	}
	if exists && req.MeteredRates == nil && len(rates) > 0 && merged.Currency != current.Currency {
		return merged, status.Errorf(codes.FailedPrecondition,
			"cluster has metered rates in %s; send the rates in %s with the currency change", nullCurrencyName(current.Currency), merged.Currency.String)
	}
	return merged, nil
}

func nullCurrencyName(currency sql.NullString) string {
	if !currency.Valid || currency.String == "" {
		return "the subscriber's tier currency"
	}
	return currency.String
}

func clusterPricingRowsEqual(a, b clusterPricingRow) bool {
	return a.PricingModel == b.PricingModel && a.BasePrice == b.BasePrice && a.Currency == b.Currency &&
		a.RequiredTierLevel == b.RequiredTierLevel && a.AllowFreeTier == b.AllowFreeTier &&
		a.StripeProductID == b.StripeProductID && a.StripePriceIDMonthly == b.StripePriceIDMonthly &&
		a.StripeMeterEventName == b.StripeMeterEventName &&
		jsonDocumentsEqual(a.MeteredRates, b.MeteredRates) && jsonDocumentsEqual(a.DefaultQuotas, b.DefaultQuotas)
}

func jsonDocumentsEqual(a, b json.RawMessage) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(left, right)
}
