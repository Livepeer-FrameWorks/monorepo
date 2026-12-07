package bootstrap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/pricing"
)

// ReconcileClusterPricing upserts every ClusterPricing row in desired into
// purser.cluster_pricing. The Stripe columns (stripe_product_id,
// stripe_price_id_monthly, stripe_meter_event_name) are never written here.
// On an existing row, base price, currency, metered rates, required tier
// level, free-tier access and default quotas are written only when the entry
// sets them, so values the owner set survive; a new row gets the defaults for
// the ones it leaves out. A currency
// change over stored rates the entry does not replace is refused, since rating
// would read the same numbers in the new currency.
//
// Stable key: cluster_id. Result reports created/updated/noop per row so callers
// can assert the idempotency contract on a re-run.
func ReconcileClusterPricing(ctx context.Context, exec DBTX, desired []ClusterPricing) (Result, error) {
	if exec == nil {
		return Result{}, errors.New("ReconcileClusterPricing: nil executor")
	}

	res := Result{}
	for _, cp := range desired {
		if cp.ClusterID == "" {
			return Result{}, errors.New("ReconcileClusterPricing: cluster_id required")
		}
		if !validPricingModel(cp.PricingModel) {
			return Result{}, fmt.Errorf("ReconcileClusterPricing: cluster %q: invalid pricing_model %q", cp.ClusterID, cp.PricingModel)
		}
		if cp.MeteredRates != nil {
			if err := pricing.ValidateMeteredRates(cp.MeteredRates, pricing.Model(cp.PricingModel)); err != nil {
				return Result{}, fmt.Errorf("ReconcileClusterPricing: cluster %q: %w", cp.ClusterID, err)
			}
		}
		action, err := upsertClusterPricing(ctx, exec, cp)
		if err != nil {
			return Result{}, fmt.Errorf("upsert cluster_pricing %q: %w", cp.ClusterID, err)
		}
		switch action {
		case "created":
			res.Created = append(res.Created, cp.ClusterID)
		case "updated":
			res.Updated = append(res.Updated, cp.ClusterID)
		case "noop":
			res.Noop = append(res.Noop, cp.ClusterID)
		}
	}

	return res, nil
}

func upsertClusterPricing(ctx context.Context, exec DBTX, cp ClusterPricing) (string, error) {
	metered, err := jsonBytes(cp.MeteredRates)
	if err != nil {
		return "", fmt.Errorf("metered_rates: %w", err)
	}
	quotas, err := jsonBytes(cp.DefaultQuotas)
	if err != nil {
		return "", fmt.Errorf("default_quotas: %w", err)
	}

	basePrice, err := parseMoney(cp.BasePrice)
	if err != nil {
		return "", fmt.Errorf("base_price: %w", err)
	}
	currency := strings.ToUpper(cp.Currency)
	if currency == "" {
		currency = "EUR"
	}
	requiredTier := int32(0)
	if cp.RequiredTierLevel != nil {
		requiredTier = *cp.RequiredTierLevel
	}
	allowFree := false
	if cp.AllowFreeTier != nil {
		allowFree = *cp.AllowFreeTier
	}

	queries := purserdb.New(exec)
	current, err := queries.GetBootstrapClusterPricing(ctx, cp.ClusterID)
	exists := false
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", fmt.Errorf("probe cluster_pricing: %w", err)
	default:
		exists = true
	}

	if !exists {
		if cp.MeteredRates == nil {
			if err := pricing.ValidateMeteredRates(nil, pricing.Model(cp.PricingModel)); err != nil {
				return "", err
			}
		}
		if err := queries.InsertBootstrapClusterPricing(ctx, purserdb.InsertBootstrapClusterPricingParams{
			ClusterID: cp.ClusterID, PricingModel: cp.PricingModel, BasePrice: moneyText(basePrice),
			Currency:          sql.NullString{String: currency, Valid: true},
			RequiredTierLevel: sql.NullInt32{Int32: requiredTier, Valid: true},
			AllowFreeTier:     sql.NullBool{Bool: allowFree, Valid: true},
			MeteredRates:      json.RawMessage(metered), DefaultQuotas: json.RawMessage(quotas),
		}); err != nil {
			return "", err
		}
		return "created", nil
	}

	// Fields the entry does not set keep the stored values.
	setPrice, setCurrency, setRates := cp.BasePrice != "", cp.Currency != "", cp.MeteredRates != nil
	if !setRates {
		var stored map[string]any
		if err := json.Unmarshal(current.MeteredRates, &stored); err != nil {
			return "", fmt.Errorf("stored metered_rates: %w", err)
		}
		if err := pricing.ValidateMeteredRates(stored, pricing.Model(cp.PricingModel)); err != nil {
			return "", fmt.Errorf("stored metered_rates: %w", err)
		}
		if setCurrency && currency != current.Currency && len(stored) > 0 {
			return "", fmt.Errorf("currency %s over stored metered rates in %s: set metered_rates in %s as well", currency, current.Currency, currency)
		}
	}

	setTier, setAllowFree, setQuotas := cp.RequiredTierLevel != nil, cp.AllowFreeTier != nil, cp.DefaultQuotas != nil
	if current.PricingModel == cp.PricingModel &&
		(!setPrice || moneyEq(current.BasePrice, basePrice)) &&
		(!setCurrency || current.Currency == currency) &&
		(!setTier || current.RequiredTierLevel == requiredTier) &&
		(!setAllowFree || current.AllowFreeTier == allowFree) &&
		(!setRates || jsonEq(string(current.MeteredRates), metered)) &&
		(!setQuotas || jsonEq(string(current.DefaultQuotas), quotas)) {
		return "noop", nil
	}

	params := purserdb.UpdateBootstrapClusterPricingParams{ClusterID: cp.ClusterID, PricingModel: cp.PricingModel}
	if setTier {
		params.RequiredTierLevel = sql.NullInt32{Int32: requiredTier, Valid: true}
	}
	if setAllowFree {
		params.AllowFreeTier = sql.NullBool{Bool: allowFree, Valid: true}
	}
	if setQuotas {
		params.DefaultQuotas = sql.NullString{String: string(quotas), Valid: true}
	}
	if setPrice {
		params.BasePrice = sql.NullString{String: moneyText(basePrice), Valid: true}
	}
	if setCurrency {
		params.Currency = sql.NullString{String: currency, Valid: true}
	}
	if setRates {
		params.MeteredRates = sql.NullString{String: string(metered), Valid: true}
	}
	if err := queries.UpdateBootstrapClusterPricing(ctx, params); err != nil {
		return "", err
	}
	return "updated", nil
}

func validPricingModel(m string) bool {
	switch m {
	case "free_unmetered", "metered", "monthly", "tier_inherit", "custom":
		return true
	}
	return false
}

// parseMoney converts a manifest-supplied price string into a NUMERIC value
// driver-suitable. Empty strings are 0.00; everything else must be a single
// non-negative decimal literal with up to four fractional digits and nothing
// else.
//
// The regex+ParseFloat combo rejects every shape `fmt.Sscanf("%f")` silently
// accepted: trailing garbage (`10oops`), exponents (`1e3`), `Inf`/`NaN`,
// multiple tokens, leading whitespace, and negative amounts (no negative
// price makes sense for billing).
var moneyRE = regexp.MustCompile(`^\d+(\.\d{1,4})?$`)

func parseMoney(s string) (float64, error) {
	if s == "" {
		return 0, nil
	}
	if !moneyRE.MatchString(s) {
		return 0, fmt.Errorf("invalid money %q: expected `-?\\d+(\\.\\d{1,4})?`", s)
	}
	return strconv.ParseFloat(s, 64)
}
