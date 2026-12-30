package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/updater"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// MistProcAV capabilities as the two Mist lines advertise them. The production
// line reads gopsize as a frame count and advertises no gop_unit; the FFmpeg
// node pipeline line reads it in milliseconds.
const (
	frameCountMistAV  = `{"name":"AV","optional":{"gopsize":[{"name":"GOP Size","type":"uint","default":40}],"tune":{"type":"select","select":[["zerolatency","Low latency"],["animation","Cartoon-like content"],["film","Movie-like content"]],"default":"No tuning (generic)"},"preset":{"type":"select","default":"faster"}}}`
	millisecondMistAV = `{"name":"AV","gop_unit":"ms","renditions":1,"optional":{"common":{"options":{"gopsize":[{"name":"Keyframe interval","type":"selectinput","default":0}]}},"advanced":{"options":{"tune":{"type":"select","select":[["zerolatency","Low latency"],["ull","Ultra low latency"],["animation","Cartoon-like content"],["film","Movie-like content"],["hq","No tuning (generic, hq)"]],"default":"zerolatency"},"preset":{"type":"select","default":"faster"}}}}}`
)

// localMist is a local Mist controller API for the dialect tests: its MistProcAV
// advertises av, and while down is set (or delay passes) a capability read fails.
// Every other request is answered with the controller's identity (config.iid and
// config.version), as Mist answers each request made without "minimal".
type localMist struct {
	reads atomic.Int32
	down  atomic.Bool
	// apiDown fails every request, as a controller that does not answer.
	apiDown atomic.Bool
	// delay holds every capability read before it is answered.
	delay time.Duration
	// hold, while set, holds every capability read until it is closed.
	hold     atomic.Pointer[chan struct{}]
	av       atomic.Pointer[string]
	identity atomic.Pointer[string]
	url      string
}

// serveLocalMist starts a local Mist controller API whose MistProcAV advertises av.
func serveLocalMist(t *testing.T, av string, delay time.Duration) *localMist {
	t.Helper()
	m := &localMist{delay: delay}
	m.replace(av, "controller-1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.apiDown.Load() {
			http.Error(w, "controller down", http.StatusServiceUnavailable)
			return
		}
		var command map[string]any
		if err := json.Unmarshal([]byte(r.URL.Query().Get("command")), &command); err != nil {
			t.Error(err)
		}
		if command["capabilities"] == true {
			m.reads.Add(1)
			time.Sleep(m.delay)
			if hold := m.hold.Load(); hold != nil {
				<-*hold
			}
			if m.down.Load() {
				http.Error(w, "controller busy", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"authorize":{"status":"OK"},"capabilities":{"processes":{"AV":` + *m.av.Load() + `}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"authorize":{"status":"OK"},"active_streams":{},"config":{"iid":"` + *m.identity.Load() + `","version":"3.10 Generic_64"}}`))
	}))
	t.Cleanup(srv.Close)
	m.url = srv.URL
	appconfigtest.Setenv(t, "MISTSERVER_URL", srv.URL)
	return m
}

// replace makes the controller a freshly started one, with instance ID iid,
// whose MistProcAV advertises av.
func (m *localMist) replace(av, iid string) {
	m.av.Store(&av)
	m.identity.Store(&iid)
}

// holdCapabilityReads holds capability reads until the returned func is called.
func (m *localMist) holdCapabilityReads(t *testing.T) func() {
	t.Helper()
	hold := make(chan struct{})
	m.hold.Store(&hold)
	var once sync.Once
	release := func() {
		once.Do(func() {
			m.hold.Store(nil)
			close(hold)
		})
	}
	t.Cleanup(release)
	return release
}

// waitForReads waits until the controller answered want capability reads.
func (m *localMist) waitForReads(t *testing.T, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for m.reads.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("capability reads = %d, want %d", m.reads.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// localMistWithAV serves a local Mist controller API whose MistProcAV advertises
// av, and counts the capability reads.
func localMistWithAV(t *testing.T, av string) *atomic.Int32 {
	t.Helper()
	return &serveLocalMist(t, av, 0).reads
}

func decodeProcesses(t *testing.T, body string) []map[string]any {
	t.Helper()
	var processes []map[string]any
	if err := json.Unmarshal([]byte(body), &processes); err != nil {
		t.Fatalf("process list %q: %v", body, err)
	}
	return processes
}

// A Livepeer rung that carries gopsize in frames: the local fallback hands it
// to the local MistProcAV in the unit that MistProcAV reads.
const livepeerConfigWithGOPSize = `{"process":"Livepeer","source":"live+gop","target_profiles":[{"name":"720p","profile":"H264ConstrainedHigh","height":720,"bitrate":3000000,"fps":30,"gopsize":60},{"name":"360p","profile":"H264ConstrainedHigh","height":360,"bitrate":800000,"gopsize":60}]}`

func TestLocalFallbackGOPSizeFollowsLocalMistGOPUnit(t *testing.T) {
	for _, tc := range []struct {
		name string
		av   string
		// want is each rendition's gopsize; nil means none is sent.
		want []any
	}{
		// A frame count stays a frame count, exactly as before.
		{"frame-count MistProcAV", frameCountMistAV, []any{float64(60), float64(60)}},
		// 60 frames at 30 fps is 2000 ms. Without a frame rate the frame count has no
		// duration, so the rendition follows the source's keyframes.
		{"millisecond MistProcAV", millisecondMistAV, []any{float64(2000), nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reported := stubDegradedReports(t)
			reported.Add(1)
			localMistWithAV(t, tc.av)
			code, body := callProcessReplace(t, processReplaceBody("live+gop", "Livepeer", livepeerConfigWithGOPSize))
			reported.Wait()
			if code != http.StatusOK {
				t.Fatalf("PROCESS_REPLACE answered %d: %s", code, body)
			}
			processes := decodeProcesses(t, body)
			if len(processes) != len(tc.want) {
				t.Fatalf("replacement %s, want %d AV processes", body, len(tc.want))
			}
			for i, want := range tc.want {
				if got := processes[i]["gopsize"]; got != want {
					t.Fatalf("rendition %d gopsize = %v, want %v (replacement %s)", i, got, want, body)
				}
			}
		})
	}
}

// The process list Helmsman answers STREAM_PROCESS with (a processing job's
// admitted policy, or Foghorn's answer) reaches the local MistProcAV in the unit
// it reads gopsize in.
func TestStreamProcessGOPSizeFollowsLocalMistGOPUnit(t *testing.T) {
	const policy = `[{"process":"AV","codec":"H264","resolution":"x720","framerate":25,"gopsize":50}]`
	for _, tc := range []struct {
		name string
		av   string
		want any
	}{
		{"frame-count MistProcAV", frameCountMistAV, float64(50)},
		{"millisecond MistProcAV", millisecondMistAV, float64(2000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupTriggerTest(t, "tenant-gop")
			localMistWithAV(t, tc.av)

			if err := setProcessingProcessOverride("processing+gop", policy, "gop-job", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { clearProcessingProcessOverride("processing+gop") })
			ctx, rec := newWebhookContext("processing+gop")
			HandleStreamProcess(ctx)
			if got := decodeProcesses(t, rec.Body.String())[0]["gopsize"]; got != tc.want {
				t.Fatalf("processing policy gopsize = %v, want %v (%s)", got, tc.want, rec.Body.String())
			}

			stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
				return &control.MistTriggerResult{Response: policy}, nil
			})
			ctx, rec = newWebhookContext("live+gop")
			HandleStreamProcess(ctx)
			if got := decodeProcesses(t, rec.Body.String())[0]["gopsize"]; got != tc.want {
				t.Fatalf("Foghorn's process list gopsize = %v, want %v (%s)", got, tc.want, rec.Body.String())
			}
		})
	}
}

// A process list without AV options to translate is answered as it came, without
// asking the local Mist anything.
func TestStreamProcessWithoutAVOptionsSkipsCapabilityRead(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	reads := localMistWithAV(t, millisecondMistAV)
	const list = `[{"process":"Livepeer","target_profiles":[{"name":"720p","gopsize":60}]},{"process":"Thumbs","gopsize":5}]`
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		return &control.MistTriggerResult{Response: list}, nil
	})
	ctx, rec := newWebhookContext("live+gop")
	HandleStreamProcess(ctx)
	if body := rec.Body.String(); body != list || reads.Load() != 0 {
		t.Fatalf("answered %q after %d capability reads; want the list unchanged and no read", body, reads.Load())
	}
	if !strings.Contains(rec.Body.String(), `"gopsize":60`) {
		t.Fatal("Livepeer gopsize changed")
	}
}

// While the local MistProcAV's dialect is unknown, a frame count is never sent:
// a millisecond MistProcAV would read it as milliseconds. Without gopsize the
// frame-count MistProcAV keeps its 40-frame default and the millisecond one
// follows the source's keyframes.
func TestUnknownLocalMistDialectSendsNoGOPSize(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	mist := serveLocalMist(t, millisecondMistAV, 0)
	mist.down.Store(true)
	const policy = `[{"process":"AV","codec":"H264","framerate":25,"gopsize":50}]`
	if err := setProcessingProcessOverride("processing+gop-unknown", policy, "gop-unknown-job", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clearProcessingProcessOverride("processing+gop-unknown") })
	ctx, rec := newWebhookContext("processing+gop-unknown")
	HandleStreamProcess(ctx)
	processes := decodeProcesses(t, rec.Body.String())
	if gop, set := processes[0]["gopsize"]; set {
		t.Fatalf("unknown dialect sent gopsize %v (%s)", gop, rec.Body.String())
	}
	if _, tuned := processes[0]["tune"]; tuned {
		t.Fatalf("unknown dialect sent a tune: %s", rec.Body.String())
	}
}

// Triggers that arrive while the local Mist does not answer share one capability
// read instead of each starting their own.
func TestConcurrentTriggersDuringOutageShareOneDialectProbe(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	mist := serveLocalMist(t, millisecondMistAV, 300*time.Millisecond)
	mist.down.Store(true)
	const policy = `[{"process":"AV","codec":"H264","framerate":25,"gopsize":50}]`
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		return &control.MistTriggerResult{Response: policy}, nil
	})
	var wg sync.WaitGroup
	bodies := make([]string, 10)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, rec := newWebhookContext("live+gop-outage")
			HandleStreamProcess(ctx)
			bodies[i] = rec.Body.String()
		}()
	}
	wg.Wait()
	if reads := mist.reads.Load(); reads != 1 {
		t.Fatalf("ten triggers during an outage read the capabilities %d times, want once", reads)
	}
	for _, body := range bodies {
		if strings.Contains(body, "gopsize") {
			t.Fatalf("trigger answered a gopsize while the dialect is unknown: %s", body)
		}
	}
}

// A failed controller poll says nothing about the MistProcAV binary: the dialect
// read before it stays the answer.
func TestFailedMistPollKeepsKnownDialect(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	mist := serveLocalMist(t, millisecondMistAV, 0)
	const policy = `[{"process":"AV","codec":"H264","framerate":25,"gopsize":50}]`
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("gopsize = %v, want 2000", got)
	}
	mist.down.Store(true)
	var health mistAPIHealth
	for range mistAPIUnreachableThreshold {
		health.recordFailure()
	}
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("after failed polls gopsize = %v, want the known dialect's 2000", got)
	}
	health.recordSuccess()
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("after recovery gopsize = %v, want 2000", got)
	}
	if reads := mist.reads.Load(); reads != 1 {
		t.Fatalf("polls made the dialect be read %d times, want once", reads)
	}
}

// A Mist update may have replaced MistProcAV: its dialect is unknown until a read
// succeeds, and a frame count is not sent meanwhile.
func TestMistUpdateMakesDialectUnknown(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	mist := serveLocalMist(t, millisecondMistAV, 0)
	const policy = `[{"process":"AV","codec":"H264","framerate":25,"gopsize":50}]`
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("gopsize = %v, want 2000", got)
	}
	mist.down.Store(true)
	updater.NotifyMistChanged()
	if gop, set := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; set {
		t.Fatalf("after a Mist update with the controller not answering, gopsize = %v; want none", gop)
	}
	if reads := mist.reads.Load(); reads != 2 {
		t.Fatalf("a Mist update read the dialect %d times in all, want 2", reads)
	}
}

// Production MistProcAV runs an H264 process that sets no tune and no preset
// with libx264's own tuning and the empty preset, which libx264 reads as preset
// 0 (ultrafast); NVENC keeps its own tune and its p4 preset. The node pipeline
// MistProcAV fills in tune zerolatency and preset faster instead. An H264
// process reaches it with tune hq (no tuning) and preset 0, which give libx264
// and NVENC what production MistProcAV gives them; a process's own tune and
// preset are kept, and other codecs are left as they are.
func TestLocalH264EncodesKeepProductionTuningOnLocalMist(t *testing.T) {
	type tuning struct{ tune, preset any }
	for _, tc := range []struct {
		name string
		av   string
		want tuning
	}{
		{"production MistProcAV", frameCountMistAV, tuning{nil, nil}},
		{"node pipeline MistProcAV", millisecondMistAV, tuning{"hq", "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupTriggerTest(t, "tenant-tune")
			localMistWithAV(t, tc.av)

			// Live: the local fallback for a failed Livepeer ladder.
			_, reported := stubDegradedReports(t)
			reported.Add(1)
			code, body := callProcessReplace(t, processReplaceBody("live+tune", "Livepeer", failedLivepeerConfig))
			reported.Wait()
			if code != http.StatusOK {
				t.Fatalf("PROCESS_REPLACE answered %d: %s", code, body)
			}
			live := decodeProcesses(t, body)
			if len(live) != 2 {
				t.Fatalf("replacement %s, want 2 AV processes", body)
			}
			for _, process := range live {
				if got := (tuning{process["tune"], process["preset"]}); got != tc.want {
					t.Fatalf("live rendition tune/preset = %v, want %v (%s)", got, tc.want, body)
				}
			}

			// VOD: a processing job's admitted policy, including the lookahead
			// memory admission may set and processes that set their own tuning.
			const policy = `[{"process":"AV","codec":"H264","resolution":"x720","encode_threads":4,"lookahead":0},{"process":"AV","codec":"H264","resolution":"x480","tune":"film","preset":"medium"},{"process":"AV","codec":"H264","resolution":"x360","preset":"veryfast"},{"process":"AV","codec":"opus","track_select":"video=none&audio=maxbps"},{"process":"Thumbs"}]`
			if err := setProcessingProcessOverride("processing+tune", policy, "tune-job", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { clearProcessingProcessOverride("processing+tune") })
			ctx, rec := newWebhookContext("processing+tune")
			HandleStreamProcess(ctx)
			vod := decodeProcesses(t, rec.Body.String())
			if got := (tuning{vod[0]["tune"], vod[0]["preset"]}); got != tc.want || vod[0]["lookahead"] != float64(0) || vod[0]["encode_threads"] != float64(4) {
				t.Fatalf("VOD rendition = %v, want tune/preset %v with its lookahead and threads (%s)", vod[0], tc.want, rec.Body.String())
			}
			if vod[1]["tune"] != "film" || vod[1]["preset"] != "medium" {
				t.Fatalf("a process's own tune and preset changed: %v", vod[1])
			}
			wantTune := tc.want.tune
			if got := (tuning{vod[2]["tune"], vod[2]["preset"]}); got != (tuning{wantTune, "veryfast"}) {
				t.Fatalf("process with its own preset = %v, want tune %v and its preset", got, wantTune)
			}
			for _, i := range []int{3, 4} {
				if _, tuned := vod[i]["tune"]; tuned {
					t.Fatalf("non-H264 process got a tune: %v", vod[i])
				}
				if _, preset := vod[i]["preset"]; preset {
					t.Fatalf("non-H264 process got a preset: %v", vod[i])
				}
			}
		})
	}
}

// A Mist replaced outside Helmsman's updater (provisioning, a reinstall, a
// rollback) shows up in the controller poll as another instance ID. The dialect
// read from the replaced Mist is not used for it: the next trigger sends no frame
// count, and once the background read of the new Mist succeeds it gets the new
// MistProcAV's unit.
func TestMistReplacedWhileHelmsmanRunsMakesDialectUnknownUntilRead(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	pm := newStreamWSTestMonitor(t)
	mist := serveLocalMist(t, frameCountMistAV, 0)
	const policy = `[{"process":"AV","codec":"H264","framerate":25,"gopsize":50}]`
	pollActiveStreamsOnce(t, pm, mist.url)
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(50) {
		t.Fatalf("frame-count MistProcAV gopsize = %v, want 50", got)
	}
	readsBefore := mist.reads.Load()

	mist.replace(millisecondMistAV, "controller-2")
	release := mist.holdCapabilityReads(t)
	pollActiveStreamsOnce(t, pm, mist.url)
	// The trigger is answered while the read of the new Mist is still held, well
	// inside the read's own timeout.
	answer := avOptionsForLocalMistBy(policy, time.Now().Add(100*time.Millisecond))
	if gop, set := decodeProcesses(t, answer)[0]["gopsize"]; set {
		t.Fatalf("after the Mist was replaced, gopsize = %v; want none until the new MistProcAV is read", gop)
	}
	release()
	mist.waitForReads(t, readsBefore+1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]
		if got == float64(2000) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after reading the replacing Mist, gopsize = %v, want its 2000 ms", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reads := mist.reads.Load(); reads != readsBefore+1 {
		t.Fatalf("the replacing Mist was read %d times, want once", reads-readsBefore)
	}
}

// When the controller answers again after failed polls and is the same Mist, the
// known dialect stays the answer while one background read confirms it.
func TestMistAPIRecoveryKeepsDialectAndReadsItOnce(t *testing.T) {
	setupTriggerTest(t, "tenant-gop")
	pm := newStreamWSTestMonitor(t)
	mist := serveLocalMist(t, millisecondMistAV, 0)
	const policy = `[{"process":"AV","codec":"H264","framerate":25,"gopsize":50}]`
	pollActiveStreamsOnce(t, pm, mist.url)
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("gopsize = %v, want 2000", got)
	}
	readsBefore := mist.reads.Load()

	mist.apiDown.Store(true)
	for range mistAPIUnreachableThreshold {
		pollActiveStreamsOnce(t, pm, mist.url)
	}
	mist.apiDown.Store(false)
	release := mist.holdCapabilityReads(t)
	pollActiveStreamsOnce(t, pm, mist.url)
	mist.waitForReads(t, readsBefore+1)
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("while the recovery read runs, gopsize = %v, want the known 2000", got)
	}
	release()
	pollActiveStreamsOnce(t, pm, mist.url)
	if got := decodeProcesses(t, avOptionsForLocalMist(policy))[0]["gopsize"]; got != float64(2000) {
		t.Fatalf("after the recovery read, gopsize = %v, want 2000", got)
	}
	time.Sleep(50 * time.Millisecond)
	if reads := mist.reads.Load() - readsBefore; reads != 1 {
		t.Fatalf("API recovery read the dialect %d times, want once", reads)
	}
}
