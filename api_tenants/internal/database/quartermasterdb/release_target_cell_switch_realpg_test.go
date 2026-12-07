//go:build schema_verify

package quartermasterdb

import (
	"database/sql"
	"errors"
	"testing"
	"time"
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

// A hold on a tenant-private cluster's edge updates shows as switching until
// it is lifted or ends, and the start of the move lifts it.
func TestClusterEdgeUpdateHold_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := t.Context()
	q := New(db)
	const cluster = "release-hold-private"
	releaseTargetCluster(t, db, cluster)
	if _, err := db.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET cluster_class = 'tenant_private', control_cell_id = 'cell-a' WHERE cluster_id = $1`, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertClusterReleaseTarget(ctx, releaseTargetParams(cluster, "v0.3.18", false)); err != nil {
		t.Fatal(err)
	}
	switching := func() bool {
		t.Helper()
		id := cluster
		rows, err := q.ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{ClusterID: &id})
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows %+v, err %v", rows, err)
		}
		return rows[0].ControlCellSwitching
	}
	hold := func(on bool) {
		t.Helper()
		until, err := q.HoldClusterEdgeUpdates(ctx, cluster, on)
		if err != nil || until.Valid != on {
			t.Fatalf("hold %t: until %+v, err %v", on, until, err)
		}
	}
	hold(true)
	if !switching() {
		t.Fatal("a held cluster does not show as switching")
	}
	hold(false)
	if switching() {
		t.Fatal("a lifted hold still shows as switching")
	}
	hold(true)
	if _, err := db.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET edge_update_hold_until = NOW() - INTERVAL '1 second' WHERE cluster_id = $1`, cluster); err != nil {
		t.Fatal(err)
	}
	if switching() {
		t.Fatal("an ended hold still shows as switching")
	}
	hold(true)
	if _, err := q.StartClusterControlCellReassignment(ctx, StartClusterControlCellReassignmentParams{ClusterID: cluster, TargetCellID: "cell-b", DeadlineAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var until sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT edge_update_hold_until FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1`, cluster).Scan(&until); err != nil || until.Valid {
		t.Fatalf("hold after the move started: %+v, err %v; want lifted", until, err)
	}
	if !switching() {
		t.Fatal("the moving cluster does not show as switching")
	}
	if _, err := q.HoldClusterEdgeUpdates(ctx, "release-switch-none-such", true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("hold of an unknown cluster: err %v, want sql.ErrNoRows", err)
	}
}
