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
