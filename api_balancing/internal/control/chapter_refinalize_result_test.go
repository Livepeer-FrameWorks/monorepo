package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// expectRefinalizeResultTx expects the finalize transaction of a chapter whose
// playback artifact is already 'ready': it is built again and the new version
// replaces the old one. Its completion writes only the lifecycle row, which
// carries the new size, and the fan-out of the new version, which waits for
// its stored object (and so its version) and keeps the finalizing node's copy.
func expectRefinalizeResultTx(t *testing.T, mock sqlmock.Sqlmock, chapterID, tenant string) {
	t.Helper()
	mock.ExpectBegin()
	expectChapterParentLock(mock, chapterID)
	mock.ExpectQuery(`SELECT c.state, COALESCE\(c.playback_artifact_hash`).
		WithArgs(chapterID).
		WillReturnRows(sqlmock.NewRows([]string{"state", "playback_artifact_hash", "tenant_id", "status", "parent_status", "finalize_node_id", "finalize_attempts"}).
			AddRow(ChapterStateFinalizing, chapterHash32, tenant, "ready", "recording", "node-1", chapterFinalizeAttempt))
	mock.ExpectExec(`UPDATE foghorn.artifacts\s+SET status = 'ready'`).
		WithArgs(int64(8192), true, completionTracksJSON(t, 12000), int64(0), chapterHash32).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectChapterParentRecordingTracks(t, mock, chapterID, tenant)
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
	mock.ExpectExec(`INSERT INTO foghorn.replaced_version_fanouts`).
		WithArgs(chapterHash32, tenant, "node-1", int64(8192), "", "awaiting_key").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
}

func refinalizeResult(chapterID string) *ipcpb.ProcessingJobResult {
	return &ipcpb.ProcessingJobResult{
		JobId:           chapterFinalizeJobIDPrefix + chapterID,
		Outputs:         map[string]string{"artifact_hash": chapterHash32, "chapter_segment_count": "8"},
		OutputPath:      "/data/vod/" + chapterHash32 + ".mkv",
		OutputSizeBytes: 8192,
		Tracks:          completionTrackSummary(12000),
		TracksPresent:   true,
	}
}

// A chapter finalized again was announced ready before. Its new version emits
// no second recording.chapter_ready (nor recording.ready): the public contract
// has no event for an updated chapter, so customers see no duplicate.
func TestHandleChapterFinalizeResult_RefinalizeEmitsNoSecondChapterReady(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	startFakeCommodoreServer(t, &fakeCommodoreInternal{})
	const chapterID = "chap-refin-1"
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	expectRefinalizeResultTx(t, mock, chapterID, tenant)
	stubChapterFanOut(t)

	handleChapterFinalizeResult(context.Background(), chapterID, "completed", chapterFinalizeAttempt, refinalizeResult(chapterID), "node-1", logging.NewLogger())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

// stubChapterFanOut makes node-1 and node-2 heartbeating, keeps the drop
// ledger in memory, and returns the VOD deletes sent to them.
func stubChapterFanOut(t *testing.T) *[]string {
	t.Helper()
	installDropStore(t)
	oldIDs, oldSend := fanOutNodeIDs, fanOutSendVod
	t.Cleanup(func() { fanOutNodeIDs, fanOutSendVod = oldIDs, oldSend })
	installMediaHolders(t, map[string]string{"node-1": "platform-eu", "node-2": "platform-eu"})
	fanOutNodeIDs = func() []string { return []string{"node-1", "node-2"} }
	sent := &[]string{}
	fanOutSendVod = func(nodeID string, req *ipcpb.VodDeleteRequest) error {
		*sent = append(*sent, fmt.Sprintf("%s/%s@%d", nodeID, req.GetVodHash(), req.GetCurrentSizeBytes()))
		return nil
	}
	return sent
}

// A chapter finalized again replaces bytes that other nodes may hold as a
// copy or a peer relay cache, which carries no version identity. Every node
// but the one holding the new version is told to drop its copy, so its next
// fetch gets the new version.
func TestHandleChapterFinalizeResult_RefinalizeDropsThePreviousVersionOnOtherNodes(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	startFakeCommodoreServer(t, &fakeCommodoreInternal{})
	const chapterID = "chap-refin-2"
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	expectRefinalizeResultTx(t, mock, chapterID, tenant)
	sent := stubChapterFanOut(t)

	handleChapterFinalizeResult(context.Background(), chapterID, "completed", chapterFinalizeAttempt, refinalizeResult(chapterID), "node-1", logging.NewLogger())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
	if len(*sent) != 1 || (*sent)[0] != "node-2/"+chapterHash32+"@8192" {
		t.Fatalf("VOD deletes = %v, want only node-2 told to drop copies of %s other than the 8192-byte current version", *sent, chapterHash32)
	}
	if _, recorded := fanOutDelivery.sent[chapterHash32]; recorded {
		t.Fatal("the replacement fan-out recorded a deletion delivery, which would suppress the chapter's real delete")
	}
}

// The node that holds the new version keeps it, and a node the delete could
// not reach is returned for the caller to log.
func TestSendReplacedChapterToClusterNodes_SkipsTheNewVersionsNode(t *testing.T) {
	sent := stubChapterFanOut(t)
	fanOutSendVod = func(nodeID string, req *ipcpb.VodDeleteRequest) error {
		if nodeID == "node-2" {
			return errors.New("stream down")
		}
		*sent = append(*sent, nodeID)
		return nil
	}
	failures := SendReplacedChapterToClusterNodes(t.Context(), chapterHash32, holderTenant, "node-1", 8192, "")
	if len(*sent) != 0 || len(failures) != 1 || failures["node-2"] == nil {
		t.Fatalf("sent=%v failures=%v, want node-1 skipped and node-2's failure returned", *sent, failures)
	}
}
