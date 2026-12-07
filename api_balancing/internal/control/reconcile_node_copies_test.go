package control

import (
	"context"
	"fmt"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// Seeding never-announced copies costs the same statements for one copy as for a backlog: one transaction locks a
// batch of copies in one statement and announces them through the set-based node-copy statements. A copy per
// transaction cost about 8 round trips each, so a backlog of 1,000 took longer than the 5-minute pass interval.
func TestReconcileNodeCopiesSeedsABacklogInFixedStatements(t *testing.T) {
	for _, backlog := range []int{1, 50} {
		t.Run(fmt.Sprintf("%d copies", backlog), func(t *testing.T) {
			repo, mock := setupRepoTest(t)

			mock.ExpectBegin()
			mock.ExpectQuery("WITH stale AS.*UPDATE foghorn.artifact_nodes an SET is_orphaned = true").
				WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "node_id", "role"}))
			mock.ExpectCommit()

			locked := sqlmock.NewRows([]string{"artifact_hash", "node_id", "role", "is_complete", "size_bytes", "tenant_id"})
			versions := sqlmock.NewRows([]string{"artifact_hash", "node_id", "version"})
			for i := range backlog {
				hash, node := fmt.Sprintf("hash-%03d", i), fmt.Sprintf("node-%d", i%3)
				locked.AddRow(hash, node, "cache", true, int64(100), mockTenantUUID)
				versions.AddRow(hash, node, int64(i+1))
			}
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT an.artifact_hash, an.node_id, an.role.*FROM foghorn.artifact_nodes an.*JOIN foghorn.artifacts.*last_emitted_version = 0.*FOR UPDATE OF an SKIP LOCKED").
				WithArgs(int32(reconcileSeedBatch)).
				WillReturnRows(locked)
			mock.ExpectQuery("INSERT INTO foghorn.artifact_node_copy_version_counter").
				WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnRows(versions)
			mock.ExpectExec("UPDATE foghorn.artifact_nodes AS an SET last_emitted_version").
				WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(0, int64(backlog)))
			mock.ExpectExec("INSERT INTO foghorn.domain_event_outbox").
				WillReturnResult(sqlmock.NewResult(0, int64(backlog)))
			mock.ExpectExec("INSERT INTO foghorn.artifact_event_outbox").
				WillReturnResult(sqlmock.NewResult(0, int64(backlog)))
			mock.ExpectCommit()

			n, err := repo.ReconcileNodeCopies(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if n != backlog {
				t.Fatalf("emitted = %d, want %d", n, backlog)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
