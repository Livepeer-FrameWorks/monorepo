package control

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Storage authority: the durable destination is the artifact's origin cluster, and only that cluster's nodes may
// upload into it. The node's cluster is its authenticated binding; a node elsewhere never obtains a PUT.
func TestAuthorizeStorageReplication(t *testing.T) {
	cases := []struct {
		name                       string
		nodeCluster, originCluster string
		want                       bool
	}{
		{"origin-cluster node stores into its origin", "platform-eu", "platform-eu", true},
		{"node in another cell denied", "platform-us", "platform-eu", false},
		{"unresolved node fails closed", "", "platform-eu", false},
		{"unknown origin fails closed", "platform-eu", "", false},
		{"both empty fails closed", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authorizeStorageReplication(tc.nodeCluster, tc.originCluster); got != tc.want {
				t.Fatalf("authorizeStorageReplication(node=%q, origin=%q) = %v, want %v", tc.nodeCluster, tc.originCluster, got, tc.want)
			}
		})
	}
}

// A freeze claim must fail closed when the identity is incomplete (no tenant): permission can never be
// granted without an attempt scoped to a tenant, and no UPDATE must be issued.
func TestClaimFreezeAttempt_DeniesIncompleteIdentity(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	for _, tc := range []struct{ tenant, req, node string }{
		{"", "req-1", "node-1"},
		{"tenant-1", "", "node-1"},
		{"tenant-1", "req-1", ""},
	} {
		claimed, err := claimFreezeAttempt(context.Background(), "hash-1", tc.req, tc.node, tc.tenant, "", "key-1")
		if err != nil || claimed {
			t.Fatalf("expected deny (claimed=false, err=nil) for %+v, got claimed=%v err=%v", tc, claimed, err)
		}
	}
	// No DB expectations were registered → asserts no UPDATE was attempted.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A freeze claim must also fail closed when no server-derived object key is bound: without the exact
// descriptor, completion could not promote the same object, so the claim is denied and no UPDATE runs.
func TestClaimFreezeAttempt_DeniesMissingObjectKey(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	claimed, err := claimFreezeAttempt(context.Background(), "hash-1", "req-1", "node-1", "tenant-1", "", "")
	if err != nil || claimed {
		t.Fatalf("expected deny for empty object key, got claimed=%v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A claim is tenant-scoped and only fires for the explicit claimable states or the same request+node
// idempotent case. The predicate must carry the mandatory tenant match and NOT the old permissive
// "any non-in_progress" clause.
func TestClaimFreezeAttempt_TenantScopedClaimableStates(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	// The claim + its publication-ledger rows commit in one transaction.
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_object_key = \\$4.*tenant_id::text = \\$7.*status = 'ready'.*is_complete = true AND an.is_orphaned = false.*sync_status IN \\('pending', 'failed', 'synced'\\).*sync_status = 'in_progress'.*sync_request_id = \\$1.*sync_node_id = \\$2.*sync_object_key = \\$4.*storage_cluster_id IS NOT DISTINCT FROM NULLIF\\(\\$3::text, ''\\)").
		WithArgs("req-1", "node-1", "", "key-1", sqlmock.AnyArg(), "hash-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.freeze_publication_ledger").WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectCommit()

	claimed, err := claimFreezeAttempt(context.Background(), "hash-1", "req-1", "node-1", "tenant-1", "", "key-1")
	if err != nil || !claimed {
		t.Fatalf("expected claim to succeed, got claimed=%v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An unclaimable row (e.g. in_progress under a different request, or terminal lost_local) matches zero
// rows → deny.
func TestClaimFreezeAttempt_UnclaimableDenies(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	// Zero rows claimed → the transaction rolls back with no ledger rows.
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE foghorn.artifacts.*sync_status IN \\('pending', 'failed', 'synced'\\)").
		WithArgs("req-1", "node-1", "", "key-1", sqlmock.AnyArg(), "hash-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	claimed, err := claimFreezeAttempt(context.Background(), "hash-1", "req-1", "node-1", "tenant-1", "", "key-1")
	if err != nil || claimed {
		t.Fatalf("expected deny on 0 rows, got claimed=%v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A .dtsh attempt is claimable only on a synced, not-yet-dtsh-synced row of the right tenant,
// recording request+node, and its retry predicate reads dtsh_failure_count for backoff.
func TestClaimDtshAttempt_ClaimsOnSyncedRow(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	// One transaction: the CTE snapshots the previous attempt before the guarded UPDATE. A fresh claim (no
	// prior attempt) returns empty prev fields, so nothing is enqueued.
	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'in_progress'.*tenant_id::text = \\$4.*artifact_type IN \\('clip', 'vod'\\).*status = 'ready'.*sync_status = 'synced'.*COALESCE\\(a.dtsh_synced, false\\) = false OR \\$6::bigint > COALESCE\\(a.dtsh_version, -1\\).*a.sync_object_key, ''\\) = \\$5::text.*RETURNING").
		WithArgs("hash-d", "dtsh-req", "node-1", "tenant-1", "vod/t/hash-d/h.mkv.att-1", nil).
		WillReturnRows(sqlmock.NewRows([]string{"ok", "old_req"}).AddRow("", ""))
	mock.ExpectCommit()

	claimed, err := claimDtshAttempt(context.Background(), "hash-d", "dtsh-req", "node-1", "tenant-1", "vod/t/hash-d/h.mkv.att-1", sql.NullInt64{})
	if err != nil || !claimed {
		t.Fatalf("expected dtsh claim to succeed, got claimed=%v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A claim that names no media the index was built from fails closed without
// touching the DB.
func TestClaimDtshAttempt_NoMediaKeyFailsClosed(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	claimed, err := claimDtshAttempt(context.Background(), "hash-d", "dtsh-req", "node-1", "tenant-1", "", sql.NullInt64{})
	if err != nil || claimed {
		t.Fatalf("claimed=%v err=%v; want an index claim without its media refused", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A claim with no tenant fails closed without touching the DB.
func TestClaimDtshAttempt_DeniesEmptyTenant(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	claimed, err := claimDtshAttempt(context.Background(), "hash-d", "dtsh-req", "node-1", "", "vod/t/hash-d/h.mkv.att-1", sql.NullInt64{})
	if err != nil || claimed {
		t.Fatalf("expected deny on empty tenant, got claimed=%v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A failure that matches the persisted dtsh attempt is recorded (retryable) and reported handled, so
// the caller does NOT also run the main-upload failure guard.
func TestApplyDtshCompletionFailure_MatchesAttempt(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	// The DTSH failure settlement runs in a transaction: clear the attempt (RETURNING the descriptor), then
	// durably enqueue BOTH the .dtsh staging object (the node may have uploaded it despite reporting failure)
	// AND its versioned candidate (a completion may have promoted it before losing the CAS). The terminal-status
	// exclusion still applies so a late failure never writes onto a deleted/expired/aborted row.
	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*dtsh_sync_request_id = \\$3 AND dtsh_sync_node_id = \\$4.*status NOT IN \\('deleted', 'expired', 'aborted'\\).*tenant_id::text = \\$5.*RETURNING").
		WithArgs("boom", "hash-d", "dtsh-req", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}).AddRow("obj/hash-d"))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezeStagingKey("obj/hash-d.dtsh", "dtsh-req"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").
		WithArgs(FreezePublishDtshKey("obj/hash-d", "dtsh-req"), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if handled := applyDtshCompletionFailure(context.Background(), "hash-d", "node-1", "dtsh-req", "boom", "tenant-1", logging.NewLogger()); !handled {
		t.Fatal("expected dtsh failure to be handled")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A failure that is NOT a known dtsh attempt matches zero rows → not handled, so the main-upload guard
// takes over.
func TestApplyDtshCompletionFailure_NotADtshAttempt(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	// No matching dtsh attempt → the guarded UPDATE affects zero rows → RETURNING yields no row → rollback.
	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("boom", "hash-x", "main-req", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}))
	mock.ExpectRollback()

	if handled := applyDtshCompletionFailure(context.Background(), "hash-x", "node-1", "main-req", "boom", "tenant-1", logging.NewLogger()); handled {
		t.Fatal("expected a non-dtsh failure to be left for the main-upload guard")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Every DTSH mutation fails closed without a tenant: no DB statement is issued.
func TestDtshMutations_DenyEmptyTenant(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	if handled := applyDtshCompletionFailure(context.Background(), "hash-d", "node-1", "dtsh-req", "boom", "", logging.NewLogger()); handled {
		t.Fatal("empty-tenant dtsh failure must not be handled")
	}
	clearDtshAttempt(context.Background(), "hash-d", "dtsh-req", "node-1", "") // must be a no-op
	if claimed, err := claimDtshAttempt(context.Background(), "hash-d", "dtsh-req", "node-1", "", "vod/t/hash-d/h.mkv.att-1", sql.NullInt64{}); err != nil || claimed {
		t.Fatalf("empty-tenant claim must deny, got claimed=%v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
