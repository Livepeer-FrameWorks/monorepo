//go:build schema_verify

package quartermasterdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

const (
	releaseTargetOwner = "22222222-2222-4222-8222-000000000101"
	releaseTargetNext  = "22222222-2222-4222-8222-000000000102"
)

var errReleaseTargetOwnerChanged = errors.New("owner changed")

// releaseTargetCluster creates a cluster owned by releaseTargetOwner.
func releaseTargetCluster(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	for i, tenant := range []string{releaseTargetOwner, releaseTargetNext} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO quartermaster.tenants (id, name, subdomain) VALUES ($1::uuid, $2, $2) ON CONFLICT (id) DO NOTHING`,
			tenant, fmt.Sprintf("release-target-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id)
		VALUES ($1, $1, 'edge', 'release-target.example', $2::uuid)`, name, releaseTargetOwner); err != nil {
		t.Fatal(err)
	}
	return name
}

func releaseTargetParams(cluster, version string, paused bool) UpsertClusterReleaseTargetParams {
	return UpsertClusterReleaseTargetParams{ClusterID: cluster, Channel: "stable", TargetVersion: version,
		RolloutPlanJSON: `{"max_failed": 1}`, Paused: paused}
}

func readReleaseTarget(t *testing.T, db *sql.DB, cluster string) ClusterReleaseTargetRow {
	t.Helper()
	row, err := New(db).GetClusterReleaseTarget(t.Context(), cluster)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// sameReleaseTargetRow compares the times as instants. The == operator also
// compares their locations.
func sameReleaseTargetRow(a, b ClusterReleaseTargetRow) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return false
	}
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	return a == b
}

// A save from an older read changes nothing, whichever value another writer
// changed, and even when that writer kept updated_at.
func TestReleaseTargetConditionalSave_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := t.Context()
	queries := New(db)

	cluster := releaseTargetCluster(t, db, "release-target-values")
	created, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v1.0.0", false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if read := readReleaseTarget(t, db, cluster); !sameReleaseTargetRow(read, created) {
		t.Fatalf("read %+v, want the created %+v", read, created)
	}
	if _, createErr := queries.SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v2.0.0", true), nil); !errors.Is(createErr, sql.ErrNoRows) {
		t.Errorf("create over an existing target: %v, want sql.ErrNoRows", createErr)
	}
	if read := readReleaseTarget(t, db, cluster); !sameReleaseTargetRow(read, created) {
		t.Errorf("a refused create changed %+v to %+v", created, read)
	}

	// The first four changes keep updated_at, and the last changes nothing else.
	for _, change := range []string{
		"channel = 'rc'",
		"target_version = NULL",
		"paused = NOT paused",
		"rollout_plan = '{\"max_failed\": 2}'::jsonb",
		"updated_at = NOW() - INTERVAL '1 hour'",
	} {
		read := readReleaseTarget(t, db, cluster)
		if _, err := db.ExecContext(ctx, `UPDATE quartermaster.cluster_release_targets SET `+change+` WHERE cluster_id = $1`, cluster); err != nil {
			t.Fatal(err)
		}
		changed := readReleaseTarget(t, db, cluster)
		if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v9.0.0", true), &read); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("save after %q: %v, want sql.ErrNoRows", change, err)
		}
		if after := readReleaseTarget(t, db, cluster); !sameReleaseTargetRow(after, changed) {
			t.Errorf("save after %q changed %+v to %+v", change, changed, after)
		}
		if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v1.0.0", false), &changed); err != nil {
			t.Fatalf("save from the current target after %q: %v", change, err)
		}
	}

	read := readReleaseTarget(t, db, cluster)
	if _, err := db.ExecContext(ctx, `DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id = $1`, cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v2.0.0", true), &read); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("save over a removed target: %v, want sql.ErrNoRows", err)
	}
}

func TestReleaseTargetUpdatedAtAdvances_RealPG(t *testing.T) {
	verifyReleaseTargetUpdatedAtAdvances(t, startQuartermasterQueryCatalogRealPG(t))
}

func TestReleaseTargetUpdatedAtAdvances_RealYugabyte(t *testing.T) {
	verifyReleaseTargetUpdatedAtAdvances(t, startQuartermasterQueryCatalogRealYugabyte(t))
}

// verifyReleaseTargetUpdatedAtAdvances checks that both writes take a later
// time than the stored one, also when NOW() is the same or earlier.
func verifyReleaseTargetUpdatedAtAdvances(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	writes := []struct {
		name string
		run  func(*Queries, string, ClusterReleaseTargetRow) (ClusterReleaseTargetRow, error)
	}{
		{"unconditional", func(q *Queries, cluster string, _ ClusterReleaseTargetRow) (ClusterReleaseTargetRow, error) {
			return q.UpsertClusterReleaseTarget(ctx, releaseTargetParams(cluster, "v1.0.0", false))
		}},
		{"conditional", func(q *Queries, cluster string, read ClusterReleaseTargetRow) (ClusterReleaseTargetRow, error) {
			return q.SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v1.0.0", false), &read)
		}},
	}
	for _, write := range writes {
		t.Run(write.name, func(t *testing.T) {
			cluster := releaseTargetCluster(t, db, "release-target-time-"+write.name)
			if _, err := New(db).SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v1.0.0", false), nil); err != nil {
				t.Fatal(err)
			}

			// NOW() has one value in a transaction, so the second write sees the
			// same NOW() as the first. Both keep every other value.
			var first, second ClusterReleaseTargetRow
			if err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
				queries := New(tx)
				read, err := queries.GetClusterReleaseTarget(ctx, cluster)
				if err != nil {
					return err
				}
				if first, err = write.run(queries, cluster, read); err != nil {
					return err
				}
				second, err = write.run(queries, cluster, first)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if got := second.UpdatedAt.Sub(first.UpdatedAt); got != time.Microsecond {
				t.Errorf("updated_at moved by %s in one transaction, want 1µs", got)
			}
			if _, err := New(db).SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v9.0.0", true), &first); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("save from the first of two close writes: %v, want sql.ErrNoRows", err)
			}

			if _, err := db.ExecContext(ctx, `UPDATE quartermaster.cluster_release_targets SET updated_at = NOW() + INTERVAL '1 hour' WHERE cluster_id = $1`, cluster); err != nil {
				t.Fatal(err)
			}
			ahead := readReleaseTarget(t, db, cluster)
			saved, err := write.run(New(db), cluster, ahead)
			if err != nil {
				t.Fatal(err)
			}
			if got := saved.UpdatedAt.Sub(ahead.UpdatedAt); got != time.Microsecond {
				t.Errorf("updated_at moved by %s from a stored time after NOW(), want 1µs", got)
			}
		})
	}
}

func TestReleaseTargetConcurrentSaves_RealPG(t *testing.T) {
	verifyReleaseTargetConcurrentSaves(t, startQuartermasterQueryCatalogRealPG(t))
}

func TestReleaseTargetConcurrentSaves_RealYugabyte(t *testing.T) {
	verifyReleaseTargetConcurrentSaves(t, startQuartermasterQueryCatalogRealYugabyte(t))
}

// verifyReleaseTargetConcurrentSaves makes a first change in an open
// transaction, and starts the second one on another connection before the
// first one commits. Versions are v1.0.0 before, v2.0.0 by the first change
// and v3.0.0 by the second.
func verifyReleaseTargetConcurrentSaves(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	type change func(q DBTX, cluster string, read *ClusterReleaseTargetRow) error
	// The database work of a conditional save by a service.
	save := func(version string) change {
		return func(q DBTX, cluster string, read *ClusterReleaseTargetRow) error {
			_, err := New(q).SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, version, true), read)
			return err
		}
	}
	// The database work of a conditional save by the cluster's owner.
	ownerSave := func(version string) change {
		return func(q DBTX, cluster string, read *ClusterReleaseTargetRow) error {
			owned, err := New(q).LockClusterOwnedBy(ctx, cluster, releaseTargetOwner)
			if err != nil {
				return err
			}
			if !owned {
				return errReleaseTargetOwnerChanged
			}
			return save(version)(q, cluster, read)
		}
	}
	// The statement of a Quartermaster without the conditional save.
	oldWrite := func(version string) change {
		return func(q DBTX, cluster string, _ *ClusterReleaseTargetRow) error {
			_, err := q.ExecContext(ctx, `
				INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused, updated_at)
				VALUES ($1, 'stable', $2, '{}'::jsonb, false, NOW())
				ON CONFLICT (cluster_id) DO UPDATE SET
					channel = EXCLUDED.channel, target_version = EXCLUDED.target_version,
					rollout_plan = EXCLUDED.rollout_plan, paused = EXCLUDED.paused, updated_at = NOW()`, cluster, version)
			return err
		}
	}
	transfer := func(q DBTX, cluster string, _ *ClusterReleaseTargetRow) error {
		_, err := q.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET owner_tenant_id = $2::uuid WHERE cluster_id = $1`,
			cluster, releaseTargetNext)
		return err
	}
	for _, tc := range []struct {
		name          string
		existing      bool
		first, second change
		want          error
		version       string
		paused        bool
		owner         string
	}{
		{"two creates", false, save("v2.0.0"), save("v3.0.0"), sql.ErrNoRows, "v2.0.0", true, releaseTargetOwner},
		{"two saves from one read", true, save("v2.0.0"), save("v3.0.0"), sql.ErrNoRows, "v2.0.0", true, releaseTargetOwner},
		{"a create after an unconditional one", false, oldWrite("v2.0.0"), save("v3.0.0"), sql.ErrNoRows, "v2.0.0", false, releaseTargetOwner},
		{"a save after an unconditional one", true, oldWrite("v2.0.0"), save("v3.0.0"), sql.ErrNoRows, "v2.0.0", false, releaseTargetOwner},
		// Not prevented: the unconditional write replaces and unpauses the
		// target that was just saved.
		{"an unconditional write after a save", true, save("v2.0.0"), oldWrite("v3.0.0"), nil, "v3.0.0", false, releaseTargetOwner},
		{"an owner's save after a transfer", true, transfer, ownerSave("v3.0.0"), errReleaseTargetOwnerChanged, "v1.0.0", false, releaseTargetNext},
		{"a transfer after an owner's save", true, ownerSave("v2.0.0"), transfer, nil, "v2.0.0", true, releaseTargetNext},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := releaseTargetCluster(t, db, fmt.Sprintf("release-target-%d", time.Now().UnixNano()))
			var read *ClusterReleaseTargetRow
			if tc.existing {
				created, err := New(db).SaveClusterReleaseTargetIfUnchanged(ctx, releaseTargetParams(cluster, "v1.0.0", false), nil)
				if err != nil {
					t.Fatal(err)
				}
				read = &created
			}

			first, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer first.Rollback() //nolint:errcheck
			if firstErr := tc.first(first, cluster, read); firstErr != nil {
				t.Fatal(firstErr)
			}
			done := make(chan error, 1)
			go func() {
				done <- database.WithRetryablePostgresTx(context.WithoutCancel(ctx), db, nil, func(tx *sql.Tx) error {
					return tc.second(tx, cluster, read)
				})
			}()
			early := false
			var second error
			select {
			case second = <-done:
				early = true
			case <-time.After(time.Second):
			}
			if commitErr := first.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			if !early {
				second = <-done
			}
			if early || !errors.Is(second, tc.want) {
				t.Errorf("second change = %v (before commit: %v), want %v after commit", second, early, tc.want)
			}
			if after := readReleaseTarget(t, db, cluster); after.TargetVersion != tc.version || after.Paused != tc.paused {
				t.Errorf("target = %+v, want %s paused=%t", after, tc.version, tc.paused)
			}
			var owner string
			if err := db.QueryRowContext(ctx, `SELECT owner_tenant_id::text FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1`, cluster).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			if owner != tc.owner {
				t.Errorf("owner = %s, want %s", owner, tc.owner)
			}
		})
	}
}
