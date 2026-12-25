package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"frameworks/cli/internal/ux"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// tenantVerificationClient is the Purser surface the verification commands use.
type tenantVerificationClient interface {
	GetTenantVerification(context.Context, *purserpb.GetTenantVerificationRequest) (*purserpb.TenantVerification, error)
	AdminSetTenantVerification(context.Context, *purserpb.AdminSetTenantVerificationRequest) (*purserpb.TenantVerification, error)
}

const tenantVerificationLong = `An unverified tenant ingests, and its owner previews its streams in the
dashboard. Public playback, restreaming, pull sources, video imports from a
URL and the full free tier start once it is verified: by a saved card (no
charge), by any payment or top-up, by a paid plan or operator grant, or by an
operator. Zero-balance pay as you go does not verify a tenant.`

func newAdminTenantsVerifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify <tenant-id>",
		Short: "Verify a tenant: public playback, restreaming and the full free tier",
		Long:  tenantVerificationLong,
		Args:  cobra.ExactArgs(1),
	}
	return withTenantVerificationSet(cmd, true)
}

// newAdminTenantsUnverifyCmd unverifies a tenant and holds it: a later card
// or payment does not verify it until an operator verifies it again.
func newAdminTenantsUnverifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "unverify <tenant-id>",
		Short: "Unverify a tenant and hold it unverified",
		Long: tenantVerificationLong + `

Unverifying holds the tenant: a card or payment does not verify it again until
an operator runs 'frameworks admin tenants verify'.`,
		Args: cobra.ExactArgs(1),
	}
	return withTenantVerificationSet(cmd, false)
}

func withTenantVerificationSet(cmd *cobra.Command, verified bool) *cobra.Command {
	var reason string
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := validateUUID(args[0]); err != nil {
			return err
		}
		if strings.TrimSpace(reason) == "" {
			return fmt.Errorf("--reason is required")
		}
		client, cfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer client.Close()
		callCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
		defer cancel()
		return runSetTenantVerification(callCtx, cmd.OutOrStdout(), client, uuid.MustParse(args[0]).String(), verified, reason, output == "json")
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the tenant's verification audit (required)")
	return cmd
}

func runSetTenantVerification(ctx context.Context, w io.Writer, client tenantVerificationClient, tenantID string, verified bool, reason string, jsonOutput bool) error {
	state, err := client.AdminSetTenantVerification(ctx, &purserpb.AdminSetTenantVerificationRequest{TenantId: tenantID, Verified: verified, Reason: reason})
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, state)
	}
	if verified {
		ux.Success(w, "Tenant verified; public playback, restreaming and the full free tier are on")
	} else {
		ux.Success(w, "Tenant unverified and held; its streams play only as the owner's preview")
	}
	return writeTenantVerification(w, state)
}

// newAdminTenantsVerificationCmd shows a tenant's trust level and its audit.
func newAdminTenantsVerificationCmd() *cobra.Command {
	return &cobra.Command{
		Use: "verification <tenant-id>", Short: "Show a tenant's verification state and audit", Long: tenantVerificationLong, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUUID(args[0]); err != nil {
				return err
			}
			client, cfg, cleanup, err := purserGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			callCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
			defer cancel()
			state, err := client.GetTenantVerification(callCtx, &purserpb.GetTenantVerificationRequest{TenantId: uuid.MustParse(args[0]).String(), IncludeHistory: true})
			if err != nil {
				return err
			}
			if output == "json" {
				return writeProtoJSON(cmd.OutOrStdout(), state)
			}
			return writeTenantVerification(cmd.OutOrStdout(), state)
		},
	}
}

func writeTenantVerification(w io.Writer, state *purserpb.TenantVerification) error {
	status := "unverified"
	if state.GetVerified() {
		status = "verified by " + state.GetMethod()
		if state.GetVerifiedAt() != nil {
			status += " at " + formatAccountTime(state.GetVerifiedAt())
		}
	}
	fmt.Fprintf(w, "Verification: %s\n", status)
	if state.GetOperatorHold() {
		fmt.Fprintln(w, "Operator hold: yes (a card or payment does not verify this tenant)")
	}
	if state.GetCardLast4() != "" {
		fmt.Fprintf(w, "Card: %s ending %s\n", state.GetCardBrand(), state.GetCardLast4())
	}
	if state.GetLastRefusal() != "" {
		fmt.Fprintf(w, "Last refused card: %s at %s\n", state.GetLastRefusal(), formatAccountTime(state.GetLastRefusalAt()))
	}
	for _, event := range state.GetHistory() {
		actor := event.GetActorKind()
		if event.GetActorId() != "" {
			actor += " " + event.GetActorId()
		}
		fmt.Fprintf(w, "  %s  %-10s %-9s %s: %s\n", formatAccountTime(event.GetCreatedAt()), event.GetOutcome(), event.GetMethod(), actor, event.GetReason())
	}
	return nil
}
