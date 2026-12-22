package handlers

import (
	"strings"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func writtenTrack(kind, codec string, firstMs, lastMs int64) *ipcpb.StreamTrack {
	return &ipcpb.StreamTrack{TrackType: kind, Codec: codec, WrittenFirstMs: &firstMs, WrittenLastMs: &lastMs}
}

// A chapter remux is published only when it holds the media of its input. The
// reclaim sweep deletes a chapter's source segments by the media range the
// finalize reports, so an output that lost a track loses that media for good.
// Prod 2026-12-19: chapters of 14 segments (66.5 MB of A/V) were published as
// 1.3 MB files at about 100 kbit/s, passing the duration gate with the full
// duration, and every source segment was reclaimed.
func TestChapterOutputErrorRequiresEveryInputTrackOverTheChapter(t *testing.T) {
	const spanMs = 83823
	av := map[string]string{"video_codec": "H264", "audio_codec": "AAC"}
	cases := []struct {
		name    string
		input   map[string]string
		tracks  []*ipcpb.StreamTrack
		gaps    []chapterGap
		wantErr string
	}{
		{
			name:    "audio-only output of a video recording",
			input:   av,
			tracks:  []*ipcpb.StreamTrack{writtenTrack("audio", "AAC", 0, spanMs-20)},
			wantErr: "no video track",
		},
		{
			name:  "video that stopped after one segment",
			input: av,
			tracks: []*ipcpb.StreamTrack{
				writtenTrack("video", "H264", 0, 6000),
				writtenTrack("audio", "AAC", 0, spanMs-20),
				writtenTrack("video", "JPEG", 0, spanMs),
			},
			wantErr: "video covers 6000ms",
		},
		{
			name:    "thumbnails do not stand in for video",
			input:   av,
			tracks:  []*ipcpb.StreamTrack{writtenTrack("video", "JPEG", 0, spanMs), writtenTrack("audio", "AAC", 0, spanMs)},
			wantErr: "no video track",
		},
		{
			name:   "complete remux",
			input:  av,
			tracks: []*ipcpb.StreamTrack{writtenTrack("video", "H264", 0, spanMs-33), writtenTrack("audio", "AAC", 0, spanMs-21)},
		},
		{
			name:   "gap kept on the timeline",
			input:  av,
			gaps:   []chapterGap{{startMs: 30000, endMs: 34000, beforeIndex: 5}},
			tracks: []*ipcpb.StreamTrack{writtenTrack("video", "H264", 0, spanMs-33), writtenTrack("audio", "AAC", 0, spanMs-21)},
		},
		{
			name:   "gap collapsed out of the timeline",
			input:  av,
			gaps:   []chapterGap{{startMs: 30000, endMs: 34000, beforeIndex: 5}},
			tracks: []*ipcpb.StreamTrack{writtenTrack("video", "H264", 0, spanMs-4033), writtenTrack("audio", "AAC", 0, spanMs-4021)},
		},
		{
			name:   "audio-only recording",
			input:  map[string]string{"audio_codec": "AAC"},
			tracks: []*ipcpb.StreamTrack{writtenTrack("audio", "AAC", 0, spanMs-21)},
		},
		{
			name:   "Mist without written spans",
			input:  av,
			tracks: []*ipcpb.StreamTrack{{TrackType: "video", Codec: "H264"}, {TrackType: "audio", Codec: "AAC"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			end := ProcessingRecordingEndEvent{MediaDurationMs: spanMs, FullTracks: tc.tracks}
			err := chapterOutputError(end, tc.input, spanMs, tc.gaps)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("complete output refused: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("output missing media was accepted; want error containing %q", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("error %q does not name %q", err, tc.wantErr)
			}
		})
	}
}

// The duration gate stays: an output shorter than the chapter's media is
// refused whatever its tracks.
func TestChapterOutputErrorRefusesShortOutput(t *testing.T) {
	end := ProcessingRecordingEndEvent{MediaDurationMs: 6000}
	if err := chapterOutputError(end, map[string]string{"video_codec": "H264"}, 60000, nil); err == nil {
		t.Fatal("6 s output of a 60 s chapter was accepted")
	}
}
