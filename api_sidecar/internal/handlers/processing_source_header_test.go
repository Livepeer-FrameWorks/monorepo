package handlers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"frameworks/api_sidecar/internal/relay"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// sourceIndexBytes is the index MistServer writes for an MP4 whose header
// holds a video and an audio track of durationMs each.
func sourceIndexBytes(durationMs uint64) []byte {
	return sourceIndexBytesAV(durationMs, durationMs)
}

// sourceIndexBytesAV is the index of an MP4 whose header holds a video track
// of videoMs and an audio track of audioMs.
func sourceIndexBytesAV(videoMs, audioMs uint64) []byte {
	track := func(kind, codec string, lastMs uint64) []byte {
		return packedObject(
			packedMember("type", packedString(kind)),
			packedMember("codec", packedString(codec)),
			packedMember("firstms", packedInt(0)),
			packedMember("lastms", packedInt(lastMs)),
		)
	}
	return dtscHeaderPacket(packedObject(
		packedMember("version", packedInt(1)),
		packedMember("tracks", packedObject(
			packedMember("1", track("video", "H264", videoMs)),
			packedMember("2", track("audio", "AAC", audioMs)),
		)),
	))
}

// putSourceIndexThroughRelay writes hash's processing input index through a
// real relay, as MistServer does once it has read the source's header.
func putSourceIndexThroughRelay(t *testing.T, hash string, durationMs uint64) {
	t.Helper()
	putIndexThroughRelay(t, hash, sourceIndexBytes(durationMs))
}

// putIndexThroughRelay writes index as hash's processing input index through
// a real relay.
func putIndexThroughRelay(t *testing.T, hash string, index []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	relay.New(relay.Options{
		BasePath: t.TempDir(),
		Admitter: stallTestAdmitter{},
		Resolver: stallTestResolver{upstream: "http://127.0.0.1:9/" + hash},
		Logger:   logging.NewLogger(),
	}).MountRoutes(engine)
	rs := httptest.NewServer(engine)
	t.Cleanup(rs.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, rs.URL+"/internal/artifact/upload/"+hash+".mp4.dtsh", bytes.NewReader(index))
	if err != nil {
		t.Error(err)
		return
	}
	req.Header.Set("User-Agent", "MistServer/test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("relay answered the index PUT with %d", resp.StatusCode)
	}
}

const (
	// outageSourceMs is the length the source's MP4 header states.
	outageSourceMs = 60000
	// outageRecordedMs is how far the processing stream got before storage
	// stopped delivering the source: the stream's lastms, and what Mist
	// recorded before it ended the recording cleanly.
	outageRecordedMs = 23832
)

const livepeer180p = `[{"process":"Livepeer","target_profiles":[{"name":"180p","profile":"H264ConstrainedHigh","height":180,"bitrate":300000}]}]`

// outageJob is a processing job on a 640x360 upload whose header states
// outageSourceMs while its realtime processing stream, as Mist lists it,
// only ever reaches what it played. indexMs, when set, is the duration of the
// header Mist reads through the relay when the job boots its stream.
func outageJob(t *testing.T, hash, processes, fallbackPhase string, indexMs uint64, reachedMs float64) *recordingGraceHarness {
	t.Helper()
	geometry := recordingGeometry{width: 640, height: 360, sourceEnd: 1000, completedEnd: reachedMs, processes: processes, fallbackPhase: fallbackPhase}
	if indexMs > 0 {
		geometry.onBoot = func() { putSourceIndexThroughRelay(t, hash, indexMs) }
	}
	hx := startRecordingGraceJob(t, "vod", hash, geometry)
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	return hx
}

// endRecordingCleanly reports a recording Mist ended as CLEAN_EOF after
// recordedMs of a 180p rendition, with the push that wrote it succeeding.
func endRecordingCleanly(hx *recordingGraceHarness, recordedMs float64) {
	evt := hx.cleanRecordingEnd()
	evt.MediaDurationMs = int64(recordedMs)
	evt.Tracks = []processingMetaVideoTrack{renditionTrack(2, 320, 180, recordedMs)}
	SignalProcessingRecordingEnd(evt)
	hx.pushEnd(`{"active_seconds":24}`)
}

const local180p = `[{"process":"AV","codec":"H264","resolution":"x180"}]`

// A processing attempt whose source storage stopped delivering is a source
// stall however Mist ended it, CLEAN_EOF included, on every transcode path:
// the realtime processing stream only lists what it played, so its end says
// nothing about the source's length.
func TestCleanlyEndedRecordingOfStalledSourceIsASourceStall(t *testing.T) {
	for name, tc := range map[string]struct {
		processes, fallbackPhase string
		indexMs                  uint64
		pushes                   int32
	}{
		"local AV":                {processes: local180p, indexMs: outageSourceMs, pushes: 1},
		"Livepeer":                {processes: livepeer180p, indexMs: outageSourceMs, pushes: 1},
		"Livepeer to local":       {processes: livepeer180p, fallbackPhase: "push", indexMs: outageSourceMs, pushes: 2},
		"local AV without header": {processes: local180p, pushes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			setRecordingEndGraceForTest(t, 0)
			hash := "cleanstall" + strings.ReplaceAll(name, " ", "")
			hx := outageJob(t, hash, tc.processes, tc.fallbackPhase, tc.indexMs, outageRecordedMs)
			stallJobSource(t, hash)
			endRecordingCleanly(hx, outageRecordedMs)
			requireSourceStall(t, hx.awaitResult(t, 45*time.Second))
			if got := hx.pushCount.Load(); got != tc.pushes {
				t.Fatalf("the job started %d recordings, want %d", got, tc.pushes)
			}
		})
	}
}

// A recording shorter than the duration its source's header states is never
// published, even while the source was delivered whole and the processing
// stream, which lists only what it played, ended where the recording did.
func TestRecordingShorterThanSourceHeaderIsNotPublished(t *testing.T) {
	setRecordingEndGraceForTest(t, 0)
	const hash = "headershort"
	hx := outageJob(t, hash, local180p, "", outageSourceMs, outageRecordedMs)
	endRecordingCleanly(hx, outageRecordedMs)
	result := hx.awaitResult(t, 45*time.Second)
	if result.GetStatus() == "completed" {
		t.Fatalf("a %dms recording of a %dms source was published as completed", outageRecordedMs, outageSourceMs)
	}
	if want := "recording holds 23832ms of a 60000ms source"; !strings.Contains(result.GetError(), want) {
		t.Fatalf("status %q, error %q, want it to name %q", result.GetStatus(), result.GetError(), want)
	}
	if _, err := os.Stat(hx.publishedPath); err == nil {
		t.Fatal("the short recording was published")
	}
}

// A recording that holds its whole source, as its header states it, is
// published.
func TestRecordingOfWholeSourceHeaderIsPublished(t *testing.T) {
	setRecordingEndGraceForTest(t, 0)
	const hash = "headerwhole"
	hx := outageJob(t, hash, local180p, "", outageSourceMs, outageSourceMs)
	endRecordingCleanly(hx, outageSourceMs)
	result := hx.awaitResult(t, 45*time.Second)
	if result.GetStatus() != "completed" {
		t.Fatalf("status = %q (%s), want completed", result.GetStatus(), result.GetError())
	}
}

// A source whose audio runs past its video is published when its video
// renditions reach the end of its video and the recording holds the audio:
// video renditions are held to the header's video span, not to its audio.
func TestSourceWithAudioPastVideoIsPublished(t *testing.T) {
	setRecordingEndGraceForTest(t, 0)
	const hash = "headeraudiolonger"
	const videoMs, audioMs = outageSourceMs, outageSourceMs + 5000
	geometry := recordingGeometry{width: 640, height: 360, sourceEnd: 1000, completedEnd: videoMs, processes: local180p}
	geometry.onBoot = func() { putIndexThroughRelay(t, hash, sourceIndexBytesAV(videoMs, audioMs)) }
	hx := startRecordingGraceJob(t, "vod", hash, geometry)
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	evt := hx.cleanRecordingEnd()
	evt.MediaDurationMs = audioMs
	evt.Tracks = []processingMetaVideoTrack{renditionTrack(2, 320, 180, videoMs)}
	SignalProcessingRecordingEnd(evt)
	hx.pushEnd(`{"active_seconds":65}`)
	result := hx.awaitResult(t, 45*time.Second)
	if result.GetStatus() != "completed" {
		t.Fatalf("status = %q (%s), want completed", result.GetStatus(), result.GetError())
	}
}

// The stall note is decided before the attempt is torn down: tearing the
// stream down closes Mist's reads of the source, and a read cut short there
// can end the note before the attempt reports it.
func TestSourceStallNoteEndedByTeardownStillReportsTheStall(t *testing.T) {
	setRecordingEndGraceForTest(t, 0)
	const hash = "stallteardown"
	geometry := recordingGeometry{width: 640, height: 360, sourceEnd: 1000, completedEnd: outageRecordedMs, processes: local180p}
	geometry.onBoot = func() { putSourceIndexThroughRelay(t, hash, outageSourceMs) }
	geometry.onNuke = func() { relay.TakeProcessingInputFailure(hash) }
	hx := startRecordingGraceJob(t, "vod", hash, geometry)
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	stallJobSource(t, hash)
	endRecordingCleanly(hx, outageRecordedMs)
	requireSourceStall(t, hx.awaitResult(t, 45*time.Second))
}

// A source with a second audio track longer than its video is published when
// the recording holds its video: the recording need not carry every audio
// track, so a longer one bounds nothing.
func TestSourceWithLongerSecondAudioIsPublished(t *testing.T) {
	setRecordingEndGraceForTest(t, 0)
	const hash = "headersecondaudio"
	track := func(kind, codec string, lastMs uint64) []byte {
		return packedObject(
			packedMember("type", packedString(kind)),
			packedMember("codec", packedString(codec)),
			packedMember("firstms", packedInt(0)),
			packedMember("lastms", packedInt(lastMs)),
		)
	}
	index := dtscHeaderPacket(packedObject(
		packedMember("version", packedInt(1)),
		packedMember("tracks", packedObject(
			packedMember("1", track("video", "H264", outageSourceMs)),
			packedMember("2", track("audio", "AAC", outageSourceMs)),
			packedMember("3", track("audio", "AAC", outageSourceMs+10000)),
		)),
	))
	geometry := recordingGeometry{width: 640, height: 360, sourceEnd: 1000, completedEnd: outageSourceMs, processes: local180p}
	geometry.onBoot = func() { putIndexThroughRelay(t, hash, index) }
	hx := startRecordingGraceJob(t, "vod", hash, geometry)
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	endRecordingCleanly(hx, outageSourceMs)
	result := hx.awaitResult(t, 45*time.Second)
	if result.GetStatus() != "completed" {
		t.Fatalf("status = %q (%s), want completed", result.GetStatus(), result.GetError())
	}
}
