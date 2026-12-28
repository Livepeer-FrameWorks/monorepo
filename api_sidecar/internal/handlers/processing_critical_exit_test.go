package handlers

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const criticalExitLadder = `[{"process":"AV","codec":"H264","resolution":"0x360","restart_type":"disabled"}]`

// videoAVExit is the PROCESS_EXIT Mist sends for a job's video rendition process. A job's
// processes run with restarts disabled, so an error exit other than 2 is "disabled".
func videoAVExit(streamName string, exitCode int, status string) ProcessExitEvent {
	return ProcessExitEvent{StreamName: streamName, ProcessType: "AV", Config: `{"process":"AV","codec":"H264","resolution":"0x360","restart_type":"disabled"}`, ExitCode: exitCode, BootCount: 1, Status: status}
}

// A transcode job whose video rendition process exited with an error Mist will not restart has
// no rendition coming. It fails at once instead of driving the whole source through the stream
// and failing only when the recording lacks the rendition.
func TestTranscodeJobFailsWhenVideoAVExitsForGood(t *testing.T) {
	for _, tc := range []struct {
		code   int
		status string
	}{
		{127, "disabled"},
		{-11, "disabled"},
		{3, "disabled"},
		{2, "unrecoverable"},
	} {
		t.Run(fmt.Sprintf("while the recording runs, exit %d %s", tc.code, tc.status), func(t *testing.T) {
			hx := startRecordingGraceJob(t, "vod", fmt.Sprintf("avgonepush%d", tc.code), recordingGeometry{width: 1280, height: 720, sourceEnd: 10000, processes: criticalExitLadder})
			RouteProcessExit(videoAVExit(hx.streamName, tc.code, tc.status))
			result := hx.awaitResult(t, 10*time.Second)
			if result.GetStatus() != "failed" || !strings.Contains(result.GetError(), "AV") {
				t.Fatalf("result %q (%s), want failed naming the AV process", result.GetStatus(), result.GetError())
			}
		})
	}
	t.Run("while the stream starts", func(t *testing.T) {
		hx := startRecordingGraceJob(t, "vod", "avgonereadiness", recordingGeometry{width: 1280, height: 720, sourceEnd: 10000, processes: criticalExitLadder,
			readinessExit: func(stream string) ProcessExitEvent { return videoAVExit(stream, 127, "disabled") }, endsBeforePush: true})
		result := hx.awaitResult(t, 10*time.Second)
		if result.GetStatus() != "failed" || !strings.Contains(result.GetError(), "AV") {
			t.Fatalf("result %q (%s), want failed naming the AV process", result.GetStatus(), result.GetError())
		}
	})
}

// A rendition process ends by itself at the end of its source with exit 0, which Mist reports as
// "clean"; the job completes on its recording as before.
func TestTranscodeJobCompletesAfterVideoAVEndsWithItsSource(t *testing.T) {
	hx := startRecordingGraceJob(t, "vod", "avcleanend", recordingGeometry{width: 1280, height: 720, sourceEnd: 10000, processes: criticalExitLadder})
	if err := os.WriteFile(hx.outputPath, []byte("mkv bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	RouteProcessExit(videoAVExit(hx.streamName, 0, "clean"))
	evt := hx.cleanRecordingEnd()
	evt.Tracks = []processingMetaVideoTrack{renditionTrack(2, 640, 360, 10000)}
	SignalProcessingRecordingEnd(evt)
	hx.pushEnd(`{"active_seconds":10}`)
	result := hx.awaitResult(t, 30*time.Second)
	if result.GetStatus() != "completed" {
		t.Fatalf("status = %q (%s), want completed", result.GetStatus(), result.GetError())
	}
}

// A DVR chapter finalize or clip job keeps a raw video AV process of its config. When that process
// exits with an error Mist will not restart, the job fails at once naming the process instead of
// driving the whole source through the stream.
func assertJobFailsWhenVideoAVExitsForGood(t *testing.T, kind string) {
	t.Helper()
	for _, tc := range []struct {
		code   int
		status string
	}{
		{127, "disabled"},
		{2, "unrecoverable"},
	} {
		t.Run(fmt.Sprintf("exit %d %s", tc.code, tc.status), func(t *testing.T) {
			hx := startRecordingGraceJob(t, kind, fmt.Sprintf("avgonepush%s%d", kind, tc.code), recordingGeometry{width: 640, height: 360, sourceEnd: 10000, processes: criticalExitLadder})
			RouteProcessExit(videoAVExit(hx.streamName, tc.code, tc.status))
			result := hx.awaitResult(t, 10*time.Second)
			if result.GetStatus() != "failed" || !strings.Contains(result.GetError(), "AV") {
				t.Fatalf("result %q (%s), want failed naming the AV process", result.GetStatus(), result.GetError())
			}
		})
	}
}

func TestChapterJobFailsWhenVideoAVExitsForGood(t *testing.T) {
	assertJobFailsWhenVideoAVExitsForGood(t, "chapter")
}

func TestClipJobFailsWhenVideoAVExitsForGood(t *testing.T) {
	assertJobFailsWhenVideoAVExitsForGood(t, "clip")
}
