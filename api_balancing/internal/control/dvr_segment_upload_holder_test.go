package control

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/lib/pq"
)

const dvrSegmentsUploadedRe = `UPDATE foghorn.dvr_segments\s+SET status = 'uploaded'`

const dvrSegmentProgressRe = `SELECT COUNT\(\*\)::bigint AS segment_count`

const dvrExistingSegmentsRe = `SELECT sequence, status, media_start_ms, media_end_ms, duration_ms`

var dvrExistingSegmentCols = []string{"sequence", "status", "media_start_ms", "media_end_ms", "duration_ms", "segment_name", "node_id"}

func expectDVRRecordingNodes(mock sqlmock.Sqlmock, dvrHash string, nodes ...string) {
	rows := sqlmock.NewRows([]string{"node_id"})
	for _, node := range nodes {
		rows.AddRow(node)
	}
	mock.ExpectQuery(dvrRecordingNodesRe).WithArgs(dvrHash).WillReturnRows(rows)
}

// uploadAndSettle reports one uploaded segment from nodeID and waits for the
// work it starts, so the test's expectations are complete when it returns.
func uploadAndSettle(t *testing.T, dvrHash, segment, nodeID string) {
	t.Helper()
	if err := processMarkDVRSegmentUploaded(&ipcpb.MarkDVRSegmentUploaded{
		DvrHash: dvrHash, SegmentName: segment, SizeBytes: 4096,
	}, nodeID, logging.NewLogger()); err != nil {
		t.Fatalf("a report must be applied or refused for good, got %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := WaitDVRUploadFollowups(ctx); err != nil {
		t.Fatal(err)
	}
}

func expectSegmentMarkedUploaded(mock sqlmock.Sqlmock, dvrHash, segment, nodeID string) {
	mock.ExpectQuery(dvrSegmentsUploadedRe).
		WithArgs(dvrHash, "tenant-1", pq.Array([]int64{4096}), pq.Array([]string{segment}), nodeID, sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"marked_segments", "parent_status"}).AddRow(1, "recording"))
	mock.ExpectQuery(dvrSegmentProgressRe).WithArgs(dvrHash, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"count", "sum"}).AddRow(1, 4096))
	expectReopenReclaimedChapters(mock, dvrHash, "tenant-1", []string{segment})
	mock.ExpectQuery(`name: HasDVRChapterLackingStoredSegment`).
		WithArgs(dvrHash, pq.Array([]string{segment}), ChapterReclaimFreshness.Seconds()).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
}

// An uploaded report settles a segment the reporting node holds. After a
// recording moved from node-old to node-new, node-old still uploads the
// segments on its disk; refusing its reports because node-new is the
// dispatched node left them pending, so under proof of loss their chapters
// waited for them forever. node-new's report of node-old's segment changes
// nothing.
func TestDVRSegmentUploadedFromTheHoldingNode(t *testing.T) {
	t.Run("the node the recording moved from settles its segment", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		s3.headObjectInfoFn = storedDVRSegmentObjects(4096)
		mock.MatchExpectationsInOrder(false)
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-moved").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-moved", []string{"old-1.ts"}, "node-old")
		expectSegmentMarkedUploaded(mock, "dvr-moved", "old-1.ts", "node-old")

		uploadAndSettle(t, "dvr-moved", "old-1.ts", "node-old")
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("another node's report changes nothing", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-moved").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-moved", []string{"old-1.ts"}, "node-old")
		// No UPDATE foghorn.dvr_segments: the report is refused.

		uploadAndSettle(t, "dvr-moved", "old-1.ts", "node-new")
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// A row recorded before segments carried their node may sit on any node that
// held the recording: its upload report is applied, any other node's refused.
func TestDVRSegmentUploadedForARowWithoutNode(t *testing.T) {
	t.Run("a node that held the recording", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		s3.headObjectInfoFn = storedDVRSegmentObjects(4096)
		mock.MatchExpectationsInOrder(false)
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-legacy", []string{"seg-1.ts"}, "")
		expectDVRRecordingNodes(mock, "dvr-legacy", "node-a", "node-b")
		expectSegmentMarkedUploaded(mock, "dvr-legacy", "seg-1.ts", "node-b")

		uploadAndSettle(t, "dvr-legacy", "seg-1.ts", "node-b")
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a node that never held it", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-legacy", []string{"seg-1.ts"}, "")
		expectDVRRecordingNodes(mock, "dvr-legacy", "node-a")
		mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr-legacy", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("recording", "node-a"))

		uploadAndSettle(t, "dvr-legacy", "seg-1.ts", "rogue-node")
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func expectRecordTenant(mock sqlmock.Sqlmock, dvrHash string) {
	mock.ExpectQuery("SELECT tenant_id::text, stream_internal_name").WithArgs(dvrHash).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "stream_internal_name"}).AddRow("tenant-1", "live+demo"))
}

func expectRecordLedgerLock(mock sqlmock.Sqlmock, dvrHash string, existing *sqlmock.Rows) {
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT status FROM foghorn\.artifacts WHERE artifact_hash =`).WithArgs(dvrHash, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("recording"))
	mock.ExpectQuery(dvrExistingSegmentsRe).WillReturnRows(existing)
}

func recordFrom(t *testing.T, dvrHash, segment, nodeID string) *ipcpb.RecordDVRSegmentResponse {
	t.Helper()
	cs := &captureStream{}
	processRecordDVRSegment(&ipcpb.RecordDVRSegmentRequest{
		RequestId: "r-" + segment, DvrHash: dvrHash, SegmentName: segment,
		MediaStartMs: 6000, MediaEndMs: 12000, DurationMs: 6000,
	}, nodeID, cs, logging.NewLogger())
	return extractRecordResp(t, cs)
}

// A segment record is the node's claim that it holds the segment and will
// upload it. The node a recording moved from still records the segments on
// its disk and gets their upload URL; a node that recorded the recording adds
// new segments; a record of a segment another node holds is refused.
func TestDVRSegmentRecordedByTheHoldingNode(t *testing.T) {
	t.Run("the node the recording moved from records its pending segment", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		expectRecordTenant(mock, "dvr-moved")
		expectDVRRecordingNodes(mock, "dvr-moved", "node-old", "node-new")
		expectRecordLedgerLock(mock, "dvr-moved", sqlmock.NewRows(dvrExistingSegmentCols).
			AddRow(int64(1), "pending", int64(6000), int64(12000), int64(6000), "old-1.ts", "node-old"))
		mock.ExpectCommit()

		resp := recordFrom(t, "dvr-moved", "old-1.ts", "node-old")
		if !resp.GetAccepted() || resp.GetSequence() != 1 || resp.GetPresignedPutUrl() == "" {
			t.Fatalf("the holder's record must be accepted with its sequence and an upload URL, got %+v", resp)
		}
		if len(s3.presignPUTCalls) != 1 {
			t.Fatalf("presigned PUTs: %v", s3.presignPUTCalls)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a record of another node's segment is refused", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		expectRecordTenant(mock, "dvr-moved")
		expectDVRRecordingNodes(mock, "dvr-moved", "node-old", "node-new")
		expectRecordLedgerLock(mock, "dvr-moved", sqlmock.NewRows(dvrExistingSegmentCols).
			AddRow(int64(1), "lost_local", int64(6000), int64(12000), int64(6000), "old-1.ts", "node-old"))
		mock.ExpectRollback()

		resp := recordFrom(t, "dvr-moved", "old-1.ts", "node-new")
		if resp.GetAccepted() || resp.GetReason() != "not_segment_holder" {
			t.Fatalf("want not_segment_holder, got %+v", resp)
		}
		if len(s3.presignPUTCalls) != 0 {
			t.Fatalf("a refused record must mint no upload URL, got %v", s3.presignPUTCalls)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a node that never recorded the recording is refused before the ledger", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		expectRecordTenant(mock, "dvr-moved")
		expectDVRRecordingNodes(mock, "dvr-moved", "node-old", "node-new")
		mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr-moved", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("recording", "node-new"))
		expectSegmentHolders(mock, "dvr-moved", []string{"new-1.ts"})
		// No ledger transaction, no artifact_nodes revive.

		resp := recordFrom(t, "dvr-moved", "new-1.ts", "rogue-node")
		if resp.GetAccepted() || resp.GetReason() != "not_recording_owner" {
			t.Fatalf("want not_recording_owner, got %+v", resp)
		}
		if len(s3.presignPUTCalls) != 0 {
			t.Fatalf("a refused record must mint no upload URL, got %v", s3.presignPUTCalls)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
