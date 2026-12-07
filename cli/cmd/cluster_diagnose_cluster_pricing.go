package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/spf13/cobra"
)

type clusterPricingDiagnosisClient interface {
	AdminDiagnoseClusterPricing(ctx context.Context, req *purserpb.AdminDiagnoseClusterPricingRequest) (*purserpb.AdminDiagnoseClusterPricingResponse, error)
}

func newClusterDiagnoseClusterPricingCmd() *cobra.Command {
	var clusterID string
	var limit int32
	cmd := &cobra.Command{
		Use:   "cluster-pricing",
		Short: "Show every cluster's pricing, its saved Stripe price and currency changes (read-only)",
		Long: `Show, per cluster: pricing model, currency, base price, the currency each
metered rate is rated in, whether a Stripe monthly price ID is saved and whether
that Stripe price bills the base price in the cluster's currency every month,
and how many currency changes the pricing history holds. kept_rates counts the
currency changes that kept the previous metered rates unchanged, so the same
numbers are rated in the new currency.

Purser reads each saved Stripe price and changes nothing in Stripe or in its
database. Needs a platform-operator session or the manifest service token.`,
		Example: `  frameworks cluster diagnose cluster-pricing
  frameworks cluster diagnose cluster-pricing --cluster-id <id> --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, cfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer func() {
				_ = p.Close()
				cleanup()
			}()
			return runClusterPricingDiagnose(cmd.Context(), cmd.OutOrStdout(), p, cfg.Auth.JWT, clusterID, limit, output == "json")
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "only this cluster")
	cmd.Flags().Int32Var(&limit, "limit", 0, "at most this many clusters (default 500)")
	return cmd
}

func runClusterPricingDiagnose(ctx context.Context, w io.Writer, p clusterPricingDiagnosisClient, jwt, clusterID string, limit int32, jsonOutput bool) error {
	if limit < 0 {
		return fmt.Errorf("--limit must not be negative")
	}
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 60*time.Second)
	defer cancel()
	resp, err := p.AdminDiagnoseClusterPricing(cctx, &purserpb.AdminDiagnoseClusterPricingRequest{ClusterId: strings.TrimSpace(clusterID), Limit: limit})
	if err != nil {
		return fmt.Errorf("diagnose cluster pricing: %w", err)
	}
	if jsonOutput {
		return writeProtoJSON(w, resp)
	}
	if len(resp.GetClusters()) == 0 {
		ux.Success(w, "No cluster has pricing")
		return nil
	}
	ux.Heading(w, fmt.Sprintf("Cluster pricing (%d)", len(resp.GetClusters())))
	for _, c := range resp.GetClusters() {
		fmt.Fprintf(w, "  %s model=%s currency=%s base_price=%s currency_changes=%d kept_rates=%d\n",
			c.GetClusterId(), c.GetPricingModel(), dashIfEmpty(c.GetCurrency()), dashIfEmpty(c.GetBasePrice()),
			c.GetCurrencyChanges(), c.GetCurrencyChangesKeepingRates())
		fmt.Fprintf(w, "    stripe_price=%s check=%s", dashIfEmpty(c.GetStripePriceId()), c.GetStripePriceCheck())
		if c.GetStripeCurrency() != "" {
			fmt.Fprintf(w, " stripe_amount_cents=%d stripe_currency=%s", c.GetStripeUnitAmountCents(), c.GetStripeCurrency())
		}
		if c.GetStripeCheckDetail() != "" {
			fmt.Fprintf(w, " (%s)", c.GetStripeCheckDetail())
		}
		fmt.Fprintln(w)
		for _, rate := range c.GetRates() {
			fmt.Fprintf(w, "    rate %s=%s %s\n", rate.GetMeter(), dashIfEmpty(rate.GetUnitPrice()), dashIfEmpty(rate.GetCurrency()))
		}
	}
	if resp.GetTruncated() {
		fmt.Fprintln(w, "The list stopped at --limit; raise it to see the rest.")
	}
	return nil
}
