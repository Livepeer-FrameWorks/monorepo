//go:build schema_verify

package quartermasterdb

import (
	"database/sql"
	"os"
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
	created := "release-default-created"
	if _, err := db.ExecContext(ctx, `INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, deployment_model, base_url)
		VALUES ($1, $1, 'edge', 'self-hosted', 'https://created.example')`, created); err != nil {
		t.Fatal(err)
	}
	if got := readReleaseTarget(t, db, created); got.Channel != "stable" || got.Paused || got.TargetVersion != "" {
		t.Fatalf("new self-hosted cluster target = %+v", got)
	}
	converted := "release-default-converted"
	releaseTargetCluster(t, db, converted)
	if _, err := db.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET deployment_model = 'self-hosted' WHERE cluster_id = $1`, converted); err != nil {
		t.Fatal(err)
	}
	if got := readReleaseTarget(t, db, converted); got.Channel != "stable" || got.Paused || got.TargetVersion != "" {
		t.Fatalf("converted self-hosted cluster target = %+v", got)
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
	if _, err := db.ExecContext(ctx, `DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id = $1`, missing); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../../../pkg/database/sql/migrations/quartermaster/v0.3.18/expand/001_self_hosted_release_targets.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := q.ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{}); err != nil {
			t.Fatal(err)
		}
	}
	// Raw transaction: the test verifies the target reads against a read-only connection.
	readOnly, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Rollback()
	if _, err := New(readOnly).ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{}); err != nil {
		t.Fatalf("list on read-only connection: %v", err)
	}
	if _, err := New(readOnly).GetClusterReleaseTarget(ctx, created); err != nil {
		t.Fatalf("get on read-only connection: %v", err)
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
