package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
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
	// Status is the worst tenant status for tenant error classes, and the
	// total's own score for auth_rejections, which have no tenant.
	Status  string           `json:"status"`
	Tenants []apiAbuseTenant `json:"tenants,omitempty"`
}

// apiAbuseTenant is one tenant's count of an error class, scored against the
// tenant's own preceding week.
type apiAbuseTenant struct {
	TenantID   string              `json:"tenant_id"`
	Name       string              `json:"name,omitempty"`
	Count      uint64              `json:"count"`
	PerHour    float64             `json:"per_hour"`
	Baseline   *float64            `json:"baseline_per_hour,omitempty"`
	Status     string              `json:"status"`
	Pattern    string              `json:"pattern,omitempty"` // scope_misconfiguration
	Operations []apiAbuseOperation `json:"operations,omitempty"`
}

type apiAbuseOperation struct {
	Operation   string `json:"operation"`
	Count       uint64 `json:"count"`
	ActiveHours uint64 `json:"active_hours"`
	Callers     uint64 `json:"callers"`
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
			record("disposable_domain", hostname.Comparable(user.GetEmail()[strings.LastIndexByte(user.GetEmail(), '@')+1:]))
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
		prior := float64(duringBaseline[name]) / apiAuthBaselineWindow.Hours()
		if !report.Partial {
			row.Baseline = &prior
		}
		if name == "auth_rejections" {
			// Rejected callers never authenticated, so they have no tenant.
			if !report.Partial {
				row.Status = scoreAPIAbuse(total, row.PerHour, prior)
			}
		} else {
			row.Tenants = apiAbuseTenants(current, baseline, name, window, report.Partial)
			if !report.Partial {
				row.Status = "green"
				for _, tenant := range row.Tenants {
					row.Status = worseAPIAbuseStatus(row.Status, tenant.Status)
				}
			}
		}
		report.Counts[name] = row
	}
	return report
}

// apiAbuseTenants scores one error class per tenant against that tenant's
// own preceding week, so one tenant's misconfigured integration is not added
// to every other tenant's traffic. Tenants without the class are left out.
func apiAbuseTenants(current, baseline *platformSignalsReport, class string, window time.Duration, partial bool) []apiAbuseTenant {
	prior := make(map[string]uint64, len(baseline.Tenants))
	for _, t := range baseline.Tenants {
		prior[t.TenantID] = apiTenantClassCount(t, class)
	}
	operations := make(map[string][]apiAbuseOperation)
	for _, o := range current.APIRefusalOperations {
		var n uint64
		switch class {
		case "forbidden":
			n = o.Forbidden
		case "not_found":
			n = o.NotFound
		}
		if n > 0 {
			operations[o.TenantID] = append(operations[o.TenantID], apiAbuseOperation{Operation: o.Operation, Count: n, ActiveHours: o.ActiveHours, Callers: o.Callers})
		}
	}
	var out []apiAbuseTenant
	for _, t := range current.Tenants {
		count := apiTenantClassCount(t, class)
		if count == 0 {
			continue
		}
		row := apiAbuseTenant{TenantID: t.TenantID, Name: t.Name, Count: count, PerHour: float64(count) / window.Hours(),
			Operations: operations[t.TenantID], Status: "unknown"}
		sort.Slice(row.Operations, func(i, j int) bool { return row.Operations[i].Count > row.Operations[j].Count })
		if !partial {
			base := float64(prior[t.TenantID]) / apiAuthBaselineWindow.Hours()
			row.Baseline = &base
			row.Status = scoreAPIAbuse(count, row.PerHour, base)
			if row.Status != "green" && !current.APIRefusalOperationsTruncated && isScopeMisconfiguration(row, window) {
				row.Status, row.Pattern = "amber", "scope_misconfiguration"
			}
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].TenantID < out[j].TenantID
	})
	return out
}

// isScopeMisconfiguration reports refusals that all fall on one operation at
// a steady rate, in at least half the window's hours: an integration whose
// token lacks one scope and retries on a schedule. Enumeration of object IDs
// (OWASP API1:2023) varies the object and usually the operation and arrives
// in bursts. Object IDs are not recorded, so a caller probing IDs on a single
// operation at a steady rate looks the same; the label names the likelier cause.
func isScopeMisconfiguration(row apiAbuseTenant, window time.Duration) bool {
	if len(row.Operations) != 1 || row.Operations[0].Count != row.Count {
		return false
	}
	hours := uint64(math.Ceil(window.Hours()))
	if hours < 2 {
		return false
	}
	return row.Operations[0].ActiveHours*2 >= hours
}

func apiTenantClassCount(t signalsTenant, class string) uint64 {
	switch class {
	case "errors":
		return t.APIErrors
	case "not_found":
		return t.APINotFound
	case "forbidden":
		return t.APIForbidden
	case "unauthenticated":
		return t.APIUnauthenticated
	case "invalid_argument":
		return t.APIInvalidArgument
	}
	return 0
}

func worseAPIAbuseStatus(a, b string) string {
	rank := map[string]int{"green": 0, "unknown": 1, "amber": 2, "red": 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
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

// apiAbuseTenantLines is how many tenants the text output lists per class;
// --output json lists every one.
const apiAbuseTenantLines = 10

func writeAPIAbuseTenants(w io.Writer, tenants []apiAbuseTenant) {
	for i, t := range tenants {
		if i == apiAbuseTenantLines {
			fmt.Fprintf(w, "    ... %d more tenants (--output json lists all)\n", len(tenants)-i)
			return
		}
		prior := "unknown"
		if t.Baseline != nil {
			prior = fmt.Sprintf("%.2f/h", *t.Baseline)
		}
		label := t.TenantID
		if t.Name != "" {
			label += " (" + t.Name + ")"
		}
		fmt.Fprintf(w, "    tenant %s  %d  %.2f/h  baseline=%s  %s\n", label, t.Count, t.PerHour, prior, t.Status)
		if t.Pattern == "scope_misconfiguration" {
			op := t.Operations[0]
			fmt.Fprintf(w, "      likely scope misconfiguration: every refusal on %s, steady over %d hours, %d callers\n", dashIfEmpty(op.Operation), op.ActiveHours, op.Callers)
			continue
		}
		for j, op := range t.Operations {
			if j == 3 {
				fmt.Fprintf(w, "      ... %d more operations\n", len(t.Operations)-j)
				break
			}
			fmt.Fprintf(w, "      %s  %d over %d hours, %d callers\n", dashIfEmpty(op.Operation), op.Count, op.ActiveHours, op.Callers)
		}
	}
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
			writeAPIAbuseTenants(w, row.Tenants)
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
