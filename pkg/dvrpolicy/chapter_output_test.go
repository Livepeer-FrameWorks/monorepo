package dvrpolicy

import (
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestChapterGapRangesTotalMs(t *testing.T) {
	for in, want := range map[string]int64{
		"":                     0,
		"1000-4000":            3000,
		"1000-4000, 9000-9500": 3500,
		"bad,5-2,7-x,10-20":    10,
	} {
		if got := ChapterGapRangesTotalMs(in); got != want {
			t.Errorf("ChapterGapRangesTotalMs(%q) = %d, want %d", in, got, want)
		}
	}
}

// A track the recording selected but never wrote holds no media, so it does
// not stand in for the input's video.
func TestChapterOutputCoverageIgnoresUnwrittenTracks(t *testing.T) {
	first, last := int64(0), int64(60000)
	tracks := []*ipcpb.StreamTrack{
		{TrackType: "video", Codec: "H264"},
		{TrackType: "audio", Codec: "AAC", WrittenFirstMs: &first, WrittenLastMs: &last},
	}
	if err := ChapterOutputCoverageError(tracks, true, true, 60000, nil); err == nil {
		t.Fatal("an unwritten video track counted as the chapter's video")
	}
}

// An encoder that sends a few seconds of audio before its first video keyframe
// leaves the video track a little shorter than the recorded media; the remux
// still holds every frame of the input.
func TestChapterOutputCoverageAcceptsLateFirstVideoKeyframe(t *testing.T) {
	aFirst, aLast := int64(0), int64(600000)
	vFirst, vLast := int64(4000), int64(600000)
	tracks := []*ipcpb.StreamTrack{
		{TrackType: "video", Codec: "H264", WrittenFirstMs: &vFirst, WrittenLastMs: &vLast},
		{TrackType: "audio", Codec: "AAC", WrittenFirstMs: &aFirst, WrittenLastMs: &aLast},
	}
	if err := ChapterOutputCoverageError(tracks, true, true, 600000, nil); err != nil {
		t.Fatalf("a video track starting 4s after the audio was refused: %v", err)
	}
}

// Thumbnail and cover-art tracks are still images, whatever image codec Mist
// names them by (Util::isImageCodec: JPEG, PNG), and the thumbnail VTT index is
// metadata: none of them stands in for the input's video.
func TestChapterOutputCoverageIgnoresStillImageTracks(t *testing.T) {
	first, last := int64(0), int64(60000)
	for _, codec := range []string{"JPEG", "PNG", "jpeg", "MJPEG"} {
		tracks := []*ipcpb.StreamTrack{
			{TrackType: "video", Codec: codec, WrittenFirstMs: &first, WrittenLastMs: &last},
			{TrackType: "meta", Codec: "thumbvtt", WrittenFirstMs: &first, WrittenLastMs: &last},
			{TrackType: "audio", Codec: "AAC", WrittenFirstMs: &first, WrittenLastMs: &last},
		}
		if err := ChapterOutputCoverageError(tracks, true, true, 0, nil); err == nil {
			t.Errorf("a %s image track counted as the output's video", codec)
		}
	}
}

func spanOutputs(vFirst, vLast, aFirst, aLast string) map[string]string {
	out := map[string]string{}
	for k, v := range map[string]string{
		"source_video_first_ms": vFirst, "source_video_last_ms": vLast,
		"source_audio_first_ms": aFirst, "source_audio_last_ms": aLast,
	} {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func TestInputKindAbsenceMs(t *testing.T) {
	cases := []struct {
		name    string
		outputs map[string]string
		want    map[string]int64
	}{
		{"video starts 30 s after audio", spanOutputs("30000", "600000", "0", "600000"), map[string]int64{"video": 30000, "audio": 0}},
		{"video stops 20 s before audio", spanOutputs("0", "580000", "0", "600000"), map[string]int64{"video": 20000, "audio": 0}},
		{"audio starts late", spanOutputs("1000", "601000", "11000", "601000"), map[string]int64{"video": 0, "audio": 10000}},
		{"video-only input", spanOutputs("0", "600000", "", ""), map[string]int64{"video": 0}},
		{"no span outputs", map[string]string{"video_codec": "H264"}, nil},
		{"malformed and empty spans", spanOutputs("x", "600000", "500", "500"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := InputKindAbsenceMs(tc.outputs)
			if len(got) != len(tc.want) {
				t.Fatalf("InputKindAbsenceMs = %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("InputKindAbsenceMs = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// Each media kind of a chapter remux is held to the span that kind has in the
// remux input: a source whose video starts 30 s after its audio is complete
// with video 30 s shorter than the chapter, while video the input holds over
// the whole chapter must cover it in the output.
func TestChapterOutputCoverageHoldsEachKindToItsInputSpan(t *testing.T) {
	const contentMs = 600000
	written := func(kind, codec string, first, last int64) *ipcpb.StreamTrack {
		return &ipcpb.StreamTrack{TrackType: kind, Codec: codec, WrittenFirstMs: &first, WrittenLastMs: &last}
	}
	lateVideo := InputKindAbsenceMs(spanOutputs("30000", "600000", "0", "600000"))
	fullVideo := InputKindAbsenceMs(spanOutputs("0", "600000", "0", "600000"))
	shortVideo := []*ipcpb.StreamTrack{written("video", "H264", 30000, 600000), written("audio", "AAC", 0, 600000)}
	cases := []struct {
		name    string
		tracks  []*ipcpb.StreamTrack
		absence map[string]int64
		wantErr bool
	}{
		{"late input video, output video 30 s short", shortVideo, lateVideo, false},
		{"full input video, output video 30 s short", shortVideo, fullVideo, true},
		{"late input video, output video 45 s short", []*ipcpb.StreamTrack{written("video", "H264", 45000, 600000), written("audio", "AAC", 0, 600000)}, lateVideo, true},
		{"late input video, audio cut to the first keyframe", []*ipcpb.StreamTrack{written("video", "H264", 30000, 600000), written("audio", "AAC", 30000, 600000)}, lateVideo, true},
		{"input video, output without video", []*ipcpb.StreamTrack{written("audio", "AAC", 0, 600000)}, lateVideo, true},
		{"no input spans", shortVideo, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ChapterOutputCoverageError(tc.tracks, true, true, contentMs, tc.absence)
			if tc.wantErr && err == nil {
				t.Fatal("an output missing media of its input was accepted")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("a complete output was refused: %v", err)
			}
		})
	}
}
