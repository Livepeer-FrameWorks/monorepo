package cmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"frameworks/cli/internal/ux"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/spf13/cobra"
)

type unsubscribedClusterBillingClient interface {
	AdminListUnsubscribedClusterBilling(ctx context.Context, req *purserpb.AdminListUnsubscribedClusterBillingRequest) (*purserpb.AdminListUnsubscribedClusterBillingResponse, error)
}

func newClusterDiagnoseUnsubscribedBillingCmd() *cobra.Command {
	var limit int32
	cmd := &cobra.Command{
		Use:   "unsubscribed-billing",
		Short: "List cluster subscriptions Purser bills without the tenant having cluster access (read-only)",
		Long: `List every cluster subscription Purser still bills (active or past_due)
while Quartermaster gives the tenant no access to that cluster. access=inactive
is an unsubscribe that removed access but never stopped billing, as happened
before unsubscribe cancelled Purser billing first; access=none means the tenant
has no access row for the cluster.

Purser reads each tenant's cluster access from Quartermaster and changes
nothing in either service. Tenants whose access could not be read are listed as
unchecked. Cancel a listed subscription with the cluster's billing tools after
checking it. Needs a platform-operator session or the manifest service token.`,
		Example: `  frameworks cluster diagnose unsubscribed-billing
  frameworks cluster diagnose unsubscribed-billing --output json`,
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
			return runUnsubscribedClusterBillingDiagnose(cmd.Context(), cmd.OutOrStdout(), p, cfg.Auth.JWT, limit, output == "json")
		},
	}
	cmd.Flags().Int32Var(&limit, "limit", 0, "check at most this many billed cluster subscriptions (default 500)")
	return cmd
}

func runUnsubscribedClusterBillingDiagnose(ctx context.Context, w io.Writer, p unsubscribedClusterBillingClient, jwt string, limit int32, jsonOutput bool) error {
	if limit < 0 {
		return fmt.Errorf("--limit must not be negative")
	}
	cctx, cancel := adminRPCContextTimeout(ctx, jwt, 120*time.Second)
	defer cancel()
	resp, err := p.AdminListUnsubscribedClusterBilling(cctx, &purserpb.AdminListUnsubscribedClusterBillingRequest{Limit: limit})
	if err != nil {
		return fmt.Errorf("list unsubscribed cluster billing: %w", err)
	}
	if jsonOutput {
		return writeProtoJSON(w, resp)
	}
	if len(resp.GetSubscriptions()) == 0 {
		ux.Success(w, fmt.Sprintf("Every billed cluster subscription has cluster access (%d checked)", resp.GetChecked()))
	} else {
		ux.Heading(w, fmt.Sprintf("Billed without cluster access (%d of %d checked)", len(resp.GetSubscriptions()), resp.GetChecked()))
		for _, s := range resp.GetSubscriptions() {
			access := s.GetAccessState()
			if access == "no_access" {
				access = "none"
			}
			fmt.Fprintf(w, "  tenant=%s cluster=%s status=%s access=%s stripe_subscription=%s activated=%s updated=%s\n",
				s.GetTenantId(), s.GetClusterId(), s.GetSubscriptionStatus(), access, dashIfEmpty(s.GetStripeSubscriptionId()),
				formatOptionalTime(s.GetActivatedAt()), formatOptionalTime(s.GetUpdatedAt()))
		}
	}
	if unchecked := resp.GetUncheckedTenantIds(); len(unchecked) > 0 {
		fmt.Fprintf(w, "\nCluster access unreadable, not checked (%d):\n", len(unchecked))
		for _, tenant := range unchecked {
			fmt.Fprintf(w, "  tenant=%s\n", tenant)
		}
	}
	if resp.GetTruncated() {
		fmt.Fprintln(w, "The check stopped at --limit; raise it to see the rest.")
	}
	return nil
}
