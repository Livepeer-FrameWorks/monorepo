package handlers

import (
	"strings"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A processed VOD or clip is published only when it holds every media kind its
// input held. A published VOD output replaces the uploaded original, which the
// first freeze of the output deletes unless the upload keeps it; a clip is the
// only stored copy of media a live buffer no longer holds. An output that lost
// its audio, or its video, still has the full duration and passes every
// duration and rendition check.
func TestProcessedOutputRequiresEveryInputMediaKind(t *testing.T) {
	const spanMs = 120000
	av := map[string]string{"video_codec": "H264", "audio_codec": "AAC"}
	audioOnlyInput := map[string]string{"audio_codec": "AAC"}
	end := func(tracks ...*ipcpb.StreamTrack) ProcessingRecordingEndEvent {
		return ProcessingRecordingEndEvent{MediaDurationMs: spanMs, FullTracks: tracks}
	}
	cases := []struct {
		name    string
		input   map[string]string
		rec     ProcessingRecordingEndEvent
		wantErr string
	}{
		{
			name:    "audio lost",
			input:   av,
			rec:     end(writtenTrack("video", "H264", 0, spanMs)),
			wantErr: "no audio track",
		},
		{
			name:    "video lost",
			input:   av,
			rec:     end(writtenTrack("audio", "AAC", 0, spanMs)),
			wantErr: "no video track",
		},
		{
			name:    "thumbnails do not stand in for video",
			input:   av,
			rec:     end(writtenTrack("audio", "AAC", 0, spanMs), writtenTrack("video", "JPEG", 0, spanMs)),
			wantErr: "no video track",
		},
		{
			name:  "complete output",
			input: av,
			rec:   end(writtenTrack("video", "H264", 0, spanMs), writtenTrack("audio", "AAC", 0, spanMs)),
		},
		{
			name:  "audio-only input",
			input: audioOnlyInput,
			rec:   end(writtenTrack("audio", "AAC", 0, spanMs)),
		},
	}
	for _, tc := range cases {
		t.Run("vod/"+tc.name, func(t *testing.T) {
			assertOutputError(t, vodOutputError(tc.rec, tc.input, spanMs), tc.wantErr)
		})
		t.Run("clip/"+tc.name, func(t *testing.T) {
			assertOutputError(t, clipOutputError(tc.rec, tc.input, spanMs), tc.wantErr)
		})
	}
}

func assertOutputError(t *testing.T, err error, wantErr string) {
	t.Helper()
	if wantErr == "" {
		if err != nil {
			t.Fatalf("complete output refused: %v", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("error = %v, want one naming %q", err, wantErr)
	}
}

// A clip cut from a live buffer has tracks of one length: every written media
// track covers the clip's span within dvrpolicy.ChapterOutputShortfallMs. An
// output whose audio stopped early keeps the video's full duration and passes
// the whole-output duration check. A VOD is judged by presence only, since an
// uploaded source can carry tracks of different lengths.
func TestClipOutputRequiresEveryTrackToCoverTheClip(t *testing.T) {
	const spanMs = 120000
	av := map[string]string{"video_codec": "H264", "audio_codec": "AAC"}
	end := func(tracks ...*ipcpb.StreamTrack) ProcessingRecordingEndEvent {
		return ProcessingRecordingEndEvent{MediaDurationMs: spanMs, FullTracks: tracks}
	}
	shortAudio := end(writtenTrack("video", "H264", 0, spanMs), writtenTrack("audio", "AAC", 0, 30000))
	assertOutputError(t, clipOutputError(shortAudio, av, spanMs), "audio track covers 30000ms of the 120000ms clip")
	shortRendition := end(writtenTrack("video", "H264", 0, spanMs), writtenTrack("video", "H264", 0, 60000), writtenTrack("audio", "AAC", 0, spanMs))
	assertOutputError(t, clipOutputError(shortRendition, av, spanMs), "video track covers 60000ms of the 120000ms clip")
	lateKeyframe := end(writtenTrack("video", "H264", 4000, spanMs), writtenTrack("audio", "AAC", 0, spanMs), writtenTrack("video", "JPEG", 0, 1000))
	assertOutputError(t, clipOutputError(lateKeyframe, av, spanMs), "")
	assertOutputError(t, vodOutputError(shortAudio, av, spanMs), "")
}
