//go:build schema_verify

package quartermasterdb

import (
	"testing"
)

func TestSelfHostedReleaseTargetDefaults_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := t.Context()
	const missing = "release-default-missing"
	const pinned = "release-default-pinned"
	const paused = "release-default-paused"
	for _, cluster := range []string{missing, pinned, paused} {
		releaseTargetCluster(t, db, cluster)
		if _, err := db.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET deployment_model = 'self-hosted' WHERE cluster_id = $1`, cluster); err != nil {
			t.Fatal(err)
		}
	}
	q := New(db)
	if _, err := q.UpsertClusterReleaseTarget(ctx, releaseTargetParams(pinned, "v0.3.15", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertClusterReleaseTarget(ctx, releaseTargetParams(paused, "", true)); err != nil {
		t.Fatal(err)
	}
	beforePinned := readReleaseTarget(t, db, pinned)
	beforePaused := readReleaseTarget(t, db, paused)
	for range 2 {
		if _, err := q.ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{}); err != nil {
			t.Fatal(err)
		}
	}
	got := readReleaseTarget(t, db, missing)
	if got.Channel != "stable" || got.TargetVersion != "" || got.Paused || got.RolloutPlanJSON != "{}" {
		t.Fatalf("default target = %+v, want unpaused stable follower", got)
	}
	if got := readReleaseTarget(t, db, pinned); !sameReleaseTargetRow(got, beforePinned) {
		t.Fatalf("pinned target changed: %+v", got)
	}
	if got := readReleaseTarget(t, db, paused); !sameReleaseTargetRow(got, beforePaused) {
		t.Fatalf("paused target changed: %+v", got)
	}
}
