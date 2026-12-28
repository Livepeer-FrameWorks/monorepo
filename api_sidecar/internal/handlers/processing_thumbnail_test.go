package handlers

import (
	"strings"
	"testing"
	"time"
)

// A thumbnail job may complete only after the thumbnails Mist last announced during the job were confirmed
// uploaded and no newer announcement followed within the quiet window; Foghorn refuses a mint once the job ended.
func TestThumbnailUploadSettled(t *testing.T) {
	start := time.Unix(1000, 0)
	update := start.Add(time.Minute)
	confirmed := update.Add(2 * time.Second)
	settledAt := update.Add(thumbnailSettleQuiet)
	cases := []struct {
		name                    string
		lastUpdate, lastConfirm time.Time
		now                     time.Time
		want                    bool
	}{
		{"confirmed after the last announcement and quiet", update, confirmed, settledAt, true},
		{"no announcement during the job", start.Add(-time.Second), confirmed, settledAt, false},
		{"announcement not yet confirmed", update, update.Add(-time.Second), settledAt, false},
		{"never confirmed", update, time.Time{}, settledAt, false},
		{"announcement still within the quiet window", update, confirmed, update.Add(thumbnailSettleQuiet - time.Second), false},
	}
	for _, tc := range cases {
		if got := thumbnailUploadSettled(start, tc.lastUpdate, tc.lastConfirm, tc.now); got != tc.want {
			t.Errorf("%s: settled = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// THUMBNAIL_UPDATED for a stream is what the thumbnail job's settle check reads.
func TestNoteThumbnailUpdatedIsPerStream(t *testing.T) {
	at := time.Unix(2000, 0)
	noteThumbnailUpdated("processing+noteupdatedhash", at)
	if got := lastThumbnailUpdate("processing+noteupdatedhash"); !got.Equal(at) {
		t.Fatalf("last update = %v, want %v", got, at)
	}
	if got := lastThumbnailUpdate("processing+otherhash"); !got.IsZero() {
		t.Fatalf("unannounced stream reports %v", got)
	}
}

// thumbsMissingLibraryExit is the PROCESS_EXIT Mist sends for a thumbnail job's Thumbs process that
// cannot load its shared libraries: exit 127, and restarts are disabled for the job's processes.
func thumbsMissingLibraryExit(streamName string) ProcessExitEvent {
	return ProcessExitEvent{StreamName: streamName, ProcessType: "Thumbs", ExitCode: 127, BootCount: 1, Status: "disabled"}
}

// A thumbnail job whose Thumbs process exited for good makes no thumbnails. It fails at once and
// frees its processing slot instead of pushing the whole asset and waiting out the upload settle,
// which holds the slot for about as long as the asset plays.
func TestThumbnailJobFailsWhenThumbsExitsForGood(t *testing.T) {
	cases := []struct {
		name  string
		shape recordingGeometry
		exit  bool
	}{
		{name: "while the stream starts", shape: recordingGeometry{width: 640, height: 360, sourceEnd: 10000, readinessExit: thumbsMissingLibraryExit, endsBeforePush: true}},
		{name: "while the recording runs", shape: recordingGeometry{width: 640, height: 360, sourceEnd: 10000}, exit: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hx := startRecordingGraceJob(t, "thumbnail", "thumbsgone"+strings.ReplaceAll(tc.name, " ", ""), tc.shape)
			if tc.exit {
				RouteProcessExit(thumbsMissingLibraryExit(hx.streamName))
			}
			result := hx.awaitResult(t, 10*time.Second)
			if result.GetStatus() != "failed" || !strings.Contains(result.GetError(), "Thumbs") {
				t.Fatalf("result %q (%s), want failed naming the Thumbs process", result.GetStatus(), result.GetError())
			}
		})
	}
}

// Mist reports a process that ended at the end of its source as "clean" (exit 0) and one it
// stopped as "stopped"; neither ends a thumbnail job.
func TestThumbsProcessGoneOnlyOnFailedExits(t *testing.T) {
	for _, evt := range []ProcessExitEvent{
		{ProcessType: "Thumbs", ExitCode: 0, Status: "clean"},
		{ProcessType: "Thumbs", ExitCode: 0, Status: "stopped"},
		{ProcessType: "AV", ExitCode: 127, Status: "disabled"},
	} {
		if thumbsProcessGone(evt) {
			t.Errorf("%+v ends the thumbnail job", evt)
		}
	}
	for _, evt := range []ProcessExitEvent{
		{ProcessType: "Thumbs", ExitCode: 127, Status: "disabled"},
		{ProcessType: "Thumbs", ExitCode: -11, Status: "disabled"},
		{ProcessType: "Thumbs", ExitCode: 2, Status: "unrecoverable"},
	} {
		if !thumbsProcessGone(evt) {
			t.Errorf("%+v does not end the thumbnail job", evt)
		}
	}
}
