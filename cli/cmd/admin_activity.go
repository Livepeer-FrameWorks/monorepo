package cmd

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/spf13/cobra"
)

type activitySource interface {
	RecordSignalsRead(ctx context.Context) error
	AccountActivity(ctx context.Context, req *periscopepb.ListAccountActivityRequest) (*periscopepb.ListAccountActivityResponse, error)
}

func (s livePlatformSignalsSource) AccountActivity(ctx context.Context, req *periscopepb.ListAccountActivityRequest) (*periscopepb.ListAccountActivityResponse, error) {
	return s.periscope.ListAccountActivity(ctx, req)
}

type activityFlags struct {
	since, until, cursor   string
	tenant, action, result string
	tokenFile, bridgeURL   string
	limit                  int32
}

func newAdminActivityCmd() *cobra.Command {
	var flags activityFlags
	cmd := &cobra.Command{
		Use:   "activity",
		Short: "List recent account activity across every tenant",
		Long: `List recorded account activity across every tenant, oldest first: sign-ups,
sign-ins, refusals, clusters, enrollments, push and pull targets, webhooks,
API tokens and streams.

A row has the time, the account, the action, the result (ok or refused) and the
coarse network (IPv4 /24 or IPv6 /48) where one is recorded. Refused sign-ups,
credentials and publishes are counted per network; COUNT is their number. They
have no account when none was identified.

--action takes a category (signup, sign_in, refusal, cluster, enrollment,
target, webhook, token, stream, account) or one action such as
push_target.changed. Addresses, credentials, stream keys and target URLs are
never shown. The end of the output lists what no event exists for.

One call prints one page. While next_cursor is set, pass it to --cursor.

Needs a platform-operator login. Every call is appended to the operator
account's private history before anything is read. Nothing is changed.

With --token-file the page is read through Bridge's public address with a read
token (see 'admin read-tokens') instead: no login and no cluster access.`,
		Example: `  frameworks admin activity --since 2h
  frameworks admin activity --action sign_in --result refused
  frameworks admin activity --tenant-id <TENANT_UUID> --since 7d --output json
  frameworks admin activity --cursor <CURSOR>`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			filtered := false
			for _, name := range []string{"since", "until", "limit", "tenant-id", "action", "result"} {
				filtered = filtered || cmd.Flags().Changed(name)
			}
			req, err := accountActivityRequest(flags, filtered, time.Now())
			if err != nil {
				return err
			}
			if flags.tokenFile != "" {
				token, tokenErr := readTokenFromFile(cmd, flags.tokenFile)
				if tokenErr != nil {
					return tokenErr
				}
				bridgeURL, urlErr := resolveLoginBridgeURL(flags.bridgeURL)
				if urlErr != nil {
					return urlErr
				}
				return runAdminActivityWithToken(cmd.Context(), cmd.OutOrStdout(), bridgeURL, token, req, output == "json")
			}
			src, jwt, cleanup, err := newLivePlatformSignalsSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			return runAdminActivity(cmd.Context(), cmd.OutOrStdout(), src, jwt, req, output == "json")
		},
	}
	cmd.Flags().StringVar(&flags.since, "since", "24h", "window start: RFC 3339 time, or a duration before --until (at most 90d)")
	cmd.Flags().StringVar(&flags.until, "until", "", "window end: RFC 3339 time (default 5 minutes ago)")
	cmd.Flags().Int32Var(&flags.limit, "limit", 200, "rows per page (at most 1000)")
	cmd.Flags().StringVar(&flags.tenant, "tenant-id", "", "only this account")
	cmd.Flags().StringVar(&flags.action, "action", "", "only this category or action")
	cmd.Flags().StringVar(&flags.result, "result", "", "only this result: ok or refused")
	cmd.Flags().StringVar(&flags.cursor, "cursor", "", "next_cursor of the previous page; replaces every other filter")
	cmd.Flags().StringVar(&flags.tokenFile, "token-file", "", "file with an operator read token, or - for standard input; replaces the login")
	cmd.Flags().StringVar(&flags.bridgeURL, "bridge-url", "", "Bridge address for --token-file (default: the active context's)")
	return cmd
}

func accountActivityRequest(flags activityFlags, filtered bool, now time.Time) (*periscopepb.ListAccountActivityRequest, error) {
	if flags.cursor != "" {
		if filtered {
			return nil, fmt.Errorf("--cursor already carries the window, the filters and the page size; drop the other flags")
		}
		return &periscopepb.ListAccountActivityRequest{Cursor: flags.cursor}, nil
	}
	if flags.limit < 1 || flags.limit > 1000 {
		return nil, fmt.Errorf("--limit must be between 1 and 1000")
	}
	window, err := authorizationDenialsRequest(flags.since, flags.until, "", flags.limit, true, now)
	if err != nil {
		return nil, err
	}
	return &periscopepb.ListAccountActivityRequest{
		Since: window.GetSince(), Until: window.GetUntil(), Limit: flags.limit,
		TenantId: flags.tenant, Action: flags.action, Result: flags.result,
	}, nil
}

func runAdminActivity(ctx context.Context, w io.Writer, src activitySource, jwt string, req *periscopepb.ListAccountActivityRequest, asJSON bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	recordCtx, cancel := adminRPCContext(ctx, jwt)
	err := src.RecordSignalsRead(recordCtx)
	cancel()
	if err != nil {
		return err
	}
	readCtx, cancel := adminRPCContextTimeout(ctx, jwt, time.Minute)
	defer cancel()
	resp, err := src.AccountActivity(readCtx, req)
	if err != nil {
		return fmt.Errorf("list account activity: %w", err)
	}
	return writeAccountActivity(w, resp, asJSON)
}

func writeAccountActivity(w io.Writer, resp *periscopepb.ListAccountActivityResponse, asJSON bool) error {
	if asJSON {
		return writeProtoJSON(w, resp)
	}
	fmt.Fprintf(w, "Account activity %s to %s\n\n", inspectTime(resp.GetSince()), inspectTime(resp.GetUntil()))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tACCOUNT\tACTION\tRESULT\tNETWORK\tCOUNT\tDETAIL\tRESOURCE")
	for _, e := range resp.GetEvents() {
		resource := e.GetResourceId()
		if resource != "" && e.GetResourceType() != "" {
			resource = e.GetResourceType() + "/" + resource
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", inspectTime(e.GetOccurredAt()), dashIfEmpty(e.GetTenantId()), e.GetAction(), e.GetResult(),
			dashIfEmpty(e.GetNetwork()), e.GetCount(), dashIfEmpty(e.GetDetail()), dashIfEmpty(resource))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(w)
	if resp.GetNextCursor() != "" {
		fmt.Fprintf(w, "More rows exist. Next page: --cursor %s\n", resp.GetNextCursor())
	}
	if resp.GetSettling() {
		fmt.Fprintln(w, "The window ended less than five minutes ago; rows may still arrive.")
	}
	fmt.Fprintln(w, "Not recorded:")
	for _, gap := range resp.GetNotRecorded() {
		fmt.Fprintf(w, "  - %s\n", gap)
	}
	return nil
}
