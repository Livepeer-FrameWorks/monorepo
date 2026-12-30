package mist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func capabilitiesServer(t *testing.T, capabilities string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		command := r.URL.Query().Get("command")
		if strings.Contains(command, "authorize") {
			_, _ = w.Write([]byte(`{"authorize":{"status":"OK"}}`))
			return
		}
		var cmd map[string]any
		if err := json.Unmarshal([]byte(command), &cmd); err != nil || cmd["capabilities"] != true {
			t.Errorf("unexpected command %q", command)
		}
		_, _ = w.Write([]byte(`{"capabilities":` + capabilities + `}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAVOptionDialectReadsMistProcAVCapability(t *testing.T) {
	for _, tc := range []struct {
		name, capabilities string
		want               AVOptionDialect
		wantErr            bool
	}{
		{"milliseconds", `{"processes":{"AV":{"name":"AV","gop_unit":"ms"}}}`, AVOptionDialect{GOPUnit: "ms"}, false},
		{"node pipeline build", `{"processes":{"AV":{"name":"AV","gop_unit":"ms","optional":{"advanced":{"options":{"tune":{"select":[["zerolatency","Low latency"],["hq","No tuning (generic, hq)"]],"default":"zerolatency"}}}}}}}`, AVOptionDialect{GOPUnit: "ms", GenericTune: "hq"}, false},
		{"frame-count build advertises nothing", `{"processes":{"AV":{"name":"AV"}}}`, AVOptionDialect{}, false},
		{"no MistProcAV", `{"processes":{"Thumbs":{}}}`, AVOptionDialect{}, false},
		{"no processes", `{"inputs":{}}`, AVOptionDialect{}, false},
		{"no capabilities", `null`, AVOptionDialect{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := capabilitiesServer(t, tc.capabilities)
			got, err := NewClient(logging.NewLogger(), ClientConfig{BaseURL: srv.URL}).AVOptionDialectContext(context.Background())
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("dialect = %+v, %v; want %+v, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestAdaptAVOptionsConvertsGOPFramesToMilliseconds(t *testing.T) {
	const input = `[{"process":"AV","codec":"H264","framerate":30,"gopsize":60},{"process":"AV","codec":"H264","framerate":24,"gopsize":1},{"process":"AV","codec":"H264","gopsize":60},{"process":"AV","codec":"H264","framerate":30,"gopsize":0},{"process":"Thumbs","gopsize":5},{"process":"Livepeer","target_profiles":[{"gopsize":60}]}]`
	var got []map[string]any
	if err := json.Unmarshal([]byte(AdaptAVOptions(input, AVOptionDialect{GOPUnit: AVGOPUnitMilliseconds})), &got); err != nil {
		t.Fatal(err)
	}
	if got[0]["gopsize"] != float64(2000) || got[1]["gopsize"] != float64(42) {
		t.Fatalf("frame counts not converted at the process frame rate: %v, %v", got[0], got[1])
	}
	for i := 2; i <= 3; i++ {
		if _, set := got[i]["gopsize"]; set {
			t.Fatalf("gopsize without a duration kept: %v", got[i])
		}
	}
	if got[4]["gopsize"] != float64(5) {
		t.Fatalf("non-AV gopsize changed: %v", got[4])
	}
	if profiles, _ := got[5]["target_profiles"].([]any); len(profiles) != 1 || profiles[0].(map[string]any)["gopsize"] != float64(60) {
		t.Fatalf("Livepeer profile changed: %v", got[5])
	}
}

// A MistProcAV that a buffer of the previous release starts gets no word of the
// unit from that buffer, so a process whose gopsize became milliseconds carries
// the unit itself.
func TestAdaptAVOptionsMarksConvertedGOPWithItsUnit(t *testing.T) {
	const input = `[{"process":"AV","codec":"H264","framerate":30,"gopsize":60},{"process":"AV","codec":"H264","gopsize":60},{"process":"AV","codec":"H264","framerate":30},{"process":"Thumbs","gopsize":5}]`
	var got []map[string]any
	if err := json.Unmarshal([]byte(AdaptAVOptions(input, AVOptionDialect{GOPUnit: AVGOPUnitMilliseconds})), &got); err != nil {
		t.Fatal(err)
	}
	if got[0]["gop_unit"] != AVGOPUnitMilliseconds {
		t.Fatalf("converted gopsize without its unit: %v", got[0])
	}
	for _, i := range []int{1, 2, 3} {
		if _, set := got[i]["gop_unit"]; set {
			t.Fatalf("unit set on a process without a millisecond gopsize: %v", got[i])
		}
	}
}

func TestAdaptAVOptionsKeepsFrameCountForMistThatAdvertisesNothing(t *testing.T) {
	const input = `[{"process":"AV","codec":"H264","framerate":30,"gopsize":60}]`
	if out := AdaptAVOptions(input, AVOptionDialect{}); out != input {
		t.Fatalf("frame-count MistProcAV got %s, want the list unchanged", out)
	}
	if out := AdaptAVOptions("not json", AVOptionDialect{GOPUnit: AVGOPUnitMilliseconds}); out != "not json" {
		t.Fatalf("malformed input changed: %q", out)
	}
	if out := AdaptAVOptions(`[{"process":"AV","codec":"H264"}]`, AVOptionDialect{GOPUnit: AVGOPUnitMilliseconds}); out != `[{"process":"AV","codec":"H264"}]` {
		t.Fatalf("list without gopsize rewritten: %q", out)
	}
}

func TestHasAdaptableAVOptions(t *testing.T) {
	if !HasAdaptableAVOptions(`[{"process":"Thumbs"},{"process":"AV","gopsize":1}]`) {
		t.Fatal("AV gopsize not found")
	}
	if HasAdaptableAVOptions(`[{"process":"Thumbs","gopsize":1},{"process":"AV"}]`) || HasAdaptableAVOptions("not json") {
		t.Fatal("non-AV gopsize or malformed input reported")
	}
}

// testClock is a settable clock for CapabilityCache's backoff.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestCapabilityCache(probe func(context.Context) (string, error)) (*CapabilityCache[string], *testClock) {
	clock := &testClock{now: time.Unix(1000, 0)}
	cache := NewCapabilityCache(probe, time.Second, time.Second, 4*time.Second)
	cache.now = clock.Now
	return cache, clock
}

func TestCapabilityCacheKeepsKnownAnswerUntilInvalidate(t *testing.T) {
	var probes atomic.Int32
	var fail atomic.Bool
	cache, _ := newTestCapabilityCache(func(context.Context) (string, error) {
		probes.Add(1)
		if fail.Load() {
			return "", errors.New("mist down")
		}
		return "ms", nil
	})
	if unit, known, err := cache.Value(context.Background()); unit != "ms" || !known || err != nil {
		t.Fatalf("first read: %q %v %v", unit, known, err)
	}
	fail.Store(true)
	if unit, known, _ := cache.Value(context.Background()); unit != "ms" || !known || probes.Load() != 1 {
		t.Fatalf("known answer re-probed or dropped: %q %v probes=%d", unit, known, probes.Load())
	}
	cache.Invalidate()
	if _, known, err := cache.Value(context.Background()); known || err == nil || probes.Load() != 2 {
		t.Fatalf("after invalidate and a failed probe: known=%v err=%v probes=%d", known, err, probes.Load())
	}
}

func TestCapabilityCacheSharesOneProbeAndBacksOff(t *testing.T) {
	var probes atomic.Int32
	release := make(chan struct{})
	cache, clock := newTestCapabilityCache(func(context.Context) (string, error) {
		probes.Add(1)
		<-release
		return "", errors.New("mist down")
	})
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, known, err := cache.Value(context.Background()); known || err == nil {
				t.Errorf("failed probe answered known=%v err=%v", known, err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if probes.Load() != 1 {
		t.Fatalf("ten callers ran %d probes, want one", probes.Load())
	}
	for _, step := range []struct {
		advance time.Duration
		probes  int32
	}{{0, 1}, {999 * time.Millisecond, 1}, {time.Millisecond, 2}, {time.Second, 2}, {time.Second, 3}, {4 * time.Second, 4}, {4 * time.Second, 5}} {
		clock.Advance(step.advance)
		_, _, _ = cache.Value(context.Background())
		if probes.Load() != step.probes {
			t.Fatalf("after %v more: %d probes, want %d (backoff 1s, 2s, then capped at 4s)", step.advance, probes.Load(), step.probes)
		}
	}
}

func TestCapabilityCacheCallerWaitEndsWithItsContext(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	cache, _ := newTestCapabilityCache(func(ctx context.Context) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "", ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, known, err := cache.Value(ctx); known || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller wait: known=%v err=%v", known, err)
	}
	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Fatalf("caller waited %v past its deadline", waited)
	}
}

// A Mist change during a probe must not leave the old Mist's answer cached.
func TestCapabilityCacheDropsAnswerFromReplacedMist(t *testing.T) {
	var cache *CapabilityCache[string]
	var probes atomic.Int32
	cache, _ = newTestCapabilityCache(func(context.Context) (string, error) {
		if probes.Add(1) == 1 {
			cache.Invalidate()
			return "", nil
		}
		return "ms", nil
	})
	if _, known, _ := cache.Value(context.Background()); known {
		t.Fatal("answer from the replaced Mist kept")
	}
	if unit, known, _ := cache.Value(context.Background()); unit != "ms" || !known || probes.Load() != 2 {
		t.Fatalf("stale answer cached: %q probes=%d", unit, probes.Load())
	}
}

func TestStripAVGOPSizeRemovesOnlyAVGOPSize(t *testing.T) {
	const input = `[{"process":"AV","codec":"H264","gopsize":60},{"process":"Thumbs","gopsize":5},{"process":"Livepeer","target_profiles":[{"gopsize":60}]}]`
	var got []map[string]any
	if err := json.Unmarshal([]byte(StripAVGOPSize(input)), &got); err != nil {
		t.Fatal(err)
	}
	if _, set := got[0]["gopsize"]; set || got[1]["gopsize"] != float64(5) {
		t.Fatalf("stripped processes = %v", got)
	}
	if out := StripAVGOPSize(`[{"process":"AV","codec":"H264"}]`); out != `[{"process":"AV","codec":"H264"}]` {
		t.Fatalf("unchanged list rewritten: %q", out)
	}
	if out := StripAVGOPSize("not json"); out != "not json" {
		t.Fatalf("malformed input changed: %q", out)
	}
}

// The tune option as the two MistProcAV lines advertise it: production's at the
// top of its optional options, defaulting to no tuning; the node pipeline's in
// its advanced option group, defaulting to zerolatency and offering hq.
func TestParseAVOptionDialectFindsGenericTune(t *testing.T) {
	for _, tc := range []struct {
		name, av string
		want     string
	}{
		{"production MistProcAV", `{"optional":{"tune":{"type":"select","select":[["zerolatency","Low latency"],["film","Movie-like content"]],"default":"No tuning (generic)"}}}`, ""},
		{"node pipeline MistProcAV", `{"gop_unit":"ms","optional":{"common":{"options":{"gopsize":[{}]}},"advanced":{"options":{"tune":{"type":"select","select":[["zerolatency","Low latency"],["hq","No tuning (generic, hq)"]],"default":"zerolatency"}}}}}`, "hq"},
		{"zerolatency default without hq", `{"optional":{"advanced":{"options":{"tune":{"select":[["zerolatency","Low latency"]],"default":"zerolatency"}}}}}`, ""},
		{"no tune option", `{"optional":{"advanced":{"options":{}}}}`, ""},
		{"no optional options", `{"name":"AV"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var av map[string]any
			if err := json.Unmarshal([]byte(tc.av), &av); err != nil {
				t.Fatal(err)
			}
			if got := ParseAVOptionDialect(av).GenericTune; got != tc.want {
				t.Fatalf("GenericTune = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAdaptAVOptionsGivesH264ProductionTuning(t *testing.T) {
	const input = `[{"process":"AV","codec":"H264","lookahead":0},{"process":"AV","codec":"h264","tune":"zerolatency"},{"process":"AV","codec":"H264","preset":"medium"},{"process":"AV","codec":"HEVC"},{"process":"AV","codec":"opus"},{"process":"Thumbs"}]`
	var got []map[string]any
	if err := json.Unmarshal([]byte(AdaptAVOptions(input, AVOptionDialect{GOPUnit: AVGOPUnitMilliseconds, GenericTune: "hq"})), &got); err != nil {
		t.Fatal(err)
	}
	if got[0]["tune"] != "hq" || got[0]["preset"] != "0" || got[0]["lookahead"] != float64(0) {
		t.Fatalf("H264 without tuning: %v", got[0])
	}
	if got[1]["tune"] != "zerolatency" || got[1]["preset"] != "0" {
		t.Fatalf("H264 with its own tune: %v", got[1])
	}
	if got[2]["tune"] != "hq" || got[2]["preset"] != "medium" {
		t.Fatalf("H264 with its own preset: %v", got[2])
	}
	for _, p := range got[3:] {
		if p["tune"] != nil || p["preset"] != nil {
			t.Fatalf("non-H264 process tuned: %v", p)
		}
	}
	if out := AdaptAVOptions(`[{"process":"AV","codec":"H264"}]`, AVOptionDialect{}); out != `[{"process":"AV","codec":"H264"}]` {
		t.Fatalf("production MistProcAV got %s, want the list unchanged", out)
	}
	if !HasAdaptableAVOptions(`[{"process":"AV","codec":"H264"}]`) || HasAdaptableAVOptions(`[{"process":"AV","codec":"H264","tune":"film","preset":"fast"}]`) {
		t.Fatal("H264 tuning to fill in misreported")
	}
}
