package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

	batch := staleCopiesFixtureFor("foghorn:OrphanStaleReportedArtifactNodesForNodes")
	b = &binder{s: &seeder{tables: map[string]*table{}}, queryID: "foghorn:OrphanStaleReportedArtifactNodesForNodes", now: time.Now().UTC()}
	params = b.bind("UPDATE foghorn.artifact_nodes SET is_orphaned = true WHERE node_id = ANY($1::text[])", []string{"node_ids"}, []string{"text[]"})
	if len(params) != 1 || params[0].Value != "{"+batch.node+"}" {
		t.Fatalf("batched node sweep must bind the fixture's node as a one-node array %q, got %+v", "{"+batch.node+"}", params)
	}

	refresh := staleCopiesFixtureFor("foghorn:RefreshNodesArtifactPresence")
	b = &binder{s: &seeder{tables: map[string]*table{}}, queryID: "foghorn:RefreshNodesArtifactPresence", now: time.Now().UTC()}
	params = b.bind("SELECT unnest($1::text[]), unnest($2::text[]), unnest($3::bigint[])",
		[]string{"node_ids", "artifact_hashes", "reported_at_ms"}, []string{"text[]", "text[]", "bigint[]"})
	if len(params) != 3 {
		t.Fatalf("presence refresh bound %d parameters, want 3", len(params))
	}
	for i, p := range params {
		values := strings.Split(strings.Trim(p.Value, "{}"), ",")
		if len(values) != staleCopiesRefreshed {
			t.Fatalf("presence refresh parameter %d binds %d values, want one per refreshed copy (%d)", i+1, len(values), staleCopiesRefreshed)
		}
	}
	if !strings.HasPrefix(params[0].Value, "{"+refresh.node+",") || !strings.HasPrefix(params[1].Value, "{"+refresh.prefix) {
		t.Fatalf("presence refresh must bind the fixture node's live copies, got %q and %q", params[0].Value[:40], params[1].Value[:40])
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
		"OrphanStaleReportedArtifactNodes":         "idx_foghorn_artifact_nodes_node_live_seen",
		"OrphanStaleReportedArtifactNodesForNodes": "idx_foghorn_artifact_nodes_node_live_seen",
		"OrphanGloballyStaleArtifactNodes":         "idx_foghorn_artifact_nodes_live_seen",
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
		nodeSweep := fixture.name == "OrphanStaleReportedArtifactNodes" || fixture.name == "OrphanStaleReportedArtifactNodesForNodes"
		if nodeSweep && r.Metrics.RowsReturned != staleCopiesStale {
			t.Errorf("%s/%s returned %.0f copies, want the %d stale ones", r.Layout, r.Name, r.Metrics.RowsReturned, staleCopiesStale)
		}
		// A copy costs its index entry and its row; the global sweep also looks each candidate up again for its
		// UPDATE and reads it once more to take its FOR UPDATE SKIP LOCKED lock. The presence refresh returns one
		// count per node, so its copies are the ones it was given.
		perCopy, copies := 3.0, r.Metrics.RowsReturned
		switch fixture.name {
		case "OrphanGloballyStaleArtifactNodes":
			perCopy = 4
		case "RefreshNodesArtifactPresence":
			copies = staleCopiesRefreshed
		}
		if bound := perCopy*copies + 60; r.Metrics.StorageRowsRead > bound {
			t.Errorf("%s/%s read %.0f rows for %.0f copies, bound %.0f", r.Layout, r.Name, r.Metrics.StorageRowsRead, copies, bound)
		}
		if requiredIndex[fixture.name] == "" {
			continue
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
		if seen[layout] != 4 {
			t.Errorf("%s has %d stale-copy sweep and presence refresh plans, want 4", layout, seen[layout])
		}
	}
}
