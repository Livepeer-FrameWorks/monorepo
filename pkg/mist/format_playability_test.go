package mist

import (
	"slices"
	"testing"
)

func TestSelectPlaybackTracksMistCases(t *testing.T) {
	video := func(codec string) PlaybackTrack { return PlaybackTrack{Type: "video", Codec: codec} }
	audio := func(codec string) PlaybackTrack { return PlaybackTrack{Type: "audio", Codec: codec} }
	subtitle := PlaybackTrack{Type: "meta", Codec: "subtitle"}
	jsonMeta := PlaybackTrack{Type: "meta", Codec: "JSON"}
	bframed := PlaybackTrack{Type: "video", Codec: "H264", BFrames: true}
	ebml := CodecSets{{{"H264", "VP9"}, {"AAC", "opus"}, {"+JSON", "+subtitle"}}}
	rtmp := CodecSets{
		{{"H264"}, {"AAC"}, {"JSON"}},
		{{"H264", "HEVC"}, {"AAC", "opus"}, {"JSON"}},
	}
	for _, tc := range []struct {
		name      string
		codecs    CodecSets
		noBFrames bool
		tracks    []PlaybackTrack
		want      []int
	}{
		{"one track per single-choice slot, every multi-select match", ebml, false,
			[]PlaybackTrack{video("H264"), video("VP9"), audio("AAC"), subtitle, subtitle, jsonMeta}, []int{0, 2, 3, 4, 5}},
		{"single-choice slot takes the first track in order", ebml, false,
			[]PlaybackTrack{video("VP9"), video("H264")}, []int{0}},
		{"unsupported codecs are never selected", ebml, false,
			[]PlaybackTrack{video("MPEG2"), audio("MP3")}, nil},
		{"the combination carrying the most tracks wins", rtmp, false,
			[]PlaybackTrack{video("HEVC"), audio("opus")}, []int{0, 1}},
		{"the first combination wins a tie", rtmp, false,
			[]PlaybackTrack{video("H264"), audio("AAC")}, []int{0, 1}},
		{"nobframes drops B-frame video and keeps what else plays", CodecSets{{{"H264", "VP8"}, {"opus", "ALAW"}}}, true,
			[]PlaybackTrack{bframed, audio("opus")}, []int{1}},
		{"nobframes with only B-frame video and unsupported audio plays nothing", CodecSets{{{"H264"}, {"opus"}}}, true,
			[]PlaybackTrack{bframed, audio("AAC")}, nil},
		{"B-frames play where the connector allows them", CodecSets{{{"H264"}, {"AAC"}}}, false,
			[]PlaybackTrack{bframed, audio("AAC")}, []int{0, 1}},
		{"by type", CodecSets{{{"@meta", "subtitle"}}}, false,
			[]PlaybackTrack{video("H264"), jsonMeta}, []int{1}},
		{"wildcard multi-select takes everything", CodecSets{{{"+*"}, {"+*"}, {"+*"}}}, false,
			[]PlaybackTrack{video("JPEG"), audio("PCM"), subtitle}, []int{0, 1, 2}},
		{"multi-select slots", CodecSets{{{"+H264"}, {"+HEVC"}, {"+AAC"}}}, false,
			[]PlaybackTrack{video("H264"), video("H264"), audio("AAC"), audio("opus")}, []int{0, 1, 2}},
		{"a later slot satisfied by an earlier selection selects nothing more", CodecSets{{{"H264"}, {"H264", "VP9"}}}, false,
			[]PlaybackTrack{video("H264"), video("VP9")}, []int{0}},
		{"no codecs plays every track", nil, false,
			[]PlaybackTrack{video("H264"), audio("AAC")}, []int{0, 1}},
		{"no codecs still honours nobframes", nil, true,
			[]PlaybackTrack{bframed, audio("AAC")}, []int{1}},
		{"no tracks", ebml, false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectPlaybackTracks(tc.codecs, tc.noBFrames, tc.tracks)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("SelectPlaybackTracks = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPlaybackFormatEntryPlayable(t *testing.T) {
	ogg := PlaybackFormatEntry{Format: FormatOGG, NoLive: true, Codecs: CodecSets{{{"theora"}, {"vorbis", "opus"}}}}
	vp9opus := []PlaybackTrack{{Type: "video", Codec: "VP9"}, {Type: "audio", Codec: "opus"}}
	if ogg.Playable(nil, true) || ogg.Playable(vp9opus, true) {
		t.Fatal("a VoD-only format must never play live")
	}
	if !ogg.Playable(vp9opus, false) {
		t.Fatal("ogg must play VoD opus")
	}
	if !ogg.Playable(nil, false) {
		t.Fatal("unknown tracks must play")
	}
	mp3 := PlaybackFormatEntry{Format: FormatMP3, Codecs: CodecSets{{{"MP3"}}}}
	if mp3.Playable([]PlaybackTrack{{Type: "video", Codec: "H264"}, {Type: "audio", Codec: "AAC"}}, true) {
		t.Fatal("mp3 must not play H264+AAC")
	}
	if !(PlaybackFormatEntry{Format: FormatMP3}).Playable([]PlaybackTrack{{Type: "audio", Codec: "AAC"}}, true) {
		t.Fatal("unknown codecs must play")
	}
}
