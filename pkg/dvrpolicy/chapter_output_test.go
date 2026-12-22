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
	if err := ChapterOutputCoverageError(tracks, true, true, 60000); err == nil {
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
	if err := ChapterOutputCoverageError(tracks, true, true, 600000); err != nil {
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
		if err := ChapterOutputCoverageError(tracks, true, true, 0); err == nil {
			t.Errorf("a %s image track counted as the output's video", codec)
		}
	}
}
