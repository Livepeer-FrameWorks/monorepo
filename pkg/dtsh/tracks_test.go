package dtsh

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func indexTrack(typ, codec string, firstMs, lastMs uint64) []byte {
	return packedObject(
		packedMember("fragments", packedString("\x00\x00\x00\x01")),
		packedMember("trackid", packedInt(1)),
		packedMember("firstms", packedInt(firstMs)),
		packedMember("lastms", packedInt(lastMs)),
		packedMember("type", packedString(typ)),
		packedMember("codec", packedString(codec)),
		packedMember("init", packedString("")),
	)
}

// The index Mist writes for a chapter's HLS input holds the span of every
// track: a source whose video starts after its audio shows it there.
func TestTrackSpansReadsEachTrack(t *testing.T) {
	data := dtscPacket(packedObject(
		packedMember("vod", packedInt(1)),
		packedMember("version", packedInt(4)),
		packedMember("tracks", packedObject(
			packedMember("1", indexTrack("video", "H264", 30000, 600000)),
			packedMember("2", indexTrack("audio", "AAC", 0, 600040)),
		)),
	))
	path := filepath.Join(t.TempDir(), "chapter.m3u8.dtsh")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := TrackSpansFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []TrackSpan{
		{Name: "1", Type: "video", Codec: "H264", FirstMs: 30000, LastMs: 600000},
		{Name: "2", Type: "audio", Codec: "AAC", FirstMs: 0, LastMs: 600040},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TrackSpans = %+v, want %+v", got, want)
	}
}

func TestTrackSpansRejectsMalformedTrack(t *testing.T) {
	data := dtscPacket(packedObject(packedMember("tracks", packedObject(
		packedMember("1", packedObject(packedMember("firstms", packedString("0")))),
	))))
	if _, err := TrackSpans(data); err == nil {
		t.Fatal("a track whose firstms is a string was read")
	}
	if _, err := TrackSpans(dtscPacket(packedObject(packedMember("tracks", packedObject())))); err == nil {
		t.Fatal("an index without tracks was read")
	}
}
