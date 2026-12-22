package control

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/lib/pq"

	"github.com/DATA-DOG/go-sqlmock"
)

const dvrSegmentHoldersRe = `SELECT segment_name, COALESCE\(node_id, ''\)::text AS node_id, s3_key\s+FROM foghorn.dvr_segments`

const dvrRecordingNodesRe = `SELECT DISTINCT node_id FROM foghorn.artifact_nodes`

func expectSegmentHolders(mock sqlmock.Sqlmock, dvrHash string, names []string, holders ...string) {
	rows := sqlmock.NewRows([]string{"segment_name", "node_id", "s3_key"})
	for i, holder := range holders {
		rows.AddRow(names[i], holder, "dvr/segments/"+names[i])
	}
	mock.ExpectQuery(dvrSegmentHoldersRe).WithArgs(dvrHash, pq.Array(names), "tenant-1").WillReturnRows(rows)
}

// A drop report is proof that the reporting node's copy of a segment is gone.
// Only the node that holds the segment can make it: after a recording moved
// from node-old to node-new, node-new's report of node-old's segment changes
// nothing, while node-old's own report is applied.
func TestDVRSegmentDroppedOnlyFromTheHoldingNode(t *testing.T) {
	t.Run("another node's report changes nothing", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		for range 2 {
			mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-moved").
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
			expectSegmentHolders(mock, "dvr-moved", []string{"old-1.ts"}, "node-old")
		}
		// No UPDATE foghorn.dvr_segments: both reports are refused.
		for _, uploaded := range []bool{true, false} {
			if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
				DvrHash: "dvr-moved", SegmentName: "old-1.ts", Reason: "missing_pre_upload", WasUploaded: uploaded,
				MediaStartMs: 1000, MediaEndMs: 7000, DurationMs: 6000,
			}, "node-new", logging.NewLogger()); err != nil {
				t.Fatalf("a refused report must be final, got %v", err)
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the holder's report is applied after the recording moved", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-moved").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-moved", []string{"old-1.ts"}, "node-old")
		mock.ExpectExec("UPDATE foghorn.dvr_segments").
			WithArgs("deleted_local", "chapter_reclaim", true, "dvr-moved", pq.Array([]string{"old-1.ts"}), "node-old", "tenant-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
			DvrHash: "dvr-moved", SegmentName: "old-1.ts", Reason: "chapter_reclaim", WasUploaded: true,
		}, "node-old", logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// A row recorded before segments carried their node may sit on any node that
// held the recording (an artifact_nodes row, or the dispatched node): their
// reports are applied, any other node's refused.
func TestDVRSegmentDroppedForARowWithoutNode(t *testing.T) {
	t.Run("a node that held the recording", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		s3.headObjectInfoFn = noStoredDVRSegmentObject
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-legacy", []string{"seg-1.ts"}, "")
		mock.ExpectQuery(dvrRecordingNodesRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-a").AddRow("node-b"))
		mock.ExpectExec("UPDATE foghorn.dvr_segments").
			WithArgs("lost_local", "missing_pre_upload", false, "dvr-legacy", pq.Array([]string{"seg-1.ts"}), "node-a", "tenant-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
			DvrHash: "dvr-legacy", SegmentName: "seg-1.ts", Reason: "missing_pre_upload", WasUploaded: false,
		}, "node-a", logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the dispatched node without an artifact_nodes row", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		s3.headObjectInfoFn = noStoredDVRSegmentObject
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-legacy", []string{"seg-1.ts"}, "")
		mock.ExpectQuery(dvrRecordingNodesRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"node_id"}))
		mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr-legacy", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("completed", "node-a"))
		mock.ExpectExec("UPDATE foghorn.dvr_segments").
			WithArgs("deleted_local", "chapter_reclaim", true, "dvr-legacy", pq.Array([]string{"seg-1.ts"}), "node-a", "tenant-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
			DvrHash: "dvr-legacy", SegmentName: "seg-1.ts", Reason: "chapter_reclaim", WasUploaded: true,
		}, "node-a", logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a node that never held it", func(t *testing.T) {
		mock, s3, _ := setupArtifactTestDeps(t)
		s3.headObjectInfoFn = noStoredDVRSegmentObject
		mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
		expectSegmentHolders(mock, "dvr-legacy", []string{"seg-1.ts"}, "")
		mock.ExpectQuery(dvrRecordingNodesRe).WithArgs("dvr-legacy").
			WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-a"))
		mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr-legacy", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("completed", "node-a"))

		if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
			DvrHash: "dvr-legacy", SegmentName: "seg-1.ts", Reason: "missing_pre_upload", WasUploaded: false,
		}, "rogue-node", logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// A segment lost before the ledger recorded it has no holder yet; only the
// recording's dispatched node may report it.
func TestDVRSegmentDroppedUnrecordedSegmentNeedsTheDispatchedNode(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-new").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
	expectSegmentHolders(mock, "dvr-new", []string{"seg-9.ts"})
	mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr-new", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("recording", "node-1"))

	if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
		DvrHash: "dvr-new", SegmentName: "seg-9.ts", Reason: "missing_pre_upload", WasUploaded: false,
		MediaStartMs: 1000, MediaEndMs: 7000, DurationMs: 6000,
	}, "rogue-node", logging.NewLogger()); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
