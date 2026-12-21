package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/spf13/cobra"
)

type tenantWatchClient interface {
	AdminWatchTenant(context.Context, *commodorepb.AdminWatchTenantRequest) (*commodorepb.AdminWatchTenantResponse, error)
	AdminListWatchedTenants(context.Context, *commodorepb.AdminListWatchedTenantsRequest) (*commodorepb.AdminListWatchedTenantsResponse, error)
	AdminUnwatchTenant(context.Context, *commodorepb.AdminUnwatchTenantRequest) (*commodorepb.AdminUnwatchTenantResponse, error)
}

type tenantActivitySource interface {
	TenantsActivity(ctx context.Context, tenantIDs []string, since, until time.Time) (*periscopepb.ListTenantActivityResponse, error)
}

type watchedTenantRow struct {
	TenantID  string `json:"tenant_id"`
	Reason    string `json:"reason"`
	AddedBy   string `json:"added_by"`
	AddedAt   string `json:"added_at"`
	ExpiresAt string `json:"expires_at"`
	Expired   bool   `json:"expired"`
	// Activity counts from the start of the UTC day the watch was added, because
	// usage is kept per day. It is null when it could not be read.
	Activity *watchedTenantActivity `json:"activity"`
}

type watchedTenantActivity struct {
	Since       string  `json:"since"`
	LiveStreams int32   `json:"live_streams"`
	IngestHours float64 `json:"ingest_hours"`
	ViewerHours float64 `json:"viewer_hours"`
	EgressGB    float64 `json:"egress_gb"`
	APIRequests int64   `json:"api_requests"`
	APIErrors   int64   `json:"api_errors"`
}

type watchedTenantsReport struct {
	Tenants   []watchedTenantRow `json:"tenants"`
	Truncated bool               `json:"truncated"`
	NextAfter string             `json:"next_after,omitempty"`
	Errors    []string           `json:"errors,omitempty"`
}

func newAdminTenantsWatchCmd() *cobra.Command {
	var reason, expires string
	cmd := &cobra.Command{
		Use:   "watch <tenant-id>",
		Short: "Put a tenant under observation without affecting it",
		Long: `Put a tenant under observation without affecting it.

A watch changes nothing for the tenant and is never shown to it. Watching a
tenant again replaces the reason and expiry and keeps the start.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request, err := tenantWatchRequest(args[0], reason, expires, time.Now())
			if err != nil {
				return err
			}
			client, cfg, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			return runTenantWatch(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, request, output == "json")
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded with the watch and in the audit (required)")
	cmd.Flags().StringVar(&expires, "expires", "", "lifetime such as 72h or 14d, at most 90d (required)")
	return cmd
}

func tenantWatchRequest(tenantID, reason, expires string, now time.Time) (*commodorepb.AdminWatchTenantRequest, error) {
	if err := validateUUID(tenantID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("--reason is required")
	}
	expiresAt, err := requiredExpiry(expires, "90d", now)
	if err != nil {
		return nil, err
	}
	return &commodorepb.AdminWatchTenantRequest{TenantId: tenantID, Reason: reason, ExpiresAt: expiresAt}, nil
}

func runTenantWatch(ctx context.Context, w io.Writer, client tenantWatchClient, jwt string, request *commodorepb.AdminWatchTenantRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminWatchTenant(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	verb := "Updated the watch on"
	if response.GetCreated() {
		verb = "Watching"
	}
	ux.Success(w, fmt.Sprintf("%s tenant %s until %s", verb, response.GetWatch().GetTenantId(), inspectTime(response.GetWatch().GetExpiresAt())))
	return nil
}

func newAdminTenantsWatchedCmd() *cobra.Command {
	request := &commodorepb.AdminListWatchedTenantsRequest{}
	cmd := &cobra.Command{
		Use:   "watched",
		Short: "List the tenants under observation with their activity since",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if request.GetAfterTenantId() != "" {
				if err := validateUUID(request.GetAfterTenantId()); err != nil {
					return fmt.Errorf("--after: %w", err)
				}
			}
			if request.GetLimit() < 1 || request.GetLimit() > 200 {
				return fmt.Errorf("--limit must be between 1 and 200")
			}
			source, jwt, cleanup, err := newLiveTenantRecentSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			return runTenantsWatched(cmd.Context(), cmd.OutOrStdout(), source.commodore, source, jwt, request, time.Now(), output == "json")
		},
	}
	cmd.Flags().BoolVar(&request.IncludeExpired, "include-expired", false, "also list watches that have expired")
	cmd.Flags().StringVar(&request.AfterTenantId, "after", "", "continue after this tenant ID")
	cmd.Flags().Int32Var(&request.Limit, "limit", 50, "tenants to list, at most 200")
	return cmd
}

// runTenantsWatched lists one page of watches. A tenant whose activity cannot
// be read is still listed, without activity, and the command exits non-zero.
func runTenantsWatched(ctx context.Context, w io.Writer, client tenantWatchClient, activity tenantActivitySource, jwt string, request *commodorepb.AdminListWatchedTenantsRequest, now time.Time, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	response, err := client.AdminListWatchedTenants(callCtx, request)
	cancel()
	if err != nil {
		return err
	}
	report := watchedTenantsReport{Tenants: []watchedTenantRow{}, Truncated: response.GetHasMore()}
	addedOn := map[time.Time][]string{}
	for _, watch := range response.GetTenants() {
		report.Tenants = append(report.Tenants, watchedTenantRow{
			TenantID: watch.GetTenantId(), Reason: watch.GetReason(), AddedBy: watch.GetAddedBy(),
			AddedAt: inspectTime(watch.GetAddedAt()), ExpiresAt: inspectTime(watch.GetExpiresAt()), Expired: !watch.GetExpiresAt().AsTime().After(now),
		})
		day := watch.GetAddedAt().AsTime().UTC().Truncate(24 * time.Hour)
		addedOn[day] = append(addedOn[day], watch.GetTenantId())
	}
	if report.Truncated && len(report.Tenants) > 0 {
		report.NextAfter = report.Tenants[len(report.Tenants)-1].TenantID
	}

	// One read per day a watch was added.
	read := map[string]*watchedTenantActivity{}
	days := make([]time.Time, 0, len(addedOn))
	for day := range addedOn {
		days = append(days, day)
	}
	slices.SortFunc(days, time.Time.Compare)
	for _, day := range days {
		readCtx, cancelRead := context.WithTimeout(ctx, 30*time.Second)
		since, readErr := activity.TenantsActivity(readCtx, addedOn[day], day, now)
		cancelRead()
		if readErr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("activity since %s: %v", day.Format(time.DateOnly), readErr))
			continue
		}
		for _, id := range addedOn[day] {
			read[id] = &watchedTenantActivity{Since: day.Format(time.RFC3339)}
		}
		for _, a := range since.GetTenants() {
			if row := read[a.GetTenantId()]; row != nil {
				row.LiveStreams, row.IngestHours, row.ViewerHours = a.GetLiveStreams(), a.GetIngestHours(), a.GetViewerHours()
				row.EgressGB, row.APIRequests, row.APIErrors = a.GetEgressGb(), a.GetApiRequests(), a.GetApiErrors()
			}
		}
	}
	for i := range report.Tenants {
		report.Tenants[i].Activity = read[report.Tenants[i].TenantID]
	}

	if jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else if err := writeWatchedTenants(w, report); err != nil {
		return err
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("watch list incomplete: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}

func writeWatchedTenants(w io.Writer, report watchedTenantsReport) error {
	if len(report.Tenants) == 0 {
		fmt.Fprintln(w, "No watched tenants.")
		return nil
	}
	fmt.Fprintln(w, "Activity counts from the start of the UTC day each watch was added.")
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "TENANT\tADDED\tEXPIRES\tLIVE\tINGEST H\tVIEWER H\tEGRESS GB\tAPI REQS\tAPI ERRS\tBY\tREASON")
	for _, row := range report.Tenants {
		expires := row.ExpiresAt
		if row.Expired {
			expires += " (expired)"
		}
		activity := "?\t?\t?\t?\t?\t?"
		if a := row.Activity; a != nil {
			activity = fmt.Sprintf("%d\t%.1f\t%.1f\t%.1f\t%d\t%d", a.LiveStreams, a.IngestHours, a.ViewerHours, a.EgressGB, a.APIRequests, a.APIErrors)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", row.TenantID, row.AddedAt, expires, activity, row.AddedBy, row.Reason)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if report.Truncated {
		fmt.Fprintf(w, "truncated: more tenants are watched; continue with --after %s\n", report.NextAfter)
	}
	for _, e := range report.Errors {
		fmt.Fprintf(w, "incomplete: %s\n", e)
	}
	return nil
}

func newAdminTenantsUnwatchCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "unwatch <tenant-id>",
		Short: "End a tenant's observation",
		Args:  cobra.ExactArgs(1),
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
			return runTenantUnwatch(cmd.Context(), cmd.OutOrStdout(), client, cfg.Auth.JWT, &commodorepb.AdminUnwatchTenantRequest{TenantId: args[0], Reason: reason}, output == "json")
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "reason recorded in the audit (required)")
	return cmd
}

func runTenantUnwatch(ctx context.Context, w io.Writer, client tenantWatchClient, jwt string, request *commodorepb.AdminUnwatchTenantRequest, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	callCtx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	response, err := client.AdminUnwatchTenant(callCtx, request)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeProtoJSON(w, response)
	}
	ux.Success(w, "No longer watching tenant "+response.GetWatch().GetTenantId())
	return nil
}
