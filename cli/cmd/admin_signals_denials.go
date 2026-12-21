package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// authzDecisionsSchema names the JSON format of one page of denials.
const authzDecisionsSchema = "frameworks.authz-decisions/v1"

type authorizationDenialsSource interface {
	RecordSignalsRead(ctx context.Context) error
	AuthorizationDenials(ctx context.Context, req *periscopepb.ListAuthorizationDenialsRequest) (*periscopepb.ListAuthorizationDenialsResponse, error)
}

func (s livePlatformSignalsSource) AuthorizationDenials(ctx context.Context, req *periscopepb.ListAuthorizationDenialsRequest) (*periscopepb.ListAuthorizationDenialsResponse, error) {
	return s.periscope.ListAuthorizationDenials(ctx, req)
}

type authzDecision struct {
	EventID       string `json:"event_id"`
	Time          string `json:"time"`
	TenantID      string `json:"tenant_id"`
	PrincipalType string `json:"principal_type"`
	PrincipalRef  string `json:"principal_ref,omitempty"`
	Action        string `json:"action"`
	Result        string `json:"result"`
	TargetClass   string `json:"target_class"`
	TargetRef     string `json:"target_ref,omitempty"`
}

type authzDecisionsPage struct {
	Schema    string          `json:"schema"`
	Since     string          `json:"since"`
	Until     string          `json:"until"`
	Page      int32           `json:"page"`
	PageCount int32           `json:"page_count"`
	Events    []authzDecision `json:"events"`
	// NextCursor reads the next page; it is empty on the last one.
	NextCursor string `json:"next_cursor"`
	// Complete is true on the last page of a window that lacks nothing: no
	// refusal was dropped and none can still arrive.
	Complete bool   `json:"complete"`
	Dropped  uint64 `json:"dropped"`
	Settling bool   `json:"settling"`
}

func newAdminSignalsDenialsCmd() *cobra.Command {
	var since, until, cursor string
	var limit int32
	cmd := &cobra.Command{
		Use:   "denials",
		Short: "List refused API operations across every tenant, one record per GraphQL field or MCP call",
		Long: `List the authenticated API operations that Bridge or an owning service refused,
oldest first, one record per GraphQL root field or MCP call. A refusal returned
as a typed error in an HTTP 200 response is listed too.

A record has the time, the caller's tenant and principal type, the action name
the server resolved, the result (denied or not_found) and whose resource was
named:

  own           the caller's tenant owns it
  other_tenant  another tenant owns it
  platform      the platform owns it, or it has no owner
  unknown       it does not exist
  none          the call named no resource, or its owner is not looked up

target_ref and principal_ref are keyed hashes: the same resource or caller
always has the same value, and the ID cannot be read from it. Arguments, IDs,
addresses and credentials are not recorded.

One call prints one page. While next_cursor is set, pass it to --cursor for the
next page of the same window. "complete" is true on the last page when nothing
is missing. Bridge records a bounded number of refusals per tenant every 30
seconds and counts the rest in "dropped". "settling" means the window ended
less than five minutes ago, so records may still arrive.

Needs a platform-operator login. Every call is appended to the operator
account's private history before anything is read. Nothing is changed.`,
		Example: `  frameworks admin signals denials
  frameworks admin signals denials --since 6h --output json
  frameworks admin signals denials --since 2026-12-01T00:00:00Z --until 2026-12-02T00:00:00Z --limit 5000 --output json
  frameworks admin signals denials --cursor <CURSOR> --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, err := authorizationDenialsRequest(since, until, cursor, limit, cmd.Flags().Changed("since") || cmd.Flags().Changed("until") || cmd.Flags().Changed("limit"), time.Now())
			if err != nil {
				return err
			}
			src, jwt, cleanup, err := newLivePlatformSignalsSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			return runAuthorizationDenials(cmd.Context(), cmd.OutOrStdout(), src, jwt, req, output == "json")
		},
	}
	cmd.Flags().StringVar(&since, "since", "24h", "window start: RFC 3339 time, or a duration before --until (at most 90d)")
	cmd.Flags().StringVar(&until, "until", "", "window end: RFC 3339 time (default 5 minutes ago)")
	cmd.Flags().Int32Var(&limit, "limit", 1000, "records per page (at most 5000)")
	cmd.Flags().StringVar(&cursor, "cursor", "", "next_cursor of the previous page; replaces --since, --until and --limit")
	return cmd
}

func authorizationDenialsRequest(since, until, cursor string, limit int32, windowGiven bool, now time.Time) (*periscopepb.ListAuthorizationDenialsRequest, error) {
	if cursor != "" {
		if windowGiven {
			return nil, fmt.Errorf("--cursor already carries the window and page size; drop --since, --until and --limit")
		}
		return &periscopepb.ListAuthorizationDenialsRequest{Cursor: cursor}, nil
	}
	if limit < 1 || limit > 5000 {
		return nil, fmt.Errorf("--limit must be between 1 and 5000")
	}
	end := now.UTC().Add(-5 * time.Minute)
	if until != "" {
		var err error
		if end, err = time.Parse(time.RFC3339, until); err != nil {
			return nil, fmt.Errorf("--until: %w", err)
		}
	}
	start, err := time.Parse(time.RFC3339, since)
	if err != nil {
		normalized, durationErr := normalizeDuration(since)
		if durationErr != nil {
			return nil, fmt.Errorf("--since: %w", durationErr)
		}
		window, durationErr := time.ParseDuration(normalized)
		if durationErr != nil {
			return nil, fmt.Errorf("--since: %w", durationErr)
		}
		start = end.Add(-window)
	}
	if !start.Before(end) {
		return nil, fmt.Errorf("--since must be before --until")
	}
	return &periscopepb.ListAuthorizationDenialsRequest{Since: timestamppb.New(start), Until: timestamppb.New(end), Limit: limit}, nil
}

func runAuthorizationDenials(ctx context.Context, w io.Writer, src authorizationDenialsSource, jwt string, req *periscopepb.ListAuthorizationDenialsRequest, asJSON bool) error {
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
	resp, err := src.AuthorizationDenials(readCtx, req)
	if err != nil {
		return fmt.Errorf("list authorization denials: %w", err)
	}

	stamp := func(ts *timestamppb.Timestamp) string { return ts.AsTime().UTC().Format("2006-01-02T15:04:05.000Z") }
	page := authzDecisionsPage{
		Schema: authzDecisionsSchema, Since: stamp(resp.GetSince()), Until: stamp(resp.GetUntil()),
		Page: resp.GetPage(), PageCount: resp.GetPageCount(), Events: make([]authzDecision, 0, len(resp.GetDenials())),
		NextCursor: resp.GetNextCursor(), Dropped: resp.GetDropped(), Settling: resp.GetSettling(),
		Complete: resp.GetNextCursor() == "" && resp.GetDropped() == 0 && !resp.GetSettling(),
	}
	for _, d := range resp.GetDenials() {
		page.Events = append(page.Events, authzDecision{
			EventID: d.GetEventId(), Time: stamp(d.GetOccurredAt()), TenantID: d.GetTenantId(),
			PrincipalType: d.GetPrincipalType(), PrincipalRef: d.GetPrincipalRef(), Action: d.GetAction(), Result: d.GetResult(),
			TargetClass: d.GetTargetClass(), TargetRef: d.GetTargetRef(),
		})
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(page)
	}

	fmt.Fprintf(w, "Refused API operations %s to %s, page %d of %d\n\n", page.Since, page.Until, page.Page, page.PageCount)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tTENANT\tPRINCIPAL\tACTION\tRESULT\tTARGET\tTARGET REF")
	for _, e := range page.Events {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Time, e.TenantID, e.PrincipalType, e.Action, e.Result, e.TargetClass, e.TargetRef)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(w)
	switch {
	case page.NextCursor != "":
		fmt.Fprintf(w, "Truncated. Next page: --cursor %s\n", page.NextCursor)
	case page.Complete:
		fmt.Fprintln(w, "Complete.")
	default:
		fmt.Fprintln(w, "Last page, but the window is incomplete.")
	}
	if page.Dropped > 0 {
		fmt.Fprintf(w, "%d more refusals were counted but not recorded.\n", page.Dropped)
	}
	if page.Settling {
		fmt.Fprintln(w, "The window ended less than five minutes ago; records may still arrive.")
	}
	return nil
}
