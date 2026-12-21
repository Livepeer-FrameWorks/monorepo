package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type signupNetworkListClient interface {
	AdminSetSignupNetworkList(context.Context, *commodorepb.AdminSetSignupNetworkListRequest) (*commodorepb.AdminSetSignupNetworkListResponse, error)
	AdminListSignupNetworkLists(context.Context, *commodorepb.AdminListSignupNetworkListsRequest) (*commodorepb.AdminListSignupNetworkListsResponse, error)
	AdminRemoveSignupNetworkList(context.Context, *commodorepb.AdminRemoveSignupNetworkListRequest) (*commodorepb.AdminRemoveSignupNetworkListResponse, error)
}

func newAdminSignupListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signup-list",
		Short: "Manage named network lists that may not create accounts",
		Long: `Manage named network lists that may not create accounts.

A list refuses new email and wallet accounts from its networks. Existing
accounts keep signing in, and API access, publishing and playback are
unaffected. Every list expires after at most 7 days unless it is set again.`,
	}
	cmd.AddCommand(newSignupListSetCmd(), newSignupListListCmd(), newSignupListRemoveCmd(), newSignupListPreviewCmd())
	return cmd
}

func newSignupListSetCmd() *cobra.Command {
	var file, reason, expires string
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Replace a list with the networks in a file",
		Long:  "Replace a list with the networks in a file: one address or CIDR network per line, # starts a comment.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, closeFile, err := openInputFile(cmd, file)
			if err != nil {
				return err
			}
			defer closeFile()
			request, err := signupListRequest(args[0], in, reason, expires, time.Now())
			if err != nil {
				return err
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runSignupListSet(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, request, output == "json")
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "file with one address or network per line, or - (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded with the list and in the audit (required)")
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime such as 24h or 7d, at most 7d (required)")
	return cmd
}

// signupListRequest refuses the whole file when one line is not a network, so
// a truncated or wrong download never replaces a working list.
func signupListRequest(name string, in io.Reader, reason, expires string, now time.Time) (*commodorepb.AdminSetSignupNetworkListRequest, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("--reason is required")
	}
	expiresAt, err := requiredExpiry(expires, "7d", now)
	if err != nil {
		return nil, err
	}
	networks, err := readNetworks(in)
	if err != nil {
		return nil, err
	}
	return &commodorepb.AdminSetSignupNetworkListRequest{Name: name, Reason: reason, ExpiresAt: expiresAt, Networks: networks}, nil
}

// requiredExpiry reads a mandatory --expires duration of at most longest.
func requiredExpiry(expires, longest string, now time.Time) (*timestamppb.Timestamp, error) {
	if strings.TrimSpace(expires) == "" {
		return nil, fmt.Errorf("--expires is required")
	}
	parse := func(value string) (time.Duration, error) {
		duration, err := normalizeDuration(value)
		if err != nil {
			return 0, err
		}
		return time.ParseDuration(duration)
	}
	limit, err := parse(longest)
	if err != nil {
		return nil, err
	}
	lifetime, err := parse(strings.TrimSpace(expires))
	if err != nil || lifetime <= 0 || lifetime > limit {
		return nil, fmt.Errorf("--expires must be a positive duration of at most %s", longest)
	}
	return timestamppb.New(now.Add(lifetime)), nil
}

// openInputFile opens --file, or standard input for "-".
func openInputFile(cmd *cobra.Command, file string) (io.Reader, func(), error) {
	switch file {
	case "":
		return nil, nil, fmt.Errorf("--file is required; use - for standard input")
	case "-":
		return cmd.InOrStdin(), func() {}, nil
	}
	opened, err := os.Open(file)
	if err != nil {
		return nil, nil, err
	}
	return opened, func() { _ = opened.Close() }, nil
}

func readNetworks(in io.Reader) ([]string, error) {
	var networks []string
	scanner := bufio.NewScanner(in)
	for line := 1; scanner.Scan(); line++ {
		value, _, _ := strings.Cut(scanner.Text(), "#")
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		prefix, parseErr := blocklist.ParsePrefix(value)
		if parseErr != nil {
			return nil, fmt.Errorf("line %d: %w", line, parseErr)
		}
		networks = append(networks, prefix.String())
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(networks) == 0 {
		return nil, fmt.Errorf("the file has no networks")
	}
	return networks, nil
}

func runSignupListSet(ctx context.Context, w io.Writer, client signupNetworkListClient, jwt string, request *commodorepb.AdminSetSignupNetworkListRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminSetSignupNetworkList(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	list := response.GetList()
	ux.Success(w, fmt.Sprintf("Sign-ups from %d networks on %s are refused until %s", list.GetNetworkCount(), list.GetName(), list.GetExpiresAt().AsTime().UTC().Format(time.RFC3339)))
	return nil
}

func newSignupListListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the sign-up network lists, expired ones included",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runSignupListList(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, time.Now(), output == "json")
		},
	}
}

func runSignupListList(ctx context.Context, w io.Writer, client signupNetworkListClient, jwt string, now time.Time, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminListSignupNetworkLists(callCtx, &commodorepb.AdminListSignupNetworkListsRequest{})
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	if len(response.GetLists()) == 0 {
		fmt.Fprintln(w, "No sign-up network lists.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tNETWORKS\tSTATE\tEXPIRES\tUPDATED\tBY\tREASON")
	for _, list := range response.GetLists() {
		state := "active"
		if !list.GetExpiresAt().AsTime().After(now) {
			state = "expired"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", list.GetName(), list.GetNetworkCount(), state,
			list.GetExpiresAt().AsTime().UTC().Format(time.RFC3339), list.GetUpdatedAt().AsTime().UTC().Format(time.RFC3339), list.GetUpdatedBy(), list.GetReason())
	}
	return tw.Flush()
}

func newSignupListRemoveCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a sign-up network list",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
				return err
			}
			callCtx, cancel := adminRPCContext(cmd.Context(), cfg.Auth.JWT)
			defer cancel()
			response, err := client.AdminRemoveSignupNetworkList(callCtx, &commodorepb.AdminRemoveSignupNetworkListRequest{Name: args[0], Reason: reason})
			if err != nil {
				return err
			}
			if output == "json" {
				return writeProtoJSON(cmd.OutOrStdout(), response)
			}
			ux.Success(cmd.OutOrStdout(), "Removed sign-up network list "+response.GetList().GetName())
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	return cmd
}
