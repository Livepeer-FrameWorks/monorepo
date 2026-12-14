package control

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// expectRefinalizeResultTx expects the finalize transaction of a chapter whose
// playback artifact is already 'ready': it is built again and the new version
// replaces the old one. Its completion writes only the lifecycle row, which
// carries the new size.
func expectRefinalizeResultTx(mock sqlmock.Sqlmock, chapterID, tenant string) {
	mock.ExpectBegin()
	expectChapterParentLock(mock, chapterID)
	mock.ExpectQuery(`SELECT c.state, COALESCE\(c.playback_artifact_hash`).
		WithArgs(chapterID).
		WillReturnRows(sqlmock.NewRows([]string{"state", "playback_artifact_hash", "tenant_id", "status", "parent_status", "finalize_node_id", "finalize_attempts"}).
			AddRow(ChapterStateFinalizing, chapterHash32, tenant, "ready", "recording", "node-1", chapterFinalizeAttempt))
	mock.ExpectExec(`UPDATE foghorn.artifacts\s+SET status = 'ready'`).
		WithArgs(int64(8192), false, "[]", int64(0), chapterHash32).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO foghorn.vod_metadata`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectPlacementParentLock(mock)
	mock.ExpectQuery(`SELECT role, is_complete, is_orphaned FROM foghorn.artifact_nodes`).
		WithArgs(chapterHash32, "node-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`INSERT INTO foghorn.artifact_nodes`).
		WillReturnRows(sqlmock.NewRows([]string{"is_complete"}).AddRow(true))
	expectNodeCopyTenants(mock, chapterHash32, tenant)
	expectNodeCopyEmitFor(mock, chapterHash32, "node-1", tenant, 1, 1)
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters\s+SET state\s+= 'finalized'`).
		WithArgs(int32(8), false, nil, nil, chapterID, chapterFinalizeAttempt).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO foghorn\.artifact_event_outbox`).
		WithArgs("vod_lifecycle", tenant, "", chapterHash32, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
}

func refinalizeResult(chapterID string) *ipcpb.ProcessingJobResult {
	return &ipcpb.ProcessingJobResult{
		JobId:           chapterFinalizeJobIDPrefix + chapterID,
		Outputs:         map[string]string{"artifact_hash": chapterHash32, "chapter_segment_count": "8"},
		OutputPath:      "/data/vod/" + chapterHash32 + ".mkv",
		OutputSizeBytes: 8192,
	}
}

// A chapter finalized again was announced ready before. Its new version emits
// no second recording.chapter_ready (nor recording.ready): the public contract
// has no event for an updated chapter, so customers see no duplicate.
func TestHandleChapterFinalizeResult_RefinalizeEmitsNoSecondChapterReady(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	startFakeCommodoreServer(t, &fakeCommodoreInternal{})
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	const chapterID = "chap-refin-1"
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	expectRefinalizeResultTx(mock, chapterID, tenant)

	handleChapterFinalizeResult(context.Background(), chapterID, "completed", chapterFinalizeAttempt, refinalizeResult(chapterID), "node-1", logging.NewLogger())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}
