package handlers

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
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

// A source whose video starts after its audio (an RTMP app that sends audio
// before the first video keyframe) or stops before it is recorded and remuxed
// whole, so each media kind of the remux is held to the span that kind has in
// the processing input. A kind that spans the whole input is still held to
// the whole chapter, and a chapter whose input spans are unknown is held to
// the whole chapter for every kind.
func TestChapterOutputErrorHoldsEachKindToItsInputSpan(t *testing.T) {
	const spanMs = 600000
	lateVideo := map[string]string{
		"video_codec": "H264", "audio_codec": "AAC",
		"source_video_first_ms": "30000", "source_video_last_ms": "600000",
		"source_audio_first_ms": "0", "source_audio_last_ms": "600000",
	}
	fullVideo := map[string]string{
		"video_codec": "H264", "audio_codec": "AAC",
		"source_video_first_ms": "0", "source_video_last_ms": "600000",
		"source_audio_first_ms": "0", "source_audio_last_ms": "600000",
	}
	shortVideoOut := []*ipcpb.StreamTrack{writtenTrack("video", "H264", 30000, 600000), writtenTrack("audio", "AAC", 0, 600000)}
	cases := []struct {
		name    string
		input   map[string]string
		tracks  []*ipcpb.StreamTrack
		wantErr string
	}{
		{name: "video that starts 30 s after the audio in the input", input: lateVideo, tracks: shortVideoOut},
		{name: "video the input holds over the whole chapter", input: fullVideo, tracks: shortVideoOut, wantErr: "video covers 570000ms"},
		{
			name:    "audio cut to the first video keyframe",
			input:   lateVideo,
			tracks:  []*ipcpb.StreamTrack{writtenTrack("video", "H264", 30000, 600000), writtenTrack("audio", "AAC", 30000, 600000)},
			wantErr: "audio covers 570000ms",
		},
		{name: "output without the input's video", input: lateVideo, tracks: []*ipcpb.StreamTrack{writtenTrack("audio", "AAC", 0, 600000)}, wantErr: "no video track"},
		{name: "input spans unknown", input: map[string]string{"video_codec": "H264", "audio_codec": "AAC"}, tracks: shortVideoOut, wantErr: "video covers 570000ms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			end := ProcessingRecordingEndEvent{MediaDurationMs: spanMs, FullTracks: tc.tracks}
			err := chapterOutputError(end, tc.input, spanMs, nil)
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

// The per-kind input spans come from the index Mist wrote for the chapter's
// HLS input. Thumbnails, the thumbnail VTT index and a track without media do
// not count; tracks of one kind span their union.
func TestChapterInputKindSpanOutputs(t *testing.T) {
	tracks := []dtsh.TrackSpan{
		{Name: "1", Type: "video", Codec: "H264", FirstMs: 30000, LastMs: 600000},
		{Name: "2", Type: "audio", Codec: "AAC", FirstMs: 0, LastMs: 600040},
		{Name: "3", Type: "video", Codec: "JPEG", FirstMs: 0, LastMs: 600000},
		{Name: "4", Type: "meta", Codec: "thumbvtt", FirstMs: 0, LastMs: 600000},
		{Name: "5", Type: "video", Codec: "H264", FirstMs: 25000, LastMs: 590000},
		{Name: "6", Type: "audio", Codec: "opus", FirstMs: 0, LastMs: 0},
	}
	got := chapterInputKindSpanOutputs(tracks)
	want := map[string]string{
		"source_video_first_ms": "25000", "source_video_last_ms": "600000",
		"source_audio_first_ms": "0", "source_audio_last_ms": "600040",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chapterInputKindSpanOutputs = %v, want %v", got, want)
	}

	inputs := map[string]string{"video_codec": "H264", "audio_codec": "AAC"}
	for k, v := range got {
		inputs[k] = v
	}
	end := ProcessingRecordingEndEvent{MediaDurationMs: 600040, FullTracks: []*ipcpb.StreamTrack{
		writtenTrack("video", "H264", 25000, 600000), writtenTrack("audio", "AAC", 0, 600040),
	}}
	if err := chapterOutputError(end, inputs, 600040, nil); err != nil {
		t.Fatalf("a remux holding the input's late video was refused: %v", err)
	}
}
