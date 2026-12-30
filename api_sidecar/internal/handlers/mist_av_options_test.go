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
type localMist struct {
	reads atomic.Int32
	down  atomic.Bool
	// delay holds every capability read before it is answered.
	delay time.Duration
}

// serveLocalMist starts a local Mist controller API whose MistProcAV advertises av.
func serveLocalMist(t *testing.T, av string, delay time.Duration) *localMist {
	t.Helper()
	m := &localMist{delay: delay}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var command map[string]any
		if err := json.Unmarshal([]byte(r.URL.Query().Get("command")), &command); err != nil {
			t.Error(err)
		}
		if command["capabilities"] == true {
			m.reads.Add(1)
			time.Sleep(m.delay)
			if m.down.Load() {
				http.Error(w, "controller busy", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"authorize":{"status":"OK"},"capabilities":{"processes":{"AV":` + av + `}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"authorize":{"status":"OK"}}`))
	}))
	t.Cleanup(srv.Close)
	appconfigtest.Setenv(t, "MISTSERVER_URL", srv.URL)
	return m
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
