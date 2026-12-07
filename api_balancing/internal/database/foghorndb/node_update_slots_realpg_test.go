//go:build schema_verify

package foghorndb

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestCountOpenNodeUpdatesInCluster_RealPG(t *testing.T) {
	verifyCountOpenNodeUpdatesInCluster(t, startFoghornCatalogPostgres(t))
}

func TestCountOpenNodeUpdatesInCluster_RealYugabyte(t *testing.T) {
	verifyCountOpenNodeUpdatesInCluster(t, startFoghornCatalogYugabyte(t))
}

// A cluster's open updates are those saved with the cluster, whatever node
// Foghorn tracks, and those saved without a cluster for the nodes it names.
func verifyCountOpenNodeUpdatesInCluster(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO foghorn.node_update_state (node_id, phase, cluster_id) VALUES
			('slot-gone', 'updating', 'cluster-1'),
			('slot-warming', 'warming', 'cluster-1'),
			('slot-idle', 'idle', 'cluster-1'),
			('slot-failed', 'failed', 'cluster-1'),
			('slot-other', 'updating', 'cluster-2'),
			('slot-legacy', 'updating', NULL),
			('slot-legacy-elsewhere', 'updating', NULL)`); err != nil {
		t.Fatal(err)
	}
	open, err := New(db).CountOpenNodeUpdatesInCluster(ctx, CountOpenNodeUpdatesInClusterParams{
		ClusterID: "cluster-1", NodeIds: []string{"slot-legacy", "slot-idle"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if open != 3 {
		t.Fatalf("open updates of cluster-1 = %d, want 3 (two saved with it, one saved without a cluster for a tracked node)", open)
	}
}
