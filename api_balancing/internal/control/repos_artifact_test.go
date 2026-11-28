package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

func setupRepoTest(t *testing.T) (*artifactRepositoryDB, sqlmock.Sqlmock) {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prevDB := db
	db = mockDB
	t.Cleanup(func() {
		db = prevDB
		mockDB.Close()
	})
	return &artifactRepositoryDB{}, mock
}

func TestUpsertArtifacts_EmptyNoop(t *testing.T) {
	repo, _ := setupRepoTest(t)
	err := repo.UpsertArtifacts(context.Background(), "node-1", nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpsertArtifacts_NilDB(t *testing.T) {
	prevDB := db
	db = nil
	defer func() { db = prevDB }()

	repo := &artifactRepositoryDB{}
	err := repo.UpsertArtifacts(context.Background(), "node-1", []state.ArtifactRecord{{ArtifactHash: "h1"}})
	if !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("expected ErrConnDone, got %v", err)
	}
}

func TestUpsertArtifacts_InsertsWithFKGuard(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	expectUnchangedCopyRefresh(mock)
	// Prior read locks the row and drives transition detection (not present yet).
	expectReportPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-1", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-1", "node-1").
		WillReturnError(sql.ErrNoRows)
	// INSERT with WHERE EXISTS FK guard, RETURNING the inserted flag + row role/completeness.
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes.*WHERE EXISTS.*SELECT 1 FROM foghorn.artifacts.*RETURNING").
		WithArgs("hash-1", "node-1", "/data/clip.mp4", int64(1024), int64(0), int64(0), int64(0), int64(0), int64(0), "cache", false).
		WillReturnRows(sqlmock.NewRows([]string{"role", "is_complete"}).AddRow("cache", false))
	// Newly present → durable GAINED in the same transaction.
	expectNodeCopyOutbox(mock, "hash-1")
	// Mark stale (no rows orphaned → no LOST).
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}))
	mock.ExpectCommit()
	expectReportStats(mock)

	err := repo.UpsertArtifacts(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-1", FilePath: "/data/clip.mp4", SizeBytes: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUpsertArtifacts_UnknownFileDoesNotPoisonInventory(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	expectUnchangedCopyRefresh(mock)
	mock.ExpectQuery("SELECT artifact_hash FROM foghorn.artifacts WHERE artifact_hash = \\$1 FOR KEY SHARE").
		WithArgs("hash-0").WillReturnError(sql.ErrNoRows)
	// Prior read locks the row and drives transition detection (not present yet).
	expectReportPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-1", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-1", "node-1").
		WillReturnError(sql.ErrNoRows)
	// INSERT with WHERE EXISTS FK guard, RETURNING the inserted flag + row role/completeness.
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes.*WHERE EXISTS.*SELECT 1 FROM foghorn.artifacts.*RETURNING").
		WithArgs("hash-1", "node-1", "/data/clip.mp4", int64(1024), int64(0), int64(0), int64(0), int64(0), int64(0), "cache", false).
		WillReturnRows(sqlmock.NewRows([]string{"role", "is_complete"}).AddRow("cache", false))
	// Newly present → durable GAINED in the same transaction.
	expectNodeCopyOutbox(mock, "hash-1")
	// Mark stale (no rows orphaned → no LOST).
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}))
	mock.ExpectCommit()
	expectReportStats(mock)

	result, err := repo.WriteNodeInventory(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-0", FilePath: "/data/unknown.mp4"},
		{ArtifactHash: "hash-1", FilePath: "/data/clip.mp4", SizeBytes: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Present != 1 || result.Stale || len(result.Missing) != 1 || result.Missing[0] != "hash-0" {
		t.Fatalf("write result = %+v, want one present copy and hash-0 missing (the unknown file has no artifact row)", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUpsertArtifacts_RetriesDeadlock(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes AS an SET.*RETURNING an.artifact_hash").
		WillReturnError(&pq.Error{Code: "40P01", Message: "deadlock detected"})
	mock.ExpectRollback()

	mock.ExpectBegin()
	expectUnchangedCopyRefresh(mock)
	expectReportPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-1", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-1", "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes.*WHERE EXISTS.*SELECT 1 FROM foghorn.artifacts.*RETURNING").
		WithArgs("hash-1", "node-1", "", int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), "cache", false).
		WillReturnRows(sqlmock.NewRows([]string{"role", "is_complete"}).AddRow("cache", false))
	expectNodeCopyOutbox(mock, "hash-1")
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}))
	mock.ExpectCommit()
	expectReportStats(mock)

	err := repo.UpsertArtifacts(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUpsertArtifacts_RollbackOnError(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	expectUnchangedCopyRefresh(mock)
	expectReportPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-1", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-1", "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes").
		WithArgs("hash-1", "node-1", "", int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), "cache", false).
		WillReturnError(fmt.Errorf("FK violation"))
	mock.ExpectRollback()

	err := repo.UpsertArtifacts(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-1"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A whole inventory write refreshes the copies that already exist unchanged in one statement and sends only the
// others through the per-copy transition path.
func TestWriteNodeInventory_UnchangedCopiesSkipThePerCopyPath(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO foghorn.node_artifact_report_watermark").
		WithArgs("node-1", int64(5), int64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"connection_fence"}).AddRow(int64(5)))
	expectUnchangedCopyRefresh(mock, "hash-a")
	// Only hash-b, which is new on the node, takes the per-copy path and emits GAINED.
	expectReportPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-b", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-b", "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes.*WHERE EXISTS.*RETURNING").
		WillReturnRows(sqlmock.NewRows([]string{"role", "is_complete"}).AddRow("cache", false))
	expectNodeCopyOutbox(mock, "hash-b")
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}))
	mock.ExpectCommit()
	expectReportStats(mock)

	result, err := repo.WriteNodeInventory(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-a", ReportConnectionFence: 5, ReportSeq: 4},
		{ArtifactHash: "hash-b", ReportConnectionFence: 5, ReportSeq: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Present != 2 || len(result.Missing) != 0 {
		t.Fatalf("write result = %+v, want both copies present", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An unchanged snapshot refreshes presence in one short transaction: the watermark advances, one UPDATE
// refreshes the asserted copies, and the node's stale sweep runs; reported in-progress artifacts are touched
// after the commit.
func TestRefreshNodeArtifactPresence_RefreshesWithoutRewritingCopies(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO foghorn.node_artifact_report_watermark").
		WithArgs("node-1", int64(5), int64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"connection_fence"}).AddRow(int64(5)))
	mock.ExpectExec("UPDATE foghorn.artifact_nodes AS an SET.*last_seen_at = NOW\\(\\)").
		WithArgs(int64(90000), "node-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*last_seen_at < NOW\\(\\).*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}))
	mock.ExpectCommit()
	expectInProgressTouch(mock)

	result, err := repo.RefreshNodeArtifactPresence(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-b", ReportConnectionFence: 5, ReportSeq: 9, ReportedAtMs: 90000},
		{ArtifactHash: "hash-a", ReportConnectionFence: 5, ReportSeq: 9, ReportedAtMs: 90000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Present != 2 || result.Stale {
		t.Fatalf("refresh result = %+v, want two present copies", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A refresh that loses the (fence, seq) compare-and-set changes nothing and reports itself stale.
func TestRefreshNodeArtifactPresence_StaleReportChangesNothing(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO foghorn.node_artifact_report_watermark").
		WithArgs("node-1", int64(5), int64(9)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	result, err := repo.RefreshNodeArtifactPresence(context.Background(), "node-1", []state.ArtifactRecord{
		{ArtifactHash: "hash-a", ReportConnectionFence: 5, ReportSeq: 9, ReportedAtMs: 90000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Stale {
		t.Fatalf("refresh result = %+v, want stale", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetSyncStatus_Updates(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectExec("UPDATE foghorn.artifacts.*SET sync_status.*s3_url.*WHERE artifact_hash").
		WithArgs("hash-1", "s3://bucket/key").
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := repo.SetSyncStatus(context.Background(), "hash-1", "synced", "s3://bucket/key")
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An empty s3URL must PRESERVE the stored value (COALESCE), never clear durable attribution.
func TestSetSyncStatus_EmptyURLPreservesExisting(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectExec(`UPDATE foghorn.artifacts.*SET sync_status = 'synced',\s+s3_url = COALESCE\(NULLIF\(\$2::text, ''\), s3_url\)`).
		WithArgs("hash-1", "").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.SetSyncStatus(context.Background(), "hash-1", "synced", ""); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetSyncStatus_NilDB(t *testing.T) {
	prevDB := db
	db = nil
	defer func() { db = prevDB }()

	repo := &artifactRepositoryDB{}
	err := repo.SetSyncStatus(context.Background(), "hash", "synced", "")
	if !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("expected ErrConnDone, got %v", err)
	}
}

func TestAddCachedNode(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	expectPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-1", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-1", "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes.*ON CONFLICT.*DO UPDATE.*RETURNING").
		WithArgs("hash-1", "node-1", "", int64(0), int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"size_bytes"}).AddRow(nil))
	expectNodeCopyOutbox(mock, "hash-1")
	mock.ExpectCommit()

	err := repo.AddCachedNode(context.Background(), "hash-1", "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAddCachedNodeWithPath(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	expectPlacementParentLock(mock)
	expectArtifactDeletionWatermarkLock(mock, "hash-1", 0)
	mock.ExpectQuery("SELECT role, is_orphaned, is_complete FROM foghorn.artifact_nodes.*FOR UPDATE").
		WithArgs("hash-1", "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("INSERT INTO foghorn.artifact_nodes.*file_path.*size_bytes.*RETURNING").
		WithArgs("hash-1", "node-1", "/data/clip.mp4", int64(2048), int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"size_bytes"}).AddRow(int64(2048)))
	expectNodeCopyOutbox(mock, "hash-1")
	mock.ExpectCommit()

	err := repo.AddCachedNodeWithPath(context.Background(), "hash-1", "node-1", "/data/clip.mp4", 2048)
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A STALE whole-node orphan must be dropped: the atomic (connection_fence, seq) CAS finds a newer
// pair already stored (RETURNING no row), so the delayed report from a superseded connection can't
// orphan copies a newer report restored.
func TestMarkNodeArtifactsOrphaned_StaleReportRejected(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	// CAS: (fence 5, seq 90) loses to the stored pair → no row.
	mock.ExpectQuery(`INSERT INTO foghorn.node_artifact_report_watermark AS w .* ON CONFLICT .* WHERE \(w.connection_fence, w.seq\) < \(EXCLUDED.connection_fence, EXCLUDED.seq\)\s+RETURNING connection_fence`).
		WithArgs("node-1", int64(5), int64(90)).
		WillReturnError(sql.ErrNoRows)
	// No orphan UPDATE — the stale report is dropped and the tx rolls back.
	mock.ExpectRollback()

	if err := repo.MarkNodeArtifactsOrphaned(context.Background(), "node-1", 0, 5, 90); err != nil {
		t.Fatalf("stale report must be a no-op, got: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A FRESH orphan ((fence, seq) that beats the stored pair) applies via the CAS and proceeds.
func TestMarkNodeArtifactsOrphaned_FreshReportAppliesAndAdvancesWatermark(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	// CAS applies (RETURNING the fence).
	mock.ExpectQuery(`INSERT INTO foghorn.node_artifact_report_watermark AS w .* ON CONFLICT .* WHERE \(w.connection_fence, w.seq\) < \(EXCLUDED.connection_fence, EXCLUDED.seq\)\s+RETURNING connection_fence`).
		WithArgs("node-1", int64(8), int64(90)).
		WillReturnRows(sqlmock.NewRows([]string{"connection_fence"}).AddRow(int64(8)))
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*WHERE node_id.*AND is_orphaned = false.*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}).AddRow("hash-1", "cache"))
	expectNodeCopyLostOutbox(mock, "hash-1")
	mock.ExpectCommit()

	if err := repo.MarkNodeArtifactsOrphaned(context.Background(), "node-1", 0, 8, 90); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMarkNodeArtifactsOrphaned(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifact_nodes.*SET is_orphaned = true.*WHERE node_id.*AND is_orphaned = false.*RETURNING artifact_hash, role").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "role"}).AddRow("hash-1", "cache"))
	// Each orphaned copy emits a durable LOST (last_emitted_version reset to 0).
	expectNodeCopyLostOutbox(mock, "hash-1")
	mock.ExpectCommit()

	err := repo.MarkNodeArtifactsOrphaned(context.Background(), "node-1", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMarkNodeArtifactsOrphaned_NilDB(t *testing.T) {
	prevDB := db
	db = nil
	defer func() { db = prevDB }()

	repo := &artifactRepositoryDB{}
	err := repo.MarkNodeArtifactsOrphaned(context.Background(), "node-1", 0, 0, 0)
	if !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("expected ErrConnDone, got %v", err)
	}
}

func TestAllocateNodeControlFenceRetriesSerializationFailure(t *testing.T) {
	_, mock := setupRepoTest(t)
	mock.ExpectQuery("INSERT INTO foghorn.node_control_fence_counter").
		WithArgs("node-1").
		WillReturnError(&pq.Error{Code: "40001", Message: "restart read required"})
	mock.ExpectQuery("INSERT INTO foghorn.node_control_fence_counter").
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(int64(4503599627370497)))

	fence, err := AllocateNodeControlFence(context.Background(), "node-1")
	if err != nil || fence != 4503599627370497 {
		t.Fatalf("AllocateNodeControlFence fence=%d err=%v", fence, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIsSynced(t *testing.T) {
	repo, mock := setupRepoTest(t)

	mock.ExpectQuery("SELECT EXISTS.*FROM foghorn.artifacts.*sync_status = 'synced'").
		WithArgs("hash-1").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))

	synced, err := repo.IsSynced(context.Background(), "hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if !synced {
		t.Fatal("expected synced=true")
	}
}
