package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStaleCopySweepsBindTheFixtureNode(t *testing.T) {
	f := staleCopiesFixtureFor("foghorn:OrphanStaleReportedArtifactNodes")
	if f == nil {
		t.Fatal("the node stale-copy sweep has no fixture")
	}
	b := &binder{s: &seeder{tables: map[string]*table{}}, queryID: "foghorn:OrphanStaleReportedArtifactNodes", now: time.Now().UTC()}
	params := b.bind("UPDATE foghorn.artifact_nodes SET is_orphaned = true WHERE node_id = $1", []string{"node_id"}, []string{"character varying"})
	if len(params) != 1 || params[0].Source != "stale copies fixture" || params[0].Value != f.node {
		t.Fatalf("node sweep must bind the fixture's populated node %q, got %+v", f.node, params)
	}
	if executionFixtureFor("foghorn:OrphanGloballyStaleArtifactNodes", time.Now()) == nil {
		t.Fatal("the global stale-copy sweep has no fixture")
	}
}

// The stale-copy sweeps read only live copies past the threshold: on a node with 1,200 copies of which 20 are
// stale, and 1,200 long-orphaned copies, the rows read stay near the rows returned.
func TestRecordedStaleCopySweepsReadOnlyLiveStaleCopies(t *testing.T) {
	path := os.Getenv("EXPLAIN_AUDIT_REPORT")
	if path == "" {
		t.Skip("EXPLAIN_AUDIT_REPORT selects recorded real-engine plans")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var results []result
	if err = json.Unmarshal(data, &results); err != nil {
		t.Fatal(err)
	}
	requiredIndex := map[string]string{
		"OrphanStaleReportedArtifactNodes": "idx_foghorn_artifact_nodes_node_live_seen",
		"OrphanGloballyStaleArtifactNodes": "idx_foghorn_artifact_nodes_live_seen",
	}
	seen := map[string]int{}
	for _, r := range results {
		fixture := staleCopiesFixtureFor(r.ID)
		if fixture == nil {
			continue
		}
		seen[r.Layout]++
		if r.Status != "analyzed" || r.Metrics == nil || r.Metrics.StorageRowsRead == 0 {
			t.Errorf("%s/%s did not execute against the populated node: %+v", r.Layout, r.Name, r)
			continue
		}
		if fixture.name == "OrphanStaleReportedArtifactNodes" && r.Metrics.RowsReturned != staleCopiesStale {
			t.Errorf("%s/%s returned %.0f copies, want the %d stale ones", r.Layout, r.Name, r.Metrics.RowsReturned, staleCopiesStale)
		}
		// A copy costs its index entry and its row; the global sweep also looks each candidate up again for its
		// UPDATE and reads it once more to take its FOR UPDATE SKIP LOCKED lock.
		perCopy := 3.0
		if fixture.name == "OrphanGloballyStaleArtifactNodes" {
			perCopy = 4
		}
		if bound := perCopy*r.Metrics.RowsReturned + 60; r.Metrics.StorageRowsRead > bound {
			t.Errorf("%s/%s read %.0f rows for %.0f returned, bound %.0f", r.Layout, r.Name, r.Metrics.StorageRowsRead, r.Metrics.RowsReturned, bound)
		}
		raw, readErr := os.ReadFile(filepath.Join(filepath.Dir(path), r.Layout, r.Database, safeFile(r.Name)+".json"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		var recorded struct {
			Plan []planRoot `json:"plan"`
		}
		if err = json.Unmarshal(raw, &recorded); err != nil {
			t.Fatal(err)
		}
		indexed := false
		var inspect func(planNode)
		inspect = func(node planNode) {
			if node.Index == requiredIndex[fixture.name] {
				indexed = true
			}
			for _, child := range node.Plans {
				inspect(child)
			}
		}
		for _, root := range recorded.Plan {
			inspect(root.Plan)
		}
		if !indexed {
			t.Errorf("%s/%s did not use %s", r.Layout, r.Name, requiredIndex[fixture.name])
		}
	}
	for _, layout := range []string{"declared", "distributed"} {
		if seen[layout] != 2 {
			t.Errorf("%s has %d stale-copy sweep plans, want 2", layout, seen[layout])
		}
	}
}
