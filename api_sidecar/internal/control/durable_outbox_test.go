package control

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

type durableOutboxFixture struct {
	t   *testing.T
	dir string
	now time.Time
}

func newDurableOutboxFixture(t *testing.T) *durableOutboxFixture {
	t.Helper()
	resetControlState(t)
	resetTestOutbox(t)
	f := &durableOutboxFixture{t: t, dir: t.TempDir(), now: time.Now()}
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", f.dir)
	forgetDurableOutboxMemory()
	durableOutboxNow = func() time.Time { return f.now }
	t.Cleanup(func() {
		durableOutboxNow = time.Now
		forgetDurableOutboxMemory()
	})
	return f
}

func (f *durableOutboxFixture) connect(epoch string) *streamConn {
	f.t.Helper()
	conn := ackConn(epoch)
	if err := prepareDurableOutboxForEpoch(epoch); err != nil {
		f.t.Fatal(err)
	}
	publishConn(conn)
	f.drain(conn)
	return conn
}

func (f *durableOutboxFixture) drain(conn *streamConn) {
	f.t.Helper()
	if err := drainDurableOutboxForConnection(conn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *durableOutboxFixture) restart() {
	f.t.Helper()
	clearConn()
	forgetDurableOutboxMemory()
	if err := prepareDurableOutboxAtStartup(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *durableOutboxFixture) reclaim(segments ...string) {
	dm := &DVRManager{logger: logging.NewLogger(), jobs: map[string]*DVRJob{}}
	dm.EvictUploadedSegments("missing-dvr", segments, "chapter_reclaim")
}

func (f *durableOutboxFixture) rows() int { return len(durableOutboxRows(f.t, f.dir)) }

func (f *durableOutboxFixture) requireRows(want int, what string) {
	f.t.Helper()
	if got := f.rows(); got != want {
		f.t.Fatalf("%s: outbox holds %d rows, want %d", what, got, want)
	}
}

// send submits a message the way producers do. A disconnected send reports an
// error although the row is persisted.
func (f *durableOutboxFixture) send(msg *ipcpb.ControlMessage) {
	f.t.Helper()
	if err := sendControlMessage(msg); err != nil && !durableControlWasPersisted(err) {
		f.t.Fatal(err)
	}
}

func (f *durableOutboxFixture) ack(conn *streamConn, id string) {
	handleDurableDeliveryAck(conn, &ipcpb.DurableDeliveryAck{DeliveryId: id, Success: true})
}

func (f *durableOutboxFixture) refuse(conn *streamConn, id string) {
	handleDurableDeliveryAck(conn, &ipcpb.DurableDeliveryAck{DeliveryId: id, Error: "context deadline exceeded"})
}

// writeLegacy stores a row under the name an earlier Helmsman gave it.
func (f *durableOutboxFixture) writeLegacy(nano int64, msg *ipcpb.ControlMessage) string {
	f.t.Helper()
	payload, err := proto.Marshal(msg)
	if err != nil {
		f.t.Fatal(err)
	}
	id := fmt.Sprintf("%d-%s", nano, safeOutboxID(durableOutboxMessageID(msg)))
	if err := os.WriteFile(filepath.Join(f.dir, id+".pb"), payload, 0o600); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func sentOn(conn *streamConn) []*ipcpb.ControlMessage {
	stream := conn.stream.(*fakeControlStream)
	stream.sendMu.Lock()
	defer stream.sendMu.Unlock()
	return append([]*ipcpb.ControlMessage(nil), stream.sent...)
}

func droppedMsg(segment, reason string, uploaded bool, startMs, endMs int64, size uint64) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DvrSegmentDropped{DvrSegmentDropped: &ipcpb.DVRSegmentDropped{
		DvrHash: "dvr", SegmentName: segment, Reason: reason, WasUploaded: uploaded,
		MediaStartMs: startMs, MediaEndMs: endMs, SizeBytes: size,
	}}}
}

func uploadedMsg(segment string) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_MarkDvrSegmentUploaded{
		MarkDvrSegmentUploaded: &ipcpb.MarkDVRSegmentUploaded{DvrHash: "dvr", SegmentName: segment, SizeBytes: 10},
	}}
}

func stoppedMsg(hash string) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_DvrStopped{
		DvrStopped: &ipcpb.DVRStopped{DvrHash: hash, Status: "completed"},
	}}
}

func TestRepeatedReclaimWhileDisconnectedKeepsOneRowPerSegment(t *testing.T) {
	f := newDurableOutboxFixture(t)
	for range 5 {
		f.reclaim("0.ts", "1.ts")
	}
	f.requireRows(2, "five reclaim requests for two missing segments")
}

// The in-flight report may already have been handled, so a request that
// arrives later gets one new row. It waits, and later duplicates join it.
func TestRepeatedReclaimWhileInFlightHoldsOneSuccessor(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	for range 5 {
		f.reclaim("0.ts")
	}
	f.requireRows(2, "five reclaim requests with the first unanswered")
	sent := sentOn(conn)
	if len(sent) != 1 {
		t.Fatalf("sent %d reports for one unanswered segment, want 1", len(sent))
	}
	first := sent[0].GetDurableDeliveryId()
	f.ack(conn, first)
	sent = sentOn(conn)
	if len(sent) != 2 || sent[1].GetDurableDeliveryId() == first {
		t.Fatalf("the waiting report was not sent under its own id after the ack: %v", sent)
	}
	f.ack(conn, sent[1].GetDurableDeliveryId())
	f.requireRows(0, "both reports acknowledged")
}

func TestRepeatedReclaimJoinsARefusedRowAndKeepsItsID(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.reclaim("0.ts")
	id := sentOn(conn)[0].GetDurableDeliveryId()
	f.refuse(conn, id)
	for range 5 {
		f.reclaim("0.ts")
	}
	f.requireRows(1, "five reclaim requests after a refusal")
	if got := len(sentOn(conn)); got != 1 {
		t.Fatalf("a duplicate bypassed the refused row's backoff: %d sends", got)
	}
	f.now = f.now.Add(10 * time.Minute)
	f.drain(conn)
	sent := sentOn(conn)
	if len(sent) != 2 || sent[1].GetDurableDeliveryId() != id {
		t.Fatalf("refused row was not resent under %s: %v", id, sent)
	}
}

func TestDifferentSegmentResultsAreNeverMerged(t *testing.T) {
	f := newDurableOutboxFixture(t)
	msgs := []*ipcpb.ControlMessage{
		droppedMsg("0.ts", "missing_at_startup", false, 0, 0, 0),
		droppedMsg("0.ts", "missing_at_startup", false, 1000, 3000, 0),
		droppedMsg("0.ts", "missing_at_startup", false, 1000, 3000, 42),
		droppedMsg("0.ts", "artifact_terminal", false, 1000, 3000, 42),
		uploadedMsg("0.ts"),
		droppedMsg("0.ts", "chapter_reclaim", true, 0, 0, 0),
		droppedMsg("0.ts", "disk_pressure", true, 0, 0, 0),
		droppedMsg("1.ts", "chapter_reclaim", true, 0, 0, 0),
		droppedMsg("0.ts", "chapter_reclaim", true, 0, 0, 0),
	}
	for _, msg := range msgs {
		f.send(msg)
	}
	f.requireRows(len(msgs), "distinct results")
	files, err := filepath.Glob(filepath.Join(f.dir, "*.pb"))
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range files {
		payload, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var got ipcpb.ControlMessage
		if err := proto.Unmarshal(payload, &got); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(&got, msgs[i]) {
			t.Fatalf("row %d changed: %v, want %v", i, &got, msgs[i])
		}
	}
}

// Foghorn turns a drop that overtakes the upload into a state the upload can
// no longer change, so the drop waits, also across the upload's backoff.
func TestDropWaitsForItsSegmentsUploadReport(t *testing.T) {
	for _, wasUploaded := range []bool{true, false} {
		t.Run(fmt.Sprintf("was_uploaded=%v", wasUploaded), func(t *testing.T) {
			f := newDurableOutboxFixture(t)
			conn := f.connect("a")
			f.send(uploadedMsg("0.ts"))
			upload := sentOn(conn)[0].GetDurableDeliveryId()
			f.refuse(conn, upload)
			f.send(droppedMsg("0.ts", "disk_pressure", wasUploaded, 1000, 3000, 0))
			f.send(droppedMsg("1.ts", "disk_pressure", wasUploaded, 1000, 3000, 0))
			sent := sentOn(conn)
			if len(sent) != 2 || sent[1].GetDvrSegmentDropped().GetSegmentName() != "1.ts" {
				t.Fatalf("drop overtook its segment's upload report, or another segment waited: %v", sent)
			}
			f.now = f.now.Add(10 * time.Minute)
			f.drain(conn)
			f.ack(conn, upload)
			sent = sentOn(conn)
			if last := sent[len(sent)-1].GetDvrSegmentDropped(); last.GetSegmentName() != "0.ts" {
				t.Fatalf("drop was not sent once the upload report was applied: %v", sent)
			}
		})
	}
}

func TestUploadReportNeverWaitsForAnEarlierDrop(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.send(droppedMsg("0.ts", "missing_at_startup", false, 0, 0, 0))
	f.refuse(conn, sentOn(conn)[0].GetDurableDeliveryId())
	f.send(uploadedMsg("0.ts"))
	if sent := sentOn(conn); len(sent) != 2 || sent[1].GetMarkDvrSegmentUploaded() == nil {
		t.Fatalf("upload report waited for a refused drop: %v", sent)
	}
}

// Foghorn refuses a loss without media timing for as long as the segment has
// no ledger row. A later report that has the timing must still get through.
func TestRefusedLossWithoutTimingDoesNotBlockLossWithTiming(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.send(droppedMsg("0.ts", "missing_at_startup", false, 0, 0, 0))
	f.refuse(conn, sentOn(conn)[0].GetDurableDeliveryId())
	f.send(droppedMsg("0.ts", "missing_at_startup", false, 1000, 3000, 0))
	if sent := sentOn(conn); len(sent) != 2 || sent[1].GetDvrSegmentDropped().GetMediaStartMs() != 1000 {
		t.Fatalf("loss with timing was held: %v", sent)
	}
}

// The first report may have been handled before the second request existed,
// and Foghorn answers a resend of it from memory. The second keeps its own row.
func TestLateAckAfterReconnectLeavesTheNewerReport(t *testing.T) {
	f := newDurableOutboxFixture(t)
	first := f.connect("a")
	f.reclaim("0.ts")
	firstID := sentOn(first)[0].GetDurableDeliveryId()
	second := f.connect("b")
	f.reclaim("0.ts")
	f.reclaim("0.ts")
	f.requireRows(2, "an uncertain report and its successor")
	if sent := sentOn(second); len(sent) != 1 || sent[0].GetDurableDeliveryId() != firstID {
		t.Fatalf("resends after reconnect = %v, want only %s", sent, firstID)
	}
	f.ack(first, firstID)
	f.requireRows(1, "late ack for the first report")
	f.drain(second)
	sent := sentOn(second)
	if len(sent) != 2 || sent[1].GetDurableDeliveryId() == firstID {
		t.Fatalf("newer report was not delivered under its own id: %v", sent)
	}
}

func TestRestartKeepsIDsAndNeverJoinsARowThatMayHaveBeenSent(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.reclaim("0.ts")
	id := sentOn(conn)[0].GetDurableDeliveryId()
	f.restart()
	for range 3 {
		f.reclaim("0.ts")
	}
	f.requireRows(2, "duplicates after a restart")
	conn = f.connect("b")
	if sent := sentOn(conn); len(sent) != 1 || sent[0].GetDurableDeliveryId() != id {
		t.Fatalf("sends after restart = %v, want only %s", sent, id)
	}
}

// Keeping the newest of equivalent neighbours is safe whichever of them
// Foghorn handled: it can only have handled the newest after the older ones.
func TestStartupRemovesExistingDuplicatesAndKeepsTheNewest(t *testing.T) {
	f := newDurableOutboxFixture(t)
	base := f.now.Add(-time.Hour).UnixNano()
	f.writeLegacy(base, droppedMsg("0.ts", "chapter_reclaim", true, 0, 0, 900))
	newest := f.writeLegacy(base+1, droppedMsg("0.ts", "chapter_reclaim", true, 0, 0, 0))
	upload := f.writeLegacy(base+2, uploadedMsg("0.ts"))
	afterUpload := f.writeLegacy(base+3, droppedMsg("0.ts", "chapter_reclaim", true, 0, 0, 0))
	noTiming := f.writeLegacy(base+4, droppedMsg("1.ts", "missing_at_startup", false, 0, 0, 0))
	timing := f.writeLegacy(base+5, droppedMsg("1.ts", "missing_at_startup", false, 1000, 3000, 0))
	f.restart()
	got := map[string]bool{}
	for _, path := range durableOutboxRows(t, f.dir) {
		got[durableDeliveryIDForPath(path)] = true
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("row %s mode=%v err=%v", path, info.Mode(), err)
		}
	}
	want := []string{newest, upload, afterUpload, noTiming, timing}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("startup removed %s; kept %v", id, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("startup kept %d rows, want %d: %v", len(got), len(want), got)
	}
}

func TestRefusedRowBacksOffExponentiallyWithJitter(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.send(stoppedMsg("one"))
	id := sentOn(conn)[0].GetDurableDeliveryId()
	for i, ceiling := range []time.Duration{
		20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute,
	} {
		f.refuse(conn, id)
		before := len(sentOn(conn))
		start := f.now
		f.now = start.Add(ceiling/2 - time.Millisecond)
		f.drain(conn)
		if len(sentOn(conn)) != before {
			t.Fatalf("refusal %d: resent before %s", i+1, ceiling/2)
		}
		f.now = start.Add(ceiling)
		f.drain(conn)
		if len(sentOn(conn)) != before+1 {
			t.Fatalf("refusal %d: not resent by %s", i+1, ceiling)
		}
	}
	f.ack(conn, id)
	f.requireRows(0, "accepted after refusals")
	f.send(stoppedMsg("one"))
	next := sentOn(conn)[len(sentOn(conn))-1].GetDurableDeliveryId()
	f.refuse(conn, next)
	f.now = f.now.Add(20 * time.Second)
	before := len(sentOn(conn))
	f.drain(conn)
	if len(sentOn(conn)) != before+1 {
		t.Fatal("a new report after a success did not start at the first backoff step")
	}
}

func TestReconnectKeepsRefusedRowsBackedOffAndSendsNewOnes(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.send(stoppedMsg("waiting"))
	f.send(stoppedMsg("resent"))
	waiting, resent := sentOn(conn)[0].GetDurableDeliveryId(), sentOn(conn)[1].GetDurableDeliveryId()
	f.refuse(conn, resent)
	f.now = f.now.Add(20 * time.Second)
	f.drain(conn) // "resent" is in flight again after one refusal
	f.refuse(conn, waiting)
	clearConn()
	f.send(stoppedMsg("new"))
	next := f.connect("b")
	sent := sentOn(next)
	if len(sent) != 1 || sent[0].GetDvrStopped().GetDvrHash() != "new" {
		t.Fatalf("sends right after reconnect = %v, want only the new report", sent)
	}
	f.now = f.now.Add(20 * time.Second)
	f.drain(next)
	if got := len(sentOn(next)); got != 3 {
		t.Fatalf("sends once the first backoff step passed = %d, want 3", got)
	}
}

func TestOneClassCannotBlockOthersAndRefillsOnAck(t *testing.T) {
	f := newDurableOutboxFixture(t)
	for i := range 500 {
		f.writeLegacy(f.now.Add(-time.Hour).UnixNano()+int64(i), droppedMsg(fmt.Sprintf("%d.ts", i), "chapter_reclaim", true, 0, 0, 0))
	}
	f.restart()
	conn := f.connect("a")
	if got := len(sentOn(conn)); got != 64 {
		t.Fatalf("a restarted Helmsman sent %d drops at once, want 64", got)
	}
	f.send(stoppedMsg("important"))
	if sent := sentOn(conn); len(sent) != 65 || sent[64].GetDvrStopped() == nil {
		t.Fatalf("another class waited behind the drops: %d sends", len(sent))
	}

	// Refusing the whole window lets the next untried rows go.
	for _, msg := range sentOn(conn)[:64] {
		f.refuse(conn, msg.GetDurableDeliveryId())
	}
	if got := len(sentOn(conn)); got <= 65 || got > 65+64 {
		t.Fatalf("sends after a refused window = %d, want more than 65 and at most 129", got)
	}

	// Accepting everything, as acks arrive, empties the outbox without
	// waiting for a heartbeat once the refused rows are due.
	f.now = f.now.Add(10 * time.Minute)
	f.drain(conn)
	for i := 64; i < len(sentOn(conn)); i++ {
		f.ack(conn, sentOn(conn)[i].GetDurableDeliveryId())
	}
	f.requireRows(0, "every sent row acknowledged")
}

// Foghorn may hold a report for a while, or lose an answer while the
// connection stays up. The class keeps moving without resending that row.
func TestUnansweredRowsStopCountingAgainstTheirClass(t *testing.T) {
	f := newDurableOutboxFixture(t)
	for i := range 100 {
		f.send(droppedMsg(fmt.Sprintf("%d.ts", i), "chapter_reclaim", true, 0, 0, 0))
	}
	conn := f.connect("a")
	if got := len(sentOn(conn)); got != 64 {
		t.Fatalf("first window = %d sends, want 64", got)
	}
	f.now = f.now.Add(61 * time.Second)
	f.drain(conn)
	seen := map[string]bool{}
	for _, msg := range sentOn(conn) {
		if seen[msg.GetDurableDeliveryId()] {
			t.Fatalf("%s was resent on the same connection", msg.GetDurableDeliveryId())
		}
		seen[msg.GetDurableDeliveryId()] = true
	}
	if len(seen) != 100 {
		t.Fatalf("%d rows sent after the window expired, want 100", len(seen))
	}
}

// A Foghorn without acks confirms at each heartbeat, so a window that only
// acks refill would slow it to one window per heartbeat.
func TestOlderFoghornGetsEveryRowAndReleasesWaitingReports(t *testing.T) {
	f := newDurableOutboxFixture(t)
	for i := range 100 {
		f.send(droppedMsg(fmt.Sprintf("%d.ts", i), "chapter_reclaim", true, 0, 0, 0))
	}
	conn := &streamConn{stream: &fakeControlStream{}, epoch: "old", delivery: newDurableDeliveryContract()}
	conn.delivery.observe(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ConfigSeed{ConfigSeed: &ipcpb.ConfigSeed{}}})
	publishConn(conn)
	f.drain(conn)
	if got := len(sentOn(conn)); got != 100 {
		t.Fatalf("older Foghorn got %d rows, want 100", got)
	}
	f.send(droppedMsg("0.ts", "chapter_reclaim", true, 0, 0, 0))
	if got := len(sentOn(conn)); got != 100 {
		t.Fatalf("duplicate of an unconfirmed row was sent: %d sends", got)
	}
	heartbeat := func() {
		if err := sendHeartbeatAndConfirmDurableOutbox(conn, &ipcpb.ControlMessage{
			Payload: &ipcpb.ControlMessage_Heartbeat{Heartbeat: &ipcpb.Heartbeat{}},
		}); err != nil {
			t.Fatal(err)
		}
		f.drain(conn)
	}
	heartbeat()
	f.requireRows(1, "the waiting duplicate after a heartbeat")
	heartbeat()
	f.requireRows(0, "the duplicate after the next heartbeat")
}

// Row names order the outbox and identify deliveries, so a clock that steps
// back must not put a newer result first or reuse an id.
func TestRowNamesKeepIncreasingWhenTheClockStepsBack(t *testing.T) {
	f := newDurableOutboxFixture(t)
	future := f.writeLegacy(time.Now().Add(time.Hour).UnixNano(), uploadedMsg("0.ts"))
	f.restart()
	f.send(droppedMsg("0.ts", "disk_pressure", true, 0, 0, 0))
	files, err := filepath.Glob(filepath.Join(f.dir, "*.pb"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || durableDeliveryIDForPath(files[0]) != future {
		t.Fatalf("newer drop sorts before the older upload report: %v", files)
	}
}

// A duplicate only joins a row that is really on disk.
func TestDuplicateIsPersistedWhenItsRowIsGoneFromDisk(t *testing.T) {
	f := newDurableOutboxFixture(t)
	f.reclaim("0.ts")
	for _, path := range durableOutboxRows(t, f.dir) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	f.reclaim("0.ts")
	f.requireRows(1, "duplicate after its row disappeared")
}

// Foghorn may have received a row whose Send failed, so a later duplicate
// cannot rely on that row being handled again.
func TestDuplicateAfterAFailedSendGetsItsOwnRow(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := ackConn("a")
	conn.stream.(*fakeControlStream).sendErr = errors.New("stream closed")
	publishConn(conn)
	f.reclaim("0.ts")
	clearConn()
	f.reclaim("0.ts")
	f.reclaim("0.ts")
	f.requireRows(2, "a possibly sent report and its successor")
}

func TestReportDoesNotWaitForARowRemovedFromDisk(t *testing.T) {
	for _, inflight := range []bool{false, true} {
		t.Run(fmt.Sprintf("inflight=%v", inflight), func(t *testing.T) {
			f := newDurableOutboxFixture(t)
			conn := f.connect("a")
			f.send(uploadedMsg("0.ts"))
			if !inflight {
				f.refuse(conn, sentOn(conn)[0].GetDurableDeliveryId())
			}
			f.send(droppedMsg("0.ts", "disk_pressure", true, 0, 0, 0))
			if got := len(sentOn(conn)); got != 1 {
				t.Fatalf("drop did not wait: %d sends", got)
			}
			for _, path := range durableOutboxRows(t, f.dir) {
				if durableOutboxClass(filepath.Base(path)) == durableClassSegmentUploaded {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			next := f.connect("b")
			if sent := sentOn(next); len(sent) != 1 || sent[0].GetDvrSegmentDropped() == nil {
				t.Fatalf("drop still waits for a removed row: %v", sent)
			}
		})
	}
}
