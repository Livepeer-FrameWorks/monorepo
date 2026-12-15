package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The blocklist page and the verification reminder sweep read their rows
// through the index that orders them and stop at their LIMIT, so neither
// scans its table nor sorts it to keep a page.
func TestRecordedBoundedListingsReadThroughTheirIndexes(t *testing.T) {
	reportPath := os.Getenv("EXPLAIN_AUDIT_REPORT")
	if reportPath == "" {
		t.Skip("EXPLAIN_AUDIT_REPORT selects real-engine plans")
	}
	listings := []struct{ database, name, relation, index string }{
		{"commodore", "ListActiveBlocklistValues", "platform_blocklist", "uq_platform_blocklist_entry"},
		{"purser", "ListVerificationReminderPage", "tenant_subscriptions", "idx_tenant_subscriptions_reminder_window"},
	}
	for _, layout := range []string{"declared", "distributed"} {
		for _, want := range listings {
			var recorded struct {
				result
				Plan []planRoot `json:"plan"`
			}
			data, err := os.ReadFile(filepath.Join(filepath.Dir(reportPath), layout, want.database, want.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(data, &recorded); err != nil {
				t.Fatal(err)
			}
			if recorded.Status != "analyzed" || recorded.Metrics == nil || recorded.Metrics.StorageRowsRead == 0 {
				var executed metrics
				if recorded.Metrics != nil {
					executed = *recorded.Metrics
				}
				t.Errorf("%s/%s did not execute on populated rows: %+v, metrics %+v", layout, want.name, recorded.result, executed)
				continue
			}
			for _, flag := range []string{"SEQ_SCAN_LARGE", "SORT_LARGE", "SORT_FEEDS_LIMIT", "INDEX_SCAN_AMPLIFICATION", "READ_AMPLIFICATION"} {
				if hasFlag(recorded.result, flag) {
					t.Errorf("%s/%s has %s: %+v", layout, want.name, flag, recorded.Findings)
				}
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
				t.Errorf("%s/%s does not read %s through %s", layout, want.name, want.relation, want.index)
			}
		}
	}
}
