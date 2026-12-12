package cmd

import (
	"strings"
	"testing"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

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
	}, map[string]float64{operationSignalKey(old): 899})
	var jsonReport strings.Builder
	if err := writeOperationsReport(&jsonReport, report, true); err != nil || !strings.Contains(jsonReport.String(), `"status":"red"`) ||
		!strings.Contains(jsonReport.String(), `"delta":2`) || !strings.Contains(jsonReport.String(), `"status":"unknown"`) {
		t.Fatalf("unexpected operations report: %s (%v)", jsonReport.String(), err)
	}
}
