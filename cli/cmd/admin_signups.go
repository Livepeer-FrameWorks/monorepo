package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/spf13/cobra"
)

type signupPauseClient interface {
	AdminPauseSignups(context.Context, *commodorepb.AdminPauseSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error)
	AdminListSignupPauses(context.Context, *commodorepb.AdminListSignupPausesRequest) (*commodorepb.AdminSignupPausesResponse, error)
	AdminResumeSignups(context.Context, *commodorepb.AdminResumeSignupsRequest) (*commodorepb.AdminSignupPausesResponse, error)
}

func newAdminSignupsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signups",
		Short: "Pause and resume new accounts in an emergency",
		Long: `Pause and resume new accounts in an emergency.

A pause refuses every new account of the chosen methods, on every network.
Existing accounts keep signing in, linking identities, publishing and playing.
A pause ends by itself after at most 24 hours. To refuse only some networks, use
'admin blocklist signup-list' instead.`,
	}
	cmd.AddCommand(newAdminSignupsPauseCmd(), newAdminSignupsStatusCmd(), newAdminSignupsResumeCmd())
	return cmd
}

func signupMethods(method string) ([]string, error) {
	switch method {
	case "wallet", "email":
		return []string{method}, nil
	case "both":
		return []string{"wallet", "email"}, nil
	}
	return nil, fmt.Errorf("--method must be wallet, email or both")
}

// withSignupPauseClient dials Commodore for one signups command.
func withSignupPauseClient(cmd *cobra.Command, run func(client signupPauseClient, jwt string) error) error {
	client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	defer client.Close()
	return run(client, cfg.Auth.JWT)
}

func newAdminSignupsPauseCmd() *cobra.Command {
	var method, reason, expires string
	cmd := &cobra.Command{
		Use:   "pause",
		Short: "Refuse every new account of a sign-up method for a while",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			request, err := signupPauseRequest(method, reason, expires, time.Now())
			if err != nil {
				return err
			}
			return withSignupPauseClient(cmd, func(client signupPauseClient, jwt string) error {
				return runSignupPause(cmd.Context(), cmd.OutOrStdout(), client, jwt, request, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&method, "method", "", "wallet, email or both (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime such as 2h, at most 24h (required)")
	return cmd
}

func signupPauseRequest(method, reason, expires string, now time.Time) (*commodorepb.AdminPauseSignupsRequest, error) {
	methods, err := signupMethods(method)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("--reason is required")
	}
	expiresAt, err := requiredExpiry(expires, "24h", now)
	if err != nil {
		return nil, err
	}
	return &commodorepb.AdminPauseSignupsRequest{Methods: methods, Reason: reason, ExpiresAt: expiresAt}, nil
}

func runSignupPause(ctx context.Context, w io.Writer, client signupPauseClient, jwt string, request *commodorepb.AdminPauseSignupsRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminPauseSignups(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	ux.Success(w, fmt.Sprintf("New %s accounts are refused until %s", strings.Join(request.GetMethods(), " and "), inspectTime(request.GetExpiresAt())))
	return writeSignupPauses(w, response)
}

func newAdminSignupsStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show which sign-up methods are paused",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withSignupPauseClient(cmd, func(client signupPauseClient, jwt string) error {
				return runSignupStatus(cmd.Context(), cmd.OutOrStdout(), client, jwt, output == "json")
			})
		},
	}
}

func runSignupStatus(ctx context.Context, w io.Writer, client signupPauseClient, jwt string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminListSignupPauses(callCtx, &commodorepb.AdminListSignupPausesRequest{})
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	return writeSignupPauses(w, response)
}

func newAdminSignupsResumeCmd() *cobra.Command {
	var method, reason string
	cmd := &cobra.Command{
		Use:   "resume",
		Short: "Lift a sign-up pause before it expires",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			methods, err := signupMethods(method)
			if err != nil {
				return err
			}
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			return withSignupPauseClient(cmd, func(client signupPauseClient, jwt string) error {
				return runSignupResume(cmd.Context(), cmd.OutOrStdout(), client, jwt, &commodorepb.AdminResumeSignupsRequest{Methods: methods, Reason: reason}, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&method, "method", "", "wallet, email or both (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	return cmd
}

func runSignupResume(ctx context.Context, w io.Writer, client signupPauseClient, jwt string, request *commodorepb.AdminResumeSignupsRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminResumeSignups(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	if changed := response.GetChangedMethods(); len(changed) > 0 {
		ux.Success(w, fmt.Sprintf("New %s accounts are accepted again", strings.Join(changed, " and ")))
	} else {
		fmt.Fprintln(w, "Nothing to resume.")
	}
	return writeSignupPauses(w, response)
}

func writeSignupPauses(w io.Writer, response *commodorepb.AdminSignupPausesResponse) error {
	if len(response.GetPauses()) == 0 {
		fmt.Fprintln(w, "No sign-up method is paused.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PAUSED\tSINCE\tEXPIRES\tBY\tREASON")
	for _, pause := range response.GetPauses() {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", pause.GetMethod(), inspectTime(pause.GetPausedAt()), inspectTime(pause.GetExpiresAt()), pause.GetPausedBy(), pause.GetReason())
	}
	return tw.Flush()
}
