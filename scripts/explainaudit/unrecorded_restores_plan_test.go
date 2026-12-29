package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The operator listing of unrecorded restores reads operator_asset_restores
// only through the index of the unrecorded ones, on both sides of its
// latest-restore comparison, so its reads follow the open restores and not
// every restore the cell ever committed.
func TestUnrecordedRestoreListingReadsOnlyTheUnrecordedRestores(t *testing.T) {
	reportPath := os.Getenv("EXPLAIN_AUDIT_REPORT")
	if reportPath == "" {
		t.Skip("EXPLAIN_AUDIT_REPORT selects real-engine plans")
	}
	for _, layout := range []string{"declared", "distributed"} {
		var recorded struct {
			result
			Plan []planRoot `json:"plan"`
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(reportPath), layout, "foghorn", "ListUnrecordedRestoreChapters.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(data, &recorded); err != nil {
			t.Fatal(err)
		}
		if recorded.Status != "analyzed" || recorded.Metrics == nil || recorded.Metrics.StorageRowsRead == 0 {
			t.Errorf("%s: the listing did not execute on populated rows: %+v", layout, recorded.result)
			continue
		}
		if hasFlag(recorded.result, "SEQ_SCAN_LARGE") {
			t.Errorf("%s: the listing scans a table: %+v", layout, recorded.Findings)
		}
		scans := 0
		var inspect func(planNode)
		inspect = func(n planNode) {
			if n.Relation == "operator_asset_restores" {
				scans++
				if n.Index != "idx_foghorn_operator_asset_restores_unrecorded" {
					t.Errorf("%s: %s reads operator_asset_restores through %q, not the index of unrecorded restores", layout, n.NodeType, n.Index)
				}
			}
			for _, child := range n.Plans {
				inspect(child)
			}
		}
		for _, root := range recorded.Plan {
			inspect(root.Plan)
		}
		if scans == 0 {
			t.Errorf("%s: the plan reads no operator_asset_restores", layout)
		}
	}
}
