package control

import (
	"bytes"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/lib/pq"
)

func expectDVRRecordOwner(mock sqlmock.Sqlmock, hash string) {
	mock.ExpectQuery("SELECT tenant_id::text, stream_internal_name").
		WithArgs(hash).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "stream_internal_name"}).AddRow("tenant-1", "live+demo"))
	mock.ExpectQuery(dvrNodeAuthSelectRe).
		WithArgs(hash, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("recording", "node-9"))
}

// A RecordDVRSegment for a segment the ledger already holds refreshes nothing, whichever replica answered the
// first record: the record that inserted the row refreshed the recording node's copy, and the ledger insert
// reports that the row already existed.
func TestRecordDVRSegmentDuplicateSkipsNodeRefresh(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	var logs bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logs)

	expectRecord := func(first bool) {
		expectDVRRecordOwner(mock, "dvr-dup")
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT status FROM foghorn.artifacts").
			WithArgs("dvr-dup", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("recording"))
		existing := mock.ExpectQuery("SELECT sequence, status, media_start_ms, media_end_ms, duration_ms").
			WithArgs("dvr-dup", pq.Array([]string{"seg-7.ts"}))
		if first {
			existing.WillReturnRows(sqlmock.NewRows([]string{"sequence", "status", "media_start_ms", "media_end_ms", "duration_ms", "segment_name"}))
			mock.ExpectQuery("SELECT \\(COALESCE\\(MAX\\(sequence\\), -1\\) \\+ 1\\)::bigint").
				WithArgs("dvr-dup").
				WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(7))
			mock.ExpectExec("INSERT INTO foghorn.dvr_segments").
				WithArgs("dvr-dup", "node-9", pq.Array([]string{"seg-7.ts"}), pq.Array([]int64{int64(7)}), pq.Array([]int64{int64(1000)}), pq.Array([]int64{int64(2000)}), pq.Array([]int64{int64(1000)}), pq.Array([]string{"tenant-1/live+demo/dvr/dvr-dup/segments/seg-7.ts"})).
				WillReturnResult(sqlmock.NewResult(0, 1))
		} else {
			existing.WillReturnRows(sqlmock.NewRows([]string{"sequence", "status", "media_start_ms", "media_end_ms", "duration_ms", "segment_name"}).
				AddRow(int64(7), "pending", int64(1000), int64(2000), int64(1000), "seg-7.ts"))
		}
		mock.ExpectCommit()
		if first {
			mock.ExpectExec("INSERT INTO foghorn.artifact_nodes").
				WithArgs("dvr-dup", "node-9").
				WillReturnResult(sqlmock.NewResult(0, 1))
		}
	}

	// The second replica never saw the first record.
	expectRecord(false)
	expectRecord(true)
	expectRecord(false)

	for i, requestID := range []string{"r-other-replica", "r-first", "r-again"} {
		cs := &captureStream{}
		processRecordDVRSegment(&ipcpb.RecordDVRSegmentRequest{
			RequestId: requestID, DvrHash: "dvr-dup", SegmentName: "seg-7.ts",
			MediaStartMs: 1000, MediaEndMs: 2000, DurationMs: 1000,
		}, "node-9", cs, logger)
		if resp := extractRecordResp(t, cs); !resp.GetAccepted() || resp.GetSequence() != 7 {
			t.Fatalf("record %d: accepted=%v sequence=%d reason=%q, want accepted with sequence 7", i+1, resp.GetAccepted(), resp.GetSequence(), resp.GetReason())
		}
	}
	if strings.Contains(logs.String(), "refresh active DVR recording node") {
		t.Fatalf("a record refreshed the recording node unexpectedly:\n%s", logs.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A record that heals a lost_local row brings the segment back on the node, so it refreshes the node's copy.
func TestRecordDVRSegmentHealRefreshesNode(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)

	expectDVRRecordOwner(mock, "dvr-heal")
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT status FROM foghorn.artifacts").
		WithArgs("dvr-heal", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("recording"))
	mock.ExpectQuery("SELECT sequence, status, media_start_ms, media_end_ms, duration_ms").
		WithArgs("dvr-heal", pq.Array([]string{"seg-2.ts"})).
		WillReturnRows(sqlmock.NewRows([]string{"sequence", "status", "media_start_ms", "media_end_ms", "duration_ms", "segment_name"}).
			AddRow(int64(2), "lost_local", int64(1000), int64(2000), int64(1000), "seg-2.ts"))
	mock.ExpectExec("UPDATE foghorn.dvr_segments").
		WithArgs("node-9", "dvr-heal", pq.Array([]string{"seg-2.ts"})).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectExec("INSERT INTO foghorn.artifact_nodes").
		WithArgs("dvr-heal", "node-9").
		WillReturnResult(sqlmock.NewResult(0, 1))

	cs := &captureStream{}
	processRecordDVRSegment(&ipcpb.RecordDVRSegmentRequest{
		RequestId: "r-heal", DvrHash: "dvr-heal", SegmentName: "seg-2.ts",
		MediaStartMs: 1000, MediaEndMs: 2000, DurationMs: 1000,
	}, "node-9", cs, logging.NewLogger())
	if resp := extractRecordResp(t, cs); !resp.GetAccepted() || resp.GetSequence() != 2 {
		t.Fatalf("accepted=%v sequence=%d reason=%q, want accepted with sequence 2", resp.GetAccepted(), resp.GetSequence(), resp.GetReason())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
