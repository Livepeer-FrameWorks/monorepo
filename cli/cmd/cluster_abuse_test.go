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
