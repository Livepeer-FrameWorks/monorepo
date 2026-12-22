package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type readTokenClient interface {
	AdminCreateOperatorReadToken(context.Context, *commodorepb.AdminCreateOperatorReadTokenRequest) (*commodorepb.AdminCreateOperatorReadTokenResponse, error)
	AdminListOperatorReadTokens(context.Context, *commodorepb.AdminListOperatorReadTokensRequest) (*commodorepb.AdminListOperatorReadTokensResponse, error)
	AdminRevokeOperatorReadToken(context.Context, *commodorepb.AdminRevokeOperatorReadTokenRequest) (*commodorepb.AdminRevokeOperatorReadTokenResponse, error)
}

func newAdminReadTokensCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "read-tokens",
		Short: "Manage read-only credentials for an external watcher",
		Long: `Manage read-only credentials for an external watcher.

A read token can read the account activity feed and nothing else: every other
API refuses it, so its holder can change nothing. It always expires, after at
most 90 days, can be revoked at once, and stops working when the operator who
created it is no longer an active platform operator. Its value is shown once.`,
	}
	cmd.AddCommand(newAdminReadTokensCreateCmd(), newAdminReadTokensListCmd(), newAdminReadTokensRevokeCmd())
	return cmd
}

func withReadTokenClient(cmd *cobra.Command, run func(client readTokenClient, jwt string) error) error {
	client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	defer client.Close()
	return run(client, cfg.Auth.JWT)
}

func newAdminReadTokensCreateCmd() *cobra.Command {
	var name, expires string
	cmd := &cobra.Command{
		Use:     "create",
		Short:   "Create a read-only credential and show it once",
		Example: `  frameworks admin read-tokens create --name "External watcher" --expires 30d`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("--name is required")
			}
			expiresAt, err := requiredExpiry(expires, "90d", time.Now())
			if err != nil {
				return err
			}
			return withReadTokenClient(cmd, func(client readTokenClient, jwt string) error {
				return runReadTokenCreate(cmd.Context(), cmd.OutOrStdout(), client, jwt,
					&commodorepb.AdminCreateOperatorReadTokenRequest{Name: name, ExpiresAt: expiresAt}, output == "json")
			})
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "who uses it (required)")
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime such as 30d, at most 90d (required)")
	return cmd
}

func runReadTokenCreate(ctx context.Context, w io.Writer, client readTokenClient, jwt string, request *commodorepb.AdminCreateOperatorReadTokenRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminCreateOperatorReadToken(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	ux.Success(w, fmt.Sprintf("Created read token %s (%s), valid until %s", response.GetToken().GetId(), response.GetToken().GetScope(), inspectTime(response.GetToken().GetExpiresAt())))
	fmt.Fprintf(w, "\n  %s\n\nStore it now; it will not be shown again.\n", response.GetValue())
	return nil
}

func newAdminReadTokensListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List read-only credentials without their values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withReadTokenClient(cmd, func(client readTokenClient, jwt string) error {
				return runReadTokenList(cmd.Context(), cmd.OutOrStdout(), client, jwt, output == "json")
			})
		},
	}
}

func runReadTokenList(ctx context.Context, w io.Writer, client readTokenClient, jwt string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminListOperatorReadTokens(callCtx, &commodorepb.AdminListOperatorReadTokensRequest{})
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	when := func(at *timestamppb.Timestamp) string {
		if at == nil {
			return "never"
		}
		return inspectTime(at)
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATE\tNAME\tPREFIX\tSCOPE\tEXPIRES\tLAST USED\tCREATED BY")
	for _, token := range response.GetTokens() {
		state := "active"
		switch {
		case token.GetRevokedAt() != nil:
			state = "revoked"
		case !token.GetExpiresAt().AsTime().After(time.Now()):
			state = "expired"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", token.GetId(), state, token.GetName(), token.GetPrefix(), token.GetScope(),
			inspectTime(token.GetExpiresAt()), when(token.GetLastUsedAt()), token.GetCreatedBy())
	}
	return tw.Flush()
}

func newAdminReadTokensRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke a read-only credential at once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withReadTokenClient(cmd, func(client readTokenClient, jwt string) error {
				if err := requireOperatorSession(jwt); err != nil {
					return err
				}
				callCtx, cancel := adminRPCContext(cmd.Context(), jwt)
				defer cancel()
				response, err := client.AdminRevokeOperatorReadToken(callCtx, &commodorepb.AdminRevokeOperatorReadTokenRequest{Id: args[0]})
				if err != nil {
					return err
				}
				if output == "json" {
					return writeProtoJSON(cmd.OutOrStdout(), response)
				}
				if response.GetChanged() {
					ux.Success(cmd.OutOrStdout(), "Revoked read token "+args[0])
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "No unrevoked read token has this ID.")
				}
				return nil
			})
		},
	}
}

// readTokenFromFile reads a read token from --token-file, or from standard
// input for "-".
func readTokenFromFile(cmd *cobra.Command, file string) (string, error) {
	reader, closeFile, err := openInputFile(cmd, file)
	if err != nil {
		return "", err
	}
	defer closeFile()
	raw, err := io.ReadAll(io.LimitReader(reader, 1024))
	if err != nil {
		return "", fmt.Errorf("read --token-file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(token, "fwr_") {
		return "", fmt.Errorf("--token-file holds no operator read token")
	}
	return token, nil
}

// runAdminActivityWithToken reads one page through Bridge's public address
// with a read token instead of an operator session.
func runAdminActivityWithToken(ctx context.Context, w io.Writer, bridgeURL, token string, req *periscopepb.ListAccountActivityRequest, asJSON bool) error {
	base, err := url.Parse(strings.TrimRight(bridgeURL, "/"))
	if err != nil || base.Host == "" {
		return fmt.Errorf("invalid Bridge address %q", bridgeURL)
	}
	host := base.Hostname()
	if base.Scheme != "https" && host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("a read token is sent over https only; %s is not", bridgeURL)
	}
	query := url.Values{}
	for name, value := range map[string]string{"cursor": req.GetCursor(), "tenant_id": req.GetTenantId(), "action": req.GetAction(), "result": req.GetResult()} {
		if value != "" {
			query.Set(name, value)
		}
	}
	for name, at := range map[string]*timestamppb.Timestamp{"since": req.GetSince(), "until": req.GetUntil()} {
		if at != nil {
			query.Set(name, at.AsTime().Format(time.RFC3339Nano))
		}
	}
	if req.GetLimit() > 0 {
		query.Set("limit", strconv.Itoa(int(req.GetLimit())))
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("/v1/admin/activity").String()+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("read account activity: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("read account activity: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		var problem struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &problem); err != nil || problem.Error == "" {
			return fmt.Errorf("read account activity: HTTP %d", response.StatusCode)
		}
		return fmt.Errorf("read account activity: HTTP %d: %s", response.StatusCode, problem.Error)
	}
	page := &periscopepb.ListAccountActivityResponse{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, page); err != nil {
		return fmt.Errorf("read account activity: %w", err)
	}
	return writeAccountActivity(w, page, asJSON)
}
