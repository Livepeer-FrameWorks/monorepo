package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/ux"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// newAdminTenantsSuspendCmd refuses a tenant's access reversibly. Only the
// interactive confirmation needs Quartermaster, for the tenant's name.
func newAdminTenantsSuspendCmd() *cobra.Command {
	var reason string
	var yes, block bool
	cmd := &cobra.Command{
		Use:   "suspend <tenant-id>",
		Short: "Suspend a tenant's access reversibly",
		Long: `Suspend a tenant's access reversibly.

While the tenant is suspended, Commodore refuses every sign-in, session, API
token and wallet of its users, their stream changes, its stream keys, and new
pulls. Users, wallets, API tokens and billing do not change, and 'frameworks
admin tenants unsuspend' restores access. Sessions from before the suspension
stay signed out.

Reachable cells receive the refusal and a stop for the streams they report as
live. A settled stop does not prove that a pull input already running has
ended, so check the edges for running inputs. A cell that cannot receive the
refusal can keep using the authority it already holds for up to 24 hours.

Quartermaster receives the suspension too. It then refuses the tenant's nodes,
revokes its unused enrollment tokens and withdraws the cluster invites it sent
or received. The command says whether Quartermaster confirmed; if it did not,
Commodore keeps retrying.

--block also adds the tenant's wallet addresses, mailboxes and the publisher
addresses Periscope recorded in the last 30 days to the platform blocklist,
so the same identities cannot sign up or publish again, and prints every
entry it added. Unsuspending does not remove them; use
'frameworks admin blocklist remove'.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUUID(args[0]); err != nil {
				return err
			}
			tenantID := uuid.MustParse(args[0]).String()
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			if !yes {
				if err := confirmTenantSuspension(cmd, tenantID); err != nil {
					return err
				}
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			callCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
			defer cancel()
			response, err := client.AdminSuspendTenant(callCtx, &commodorepb.AdminSuspendTenantRequest{TenantId: tenantID, Reason: reason})
			if err != nil {
				return err
			}
			if !block {
				return writeTenantSuspension(cmd.OutOrStdout(), response, output == "json")
			}
			if output != "json" {
				if err = writeTenantSuspension(cmd.OutOrStdout(), response, false); err != nil {
					return err
				}
			}
			ps, _, psCleanup, err := periscopeGRPCClientFromContext(cmd.Context())
			if err != nil {
				return fmt.Errorf("tenant suspended, but its identifiers were not blocked: %w", err)
			}
			defer psCleanup()
			defer func() { _ = ps.Close() }()
			purser, _, purserCleanup, err := purserGRPCClientFromContext(cmd.Context())
			if err != nil {
				return fmt.Errorf("tenant suspended, but its identifiers were not blocked: %w", err)
			}
			defer purserCleanup()
			defer func() { _ = purser.Close() }()
			if err = runTenantBlockIdentifiers(cmd.Context(), cmd.OutOrStdout(), client, ps, purser, cfg.Auth.JWT, tenantID, reason, time.Now(), output == "json"); err != nil {
				return fmt.Errorf("tenant suspended, but its identifiers were not blocked: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&block, "block", false, "also block the tenant's wallets, mailboxes, verified cards and publisher addresses of the last 30 days")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip typing the tenant name to confirm")
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the private operator audit (required)")
	return cmd
}

// confirmTenantSuspension asks for the tenant's current name on stderr.
func confirmTenantSuspension(cmd *cobra.Command, tenantID string) error {
	qm, cfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	defer qm.Close()
	lookupCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
	defer cancel()
	tenant, err := qm.GetTenant(lookupCtx, tenantID)
	if err != nil {
		return fmt.Errorf("read the tenant name to confirm (--yes skips this): %w", err)
	}
	name := tenant.GetTenant().GetName()
	if tenant.GetTenant().GetId() != tenantID || name == "" {
		return fmt.Errorf("tenant not found")
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Suspend all access of %s (%s). Type the tenant name to confirm: ", name, tenantID)
	typed, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read tenant name confirmation: %w", err)
	}
	if strings.TrimRight(typed, "\r\n") != name {
		return fmt.Errorf("tenant name confirmation does not match; nothing was suspended")
	}
	return nil
}

// newAdminTenantsUnsuspendCmd ends a suspension.
func newAdminTenantsUnsuspendCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "unsuspend <tenant-id>",
		Short: "End a tenant's suspension",
		Long: `End a tenant's suspension.

Every user returns to the state they had, so users who were already inactive
stay inactive. Users must sign in again. The command is refused while a session
stop is being delivered to a cell; retry it a minute later.

Enrollment tokens and cluster invites revoked by the suspension stay revoked.
The command says whether Quartermaster confirmed that the tenant's nodes may
connect again; if it did not, Commodore keeps retrying.


The command undoes nothing that 'frameworks admin tenants contain' did: revoked
sessions, API tokens, signing keys, invites and enrollment tokens, disabled push
targets and webhook endpoints, stream blocks, evicted nodes and deactivated
clusters stay as they are.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateUUID(args[0]); err != nil {
				return err
			}
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			callCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
			defer cancel()
			response, err := client.AdminUnsuspendTenant(callCtx, &commodorepb.AdminUnsuspendTenantRequest{TenantId: uuid.MustParse(args[0]).String(), Reason: reason})
			if err != nil {
				return err
			}
			return writeTenantSuspension(cmd.OutOrStdout(), response, output == "json")
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the private operator audit (required)")
	return cmd
}

func writeTenantSuspension(w io.Writer, response *commodorepb.AdminTenantSuspensionResponse, jsonOutput bool) error {
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	switch {
	case response.GetSuspended() && !response.GetChanged():
		ux.Warn(w, fmt.Sprintf("Tenant was already suspended since %s by %s; nothing changed", formatAccountTime(response.GetSuspendedAt()), response.GetSuspendedBy()))
	case !response.GetChanged():
		ux.Warn(w, "Tenant was not suspended; nothing changed")
	case response.GetSuspended():
		ux.Success(w, "Tenant suspended; 'frameworks admin tenants get' lists session stops still owed to a cell")
	default:
		ux.Success(w, "Tenant unsuspended; users must sign in again")
		fmt.Fprintln(w, containmentStaysNote)
	}
	switch {
	case response.GetQuartermasterConfirmed():
		ux.Success(w, "Quartermaster confirmed this state")
	case response.GetSuspended():
		ux.Warn(w, "Quartermaster has not confirmed the suspension, so the tenant's nodes can still enroll and reconnect. Commodore keeps retrying; 'frameworks admin tenants get' shows the delivery")
	default:
		ux.Warn(w, "Quartermaster has not confirmed the unsuspension, so the tenant's nodes are still refused. Commodore keeps retrying; 'frameworks admin tenants get' shows the delivery")
	}
	return nil
}

type tenantUsersClient interface {
	AdminListTenantUsers(context.Context, *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error)
}

// newAdminTenantsUsersCmd lists a tenant's users with their wallet addresses.
func newAdminTenantsUsersCmd() *cobra.Command {
	request := &commodorepb.AdminListTenantUsersRequest{}
	cmd := &cobra.Command{Use: "users <tenant-id>", Short: "List a tenant's users and wallet addresses", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateUUID(args[0]); err != nil {
			return err
		}
		request.TenantId = uuid.MustParse(args[0]).String()
		client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer client.Close()
		return runTenantUsers(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, request, output == "json")
	}}
	cmd.Flags().Int32Var(&request.Limit, "limit", 100, "page size (1..500)")
	cmd.Flags().StringVar(&request.AfterUserId, "after", "", "last user UUID of the preceding page")
	return cmd
}

func runTenantUsers(ctx context.Context, w io.Writer, client tenantUsersClient, jwt string, request *commodorepb.AdminListTenantUsersRequest, jsonOutput bool) error {
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminListTenantUsers(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	users := response.GetUsers()
	if len(users) == 0 {
		fmt.Fprintln(w, "No users found.")
		return nil
	}
	for _, user := range users {
		email, wallets := user.GetEmail(), make([]string, 0, len(user.GetWallets()))
		if email == "" {
			email = "-"
		}
		for _, wallet := range user.GetWallets() {
			wallets = append(wallets, wallet.GetChainType()+":"+wallet.GetAddress())
		}
		if len(wallets) == 0 {
			wallets = append(wallets, "-")
		}
		line := fmt.Sprintf("%s  email=%s  role=%s  active=%t  verified=%t  wallets=%s", user.GetUserId(), email, user.GetRole(), user.GetIsActive(), user.GetVerified(), strings.Join(wallets, ","))
		if user.GetPlatformOperator() {
			line += "  platform-operator"
		}
		fmt.Fprintln(w, line)
	}
	if response.GetHasMore() {
		fmt.Fprintf(w, "More users available; pass --after %s for the next page.\n", users[len(users)-1].GetUserId())
	}
	return nil
}
