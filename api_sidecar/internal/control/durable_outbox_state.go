package control

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

// The files in the outbox directory are the durable truth. durableOutboxState
// holds what decides when a row is sent and whether a new report repeats one
// already stored. It is rebuilt from the files after a restart.
//
// Rows are sent under these rules:
//
//   - A refused row waits out an exponential, jittered backoff. Only its own
//     success ends it; a reconnect keeps it. A refused update result instead
//     waits updateResultRetryDelay each time, and a reconnect adds no wait:
//     Foghorn fails an update whose result is late.
//   - On a connection that acks rows, each lane (message class, split into
//     rows never refused and refused rows) has at most
//     durableOutboxLaneWindow recently sent, unanswered rows. A failing class
//     cannot hold back another one, and retries cannot hold back new rows.
//     Acks refill a lane. A row stops counting after durableOutboxAnswerWait,
//     but is not resent until the connection ends.
//   - Reports about one DVR segment wait for each other where Foghorn's result
//     depends on their order; see durableSegmentReport.waitsFor.
//
// Only DVRSegmentDropped reports are merged, and only with the segment's
// newest stored report when both state the same fact. That row must be
// certain to be handled after the new report was made. That holds if it was
// never sent, or if every send of it was refused: Foghorn remembers only
// deliveries it handled successfully. A row in flight, requeued by a
// reconnect or found at startup may already have been handled, and Foghorn
// would answer its resend from memory. The new report then gets its own row
// and id, waits for the uncertain one, and absorbs later duplicates.
type durableOutboxState struct {
	dir       string
	lastNano  int64
	rows      map[string]*durableRow
	inflight  map[string]*durableRow
	segments  map[string][]*durableSegmentReport
	reports   map[string]*durableSegmentReport
	limited   map[durableOutboxLane]struct{}
	releaseID map[string]struct{}
}

type durableRow struct {
	refusals  int
	notBefore time.Time
	sentAt    time.Time
	lane      durableOutboxLane
	// uncertain marks a row whose last send ended without an answer, or
	// whose sends before a restart are unknown.
	uncertain bool
}

type durableOutboxLane struct {
	class   string
	refused bool
}

const (
	durableOutboxLaneWindow = 64
	durableOutboxAnswerWait = time.Minute

	// The first refusal waits 10 to 20 seconds; the ceiling doubles with
	// every further refusal up to durableOutboxRetryMax.
	durableOutboxRetryBase = 20 * time.Second
	durableOutboxRetryMax  = 5 * time.Minute
	updateResultRetryDelay = 10 * time.Second

	durableClassSegmentUploaded = "dvr-segment-uploaded"
	durableClassSegmentDropped  = "dvr-segment-dropped"
	durableClassUpdateResult    = "update-apply"
)

// durableOutboxClasses are the row-name prefixes of durableOutboxMessageID,
// longest first where one starts with another. Rows named after a request id
// share the empty class.
var durableOutboxClasses = []string{
	durableClassSegmentUploaded, durableClassSegmentDropped, "artifact-deleted", "config-seed-apply",
	durableClassUpdateResult, "processing", "thumbnail", "sync", "dvr",
}

// durableOutboxMemory is guarded by durableOutboxMu.
var durableOutboxMemory = newDurableOutboxState("")

func newDurableOutboxState(dir string) *durableOutboxState {
	return &durableOutboxState{
		dir:       dir,
		rows:      make(map[string]*durableRow),
		inflight:  make(map[string]*durableRow),
		segments:  make(map[string][]*durableSegmentReport),
		reports:   make(map[string]*durableSegmentReport),
		limited:   make(map[durableOutboxLane]struct{}),
		releaseID: make(map[string]struct{}),
	}
}

// durableOutboxStateLocked returns the state for dir, reading the segment
// reports already stored there when this process has not seen it yet.
func durableOutboxStateLocked(dir string) (*durableOutboxState, error) {
	if durableOutboxMemory.dir == dir {
		return durableOutboxMemory, nil
	}
	state, err := loadDurableOutboxState(dir)
	if err != nil {
		return nil, err
	}
	durableOutboxMemory = state
	return state, nil
}

func loadDurableOutboxState(dir string) (*durableOutboxState, error) {
	state := newDurableOutboxState(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return nil, err
	}
	var segmentFiles []string
	for _, entry := range entries {
		name := entry.Name()
		if nano, _, ok := strings.Cut(name, "-"); ok {
			if value, parseErr := strconv.ParseInt(nano, 10, 64); parseErr == nil {
				state.lastNano = max(state.lastNano, value)
			}
		}
		if !strings.HasSuffix(name, ".pb") && !strings.Contains(name, ".pb.sent.") {
			continue
		}
		switch durableOutboxClass(name) {
		case durableClassSegmentUploaded, durableClassSegmentDropped:
			segmentFiles = append(segmentFiles, name)
		}
	}
	sort.Strings(segmentFiles)
	for _, name := range segmentFiles {
		payload, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			// The drain reports and eventually quarantines an unreadable row.
			ControlOutboxScanErrors.WithLabelValues("load_read").Inc()
			continue
		}
		var msg ipcpb.ControlMessage
		if proto.Unmarshal(payload, &msg) != nil {
			continue
		}
		id := name[:strings.Index(name, ".pb")]
		row := state.row(id)
		row.uncertain = true
		if !strings.HasSuffix(name, ".pb") {
			state.inflight[id] = row
		}
		state.addReport(id, &msg)
	}
	return state, nil
}

// collapseDuplicates removes every stored drop report whose next report for
// the segment states the same fact, and keeps the newest. Foghorn can only
// have handled the newest after all of them were made, so delivering it
// covers the others whichever of them Foghorn already handled.
func (s *durableOutboxState) collapseDuplicates() error {
	var duplicates []string
	for _, reports := range s.segments {
		for i := 0; i+1 < len(reports); i++ {
			if reports[i].sameDrop(reports[i+1]) {
				duplicates = append(duplicates, reports[i].id)
			}
		}
	}
	if len(duplicates) == 0 {
		return nil
	}
	// The rows that stay must be durable before the ones they cover go.
	if err := syncDurableOutboxDir(s.dir); err != nil {
		return err
	}
	for _, id := range duplicates {
		if err := os.Remove(filepath.Join(s.dir, id+".pb")); err != nil && !os.IsNotExist(err) {
			return err
		}
		s.forget(id)
		ControlDeliveryOutcomes.WithLabelValues("durable", "coalesced").Inc()
	}
	return nil
}

func durableOutboxClass(name string) string {
	_, id, _ := strings.Cut(name, "-")
	for _, class := range durableOutboxClasses {
		if strings.HasPrefix(id, class+"-") {
			return class
		}
	}
	return ""
}

func (s *durableOutboxState) row(id string) *durableRow {
	row := s.rows[id]
	if row == nil {
		row = &durableRow{}
		s.rows[id] = row
	}
	return row
}

// nextNano keeps row names increasing when the clock steps back, so name
// order stays the order the rows were stored in and no id is used twice.
func (s *durableOutboxState) nextNano() int64 {
	s.lastNano = max(time.Now().UnixNano(), s.lastNano+1)
	return s.lastNano
}

func (s *durableOutboxState) lane(id string) durableOutboxLane {
	row := s.rows[id]
	return durableOutboxLane{class: durableOutboxClass(id), refused: row != nil && row.refusals > 0}
}

func (s *durableOutboxState) unanswered(now time.Time) map[durableOutboxLane]int {
	counts := make(map[durableOutboxLane]int)
	for _, row := range s.inflight {
		if now.Sub(row.sentAt) < durableOutboxAnswerWait {
			counts[row.lane]++
		}
	}
	return counts
}

func (s *durableOutboxState) sent(id string, lane durableOutboxLane, now time.Time) {
	row := s.row(id)
	row.sentAt, row.lane, row.notBefore = now, lane, time.Time{}
	s.inflight[id] = row
}

func (s *durableOutboxState) refused(id string, now time.Time) {
	row := s.row(id)
	delete(s.inflight, id)
	row.refusals++
	if durableOutboxClass(id) == durableClassUpdateResult {
		row.notBefore = now.Add(updateResultRetryDelay)
		return
	}
	row.notBefore = now.Add(durableOutboxRetryDelay(row.refusals))
}

// requeued records that a connection ended before Foghorn answered the row. A
// row refused before waits again, so a reconnect does not resend them all.
func (s *durableOutboxState) requeued(id string, now time.Time) {
	row := s.row(id)
	delete(s.inflight, id)
	row.uncertain = true
	if row.refusals > 0 && durableOutboxClass(id) != durableClassUpdateResult {
		row.notBefore = now.Add(durableOutboxRetryDelay(row.refusals))
	}
}

// forget drops a row that left the outbox and notes whether another report
// was waiting for it.
func (s *durableOutboxState) forget(id string) {
	delete(s.rows, id)
	delete(s.inflight, id)
	delete(s.releaseID, id)
	report := s.reports[id]
	if report == nil {
		return
	}
	delete(s.reports, id)
	reports := s.segments[report.segment]
	for i, other := range reports {
		if other == report {
			reports = append(reports[:i:i], reports[i+1:]...)
			break
		}
	}
	if len(reports) == 0 {
		delete(s.segments, report.segment)
		return
	}
	s.segments[report.segment] = reports
}

// forgetMissingInflight drops in-flight rows whose file was removed by
// something other than Helmsman, so nothing waits for them.
func (s *durableOutboxState) forgetMissingInflight(epoch string) {
	for id := range s.inflight {
		if _, err := os.Stat(filepath.Join(s.dir, id+".pb.sent."+epoch)); os.IsNotExist(err) {
			s.forget(id)
		}
	}
}

// onDisk reports whether a row that is not in flight still has its file.
func (s *durableOutboxState) onDisk(id string) bool {
	_, err := os.Stat(filepath.Join(s.dir, id+".pb"))
	return err == nil || !os.IsNotExist(err)
}

// ackNeedsDrain reports whether Foghorn's answer for a row lets stored rows
// go that the last drain had to leave: a report waiting for this row, or a
// lane whose window is now at most half full.
func (s *durableOutboxState) ackNeedsDrain(released bool, now time.Time) bool {
	if released {
		return true
	}
	if len(s.limited) == 0 {
		return false
	}
	unanswered := s.unanswered(now)
	for lane := range s.limited {
		if unanswered[lane] <= durableOutboxLaneWindow/2 {
			return true
		}
	}
	return false
}

func durableOutboxRetryDelay(refusals int) time.Duration {
	ceiling := durableOutboxRetryBase
	for i := 1; i < refusals && ceiling < durableOutboxRetryMax; i++ {
		ceiling *= 2
	}
	ceiling = min(ceiling, durableOutboxRetryMax)
	jitterRandMu.Lock()
	defer jitterRandMu.Unlock()
	return ceiling/2 + time.Duration(jitterRand.Int63n(int64(ceiling/2)+1))
}

type durableSegmentKind uint8

const (
	durableSegmentUploaded durableSegmentKind = iota
	durableSegmentDeleted
	durableSegmentLost
)

// durableSegmentFact is what a report says about a segment. Request ids and
// report times differ between repeats of one fact and are left out.
type durableSegmentFact struct {
	kind                       durableSegmentKind
	reason, localPath          string
	startMs, endMs, durationMs int64
	sizeBytes                  uint64
}

type durableSegmentReport struct {
	id, segment string
	fact        durableSegmentFact
}

func newDurableSegmentReport(id string, msg *ipcpb.ControlMessage) *durableSegmentReport {
	if uploaded := msg.GetMarkDvrSegmentUploaded(); uploaded != nil {
		return &durableSegmentReport{
			id: id, segment: uploaded.GetDvrHash() + "\x00" + uploaded.GetSegmentName(),
			fact: durableSegmentFact{kind: durableSegmentUploaded, sizeBytes: uploaded.GetSizeBytes()},
		}
	}
	dropped := msg.GetDvrSegmentDropped()
	if dropped == nil {
		return nil
	}
	report := &durableSegmentReport{id: id, segment: dropped.GetDvrHash() + "\x00" + dropped.GetSegmentName()}
	if dropped.GetWasUploaded() {
		// Foghorn only marks the existing ledger row, with this reason. Size,
		// path and timing describe the local file, and the repeats sent for
		// an already missing file do not have them.
		report.fact = durableSegmentFact{kind: durableSegmentDeleted, reason: dropped.GetReason()}
		return report
	}
	// Foghorn may insert a ledger row from a loss, so all of it matters.
	report.fact = durableSegmentFact{
		kind: durableSegmentLost, reason: dropped.GetReason(), localPath: dropped.GetLocalPath(),
		startMs: dropped.GetMediaStartMs(), endMs: dropped.GetMediaEndMs(),
		durationMs: dropped.GetDurationMs(), sizeBytes: dropped.GetSizeBytes(),
	}
	return report
}

func (r *durableSegmentReport) sameDrop(other *durableSegmentReport) bool {
	return r.fact.kind != durableSegmentUploaded && r.fact == other.fact
}

// waitsFor reports whether r must not be sent before Foghorn has handled the
// earlier report for the same segment:
//
//   - An upload never waits. Foghorn cannot mark a lost or deleted segment
//     uploaded, so the sooner it arrives the better.
//   - A deletion waits for every earlier report. Ahead of an upload it would
//     discard the upload's result, and ahead of a loss it would hide the loss.
//   - A loss waits for an earlier upload or deletion, and for an earlier
//     report of the same loss. It does not wait for a different loss: Foghorn
//     refuses a loss without media timing while the segment has no ledger
//     row, and a later report that has the timing must get past it.
func (r *durableSegmentReport) waitsFor(earlier *durableSegmentReport) bool {
	switch r.fact.kind {
	case durableSegmentDeleted:
		return true
	case durableSegmentLost:
		return earlier.fact.kind != durableSegmentLost || r.sameDrop(earlier)
	default:
		return false
	}
}

func (s *durableOutboxState) addReport(id string, msg *ipcpb.ControlMessage) {
	if report := newDurableSegmentReport(id, msg); report != nil {
		s.reports[id] = report
		s.segments[report.segment] = append(s.segments[report.segment], report)
	}
}

// mustWait reports whether an earlier report for the row's segment has to be
// handled first, and marks that report so its ack sends this row.
func (s *durableOutboxState) mustWait(id string) bool {
	report := s.reports[id]
	if report == nil {
		return false
	}
	for _, earlier := range s.segments[report.segment] {
		if earlier == report {
			break
		}
		if !report.waitsFor(earlier) {
			continue
		}
		if _, sent := s.inflight[earlier.id]; !sent && !s.onDisk(earlier.id) {
			s.forget(earlier.id)
			return s.mustWait(id)
		}
		s.releaseID[earlier.id] = struct{}{}
		return true
	}
	return false
}

// storedDuplicate reports whether msg repeats the segment's newest stored
// report and that report is certain to be handled after msg was made.
func (s *durableOutboxState) storedDuplicate(msg *ipcpb.ControlMessage) bool {
	report := newDurableSegmentReport("", msg)
	if report == nil {
		return false
	}
	stored := s.segments[report.segment]
	if len(stored) == 0 {
		return false
	}
	newest := stored[len(stored)-1]
	if !newest.sameDrop(report) {
		return false
	}
	if row := s.rows[newest.id]; row != nil && row.uncertain {
		return false
	}
	if _, sent := s.inflight[newest.id]; sent {
		return false
	}
	_, err := os.Stat(filepath.Join(s.dir, newest.id+".pb"))
	return err == nil
}
