package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// fakeRecordingMist answers Mist API calls for a processing stream whose
// source has fully arrived (lastms frozen at the chapter end) while its
// recording push reports its own position in push_list.
type fakeRecordingMist struct {
	mu            sync.Mutex
	stream        string
	target        string
	pushID        int
	sourceLastMs  float64
	recorderMs    float64
	recorderBytes float64
	listPush      bool
}

func (f *fakeRecordingMist) set(recorderMs, recorderBytes float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorderMs, f.recorderBytes = recorderMs, recorderBytes
}

func (f *fakeRecordingMist) serve(t *testing.T) *mist.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		body := map[string]any{
			"authorize": map[string]any{"status": "OK"},
			"active_streams": map[string]any{
				f.stream: map[string]any{"lastms": f.sourceLastMs},
			},
		}
		pushes := []any{}
		if f.listPush {
			pushes = append(pushes, []any{
				float64(f.pushID), f.stream, f.target, f.target, []any{},
				map[string]any{"mediatime": f.recorderMs, "bytes": f.recorderBytes, "active_ms": float64(0)},
			})
		}
		body["push_list"] = pushes
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return mist.NewClient(logging.NewLogger(), mist.ClientConfig{BaseURL: srv.URL})
}

func newFakeRecordingMist(t *testing.T) (*fakeRecordingMist, string) {
	outputPath := filepath.Join(t.TempDir(), "chapter.mkv")
	return &fakeRecordingMist{
		stream:       "processing+chapter",
		target:       processingMuxTargetURIWithSelectors(outputPath, "source", "all"),
		pushID:       4242,
		sourceLastMs: 1799979,
		listPush:     true,
	}, outputPath
}

const recorderProgressTick = 5 * time.Second

// Staging rc6: a 30-minute chapter's source was fully buffered (lastms
// 1799979) while its recorder, the slowest reader holding the feed back, was
// still writing. An attempt whose recorder keeps advancing is not stalled,
// however long it trails the source.
func TestRecorderStallWatchKeepsRecorderAdvancingBehindArrivedSource(t *testing.T) {
	fake, outputPath := newFakeRecordingMist(t)
	client := fake.serve(t)
	start := time.Unix(1_760_000_000, 0)
	watch := newRecorderStallWatch(start)
	recorderMs, recorderBytes := 600_000.0, 50_000_000.0
	for tick := 1; tick <= 60; tick++ {
		recorderMs += 2000
		recorderBytes += 400_000
		fake.set(recorderMs, recorderBytes)
		sample := sampleProcessingRecorderProgress(client, fake.stream, fake.target, fake.pushID, outputPath)
		known, stalledFor := watch.observe(start.Add(time.Duration(tick)*recorderProgressTick), sample)
		if stalledFor >= processingRecorderStallWindow {
			t.Fatalf("tick %d (%s in): advancing recorder at %.0fms judged stalled for %s", tick, time.Duration(tick)*recorderProgressTick, recorderMs, stalledFor)
		}
		if known.mediaMs != int64(recorderMs) {
			t.Fatalf("tick %d: reported position %dms, want the recorder's %.0fms, not the source's", tick, known.mediaMs, recorderMs)
		}
	}
}

// A recorder that stops writing fails within the stall window, even though
// the source finished arriving long ago.
func TestRecorderStallWatchFailsRecorderThatStopsAdvancing(t *testing.T) {
	fake, outputPath := newFakeRecordingMist(t)
	client := fake.serve(t)
	start := time.Unix(1_760_000_000, 0)
	watch := newRecorderStallWatch(start)
	fake.set(900_000, 80_000_000)
	stalledAt := 0
	for tick := 1; tick <= 60 && stalledAt == 0; tick++ {
		// Every other read misses the push, as a push_list that has not
		// listed it or a failed API call does; a missed read is no advance.
		fake.mu.Lock()
		fake.listPush = tick%2 == 1
		fake.mu.Unlock()
		sample := sampleProcessingRecorderProgress(client, fake.stream, fake.target, fake.pushID, outputPath)
		if _, stalledFor := watch.observe(start.Add(time.Duration(tick)*recorderProgressTick), sample); stalledFor >= processingRecorderStallWindow {
			stalledAt = tick
		}
	}
	// Tick 1 is the recorder's last advance (its first report); the window
	// runs out one window later.
	want := 1 + int(processingRecorderStallWindow/recorderProgressTick)
	if stalledAt != want {
		t.Fatalf("stopped recorder judged stalled at tick %d, want tick %d (%s after its last write)", stalledAt, want, processingRecorderStallWindow)
	}
}

// The output file growing on disk is recorder progress even when Mist has not
// listed the push's status.
func TestRecorderStallWatchCountsOutputFileGrowth(t *testing.T) {
	fake, outputPath := newFakeRecordingMist(t)
	fake.listPush = false
	client := fake.serve(t)
	start := time.Unix(1_760_000_000, 0)
	watch := newRecorderStallWatch(start)
	f, err := os.Create(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	chunk := make([]byte, 1024)
	for tick := 1; tick <= 60; tick++ {
		if _, err := f.Write(chunk); err != nil {
			t.Fatal(err)
		}
		sample := sampleProcessingRecorderProgress(client, fake.stream, fake.target, 0, outputPath)
		if _, stalledFor := watch.observe(start.Add(time.Duration(tick)*recorderProgressTick), sample); stalledFor >= processingRecorderStallWindow {
			t.Fatalf("tick %d: growing output file judged stalled for %s", tick, stalledFor)
		}
	}
}

// renditionReport is one MistProcAV segment report for a video rendition.
func renditionReport(width, height int, sinkMs int64) ProcessAVSegmentCompleteEvent {
	return ProcessAVSegmentCompleteEvent{StreamName: "processing+x", TrackType: "video", OutputCodec: "H264", OutputWidth: width, OutputHeight: height, OutputFrames: sinkMs / 40, SinkMs: sinkMs}
}

// A 2160p HEVC source transcoded in software to four rungs: the recorder
// writes nothing past its header while it waits for the slowest rung to cross
// a cluster boundary, yet every rung keeps producing at about 0.04x. That
// attempt is waiting on its renditions, not stalled, while the slowest one can
// still finish before the deadline.
func TestProcessingRecorderWaitingOnAdvancingRenditionsIsNotStalled(t *testing.T) {
	start := time.Now()
	renditions := &renditionProgressWatch{}
	rungs := [][2]int{{1190, 1080}, {792, 720}, {528, 480}, {396, 360}}
	recorder := newRecorderStallWatch(start)
	deadline := start.Add(4 * time.Hour)
	const sourceEndMs = 60000
	for tick := 1; tick <= 120; tick++ { // ten minutes
		now := start.Add(time.Duration(tick) * recorderProgressTick)
		for i, rung := range rungs {
			// 0.04x for the slowest rung, faster for the smaller ones.
			renditions.observe(now, renditionReport(rung[0], rung[1], int64(float64(tick)*float64(recorderProgressTick.Milliseconds())*0.04*float64(i+1))))
		}
		_, stalledFor := recorder.observe(now, processingRecorderProgress{fileBytes: 751, fileSeen: true, pushSeen: true})
		stalled, tooSlow := processingStallVerdict(now, stalledFor, renditions, sourceEndMs, deadline)
		if stalled || tooSlow != nil {
			t.Fatalf("tick %d (%s in): recorder waiting on advancing renditions judged stalled=%t tooSlow=%v", tick, now.Sub(start), stalled, tooSlow)
		}
	}
}

// The same wait ends as a stall once one rendition stops producing: the
// recorder cannot write past it, and the stall names that rendition.
func TestProcessingRecorderWaitingOnAStoppedRenditionStalls(t *testing.T) {
	start := time.Now()
	renditions := &renditionProgressWatch{}
	recorder := newRecorderStallWatch(start)
	deadline := start.Add(4 * time.Hour)
	stalledAt := 0
	for tick := 1; tick <= 120 && stalledAt == 0; tick++ {
		now := start.Add(time.Duration(tick) * recorderProgressTick)
		renditions.observe(now, renditionReport(792, 720, int64(tick)*400))
		stoppedMs := int64(min(tick, 6)) * 200
		renditions.observe(now, renditionReport(1190, 1080, stoppedMs))
		_, stalledFor := recorder.observe(now, processingRecorderProgress{fileBytes: 751, fileSeen: true})
		if stalled, tooSlow := processingStallVerdict(now, stalledFor, renditions, 60000, deadline); tooSlow != nil {
			t.Fatalf("tick %d: %v", tick, tooSlow)
		} else if stalled {
			stalledAt = tick
		}
	}
	// The stopped rung last advanced at tick 6; the stall window runs from there.
	if want := 6 + int(processingRecorderStallWindow/recorderProgressTick); stalledAt != want {
		t.Fatalf("stalled at tick %d, want %d", stalledAt, want)
	}
	if got := renditions.describe(); !strings.Contains(got, "H264 1190x1080 wrote up to 1200ms") {
		t.Fatalf("stall detail %q must name the rendition that stopped", got)
	}
}

// A rendition that keeps advancing, but too slowly to cover the rest of the
// source before the job deadline, ends the attempt with that projection rather
// than waiting out the deadline.
func TestProcessingRenditionTooSlowForDeadlineFails(t *testing.T) {
	start := time.Now()
	renditions := &renditionProgressWatch{}
	recorder := newRecorderStallWatch(start)
	deadline := start.Add(30 * time.Minute)
	var tooSlow error
	for tick := 1; tick <= 40 && tooSlow == nil; tick++ {
		now := start.Add(time.Duration(tick) * recorderProgressTick)
		// 0.04x: 30 minutes cover 72s of a 600s source.
		renditions.observe(now, renditionReport(1190, 1080, int64(tick)*200))
		_, stalledFor := recorder.observe(now, processingRecorderProgress{fileBytes: 751, fileSeen: true})
		var stalled bool
		stalled, tooSlow = processingStallVerdict(now, stalledFor, renditions, 600000, deadline)
		if stalled {
			t.Fatalf("tick %d: an advancing rendition judged stalled", tick)
		}
	}
	if tooSlow == nil || !strings.Contains(tooSlow.Error(), "cannot finish before the job deadline") || !strings.Contains(tooSlow.Error(), "0.040x real time") {
		t.Fatalf("too-slow verdict = %v, want the deadline projection with the rendition's rate", tooSlow)
	}
}

// Reports before the encoder opens, audio reports and finished renditions do
// not hold a recording that has stopped advancing.
func TestRenditionProgressIgnoresReportsThatNameNoRunningRendition(t *testing.T) {
	start := time.Now()
	renditions := &renditionProgressWatch{}
	renditions.observe(start, ProcessAVSegmentCompleteEvent{TrackType: "video", OutputCodec: "none"})
	renditions.observe(start, ProcessAVSegmentCompleteEvent{TrackType: "audio", OutputCodec: "opus", SinkMs: 5000})
	done := renditionReport(640, 360, 60000)
	done.IsFinal = true
	renditions.observe(start, done)
	if _, ok := renditions.slowest(); ok {
		t.Fatal("no running rendition reported, yet one holds the recording")
	}
	if stalled, _ := processingStallVerdict(start.Add(processingRecorderStallWindow), processingRecorderStallWindow, renditions, 60000, start.Add(time.Hour)); !stalled {
		t.Fatal("a recorder stopped past the window with no running rendition must stall")
	}
}
