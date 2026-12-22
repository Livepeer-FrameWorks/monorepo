package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/spf13/cobra"
)

type enrollmentPauseClient interface {
	AdminPauseEnrollment(context.Context, *quartermasterpb.AdminPauseEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error)
	AdminGetEnrollmentPause(context.Context, *quartermasterpb.AdminGetEnrollmentPauseRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error)
	AdminResumeEnrollment(context.Context, *quartermasterpb.AdminResumeEnrollmentRequest) (*quartermasterpb.AdminEnrollmentPauseResponse, error)
}

func newAdminEnrollmentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enrollment",
		Short: "Pause and resume new clusters and first-time machines",
		Long: `Pause and resume new clusters and first-time machines.

A pause refuses every new cluster and every machine that enrolls for the first
time, whoever asks, except for accounts on the Enterprise tier. A suspended
Enterprise account stays refused. Existing clusters and enrolled machines keep
working, also through restarts and re-provisioning. Nothing is paused by default.`,
	}
	cmd.AddCommand(newAdminEnrollmentPauseCmd(), newAdminEnrollmentStatusCmd(), newAdminEnrollmentResumeCmd())
	return cmd
}

// withEnrollmentPauseClient dials Quartermaster for one enrollment command.
func withEnrollmentPauseClient(cmd *cobra.Command, run func(client enrollmentPauseClient, jwt string) error) error {
	client, cfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	defer func() { _ = client.Close() }()
	return run(client, cfg.Auth.JWT)
}

func newAdminEnrollmentPauseCmd() *cobra.Command {
	var reason, expires string
	cmd := &cobra.Command{
		Use:   "pause",
		Short: "Refuse new clusters and first-time machines",
		Example: `  frameworks admin enrollment pause --reason "Investigating a wave" --expires 12h
  frameworks admin enrollment pause --reason "Until the review is done"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			request, err := enrollmentPauseRequest(reason, expires, time.Now())
			if err != nil {
				return err
			}
			return withEnrollmentPauseClient(cmd, func(client enrollmentPauseClient, jwt string) error {
				return runEnrollmentPause(cmd.Context(), cmd.OutOrStdout(), client, jwt, request, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime such as 12h or 7d; without it the pause lasts until it is resumed")
	return cmd
}

func enrollmentPauseRequest(reason, expires string, now time.Time) (*quartermasterpb.AdminPauseEnrollmentRequest, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("--reason is required")
	}
	request := &quartermasterpb.AdminPauseEnrollmentRequest{Reason: reason}
	if strings.TrimSpace(expires) != "" {
		expiresAt, err := requiredExpiry(expires, "365d", now)
		if err != nil {
			return nil, err
		}
		request.ExpiresAt = expiresAt
	}
	return request, nil
}

func runEnrollmentPause(ctx context.Context, w io.Writer, client enrollmentPauseClient, jwt string, request *quartermasterpb.AdminPauseEnrollmentRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminPauseEnrollment(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	until := "it is resumed"
	if response.GetPause().GetExpiresAt() != nil {
		until = inspectTime(response.GetPause().GetExpiresAt())
	}
	ux.Success(w, "New clusters and first-time machines are refused until "+until)
	return writeEnrollmentPause(w, response.GetPause())
}

func newAdminEnrollmentStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether new clusters and machines are paused",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withEnrollmentPauseClient(cmd, func(client enrollmentPauseClient, jwt string) error {
				return runEnrollmentStatus(cmd.Context(), cmd.OutOrStdout(), client, jwt, output == "json")
			})
		},
	}
}

func runEnrollmentStatus(ctx context.Context, w io.Writer, client enrollmentPauseClient, jwt string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminGetEnrollmentPause(callCtx, &quartermasterpb.AdminGetEnrollmentPauseRequest{})
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	return writeEnrollmentPause(w, response.GetPause())
}

func newAdminEnrollmentResumeCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "resume",
		Short: "Accept new clusters and machines again",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			return withEnrollmentPauseClient(cmd, func(client enrollmentPauseClient, jwt string) error {
				return runEnrollmentResume(cmd.Context(), cmd.OutOrStdout(), client, jwt, &quartermasterpb.AdminResumeEnrollmentRequest{Reason: reason}, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	return cmd
}

func runEnrollmentResume(ctx context.Context, w io.Writer, client enrollmentPauseClient, jwt string, request *quartermasterpb.AdminResumeEnrollmentRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminResumeEnrollment(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	if response.GetChanged() {
		ux.Success(w, "New clusters and machines are accepted again")
	} else {
		fmt.Fprintln(w, "Nothing to resume.")
	}
	return nil
}

func writeEnrollmentPause(w io.Writer, pause *quartermasterpb.EnrollmentPause) error {
	if pause == nil {
		fmt.Fprintln(w, "New clusters and first-time machines are not paused.")
		return nil
	}
	expires := "when resumed"
	if pause.GetExpiresAt() != nil {
		expires = inspectTime(pause.GetExpiresAt())
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATE\tEXEMPT\tSINCE\tENDS\tBY\tREASON")
	_, _ = fmt.Fprintf(tw, "PAUSED\tEnterprise accounts\t%s\t%s\t%s\t%s\n", inspectTime(pause.GetPausedAt()), expires, pause.GetPausedBy(), pause.GetReason())
	return tw.Flush()
}
