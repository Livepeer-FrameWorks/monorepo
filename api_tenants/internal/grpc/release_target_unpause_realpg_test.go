//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	unpauseOwner = "22222222-2222-4222-8222-000000000201"
	unpauseNext  = "22222222-2222-4222-8222-000000000202"
	// A float64 cannot hold this number.
	unpausePlan = `{"batch_size": 12345678901234567890}`
)

func TestUnpauseOneClusterAtATime_RealPG(t *testing.T) {
	verifyUnpauseOneClusterAtATime(t, openQuartermasterRealPG(t, "fw-unpause-release-target"))
}

func TestUnpauseOneClusterAtATime_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_unpause_release_target", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyUnpauseOneClusterAtATime(t, db)
}

type unpauseFixture struct {
	db     *sql.DB
	server *QuartermasterServer
	seq    int
}

func (f *unpauseFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// clusters creates an EU and a US cluster, owned by unpauseOwner, with paused
// targets on one release.
func (f *unpauseFixture) clusters(t *testing.T) (eu, us string) {
	t.Helper()
	f.seq++
	eu, us = fmt.Sprintf("unpause-%d-eu", f.seq), fmt.Sprintf("unpause-%d-us", f.seq)
	for _, cluster := range []string{eu, us} {
		f.exec(t, `INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id)
			VALUES ($1, $1, 'edge', 'unpause.example', $2::uuid)`, cluster, unpauseOwner)
		f.exec(t, `INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
			VALUES ($1, 'stable', 'v1.0.0', $2::jsonb, true)`, cluster, unpausePlan)
	}
	return eu, us
}

func (f *unpauseFixture) read(t *testing.T, cluster string) quartermasterdb.ClusterReleaseTargetRow {
	t.Helper()
	row, err := quartermasterdb.New(f.db).GetClusterReleaseTarget(t.Context(), cluster)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// request unpauses cluster from a read of all clusters.
func (f *unpauseFixture) request(t *testing.T, cluster string, checked []string, all ...string) *quartermasterpb.SetClusterReleaseTargetRequest {
	t.Helper()
	unpause := &quartermasterpb.UnpauseClusterReleaseTarget{ClusterId: cluster, CheckedClusterIds: checked}
	for _, id := range all {
		unpause.Expected = append(unpause.Expected, releaseTargetProto(f.read(t, id)))
	}
	return &quartermasterpb.SetClusterReleaseTargetRequest{Unpause: unpause}
}

func (f *unpauseFixture) send(ctx context.Context, req *quartermasterpb.SetClusterReleaseTargetRequest) error {
	_, err := f.server.SetClusterReleaseTarget(ctx, req)
	return err
}

// state shows which targets are unpaused, and fails if anything else changed.
func (f *unpauseFixture) state(t *testing.T, clusters ...string) (unpaused []string) {
	t.Helper()
	for _, cluster := range clusters {
		row := f.read(t, cluster)
		if row.Channel != "stable" || row.TargetVersion != "v1.0.0" || row.RolloutPlanJSON != unpausePlan {
			t.Errorf("target changed to %+v", row)
		}
		if !row.Paused {
			unpaused = append(unpaused, cluster)
		}
	}
	return unpaused
}

// during runs change in an open transaction, starts call on another connection
// while it is uncommitted, and commits it. It fails if call did not wait.
func (f *unpauseFixture) during(t *testing.T, change func(*sql.Tx) error, call func() error) error {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err = change(tx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	early := false
	var result error
	select {
	case result = <-done:
		early = true
	case <-time.After(time.Second):
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if early {
		t.Errorf("the second change returned %v before the first one was committed", result)
		return result
	}
	return <-done
}

// unpauseInTx does the database work of one unpause request.
func unpauseInTx(ctx context.Context, tx *sql.Tx, cluster string, rows ...quartermasterdb.ClusterReleaseTargetRow) error {
	queries := quartermasterdb.New(tx)
	for _, row := range rows {
		if err := queries.LockClusterReleaseTargetIfUnchanged(ctx, row); err != nil {
			return err
		}
	}
	_, err := queries.UnpauseLockedClusterReleaseTarget(ctx, cluster)
	return err
}

func verifyUnpauseOneClusterAtATime(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	f := &unpauseFixture{db: db, server: NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, nil)}
	for i, tenant := range []string{unpauseOwner, unpauseNext} {
		f.exec(t, `INSERT INTO quartermaster.tenants (id, name, subdomain) VALUES ($1::uuid, $2, $2)`, tenant, fmt.Sprintf("unpause-%d", i))
	}
	service := serviceCtx()
	owner := consentActor(unpauseOwner, "owner", "owner")
	refused := func(t *testing.T, err error, want codes.Code) {
		t.Helper()
		if status.Code(err) != want {
			t.Errorf("%v, want %v", err, want)
		}
	}

	// Two operators read both targets, and then each unpauses another cluster.
	for _, first := range []string{"eu", "us"} {
		t.Run(first+" is unpaused first", func(t *testing.T) {
			eu, us := f.clusters(t)
			one, two := eu, us
			if first == "us" {
				one, two = us, eu
			}
			euRow, usRow := f.read(t, eu), f.read(t, us)
			second := f.request(t, two, nil, us, eu)
			err := f.during(t, func(tx *sql.Tx) error { return unpauseInTx(ctx, tx, one, euRow, usRow) },
				func() error { return f.send(service, second) })
			refused(t, err, codes.FailedPrecondition)
			if unpaused := f.state(t, eu, us); len(unpaused) != 1 || unpaused[0] != one {
				t.Errorf("unpaused = %v, want only %s", unpaused, one)
			}
		})
	}

	t.Run("both at the same moment", func(t *testing.T) {
		for range 20 {
			eu, us := f.clusters(t)
			requests := []*quartermasterpb.SetClusterReleaseTargetRequest{f.request(t, eu, nil, eu, us), f.request(t, us, nil, us, eu)}
			start, errs := make(chan struct{}), make([]error, len(requests))
			var wg sync.WaitGroup
			for i, req := range requests {
				wg.Go(func() {
					<-start
					errs[i] = f.send(service, req)
				})
			}
			close(start)
			wg.Wait()
			succeeded := 0
			for _, err := range errs {
				if err == nil {
					succeeded++
				} else {
					refused(t, err, codes.FailedPrecondition)
				}
			}
			if unpaused := f.state(t, eu, us); succeeded != 1 || len(unpaused) != 1 {
				t.Fatalf("%d requests succeeded and %v are unpaused, want one: %v", succeeded, unpaused, errs)
			}
		}
	})

	// The second cluster needs a new read and the first one's name. A repeated
	// request, as after a lost reply, changes nothing and does not succeed.
	t.Run("one after the other", func(t *testing.T) {
		eu, us := f.clusters(t)
		usBefore, euBefore := f.read(t, us), f.read(t, eu)
		first := f.request(t, eu, nil, eu, us)
		if err := f.send(service, first); err != nil {
			t.Fatal(err)
		}
		if after := f.read(t, eu); !after.UpdatedAt.After(euBefore.UpdatedAt) {
			t.Errorf("updated_at went from %s to %s, want later", euBefore.UpdatedAt, after.UpdatedAt)
		}
		if after := f.read(t, us); !after.UpdatedAt.Equal(usBefore.UpdatedAt) {
			t.Errorf("unpausing %s changed the update time of %s", eu, us)
		}
		refused(t, f.send(service, first), codes.FailedPrecondition)
		refused(t, f.send(service, f.request(t, us, nil, eu, us)), codes.FailedPrecondition)
		if unpaused := f.state(t, eu, us); len(unpaused) != 1 {
			t.Fatalf("unpaused = %v, want only %s", unpaused, eu)
		}
		if err := f.send(service, f.request(t, us, []string{eu}, eu, us)); err != nil {
			t.Errorf("unpause of %s after %s was checked: %v", us, eu, err)
		}
	})

	t.Run("missing and changed targets", func(t *testing.T) {
		for _, change := range []string{
			`DELETE FROM quartermaster.cluster_release_targets WHERE cluster_id = $1`,
			`UPDATE quartermaster.cluster_release_targets SET paused = false WHERE cluster_id = $1`,
			`UPDATE quartermaster.cluster_release_targets SET target_version = 'v2.0.0' WHERE cluster_id = $1`,
			`UPDATE quartermaster.cluster_release_targets SET updated_at = updated_at + INTERVAL '1 microsecond' WHERE cluster_id = $1`,
		} {
			for _, changeOther := range []bool{false, true} {
				eu, us := f.clusters(t)
				req, changed, before := f.request(t, eu, nil, eu, us), eu, f.read(t, eu)
				if changeOther {
					changed = us
				}
				f.exec(t, change, changed)
				refused(t, f.send(service, req), codes.FailedPrecondition)
				if changeOther {
					if after := f.read(t, eu); !after.Paused || !after.UpdatedAt.Equal(before.UpdatedAt) {
						t.Errorf("a refused unpause changed %+v to %+v", before, after)
					}
				}
			}
		}
	})

	t.Run("ownership", func(t *testing.T) {
		transfer := func(cluster string) func(*sql.Tx) error {
			return func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET owner_tenant_id = $2::uuid WHERE cluster_id = $1`, cluster, unpauseNext)
				return err
			}
		}
		// Each cluster can be the one that changes owner, not only the one to unpause.
		for _, transferred := range []int{0, 1} {
			eu, us := f.clusters(t)
			req := f.request(t, eu, nil, eu, us)
			err := f.during(t, transfer([]string{eu, us}[transferred]), func() error { return f.send(owner, req) })
			refused(t, err, codes.FailedPrecondition)
			if unpaused := f.state(t, eu, us); len(unpaused) != 0 {
				t.Errorf("a former owner unpaused %v", unpaused)
			}
		}

		// The database work of an owner's request holds every cluster's owner.
		eu, us := f.clusters(t)
		euRow, usRow := f.read(t, eu), f.read(t, us)
		if err := f.during(t, func(tx *sql.Tx) error {
			for _, cluster := range []string{eu, us} {
				if err := requireClusterOwnerTx(ctx, tx, cluster, unpauseOwner); err != nil {
					return err
				}
			}
			return unpauseInTx(ctx, tx, eu, euRow, usRow)
		}, func() error {
			_, err := f.db.ExecContext(context.WithoutCancel(ctx), `UPDATE quartermaster.infrastructure_clusters SET owner_tenant_id = $2::uuid WHERE cluster_id = $1`, us, unpauseNext)
			return err
		}); err != nil {
			t.Errorf("transfer after the unpause: %v", err)
		}

		eu, us = f.clusters(t)
		f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET owner_tenant_id = $2::uuid WHERE cluster_id = $1`, us, unpauseNext)
		refused(t, f.send(owner, f.request(t, eu, nil, eu, us)), codes.PermissionDenied)
		if err := f.send(owner, f.request(t, eu, nil, eu)); err != nil {
			t.Errorf("owner's unpause of its only cluster: %v", err)
		}
		eu, us = f.clusters(t)
		if err := f.send(owner, f.request(t, eu, nil, eu, us)); err != nil {
			t.Errorf("owner's unpause: %v", err)
		}
	})

	// The other transaction locks the targets in the opposite order, so one of
	// the two must be replayed or refused. No change can be partial.
	t.Run("deadlock", func(t *testing.T) {
		eu, us := f.clusters(t)
		req := f.request(t, eu, nil, eu, us)
		euRow, usRow := f.read(t, eu), f.read(t, us)
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		other, err := db.BeginTx(bounded, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback() //nolint:errcheck
		if err = quartermasterdb.New(other).LockClusterReleaseTargetIfUnchanged(bounded, usRow); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- f.send(service, req) }()
		time.Sleep(time.Second)
		otherErr := quartermasterdb.New(other).LockClusterReleaseTargetIfUnchanged(bounded, euRow)
		if err = other.Rollback(); err != nil {
			t.Logf("end the other transaction: %v", err)
		}
		select {
		case err = <-done:
		case <-bounded.Done():
			t.Fatal("the unpause did not end")
		}
		// The other transaction changes nothing, so the replay can succeed.
		if err != nil {
			refused(t, err, codes.FailedPrecondition)
		}
		if unpaused := f.state(t, eu, us); (err == nil) != (len(unpaused) == 1) || len(unpaused) == 1 && unpaused[0] != eu {
			t.Errorf("unpause = %v with %v unpaused", err, unpaused)
		}
		t.Logf("unpause = %v, other transaction = %v", err, otherErr)
	})

	t.Run("normal saves", func(t *testing.T) {
		save := func(cluster string) func(*sql.Tx) error {
			return func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused, updated_at)
					VALUES ($1, 'stable', 'v1.0.0', $2::jsonb, false, NOW())
					ON CONFLICT (cluster_id) DO UPDATE SET paused = EXCLUDED.paused, updated_at = NOW()`, cluster, unpausePlan)
				return err
			}
		}
		eu, us := f.clusters(t)
		req := f.request(t, eu, nil, eu, us)
		refused(t, f.during(t, save(us), func() error { return f.send(service, req) }), codes.FailedPrecondition)
		if unpaused := f.state(t, eu, us); len(unpaused) != 1 || unpaused[0] != us {
			t.Errorf("unpaused = %v, want only the normal save's %s", unpaused, us)
		}

		// Not prevented: a normal save after an unpause unpauses a second cluster.
		eu, us = f.clusters(t)
		euRow, usRow := f.read(t, eu), f.read(t, us)
		if err := f.during(t, func(tx *sql.Tx) error { return unpauseInTx(ctx, tx, eu, euRow, usRow) }, func() error {
			tx, err := db.BeginTx(context.WithoutCancel(ctx), nil)
			if err != nil {
				return err
			}
			defer tx.Rollback() //nolint:errcheck
			if err := save(us)(tx); err != nil {
				return err
			}
			return tx.Commit()
		}); err != nil {
			t.Errorf("normal save: %v", err)
		}
		if unpaused := f.state(t, eu, us); len(unpaused) != 2 {
			t.Errorf("unpaused = %v, want both, which nothing prevents", unpaused)
		}
	})
}
