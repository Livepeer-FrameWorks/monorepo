package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/spf13/cobra"
)

const apiAuthBaselineWindow = 7 * 24 * time.Hour

type signupPattern struct {
	Kind    string   `json:"kind"`
	Tenants []string `json:"tenants"`
}

type clusterSignupReport struct {
	Since                string          `json:"since"`
	Until                string          `json:"until"`
	Signups              signalsSignups  `json:"signups"`
	Patterns             []signupPattern `json:"patterns"`
	APIBeforeFirstIngest []string        `json:"api_before_first_ingest"`
	APIPatternsPartial   bool            `json:"api_patterns_partial"`
	Errors               []string        `json:"errors,omitempty"`
}

type apiAbuseCount struct {
	Count    uint64   `json:"count"`
	PerHour  float64  `json:"per_hour"`
	Baseline *float64 `json:"baseline_per_hour,omitempty"`
	Status   string   `json:"status"`
}

type clusterAPIAbuseReport struct {
	Since          string                   `json:"since"`
	Until          string                   `json:"until"`
	BaselineSince  string                   `json:"baseline_since"`
	AuthRejections []signalsAPIAuthFailure  `json:"auth_rejections"`
	IngestRefusals []signalsIngestRefusal   `json:"ingest_refusals,omitempty"`
	Counts         map[string]apiAbuseCount `json:"counts"`
	Partial        bool                     `json:"partial"`
	Errors         []string                 `json:"errors,omitempty"`
}

func newClusterAbuseCmd(kind string) *cobra.Command {
	var since string
	var onlyMCP bool
	cmd := &cobra.Command{
		Use:   kind,
		Short: "Read platform " + kind + " activity and abuse signals",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			normalized, err := normalizeDuration(since)
			if err != nil {
				return err
			}
			window, err := time.ParseDuration(normalized)
			if err != nil || window < time.Minute || window > apiAuthBaselineWindow {
				return fmt.Errorf("--since must be between 1 minute and 7 days")
			}
			source, jwt, cleanup, err := newLivePlatformSignalsSource(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			return runClusterAbuse(cmd.Context(), cmd.OutOrStdout(), source, jwt, kind, onlyMCP, window, output == "json")
		},
	}
	cmd.Flags().StringVar(&since, "since", "24h", "activity lookback (1m to 7d)")
	if kind == "api" {
		cmd.Flags().BoolVar(&onlyMCP, "mcp", false, "only show API authentication rejections on MCP surfaces")
	}
	return cmd
}

func runClusterAbuse(ctx context.Context, w io.Writer, source platformSignalsSource, jwt, kind string, onlyMCP bool, window time.Duration, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	operator := func() (context.Context, context.CancelFunc) { return adminRPCContext(ctx, jwt) }
	service := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, 60*time.Second) }
	rpc, cancel := operator()
	err := source.RecordSignalsRead(rpc)
	cancel()
	if err != nil {
		return err
	}
	until := time.Now().UTC()
	since := until.Add(-window)
	current := &platformSignalsReport{Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339)}
	fail := func(format string, args ...any) {
		current.Errors = append(current.Errors, fmt.Sprintf(format, args...))
	}
	if kind == "signups" {
		tenants := collectSignalsTenantList(ctx, source, jwt, fail)
		groups := make(map[[2]string]map[string]bool)
		recent := collectSignalsSignupAccounts(operator, source, current, tenants, since, fail, func(tenant string, users []*commodorepb.TenantUserEntry) {
			observeSignupPatterns(groups, tenant, users)
		})
		collectSignalsPeriscope(service, source, current, tenants, recent, since, until, fail)
		return writeClusterSignupReport(w, signupDiagnosticReport(current, groups, recent), jsonOutput)
	}
	collectSignalsPeriscope(service, source, current, nil, nil, since, until, fail)
	baselineSince := since.Add(-apiAuthBaselineWindow)
	baseline := &platformSignalsReport{}
	collectSignalsPeriscope(service, source, baseline, nil, nil, baselineSince, since, func(format string, args ...any) {
		fail("baseline: "+format, args...)
	})
	return writeClusterAPIAbuseReport(w, apiAbuseDiagnosticReport(current, baseline, baselineSince, window, onlyMCP), jsonOutput)
}

func observeSignupPatterns(groups map[[2]string]map[string]bool, tenant string, users []*commodorepb.TenantUserEntry) {
	record := func(kind, value string) {
		if value == "" {
			return
		}
		key := [2]string{kind, value}
		if groups[key] == nil {
			groups[key] = make(map[string]bool)
		}
		groups[key][tenant] = true
	}
	for _, user := range users {
		record("shared_canonical_email", user.GetCanonicalEmail())
		if emailpkg.IsDisposableAddress(user.GetEmail()) {
			_, domain, _ := strings.Cut(strings.ToLower(user.GetEmail()), "@")
			record("disposable_domain", domain)
		}
		for _, wallet := range user.GetWallets() {
			chain, address := wallet.GetChainType(), wallet.GetAddress()
			if chain == "ethereum" || chain == "evm" {
				address = strings.ToLower(address)
			}
			if address != "" {
				record("shared_wallet", chain+"\x00"+address)
			}
		}
	}
}

func signupDiagnosticReport(current *platformSignalsReport, groups map[[2]string]map[string]bool, recent []*quartermasterpb.Tenant) clusterSignupReport {
	report := clusterSignupReport{Since: current.Since, Until: current.Until, Signups: current.Signups, Errors: current.Errors,
		APIPatternsPartial: current.TenantsTruncated || current.Signups.ActivityTruncated || len(current.Errors) > 0}
	for key, members := range groups {
		if key[0] != "disposable_domain" && len(members) < 2 {
			continue
		}
		item := signupPattern{Kind: key[0]}
		for tenant := range members {
			item.Tenants = append(item.Tenants, tenant)
		}
		sort.Strings(item.Tenants)
		report.Patterns = append(report.Patterns, item)
	}
	sort.Slice(report.Patterns, func(i, j int) bool {
		a, b := report.Patterns[i], report.Patterns[j]
		return a.Kind+strings.Join(a.Tenants, ",") < b.Kind+strings.Join(b.Tenants, ",")
	})
	if report.APIPatternsPartial || len(recent) == 0 {
		return report
	}
	firstIngest := make(map[string]string, len(recent))
	for _, signup := range current.Signups.Tenants {
		firstIngest[signup.TenantID] = signup.FirstIngestAt
	}
	for _, tenant := range current.Tenants {
		if first, exists := firstIngest[tenant.TenantID]; exists && first == "" && tenant.IngestSeconds == 0 && tenant.APIRequests > 0 {
			report.APIBeforeFirstIngest = append(report.APIBeforeFirstIngest, tenant.TenantID)
		}
	}
	sort.Strings(report.APIBeforeFirstIngest)
	return report
}

func writeClusterSignupReport(w io.Writer, report clusterSignupReport, jsonOutput bool) error {
	if jsonOutput {
		if err := json.NewEncoder(w).Encode(report); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(w, "%d recent tenant signups\n", len(report.Signups.Tenants))
		for _, row := range report.Signups.PerHour {
			fmt.Fprintf(w, "  %s  email=%d wallet=%d unknown=%d\n", row.Hour, row.Email, row.Wallet, row.Unknown)
		}
		for _, cluster := range report.Signups.Clusters {
			fmt.Fprintf(w, "  %s %s  %s\n", cluster.Kind, cluster.Value, strings.Join(cluster.Tenants, ", "))
		}
		for _, pattern := range report.Patterns {
			fmt.Fprintf(w, "  %s  %s\n", pattern.Kind, strings.Join(pattern.Tenants, ", "))
		}
		for _, tenant := range report.APIBeforeFirstIngest {
			fmt.Fprintf(w, "  API requests without ingest  %s\n", tenant)
		}
		if report.APIPatternsPartial {
			fmt.Fprintln(w, "  API and ingest history is incomplete")
		}
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("signup investigation incomplete: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}

func apiAbuseDiagnosticReport(current, baseline *platformSignalsReport, baselineSince time.Time, window time.Duration, onlyMCP bool) clusterAPIAbuseReport {
	report := clusterAPIAbuseReport{Since: current.Since, Until: current.Until, BaselineSince: baselineSince.Format(time.RFC3339),
		Errors: current.Errors, Counts: make(map[string]apiAbuseCount)}
	report.Partial = len(current.Errors) > 0 || current.APIAuthFailuresTruncated || baseline.APIAuthFailuresTruncated ||
		(!onlyMCP && (current.TenantsTruncated || baseline.TenantsTruncated))
	for _, row := range current.APIAuthFailures {
		if !onlyMCP || isMCPAPISurface(row.Surface) {
			report.AuthRejections = append(report.AuthRejections, row)
		}
	}
	if !onlyMCP {
		report.IngestRefusals = current.IngestRefusals
	}
	counts := apiDiagnosticTotals(current, onlyMCP)
	duringBaseline := apiDiagnosticTotals(baseline, onlyMCP)
	for name, total := range counts {
		row := apiAbuseCount{Count: total, PerHour: float64(total) / window.Hours(), Status: "unknown"}
		if !report.Partial {
			prior := float64(duringBaseline[name]) / apiAuthBaselineWindow.Hours()
			row.Baseline = &prior
			row.Status = scoreAPIAbuse(total, row.PerHour, prior)
		}
		report.Counts[name] = row
	}
	return report
}

func isMCPAPISurface(surface string) bool {
	return surface == "mcp" || surface == "/mcp" || strings.HasPrefix(surface, "/mcp/")
}

func apiDiagnosticTotals(report *platformSignalsReport, onlyMCP bool) map[string]uint64 {
	counts := map[string]uint64{"auth_rejections": 0}
	for _, bucket := range report.APIAuthFailures {
		if !onlyMCP || isMCPAPISurface(bucket.Surface) {
			counts["auth_rejections"] += bucket.Failures
		}
	}
	if onlyMCP {
		return counts
	}
	for _, name := range []string{"errors", "not_found", "forbidden", "unauthenticated", "invalid_argument"} {
		counts[name] = 0
	}
	for _, tenant := range report.Tenants {
		counts["errors"] += tenant.APIErrors
		counts["not_found"] += tenant.APINotFound
		counts["forbidden"] += tenant.APIForbidden
		counts["unauthenticated"] += tenant.APIUnauthenticated
		counts["invalid_argument"] += tenant.APIInvalidArgument
	}
	return counts
}

func scoreAPIAbuse(count uint64, perHour, baseline float64) string {
	if count >= 50 && perHour >= 5*baseline {
		return "red"
	}
	if count >= 20 && perHour >= 3*baseline {
		return "amber"
	}
	return "green"
}

func writeClusterAPIAbuseReport(w io.Writer, report clusterAPIAbuseReport, jsonOutput bool) error {
	if jsonOutput {
		if err := json.NewEncoder(w).Encode(report); err != nil {
			return err
		}
	} else {
		names := make([]string, 0, len(report.Counts))
		for name := range report.Counts {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			row := report.Counts[name]
			prior := "unknown"
			if row.Baseline != nil {
				prior = fmt.Sprintf("%.2f/h", *row.Baseline)
			}
			fmt.Fprintf(w, "%-18s %7d  %.2f/h  baseline=%s  %s\n", name, row.Count, row.PerHour, prior, row.Status)
		}
		for _, item := range report.AuthRejections {
			fmt.Fprintf(w, "  %s %s %s  %d\n", item.IPPrefix, item.Surface, item.Reason, item.Failures)
		}
	}
	if report.Partial {
		return fmt.Errorf("API investigation has incomplete source data")
	}
	return nil
}
