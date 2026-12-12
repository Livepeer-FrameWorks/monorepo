package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

func TestSignupPatternsHideCanonicalMailboxAndWallet(t *testing.T) {
	groups := make(map[[2]string]map[string]bool)
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		observeSignupPatterns(groups, tenant, []*commodorepb.TenantUserEntry{{CanonicalEmail: "canonical@gmail.com",
			Wallets: []*commodorepb.TenantUserWallet{{ChainType: "ethereum", Address: "0xPRIVATE"}}}})
	}
	report, err := json.Marshal(signupDiagnosticReport(&platformSignalsReport{}, groups, nil))
	if err != nil || bytes.Contains(report, []byte("canonical@gmail.com")) || bytes.Contains(report, []byte("0xprivate")) ||
		!bytes.Contains(report, []byte(`"kind":"shared_wallet"`)) || !bytes.Contains(report, []byte(`"kind":"shared_canonical_email"`)) {
		t.Fatalf("unexpected public support diagnostics: %s (%v)", report, err)
	}
}

func TestAPIAbuseUsesNormalizedPrecedingWindow(t *testing.T) {
	current := &platformSignalsReport{APIAuthFailures: []signalsAPIAuthFailure{{Surface: "/mcp", Failures: 50}, {Surface: "/graphql", Failures: 80}}}
	previous := &platformSignalsReport{APIAuthFailures: []signalsAPIAuthFailure{{Surface: "/mcp", Failures: 168}}}
	report := apiAbuseDiagnosticReport(current, previous, time.Now(), 10*time.Hour, true)
	if row := report.Counts["auth_rejections"]; row.Status != "red" || row.Count != 50 || row.PerHour != 5 || *row.Baseline != 1 || len(report.AuthRejections) != 1 {
		t.Fatalf("unexpected API burst result: %+v", row)
	}
	previous.APIAuthFailuresTruncated = true
	if status := apiAbuseDiagnosticReport(current, previous, time.Now(), time.Hour, true).Counts["auth_rejections"].Status; status != "unknown" {
		t.Fatalf("truncated baseline reported %s", status)
	}
}

func TestWalletDiagnosticsReportsShortRunwayAndStaleData(t *testing.T) {
	short := .5
	report := purserWalletReport(&purserpb.DiagnoseWalletsResponse{GasBalances: []*purserpb.OperatorWalletBalance{
		{Network: "arbitrum", DaysRemaining: &short}, {Network: "base", Stale: true, BalanceLow: true},
	}, LivepeerFundingCommittedWei: "1234567890123456789012345", LivepeerFundingPaidWei: "0"})
	if report.GasBalances[0].Status != "red" || report.GasBalances[1].Status != "unknown" || report.CommittedWei != "1234567890123456789012345" {
		t.Fatalf("invalid wallet report: %+v", report)
	}
}

func TestX402DiagnosticsShowsAuthorizationConflicts(t *testing.T) {
	var output strings.Builder
	response := &purserpb.DiagnoseX402Response{AuthorizationConflictsSinceStart: 1}
	if err := writeX402Diagnostics(&output, response, false); err != nil || !strings.Contains(output.String(), "authorization conflicts=1") {
		t.Fatalf("unexpected x402 diagnostic report: %q, %v", output.String(), err)
	}
}

// Refusals are scored per tenant: two tenants with a few refusals each are
// not one tenant's burst, and the text names the tenant behind a status.
func TestAPIAbuseScoresEachTenantAndPrintsTheBreakdown(t *testing.T) {
	current := &platformSignalsReport{Tenants: []signalsTenant{
		{TenantID: "tenant-a", Name: "Alpha", APIForbidden: 30},
		{TenantID: "tenant-b", APIForbidden: 30},
	}}
	report := apiAbuseDiagnosticReport(current, &platformSignalsReport{}, time.Now(), 10*time.Hour, false)
	row := report.Counts["forbidden"]
	if row.Count != 60 || row.Status != "amber" {
		t.Fatalf("forbidden = %+v, want 60 refusals scored amber per tenant, not red on the sum", row)
	}
	if len(row.Tenants) != 2 || row.Tenants[0].Status != "amber" || row.Tenants[0].Count != 30 {
		t.Fatalf("forbidden tenants = %+v", row.Tenants)
	}
	var out strings.Builder
	if err := writeClusterAPIAbuseReport(&out, report, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "tenant-a") || !strings.Contains(out.String(), "Alpha") || !strings.Contains(out.String(), "tenant-b") {
		t.Fatalf("text output lacks the per-tenant breakdown:\n%s", out.String())
	}
}

// One tenant refused on one operation at a steady rate is a token missing a
// scope, not enumeration: it is amber and says so. The same count spread over
// several operations in a burst stays red.
func TestAPIAbuseLabelsSteadySingleOperationRefusalsAsScopeMisconfiguration(t *testing.T) {
	scope := &platformSignalsReport{
		Tenants: []signalsTenant{{TenantID: "tenant-a", APIForbidden: 200}},
		APIRefusalOperations: []signalsAPIRefusalOperation{
			{TenantID: "tenant-a", Operation: "streamKeys", Forbidden: 200, ActiveHours: 22, Callers: 1},
		},
	}
	report := apiAbuseDiagnosticReport(scope, &platformSignalsReport{}, time.Now(), 24*time.Hour, false)
	row := report.Counts["forbidden"]
	if row.Status != "amber" || len(row.Tenants) != 1 || row.Tenants[0].Pattern != "scope_misconfiguration" {
		t.Fatalf("forbidden = %+v, want amber labelled scope_misconfiguration", row)
	}
	var out strings.Builder
	if err := writeClusterAPIAbuseReport(&out, report, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "scope misconfiguration") || !strings.Contains(out.String(), "streamKeys") {
		t.Fatalf("text output does not label the scope misconfiguration:\n%s", out.String())
	}

	burst := &platformSignalsReport{
		Tenants: []signalsTenant{{TenantID: "tenant-a", APIForbidden: 200}},
		APIRefusalOperations: []signalsAPIRefusalOperation{
			{TenantID: "tenant-a", Operation: "stream", Forbidden: 100, ActiveHours: 1, Callers: 1},
			{TenantID: "tenant-a", Operation: "clip", Forbidden: 100, ActiveHours: 1, Callers: 1},
		},
	}
	if row := apiAbuseDiagnosticReport(burst, &platformSignalsReport{}, time.Now(), 24*time.Hour, false).Counts["forbidden"]; row.Status != "red" || row.Tenants[0].Pattern != "" {
		t.Fatalf("burst over several operations = %+v, want red without a scope label", row)
	}
	oneHour := &platformSignalsReport{
		Tenants: []signalsTenant{{TenantID: "tenant-a", APIForbidden: 200}},
		APIRefusalOperations: []signalsAPIRefusalOperation{
			{TenantID: "tenant-a", Operation: "streamKeys", Forbidden: 200, ActiveHours: 1, Callers: 1},
		},
	}
	if row := apiAbuseDiagnosticReport(oneHour, &platformSignalsReport{}, time.Now(), 24*time.Hour, false).Counts["forbidden"]; row.Status != "red" {
		t.Fatalf("one-hour burst on one operation = %+v, want red", row)
	}
}
