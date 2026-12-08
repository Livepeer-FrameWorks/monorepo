package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The invoice collection sweeps read their candidates through the partial index that holds only them, and the
// automatic top-up writes run past the fence the way Purser runs them, so their plans are measured.
func TestRecordedBillingSweepsReadOnlyTheirCandidates(t *testing.T) {
	reportPath := os.Getenv("EXPLAIN_AUDIT_REPORT")
	if reportPath == "" {
		t.Skip("EXPLAIN_AUDIT_REPORT selects real-engine plans")
	}
	candidateIndex := map[string]struct{ relation, index string }{
		"ListInvoicesAwaitingCollection":      {"billing_invoices", "idx_billing_invoices_collection_sweep"},
		"ReleaseStuckProviderPaymentAttempts": {"billing_payment_attempts", "idx_billing_payment_attempts_pending_range"},
	}
	for _, layout := range []string{"declared", "distributed"} {
		for name, want := range candidateIndex {
			var recorded struct {
				result
				Plan []planRoot `json:"plan"`
			}
			readRecorded(t, reportPath, layout, name, &recorded)
			if recorded.Status != "analyzed" || recorded.Metrics == nil || recorded.Metrics.StorageRowsRead == 0 {
				t.Errorf("%s/%s did not execute on populated inventory: %+v", layout, name, recorded.result)
				continue
			}
			if hasFlag(recorded.result, "SEQ_SCAN_LARGE") {
				t.Errorf("%s/%s scans a whole table: %+v", layout, name, recorded.Findings)
			}
			indexed := false
			var inspect func(planNode)
			inspect = func(n planNode) {
				if n.Relation == want.relation && n.Index == want.index {
					indexed = true
				}
				for _, child := range n.Plans {
					inspect(child)
				}
			}
			for _, root := range recorded.Plan {
				inspect(root.Plan)
			}
			if !indexed {
				t.Errorf("%s/%s does not read %s through %s", layout, name, want.relation, want.index)
			}
		}
		for _, name := range []string{"InsertAutomaticTopupAttempt", "SetAutomaticTopupSettings"} {
			var recorded result
			readRecorded(t, reportPath, layout, name, &recorded)
			if recorded.Status != "analyzed" {
				t.Errorf("%s/%s was not executed past the top-up fence: %s %s", layout, name, recorded.Status, recorded.Reason)
			}
		}
	}
}

func readRecorded(t *testing.T, reportPath, layout, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(reportPath), layout, "purser", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}
