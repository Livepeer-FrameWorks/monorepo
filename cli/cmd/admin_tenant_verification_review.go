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

// tenantVerificationReviewClient is the Purser surface of the verification
// review report.
type tenantVerificationReviewClient interface {
	AdminListTenantVerificationsWithoutEvidence(context.Context, *purserpb.AdminListTenantVerificationsWithoutEvidenceRequest) (*purserpb.AdminListTenantVerificationsWithoutEvidenceResponse, error)
}

// runTenantVerificationReview prints the tenants verified by a paid tier that
// nobody paid for and no operator granted. It only reads.
func runTenantVerificationReview(ctx context.Context, w io.Writer, client tenantVerificationReviewClient, jwt string, limit int32, jsonOutput bool) error {
	if limit < 0 {
		return fmt.Errorf("--limit must not be negative")
	}
	callCtx, cancel := adminRPCContextTimeout(ctx, jwt, 60*time.Second)
	defer cancel()
	resp, err := client.AdminListTenantVerificationsWithoutEvidence(callCtx, &purserpb.AdminListTenantVerificationsWithoutEvidenceRequest{Limit: limit})
	if err != nil {
		return fmt.Errorf("list tenant verifications without evidence: %w", err)
	}
	if jsonOutput {
		return writeProtoJSON(w, resp)
	}
	if resp.GetTotal() == 0 {
		ux.Success(w, "Every tenant verified by a paid tier has a payment, a committed tier or an operator grant")
		return nil
	}
	ux.Heading(w, fmt.Sprintf("Tenants verified by a paid tier without a payment, committed tier or operator grant (%d)", resp.GetTotal()))
	for _, tenant := range resp.GetTenants() {
		plan := "none"
		if tenant.GetTierName() != "" {
			plan = fmt.Sprintf("%s/%s (%s)", tenant.GetTierName(), tenant.GetBillingModel(), tenant.GetSubscriptionStatus())
		}
		_, _ = fmt.Fprintf(w, " - tenant=%s verified=%s plan=%s balance=%s", tenant.GetTenantId(),
			formatAccountTime(tenant.GetVerifiedAt()), plan, formatEURCents(tenant.GetBalanceCents()))
		if tenant.GetClosed() {
			_, _ = fmt.Fprint(w, " closed")
		}
		_, _ = fmt.Fprintln(w)
	}
	if shown := int64(len(resp.GetTenants())); shown < resp.GetTotal() {
		_, _ = fmt.Fprintf(w, "Showing %d of %d; raise --limit to see the rest.\n", shown, resp.GetTotal())
	}
	return nil
}

func newAdminTenantsVerificationReviewCmd() *cobra.Command {
	var limit int32
	cmd := &cobra.Command{
		Use:   "verification-review",
		Short: "List tenants verified by a paid tier without a payment or grant (read-only)",
		Long: `Count and list the tenants recorded as verified by a paid tier that have no
accepted evidence: no settled payment, no tier with a price or contract, and
no operator grant. A wallet account verified by zero-balance pay as you go is
one, also after it moved to Free.

These tenants stay verified, with public playback, restreaming and pull
sources, until an operator decides. The command only reads. Confirm a tenant
with 'frameworks admin tenants verify', which records an operator decision and
takes it off the list, or withdraw it with 'frameworks admin tenants unverify',
which also holds it: only an operator can verify it again.

Needs a platform-operator session or the manifest service token.`,
		Example: `  frameworks admin tenants verification-review
  frameworks admin tenants verification-review --limit 2000 --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, cfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runTenantVerificationReview(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, limit, output == "json")
		},
	}
	cmd.Flags().Int32Var(&limit, "limit", 0, "at most this many tenants (default 500)")
	return cmd
}
