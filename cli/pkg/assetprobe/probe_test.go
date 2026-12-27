package assetprobe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

func TestSelectEndpointUsesOnlyRoutedEdges(t *testing.T) {
	route := &sharedpb.ViewerEndpointResponse{
		Primary: &sharedpb.ViewerEndpoint{NodeId: "edge-a"}, Fallbacks: []*sharedpb.ViewerEndpoint{{NodeId: "edge-b"}},
	}
	primary, err := SelectEndpoint(route, "")
	if err != nil || primary.GetNodeId() != "edge-a" {
		t.Fatalf("default route returned %v, %v", primary, err)
	}
	fallback, err := SelectEndpoint(route, "edge-b")
	if err != nil || fallback.GetNodeId() != "edge-b" {
		t.Fatalf("fallback route returned %v, %v", fallback, err)
	}
	if _, err = SelectEndpoint(route, "edge-c"); err == nil {
		t.Fatal("selected an edge outside viewer routing")
	}
}

func TestCheckContentRangePreserves64BitOffsets(t *testing.T) {
	const start = int64(5 << 30)
	request := fmt.Sprintf("bytes=%d-%d", start, start+4095)
	resp := &http.Response{StatusCode: http.StatusPartialContent, ContentLength: 4096, Header: http.Header{}}
	resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+4095, start+(1<<20)))
	if size, err := checkContentRange(resp, request); err != nil || size != 4096 {
		t.Fatalf("valid >4 GiB range yielded %d, %v", size, err)
	}
	resp.Header.Set("Content-Range", "bytes 0-4095/1048576")
	if _, err := checkContentRange(resp, request); err == nil {
		t.Fatal("accepted a wrapped range offset")
	}
}

func TestPlaybackProbeReadsMediaAndRejectsATailOnlyAsset(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for generating playable fixture media")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is required for reading fixture timestamps")
	}
	dir := t.TempDir()
	video := filepath.Join(dir, "full.mp4")
	runFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=10", "-t", "24", "-g", "20",
		"-c:v", "libx264", "-preset", "ultrafast", "-movflags", "+faststart", video)
	runFixtureFFmpeg(t, ffmpeg, "-i", video, "-c", "copy", "-hls_time", "4", "-hls_playlist_type", "vod", filepath.Join(dir, "full.m3u8"))
	tail := filepath.Join(dir, "tail.mp4")
	runFixtureFFmpeg(t, ffmpeg, "-ss", "18", "-i", video, "-c", "copy", "-movflags", "+faststart", tail)
	runFixtureFFmpeg(t, ffmpeg, "-i", tail, "-c", "copy", "-hls_time", "4", "-hls_playlist_type", "vod", filepath.Join(dir, "tail.m3u8"))
	files := http.FileServer(http.Dir(dir))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fwjwt") != "fixture-viewer" || r.Header.Get("Origin") != "https://player.test" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/json_fixture.js" {
			_, _ = fmt.Fprint(w, `{"source":[{}]}`)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer server.Close()
	options := Options{PlaybackID: "fixture", DurationSeconds: 24, FFprobe: ffprobe, ViewerToken: "fixture-viewer", Origin: "https://player.test"}
	good := Run(t.Context(), fixtureEndpoint(server.URL, "full"), options)
	for _, step := range good {
		if step.Error != "" {
			t.Errorf("valid media failed %s: %s", step.Name, step.Error)
		}
	}
	middle, end := probeStep(good, "MP4 middle"), probeStep(good, "MP4 end")
	if middle.ObservedSeconds == nil || end.ObservedSeconds == nil || *middle.ObservedSeconds < 9 || *end.ObservedSeconds < 20 {
		t.Fatalf("expected samples from the middle and end of the actual timeline, got %+v and %+v", middle, end)
	}
	for _, step := range []Step{
		probeStep(Run(t.Context(), fixtureEndpoint(server.URL, "tail"), options), "HLS playlist"),
		probeStep(Run(t.Context(), fixtureEndpoint(server.URL, "tail"), options), "MP4 duration"),
	} {
		if !strings.Contains(step.Error, "differs from the catalog duration") {
			t.Fatalf("tail-only playback escaped duration detection: %+v", step)
		}
	}
}

func TestProbeRejectsForeignPlaylistReferences(t *testing.T) {
	var fetched bool
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fetched = true }))
	defer foreign.Close()
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n%s/foreign.m3u8\n", foreign.URL)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer edge.Close()
	steps := Run(context.Background(), fixtureEndpoint(edge.URL, "full"), Options{PlaybackID: "fixture", ViewerToken: "secret"})
	if fetched || probeStep(steps, "HLS playlist").Error != "media URL leaves the selected edge" {
		t.Fatalf("cross-origin playlist fetched or error missing: %v", steps)
	}
}

func TestSeekDetectsWrongTimestampEvenWithRangeSupport(t *testing.T) {
	step := mp4SeekStep("MP4 middle", 1800, 3600)
	if step.Error == "" {
		t.Fatal("accepted packets from the tail for a middle seek")
	}
}

func runFixtureFFmpeg(t *testing.T, ffmpeg string, args ...string) {
	t.Helper()
	args = append([]string{"-nostdin", "-loglevel", "error", "-y"}, args...)
	if output, err := exec.CommandContext(t.Context(), ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate media fixture: %v: %s", err, output)
	}
}

func fixtureEndpoint(base, asset string) *sharedpb.ViewerEndpoint {
	return &sharedpb.ViewerEndpoint{NodeId: "edge-a", BaseUrl: base, Outputs: map[string]*sharedpb.OutputEndpoint{
		"HLS": {Url: base + "/" + asset + ".m3u8"},
		"MP4": {Url: base + "/" + asset + ".mp4"},
	}}
}

func probeStep(steps []Step, name string) Step {
	for _, step := range steps {
		if step.Name == name {
			return step
		}
	}
	return Step{Name: name, Error: "missing probe step"}
}

// A stored video's input starts on its first request: the edge answers that
// the stream is booting until its index is loaded, and a player keeps asking.
func TestStreamInfoWaitsForAStreamThatIsBooting(t *testing.T) {
	previous := streamInfoRetry
	streamInfoRetry = 10 * time.Millisecond
	t.Cleanup(func() { streamInfoRetry = previous })
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests < 3 {
			_, _ = fmt.Fprint(w, `{"error":"Stream is booting"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"source":[{},{}]}`)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	v := viewer{client: server.Client(), base: base, opts: Options{PlaybackID: "fixture"}}
	if step := v.inspectStream(t.Context()); step.Error != "" || requests != 3 {
		t.Fatalf("stream info after %d requests: %+v", requests, step)
	}
}

// A stream that never becomes playable fails with the edge's own error text.
func TestStreamInfoReportsTheEdgeError(t *testing.T) {
	previousRetry, previousWait := streamInfoRetry, streamInfoWait
	streamInfoRetry, streamInfoWait = 5*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { streamInfoRetry, streamInfoWait = previousRetry, previousWait })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"error":"Stream is offline"}`)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	v := viewer{client: server.Client(), base: base, opts: Options{PlaybackID: "fixture"}}
	if step := v.inspectStream(t.Context()); !strings.Contains(step.Error, "Stream is offline") {
		t.Fatalf("stream info error: %+v", step)
	}
}

// A chapter with no media from 12.8 s to 40 s: a seek to its middle (23.4 s)
// lands at 40 s. That is the recording, not a seek error, and the step says
// so. A seek that misses outside a recorded gap still fails.
func TestSeekIntoARecordedGapIsReportedNotFailed(t *testing.T) {
	gaps := []Gap{{StartSeconds: 12.8, EndSeconds: 40}}
	step := mp4SeekStepWithGaps("MP4 middle", 23.4, 40.05, gaps)
	if step.Error != "" || !strings.Contains(step.Detail, "falls in a recorded gap (12.8-40 s)") {
		t.Fatalf("seek into a gap = %+v", step)
	}
	if step = mp4SeekStepWithGaps("MP4 middle", 45, 60, gaps); step.Error == "" {
		t.Fatalf("a seek error outside any gap passed: %+v", step)
	}
	if step = mp4SeekStepWithGaps("MP4 middle", 23.4, 52, gaps); step.Error == "" {
		t.Fatalf("a seek past the gap's end passed: %+v", step)
	}
}
