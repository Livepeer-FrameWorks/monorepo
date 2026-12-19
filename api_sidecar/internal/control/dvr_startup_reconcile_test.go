package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// decideReconcileAction is the startup reconciliation matrix. Every documented
// row is asserted here so a regression that mis-transitions a segment (the kind
// that silently corrupts chapter placement or loses media) is caught.
func TestDecideReconcileAction(t *testing.T) {
	cases := []struct {
		name                       string
		status                     string
		lossUnconfirmed            bool
		present, hasPDT, healTimed bool
		want                       reconcileAction
	}{
		// uploaded / deleted_local: never transitioned, regardless of presence.
		{"uploaded + present", "uploaded", false, true, true, true, reconcileNoop},
		{"uploaded + missing", "uploaded", false, false, false, false, reconcileNoop},
		{"deleted_local + present", "deleted_local", false, true, true, true, reconcileNoop},
		{"deleted_local + missing", "deleted_local", false, false, false, false, reconcileNoop},

		// orphan_unreachable: reconcile to ledger only when the file is present.
		{"orphan + present", "orphan_unreachable", false, true, false, false, reconcileDeleteOrphan},
		{"orphan + missing", "orphan_unreachable", false, false, false, false, reconcileNoop},

		// pending / failed_upload: upload if present, else drop pre-upload.
		{"pending + present", "pending", false, true, false, false, reconcileUpload},
		{"pending + missing", "pending", false, false, false, false, reconcileDropPreUpload},
		{"failed_upload + present", "failed_upload", false, true, false, false, reconcileUpload},
		{"failed_upload + missing", "failed_upload", false, false, false, false, reconcileDropPreUpload},

		// lost_local: heal only on present + trusted ledger timing.
		{"lost_local + present + match", "lost_local", false, true, true, true, reconcileHeal},
		{"lost_local + present + outside playlist window", "lost_local", false, true, false, true, reconcileHeal},
		{"lost_local + present + untimed ledger row", "lost_local", false, true, false, false, reconcileSkipUnhealable},
		{"lost_local + present + mismatch", "lost_local", false, true, true, false, reconcileSkipUnhealable},
		{"lost_local + missing", "lost_local", false, false, false, false, reconcileNoop},
		// A loss Foghorn only presumed (upload unfinished) is proven by reporting the missing file.
		{"unconfirmed lost_local + missing", "lost_local", true, false, false, false, reconcileDropPreUpload},
		{"unconfirmed lost_local + present + match", "lost_local", true, true, true, true, reconcileHeal},

		// No ledger row: fabricate only with trustworthy PDT.
		{"no row + present + PDT", "", false, true, true, true, reconcileInsertUpload},
		{"no row + present + no PDT", "", false, true, false, false, reconcileSkipNoPDT},
		{"no row + missing + PDT", "", false, false, true, true, reconcileInsertDrop},
		{"no row + missing + no PDT", "", false, false, false, false, reconcileSkipNoPDT},

		// reclaimed: removed on purpose after its chapters froze; never lost.
		{"reclaimed + missing + PDT", "reclaimed", false, false, true, true, reconcileNoop},
		{"reclaimed + present", "reclaimed", false, true, true, true, reconcileNoop},
		// A row in a state this node does not know is still a row: it is
		// never re-created or reported lost.
		{"unknown status + missing + PDT", "weird_status", false, false, true, true, reconcileNoop},
		{"unknown status + present + PDT", "weird_status", false, true, true, true, reconcileNoop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decideReconcileAction(tc.status, tc.lossUnconfirmed, tc.present, tc.hasPDT, tc.healTimed)
			if got != tc.want {
				t.Errorf("decideReconcileAction(%q, unconfirmed=%v, present=%v, hasPDT=%v, healTimed=%v) = %d, want %d",
					tc.status, tc.lossUnconfirmed, tc.present, tc.hasPDT, tc.healTimed, got, tc.want)
			}
		})
	}
}

// A lost_local segment whose EXTINF does not convert to an exact millisecond
// (8.014 s) and whose PDT Mist stamped before the previous segment ended is
// recorded in the ledger with dvrPlaylistClocks timing: rounded duration and
// a start clamped to the previous segment's end. The reconcile reads the same
// playlist, so it reaches the same timing and heals the reappeared file.
func TestReconcileSingleDVRHealsLostLocalWithLedgerPlaylistTiming(t *testing.T) {
	const manifest = "#EXTM3U\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-10-12T20:49:20.000Z\n#EXTINF:8.014,\nsegments/seg-1.ts\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-10-12T20:49:28.000Z\n#EXTINF:8.014,\nsegments/seg-2.ts\n"
	t0 := time.Date(2026, 10, 12, 20, 49, 20, 0, time.UTC).UnixMilli()
	ledgerStart, ledgerEnd, ledgerDuration := t0+8014, t0+16028, int64(8014)

	dvrDir := t.TempDir()
	segDir := filepath.Join(dvrDir, "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dvrDir, "dvr-1.m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "seg-2.ts"), []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	prevDM := dvrManager
	dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = reconcileSingleDVR(context.Background(), "dvr-1", dvrDir, logging.NewLogger())
	}()

	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(),
		DvrHash:   "dvr-1",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "seg-1.ts", Status: "uploaded", MediaStartMs: t0, MediaEndMs: t0 + 8014, DurationMs: 8014},
			{SegmentName: "seg-2.ts", Status: "lost_local", MediaStartMs: ledgerStart, MediaEndMs: ledgerEnd, DurationMs: ledgerDuration},
		},
	})

	var record *ipcpb.RecordDVRSegmentRequest
	select {
	case msg := <-stream.sendCh:
		record = msg.GetRecordDvrSegmentRequest()
	case <-done:
		t.Fatal("lost_local seg-2.ts was skipped: reconcile playlist timing does not match the ledger row")
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for heal RecordDVRSegment request")
	}
	if record == nil || record.GetSegmentName() != "seg-2.ts" || !record.GetRecoveryInsert() {
		t.Fatalf("expected recovery RecordDVRSegment for seg-2.ts, got %+v", record)
	}
	if record.GetMediaStartMs() != ledgerStart || record.GetMediaEndMs() != ledgerEnd || record.GetDurationMs() != ledgerDuration {
		t.Fatalf("heal timing %d-%d (%d ms), want ledger %d-%d (%d ms)",
			record.GetMediaStartMs(), record.GetMediaEndMs(), record.GetDurationMs(), ledgerStart, ledgerEnd, ledgerDuration)
	}
	handleRecordDVRSegmentResponse(&ipcpb.RecordDVRSegmentResponse{RequestId: record.GetRequestId(), Accepted: true})

	waitForTestDone(t, done, "reconcile single dvr")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// A segment the reconcile pass uploads is in storage, so the local index must
// say so: the chapter reclaim deletes only segments the index holds as
// uploaded, and an index that still says pending keeps the file on disk and
// the ledger row unreclaimed until the next index restore.
func TestReconcileSingleDVRUploadMarksLocalIndexUploaded(t *testing.T) {
	dvrDir := t.TempDir()
	segDir := filepath.Join(dvrDir, "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "seg-1.ts"), []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	localSegmentIndexMu.Lock()
	savedIdx := localSegmentIndex
	localSegmentIndex = nil
	localSegmentIndexMu.Unlock()
	t.Cleanup(func() {
		localSegmentIndexMu.Lock()
		localSegmentIndex = savedIdx
		localSegmentIndexMu.Unlock()
	})
	idx := LocalSegmentIndexInstance(logging.NewLogger())

	var puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	prevDM := dvrManager
	dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = reconcileSingleDVR(context.Background(), "dvr-1", dvrDir, logging.NewLogger())
	}()

	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(),
		DvrHash:   "dvr-1",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "seg-1.ts", Status: "pending", MediaStartMs: 1000, MediaEndMs: 7000, DurationMs: 6000},
		},
	})

	record := waitForControlMessage(t, stream.sendCh, "retry RecordDVRSegment request").GetRecordDvrSegmentRequest()
	if record == nil || record.GetSegmentName() != "seg-1.ts" {
		t.Fatalf("expected RecordDVRSegment for pending seg-1.ts, got %+v", record)
	}
	handleRecordDVRSegmentResponse(&ipcpb.RecordDVRSegmentResponse{
		RequestId: record.GetRequestId(), DvrHash: "dvr-1", SegmentName: "seg-1.ts",
		Accepted: true, PresignedPutUrl: srv.URL + "/seg-1.ts",
	})

	mark := waitForControlMessage(t, stream.sendCh, "MarkDVRSegmentUploaded").GetMarkDvrSegmentUploaded()
	if mark == nil || mark.GetSegmentName() != "seg-1.ts" {
		t.Fatalf("expected MarkDVRSegmentUploaded for seg-1.ts, got %+v", mark)
	}
	waitForTestDone(t, done, "reconcile single dvr")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := puts.Load(); n != 1 {
		t.Fatalf("PUTs = %d, want 1", n)
	}
	if !idx.EvictionEligible("dvr-1", "seg-1.ts", 0) {
		t.Fatal("seg-1.ts was uploaded by the reconcile pass but the local index does not hold it as uploaded; chapter reclaim cannot delete it")
	}
}

// Mist's DVR playlist is a rolling window: once a segment slides out of it,
// the playlist carries no timing for it. A lost_local segment whose file is
// still on disk keeps the timing its ledger row recorded when the segment was
// first reported from that playlist, so the reconcile heals it with that
// timing instead of leaving a permanent hole in the recording.
func TestReconcileSingleDVRHealsLostLocalSegmentOutsidePlaylistWindow(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:2542\n" +
		"#EXT-X-PROGRAM-DATE-TIME:2026-12-05T20:15:42.527Z\n#EXTINF:6.046,\nsegments/rec_15_2542.ts\n"
	ledgerStart := time.Date(2026, 12, 5, 19, 59, 30, 0, time.UTC).UnixMilli()
	ledgerDuration := int64(6031)
	ledgerEnd := ledgerStart + ledgerDuration
	windowStart := time.Date(2026, 12, 5, 20, 15, 42, 527_000_000, time.UTC).UnixMilli()

	dvrDir := t.TempDir()
	segDir := filepath.Join(dvrDir, "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dvrDir, "dvr-1.m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "rec_59_2380.ts"), []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	var puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	prevDM := dvrManager
	dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
	t.Cleanup(func() { dvrManager = prevDM })
	stream := connectFake(t)

	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = reconcileSingleDVR(context.Background(), "dvr-1", dvrDir, logging.NewLogger())
	}()

	restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
	handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
		RequestId: restore.GetRequestId(),
		DvrHash:   "dvr-1",
		Segments: []*ipcpb.DVRSegmentRef{
			{SegmentName: "rec_59_2380.ts", Status: "lost_local", MediaStartMs: ledgerStart, MediaEndMs: ledgerEnd, DurationMs: ledgerDuration},
			{SegmentName: "rec_15_2542.ts", Status: "uploaded", MediaStartMs: windowStart, MediaEndMs: windowStart + 6046, DurationMs: 6046},
		},
	})

	var record *ipcpb.RecordDVRSegmentRequest
	select {
	case msg := <-stream.sendCh:
		record = msg.GetRecordDvrSegmentRequest()
	case <-done:
		t.Fatal("lost_local rec_59_2380.ts with its file on disk was skipped because the rolling playlist no longer lists it; its ledger row carries its timing")
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for heal RecordDVRSegment request")
	}
	if record == nil || record.GetSegmentName() != "rec_59_2380.ts" || !record.GetRecoveryInsert() {
		t.Fatalf("expected recovery RecordDVRSegment for rec_59_2380.ts, got %+v", record)
	}
	if record.GetMediaStartMs() != ledgerStart || record.GetMediaEndMs() != ledgerEnd || record.GetDurationMs() != ledgerDuration {
		t.Fatalf("heal timing %d-%d (%d ms), want ledger %d-%d (%d ms)",
			record.GetMediaStartMs(), record.GetMediaEndMs(), record.GetDurationMs(), ledgerStart, ledgerEnd, ledgerDuration)
	}
	handleRecordDVRSegmentResponse(&ipcpb.RecordDVRSegmentResponse{
		RequestId: record.GetRequestId(), DvrHash: "dvr-1", SegmentName: "rec_59_2380.ts",
		Accepted: true, PresignedPutUrl: srv.URL + "/rec_59_2380.ts",
	})
	if mark := waitForControlMessage(t, stream.sendCh, "MarkDVRSegmentUploaded").GetMarkDvrSegmentUploaded(); mark == nil || mark.GetSegmentName() != "rec_59_2380.ts" {
		t.Fatalf("expected MarkDVRSegmentUploaded for rec_59_2380.ts, got %+v", mark)
	}
	waitForTestDone(t, done, "reconcile single dvr")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := puts.Load(); n != 1 {
		t.Fatalf("PUTs = %d, want 1", n)
	}
}

// The ledger timing heals a lost_local segment only when nothing contradicts
// it: a playlist that still lists the segment with other timing, or a row
// without complete timing, leaves the row lost_local and records nothing.
func TestReconcileSingleDVRRefusesLostLocalHealWithoutTrustedLedgerTiming(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 20, 15, 42, 527_000_000, time.UTC).UnixMilli()
	cases := []struct {
		name     string
		manifest string
		row      *ipcpb.DVRSegmentRef
	}{
		{
			name: "playlist lists the segment with other timing",
			manifest: "#EXTM3U\n#EXT-X-PROGRAM-DATE-TIME:2026-12-05T20:15:42.527Z\n" +
				"#EXTINF:6.046,\nsegments/rec_15_2542.ts\n",
			row: &ipcpb.DVRSegmentRef{SegmentName: "rec_15_2542.ts", Status: "lost_local", MediaStartMs: t0 + 1000, MediaEndMs: t0 + 7046, DurationMs: 6046},
		},
		{
			name:     "playlist lists the segment without PDT and another duration",
			manifest: "#EXTM3U\n#EXTINF:4.000,\nsegments/rec_15_2542.ts\n",
			row:      &ipcpb.DVRSegmentRef{SegmentName: "rec_15_2542.ts", Status: "lost_local", MediaStartMs: t0, MediaEndMs: t0 + 6046, DurationMs: 6046},
		},
		{
			name:     "segment outside the window with an untimed row",
			manifest: "#EXTM3U\n",
			row:      &ipcpb.DVRSegmentRef{SegmentName: "rec_15_2542.ts", Status: "lost_local"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dvrDir := t.TempDir()
			segDir := filepath.Join(dvrDir, "segments")
			if err := os.MkdirAll(segDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dvrDir, "dvr-1.m3u8"), []byte(tc.manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(segDir, "rec_15_2542.ts"), []byte("media"), 0o644); err != nil {
				t.Fatal(err)
			}

			prevDM := dvrManager
			dvrManager = &DVRManager{logger: logging.NewLogger(), jobs: make(map[string]*DVRJob), storagePath: t.TempDir()}
			t.Cleanup(func() { dvrManager = prevDM })
			stream := connectFake(t)

			done := make(chan struct{})
			var err error
			go func() {
				defer close(done)
				err = reconcileSingleDVR(context.Background(), "dvr-1", dvrDir, logging.NewLogger())
			}()

			restore := waitForControlMessage(t, stream.sendCh, "restore local segment index request").GetRestoreLocalSegmentIndexRequest()
			handleRestoreLocalSegmentIndexResponse(&ipcpb.RestoreLocalSegmentIndexResponse{
				RequestId: restore.GetRequestId(),
				DvrHash:   "dvr-1",
				Segments:  []*ipcpb.DVRSegmentRef{tc.row},
			})

			select {
			case msg := <-stream.sendCh:
				t.Fatalf("lost_local segment without trusted timing must not be recorded, got %+v", msg)
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for reconcile to finish")
			}
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
		})
	}
}
