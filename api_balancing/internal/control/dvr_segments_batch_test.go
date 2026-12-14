package control

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/lib/pq"
)

// A batch of records runs in one transaction under one parent lock, with one statement per kind of change: new
// segments get consecutive sequences in record order, a lost_local row with matching timing heals, an uploaded row
// needs no upload, a name repeated in the batch gets the row its first record inserts, and a record whose timing does
// not match its row is refused without failing the rest.
func TestInsertDVRSegments_OneTransactionPerBatch(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	const dvrHash = "dvr-batch"
	cols := []string{"sequence", "status", "media_start_ms", "media_end_ms", "duration_ms", "segment_name"}

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT status FROM foghorn\.artifacts WHERE artifact_hash =`).
		WithArgs(dvrHash, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("recording"))
	mock.ExpectQuery(`SELECT sequence, status, media_start_ms, media_end_ms, duration_ms`).
		WithArgs(dvrHash, pq.Array([]string{"new-1.ts", "lost.ts", "new-2.ts", "up.ts", "bad.ts"})).
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(int64(3), "lost_local", int64(18_000), int64(24_000), int64(6_000), "lost.ts").
			AddRow(int64(4), "uploaded", int64(24_000), int64(30_000), int64(6_000), "up.ts").
			AddRow(int64(5), "pending", int64(30_000), int64(36_000), int64(6_000), "bad.ts"))
	mock.ExpectExec(`UPDATE foghorn\.dvr_segments\s+SET status = 'pending'`).
		WithArgs("node-1", dvrHash, pq.Array([]string{"lost.ts"})).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT \(COALESCE\(MAX\(sequence\), -1\) \+ 1\)::bigint FROM foghorn\.dvr_segments`).
		WithArgs(dvrHash).
		WillReturnRows(sqlmock.NewRows([]string{"next"}).AddRow(int64(10)))
	mock.ExpectExec(`INSERT INTO foghorn\.dvr_segments`).
		WithArgs(dvrHash, "node-1", pq.Array([]string{"new-1.ts", "new-2.ts"}), pq.Array([]int64{10, 11}),
			pq.Array([]int64{60_000, 66_000}), pq.Array([]int64{66_000, 72_000}), pq.Array([]int64{6_000, 6_000}),
			pq.Array([]string{"k/new-1.ts", "k/new-2.ts"})).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()

	results, err := InsertDVRSegments(context.Background(), "tenant-1", dvrHash, "node-1", []DVRSegmentRecord{
		{SegmentName: "new-1.ts", S3Key: "k/new-1.ts", MediaStartMs: 60_000, MediaEndMs: 66_000, DurationMs: 6_000},
		{SegmentName: "lost.ts", S3Key: "k/lost.ts", MediaStartMs: 18_000, MediaEndMs: 24_000, DurationMs: 6_000},
		{SegmentName: "new-2.ts", S3Key: "k/new-2.ts", MediaStartMs: 66_000, MediaEndMs: 72_000, DurationMs: 6_000},
		{SegmentName: "new-1.ts", S3Key: "k/new-1.ts", MediaStartMs: 60_000, MediaEndMs: 66_000, DurationMs: 6_000},
		{SegmentName: "up.ts", S3Key: "k/up.ts", MediaStartMs: 24_000, MediaEndMs: 30_000, DurationMs: 6_000},
		{SegmentName: "bad.ts", S3Key: "k/bad.ts", MediaStartMs: 90_000, MediaEndMs: 96_000, DurationMs: 6_000},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []DVRSegmentRecordResult{
		{Sequence: 10},
		{Sequence: 3},
		{Sequence: 11},
		{Sequence: 10, Repeat: true},
		{Sequence: 4, Uploaded: true, Repeat: true},
		{Err: ErrDVRSegmentTimingMismatch},
	}
	for i := range want {
		if results[i] != want[i] {
			t.Errorf("record %d: got %+v, want %+v", i, results[i], want[i])
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An edge sends the records of its recordings at once after a reconnect. Each record took its own transaction and
// lock of the recording's row, so over a slow database path the backlog ran past the reply deadline (prod
// 2026-12-11: "lookup artifact: timeout" in InsertDVRSegment). Records of one recording that arrive together share
// one owner check, one ledger transaction and one node refresh, and each gets its own sequence and upload URL.
func TestRecordDVRSegment_RecordsOfOneRecordingShareOneTransaction(t *testing.T) {
	mock, s3, _ := setupArtifactTestDeps(t)
	const records = 40

	expectDVRRecordOwner(mock, "dvr-burst")
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT status FROM foghorn.artifacts").
		WithArgs("dvr-burst", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("recording"))
	mock.ExpectQuery("SELECT sequence, status, media_start_ms, media_end_ms, duration_ms").
		WillReturnRows(sqlmock.NewRows([]string{"sequence", "status", "media_start_ms", "media_end_ms", "duration_ms", "segment_name"}))
	mock.ExpectQuery("SELECT \\(COALESCE\\(MAX\\(sequence\\), -1\\) \\+ 1\\)::bigint").
		WithArgs("dvr-burst").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(0))
	mock.ExpectExec("INSERT INTO foghorn.dvr_segments").
		WillReturnResult(sqlmock.NewResult(0, records))
	mock.ExpectCommit()
	mock.ExpectExec("INSERT INTO foghorn.artifact_nodes").
		WithArgs("dvr-burst", "node-9").
		WillReturnResult(sqlmock.NewResult(0, 1))

	cs := &captureStream{}
	var wg sync.WaitGroup
	for i := range records {
		wg.Go(func() {
			processRecordDVRSegment(&ipcpb.RecordDVRSegmentRequest{
				RequestId: fmt.Sprintf("r-%d", i), DvrHash: "dvr-burst", SegmentName: fmt.Sprintf("seg-%d.ts", i),
				MediaStartMs: int64(i) * 1000, MediaEndMs: int64(i+1) * 1000, DurationMs: 1000,
			}, "node-9", cs, logging.NewLogger())
		})
	}
	wg.Wait()

	sequences := map[int64]bool{}
	for _, msg := range cs.sent {
		resp := msg.GetRecordDvrSegmentResponse()
		if !resp.GetAccepted() || resp.GetPresignedPutUrl() == "" {
			t.Fatalf("record %s: accepted=%v url=%q reason=%q", resp.GetRequestId(), resp.GetAccepted(), resp.GetPresignedPutUrl(), resp.GetReason())
		}
		sequences[resp.GetSequence()] = true
	}
	if len(cs.sent) != records || len(sequences) != records || len(s3.presignPUTCalls) != records {
		t.Fatalf("%d replies with %d distinct sequences and %d upload URLs, want %d of each", len(cs.sent), len(sequences), len(s3.presignPUTCalls), records)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
