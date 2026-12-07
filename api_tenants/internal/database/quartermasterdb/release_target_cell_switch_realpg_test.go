//go:build schema_verify

package quartermasterdb

import (
	"testing"
)

// The target list says which clusters' control is moving to another cell, so
// Foghorn starts no edge update there; a failed or finished move does not.
func TestReleaseTargetShowsAControlCellSwitch_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := t.Context()
	q := New(db)
	states := map[string]string{"release-switch-moving": "'switching'", "release-switch-failed": "'failed'", "release-switch-none": "NULL"}
	for cluster, state := range states {
		releaseTargetCluster(t, db, cluster)
		if _, err := db.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET reassignment_state = `+state+` WHERE cluster_id = $1`, cluster); err != nil {
			t.Fatal(err)
		}
		if _, err := q.UpsertClusterReleaseTarget(ctx, releaseTargetParams(cluster, "v0.3.18", false)); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := q.ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{})
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, row := range rows {
		if _, named := states[row.ClusterID]; !named {
			continue
		}
		seen++
		if want := row.ClusterID == "release-switch-moving"; row.ControlCellSwitching != want {
			t.Errorf("%s: switching %t, want %t", row.ClusterID, row.ControlCellSwitching, want)
		}
	}
	moving := "release-switch-moving"
	filtered, err := q.ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{ClusterID: &moving})
	if err != nil || len(filtered) != 1 || !filtered[0].ControlCellSwitching {
		t.Fatalf("filtered list %+v, err %v; want the moving cluster switching", filtered, err)
	}
	if seen != len(states) {
		t.Fatalf("listed %d of the %d targets", seen, len(states))
	}
}
