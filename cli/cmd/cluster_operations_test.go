package cmd

import (
	"strings"
	"testing"

	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

func TestOperationsIncludesServiceOwnedHealth(t *testing.T) {
	var report operationsReport
	appendOperationsWallets(&report, walletDiagnosticReport{GasBalances: []walletReportRow{{Network: "testnet", BalanceWei: "1", Status: "red"}}})
	appendOperationsX402(&report, &purserpb.DiagnoseX402Response{AuthorizationConflictsSinceStart: 1})
	appendOperationsWebhooks(&report, &bosunpb.DiagnoseWebhookFleetResponse{
		OldestRetrySeconds: 86400, PendingRetries: 2, DeliveriesFailed: 2, DeliveriesSucceeded: 6,
	})
	byName := make(map[string]operationsSignal)
	for _, signal := range report.Signals {
		byName[signal.Name] = signal
	}
	for _, name := range []string{"gas_wallet_days_remaining", "x402_authorization_conflicts_total", "webhook_oldest_retry_seconds"} {
		if got := byName[name].Status; got != "red" {
			t.Errorf("%s status = %q", name, got)
		}
	}
	if got := byName["webhook_delivery_failure_ratio"].Value; got == nil || *got != .25 {
		t.Errorf("webhook failure ratio = %v", got)
	}
}

func TestOperationsReportsMistLargeAssetVersion(t *testing.T) {
	var report operationsReport
	appendOperationsCell(&report, "foghorn-us", &foghornpb.DiagnoseOperationsResponse{EdgeVersions: []*foghornpb.ReportedNodeVersions{
		{NodeId: "old", Mist: "v0.3.40", Helmsman: "v0.3.18"},
		{NodeId: "fixed", Mist: "0.3.41"},
		{NodeId: "unreported", Mist: "custom"},
	}})
	want := map[string]string{"old": "red", "fixed": "green", "unreported": "unknown"}
	for _, signal := range report.Signals {
		if signal.Name == "mist_below_large_asset_version" {
			if signal.Status != want[signal.Scope] {
				t.Errorf("%s status = %s, want %s", signal.Scope, signal.Status, want[signal.Scope])
			}
			delete(want, signal.Scope)
		}
	}
	if len(want) > 0 {
		t.Fatalf("missing Mist health signals: %v", want)
	}
}

func TestOperationsSignalThresholdsAndComparison(t *testing.T) {
	for _, test := range []struct {
		name, state string
		value       float64
	}{
		{"outbox_oldest_pending_seconds", "green", 299},
		{"outbox_oldest_pending_seconds", "amber", 300},
		{"outbox_oldest_pending_seconds", "red", 900},
		{"dvr_lost_local_segments", "red", 1},
		{"chapter_failed_permanent", "red", 1},
		{"edge_egress_used_pct", "red", .85},
		{"outbox_pending", "observed", 1000},
	} {
		if got := operationStatus(test.name, test.value); got != test.state {
			t.Errorf("%s=%g: %s, expected %s", test.name, test.value, got, test.state)
		}
	}
	var report operationsReport
	old := operationsSignal{Service: "foghorn", Group: "outbox", Scope: "domain_events", Name: "outbox_oldest_pending_seconds"}
	value := 901.0
	appendOperationsCell(&report, "foghorn", &foghornpb.DiagnoseOperationsResponse{
		Signals:     []*foghornpb.OperationSignal{{Name: old.Name, Scope: old.Scope, Group: old.Group, Value: &value}},
		Unavailable: map[string]string{"unreadable": "could not read current data"},
	})
	compareOperationsSignals(&report, map[string]float64{operationSignalKey(old): 899})
	var jsonReport strings.Builder
	if err := writeOperationsReport(&jsonReport, report, true); err != nil || !strings.Contains(jsonReport.String(), `"status":"red"`) ||
		!strings.Contains(jsonReport.String(), `"delta":2`) || !strings.Contains(jsonReport.String(), `"status":"unknown"`) {
		t.Fatalf("unexpected operations report: %s (%v)", jsonReport.String(), err)
	}
}
