package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// ffprobe's compact output lists each stream and each packet; a track's span
// runs from its first packet to the end of its last one.
func TestAssetRestoreTrackProbeReadsEachTrackSpan(t *testing.T) {
	tracks := parseAssetRestoreTracks(strings.Join([]string{
		"packet|stream_index=0|pts_time=0.000000|duration_time=0.033333",
		"packet|stream_index=1|pts_time=0.000000|duration_time=0.021333",
		"packet|stream_index=0|pts_time=46.766667|duration_time=0.033333",
		"packet|stream_index=1|pts_time=12.778000|duration_time=0.021333",
		"packet|stream_index=1|pts_time=N/A|duration_time=N/A",
		"stream|index=0|codec_name=h264|codec_type=video",
		"stream|index=1|codec_name=aac|codec_type=audio",
		"stream|index=2|codec_name=mjpeg|codec_type=video",
	}, "\n"))
	want := []assetRestoreTrack{
		{Index: 0, Type: "video", Codec: "h264", StartMs: 0, EndMs: 46800, Packets: 2},
		{Index: 1, Type: "audio", Codec: "aac", StartMs: 0, EndMs: 12799, Packets: 2},
		{Index: 2, Type: "video", Codec: "mjpeg", StartMs: -1, EndMs: -1},
	}
	if len(tracks) != len(want) {
		t.Fatalf("tracks = %+v", tracks)
	}
	for i := range want {
		if tracks[i] != want[i] {
			t.Fatalf("track %d = %+v, want %+v", i, tracks[i], want[i])
		}
	}
}

// The rebuilt chapter of the prod repair: video to 46.8 s, real audio only to
// 12.8 s, and an appended track labelled mjpeg. Each defect is refused.
func TestAssetRestoreRefusesTracksThatDoNotCoverTheMedia(t *testing.T) {
	stored := []assetRestoreTrack{{Index: 0, Type: "video", Codec: "h264"}, {Index: 1, Type: "audio", Codec: "aac"}}
	good := []assetRestoreTrack{
		{Index: 0, Type: "video", Codec: "h264", StartMs: 0, EndMs: 46800},
		{Index: 1, Type: "audio", Codec: "aac", StartMs: 0, EndMs: 46790},
	}
	if err := checkAssetRestoreTracks(good, stored, false); err != nil {
		t.Fatalf("complete tracks refused: %v", err)
	}
	for name, tc := range map[string]struct {
		tracks []assetRestoreTrack
		want   string
	}{
		"audio ends early":      {[]assetRestoreTrack{good[0], {Index: 1, Type: "audio", Codec: "aac", StartMs: 0, EndMs: 12799}}, "audio track 1 (aac) ends at 12.799 s"},
		"audio starts late":     {[]assetRestoreTrack{good[0], {Index: 1, Type: "audio", Codec: "aac", StartMs: 12800, EndMs: 46790}}, "audio track 1 (aac) starts at 12.800 s"},
		"track without packets": {append(append([]assetRestoreTrack{}, good...), assetRestoreTrack{Index: 2, Type: "audio", Codec: "aac", StartMs: -1, EndMs: -1}), "audio track 2 (aac) has no media"},
		"layout differs":        {append(append([]assetRestoreTrack{}, good...), assetRestoreTrack{Index: 2, Type: "audio", Codec: "opus", StartMs: 0, EndMs: 46800}), "tracks differ from the stored media"},
		"codec differs":         {[]assetRestoreTrack{good[0], {Index: 1, Type: "audio", Codec: "opus", StartMs: 0, EndMs: 46790}}, "tracks differ from the stored media"},
	} {
		err := checkAssetRestoreTracks(tc.tracks, stored, false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	changed := append(append([]assetRestoreTrack{}, good...), assetRestoreTrack{Index: 2, Type: "subtitle", Codec: "ass", StartMs: 1000, EndMs: 2000})
	if err := checkAssetRestoreTracks(changed, stored, true); err != nil {
		t.Fatalf("an acknowledged layout change was refused: %v", err)
	}
}

// A Mist-written chapter carries its H.264 and AAC tracks plus two JPEG
// thumbnail tracks of two packets each (prod: ICv7dJUkDbSc6rEU at 0 and
// 9.6 s). Thumbnails are not held to the span rule, so the chapter is
// accepted, while the same layout with audio that ends early is refused.
func TestAssetRestoreAcceptsAMistChapterWithThumbnailTracks(t *testing.T) {
	chapter := []assetRestoreTrack{
		{Index: 0, Type: "video", Codec: "h264", StartMs: 0, EndMs: 46800},
		{Index: 1, Type: "audio", Codec: "aac", StartMs: 0, EndMs: 46790},
		{Index: 2, Type: "video", Codec: "mjpeg", StartMs: 21, EndMs: 22},
		{Index: 3, Type: "video", Codec: "mjpeg", StartMs: 9600, EndMs: 9601},
	}
	if err := checkAssetRestoreTracks(chapter, chapter, false); err != nil {
		t.Fatalf("a Mist chapter with thumbnail tracks was refused: %v", err)
	}
	stored := chapter[:2]
	if err := checkAssetRestoreTracks(chapter, stored, false); err != nil {
		t.Fatalf("thumbnail tracks the stored media lacks were counted as a layout change: %v", err)
	}
	badAudio := append([]assetRestoreTrack{}, chapter...)
	badAudio[1].EndMs = 8000
	if err := checkAssetRestoreTracks(badAudio, chapter, false); err == nil || !strings.Contains(err.Error(), "audio track 1 (aac) ends at 8.000 s") {
		t.Fatalf("a chapter whose audio ends early: %v", err)
	}
	if start, end, ok := mainMediaSpan(chapter); !ok || start != 0 || end != 46800 {
		t.Fatalf("media span = %d-%d (%v), want the main tracks' 0-46800", start, end, ok)
	}
}

// A Mist-written chapter states no container duration; a repair takes it from
// the packets of the main tracks.
func TestAssetRepairTakesTheDurationFromThePacketsWhenTheContainerHasNone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repaired.mkv")
	if err := os.WriteFile(path, []byte("repaired media"), 0600); err != nil {
		t.Fatal(err)
	}
	previousMedia, previousTracks := probeAssetRestoreMedia, probeAssetRestoreTracks
	probeAssetRestoreMedia = func(context.Context, string) (string, int64, error) { return "mkv", 0, nil }
	probeAssetRestoreTracks = func(context.Context, string, bool) ([]assetRestoreTrack, error) {
		return []assetRestoreTrack{
			{Index: 0, Type: "video", Codec: "h264", StartMs: 0, EndMs: 46800},
			{Index: 1, Type: "audio", Codec: "aac", StartMs: 0, EndMs: 46790},
			{Index: 2, Type: "video", Codec: "mjpeg", StartMs: 21, EndMs: 22},
		}, nil
	}
	t.Cleanup(func() { probeAssetRestoreMedia, probeAssetRestoreTracks = previousMedia, previousTracks })
	client := &recordingAssetRestoreClient{}
	if err := runAssetRestore(t.Context(), io.Discard, client, &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "asset"}, path, assetRestoreOptions{Repair: true}); err != nil {
		t.Fatalf("repair of a file without a container duration: %v", err)
	}
	if client.complete.GetDurationMs() != 46800 {
		t.Fatalf("repair sent duration %d, want the packets' 46800", client.complete.GetDurationMs())
	}
}

// The restore checks the tracks before anything reaches storage and prints
// each track's codec, type and span.
func TestAssetRestoreChecksTracksBeforeUpload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repaired.mkv")
	if err := os.WriteFile(path, []byte("repaired media"), 0600); err != nil {
		t.Fatal(err)
	}
	previousMedia, previousTracks := probeAssetRestoreMedia, probeAssetRestoreTracks
	probeAssetRestoreMedia = func(context.Context, string) (string, int64, error) { return "mkv", 46_800, nil }
	probeAssetRestoreTracks = func(context.Context, string, bool) ([]assetRestoreTrack, error) {
		return []assetRestoreTrack{
			{Index: 0, Type: "video", Codec: "h264", StartMs: 0, EndMs: 46800},
			{Index: 1, Type: "audio", Codec: "aac", StartMs: 0, EndMs: 12799},
		}, nil
	}
	t.Cleanup(func() { probeAssetRestoreMedia, probeAssetRestoreTracks = previousMedia, previousTracks })
	client := &recordingAssetRestoreClient{}
	var out bytes.Buffer
	err := runAssetRestore(t.Context(), &out, client, &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "asset"}, path, assetRestoreOptions{Repair: true})
	if err == nil || client.begin != nil {
		t.Fatalf("err = %v, begin = %v: a file whose audio ends early was uploaded", err, client.begin)
	}
	if !strings.Contains(out.String(), "track 1 audio aac 0.000-12.799 s") {
		t.Fatalf("output lacks the track list:\n%s", out.String())
	}
}

// A repair is done when no node lists a copy of another size and the stored
// index describes the repaired media; until then the CLI waits and says what
// it waits for, and it fails when that does not happen in time.
func TestAssetRepairWaitsUntilEveryCopyAndTheIndexAreReplaced(t *testing.T) {
	size, end := int64(803014), int64(46766)
	stale := &foghornpb.InspectAssetResponse{SizeBytes: &size, NodeCopies: []*foghornpb.InspectedNodeCopy{{NodeId: "edge-us-1", SizeBytes: 302819, Complete: true}}}
	wrongIndex := &foghornpb.InspectAssetResponse{SizeBytes: &size, ActiveDtshKey: "index", IndexEndMs: new(int64(12778)), IndexProblem: "stored index tracks end at 12778 ms"}
	done := &foghornpb.InspectAssetResponse{SizeBytes: &size, ActiveDtshKey: "index", IndexEndMs: &end,
		NodeCopies: []*foghornpb.InspectedNodeCopy{{NodeId: "edge-us-1", SizeBytes: size, Complete: true}}}
	previous := assetRepairPollInterval
	assetRepairPollInterval = time.Millisecond
	t.Cleanup(func() { assetRepairPollInterval = previous })

	reports := []*foghornpb.InspectAssetResponse{stale, wrongIndex, done}
	var out bytes.Buffer
	inspect := func(context.Context) (*foghornpb.InspectAssetResponse, error) {
		r := reports[0]
		if len(reports) > 1 {
			reports = reports[1:]
		}
		return r, nil
	}
	if err := waitForRepairedMedia(t.Context(), &out, inspect, size, time.Minute); err != nil {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	for _, want := range []string{"edge-us-1 holds 302819 bytes", "stored index tracks end at 12778 ms", "every node copy and the stored index describe the repaired media"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}

	reports = []*foghornpb.InspectAssetResponse{stale}
	err := waitForRepairedMedia(t.Context(), io.Discard, inspect, size, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "edge-us-1 holds 302819 bytes") {
		t.Fatalf("err = %v, want the timeout to name the stale copy", err)
	}
}

// A repair is not done while a node holds a relay cache of the previous
// version, or an online node told to drop the previous version has refused
// or not answered; each is named per node. A node that is offline is shown
// but does not hold the wait: it is told again when it returns.
func TestAssetRepairWaitsForRelayCachesAndEveryNodesAnswer(t *testing.T) {
	size, end := int64(803014), int64(46766)
	stored := func(caches []*foghornpb.InspectedRelayCache, drops []*foghornpb.InspectedVersionDrop) *foghornpb.InspectAssetResponse {
		return &foghornpb.InspectAssetResponse{SizeBytes: &size, ActiveDtshKey: "index", IndexEndMs: &end, RelayCaches: caches, VersionDrops: drops}
	}
	pending := repairOutstanding(stored(
		[]*foghornpb.InspectedRelayCache{{NodeId: "edge-eu-1", TotalSizeBytes: 302819, CachedBytes: 64}, {NodeId: "edge-eu-2", TotalSizeBytes: size}},
		[]*foghornpb.InspectedVersionDrop{
			{NodeId: "edge-us-1", CurrentSizeBytes: size, Outcome: "refused", Reason: "lease held", TellCount: 2, NodeOnline: true},
			{NodeId: "edge-us-2", CurrentSizeBytes: size, Outcome: "told", TellCount: 1, NodeOnline: true},
			{NodeId: "edge-ap-1", CurrentSizeBytes: size, Outcome: "told", TellCount: 1, NodeOnline: false},
			{NodeId: "edge-eu-3", CurrentSizeBytes: size, Outcome: "dropped", NodeOnline: true},
			{NodeId: "edge-eu-4", CurrentSizeBytes: size, Outcome: "not_held", NodeOnline: true},
			{NodeId: "edge-old", CurrentSizeBytes: 302819, Outcome: "told", NodeOnline: true},
		}), size)
	got := strings.Join(pending, "; ")
	for _, want := range []string{
		"edge-eu-1 holds a relay cache of a 302819-byte version",
		"edge-us-1 refused to drop the previous version (told 2 times): lease held",
		"edge-us-2 has not answered the drop of the previous version (told 1 times)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("outstanding %q lacks %q", got, want)
		}
	}
	for _, unwanted := range []string{"edge-eu-2", "edge-ap-1", "edge-eu-3", "edge-eu-4", "edge-old"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("outstanding %q names %s, which does not hold the repair", got, unwanted)
		}
	}
	if pending := repairOutstanding(stored(nil, []*foghornpb.InspectedVersionDrop{{NodeId: "edge-us-1", CurrentSizeBytes: size, Outcome: "dropped", NodeOnline: true}}), size); len(pending) != 0 {
		t.Fatalf("outstanding %v after every node dropped", pending)
	}
}

// Asset commands send each Foghorn call with the operator's current token:
// an upload of a large file outlives the 15-minute token the command started
// with, and its final publish was refused with "invalid token".
func TestOperatorAssetCallsUseTheCurrentToken(t *testing.T) {
	previous := resolveOperatorToken
	t.Cleanup(func() { resolveOperatorToken = previous })
	resolveOperatorToken = func() (string, error) { return "token-after-refresh", nil }
	source := operatorBearerSource("token-at-start")
	if got := source(); got != "token-after-refresh" {
		t.Fatalf("call sent %q, want the refreshed token", got)
	}
	resolveOperatorToken = func() (string, error) { return "", errors.New("credential store locked") }
	if got := source(); got != "token-at-start" {
		t.Fatalf("call sent %q when the store could not be read, want the token the command started with", got)
	}
}

// Thumbnails and cover art are video-typed still images: they neither have to
// cover the media nor count in the track layout. An image-codec track of
// pictures less than a second apart, and an audio or video track of any other
// codec, is media and is held to both.
func TestRestoreTrackCheckTellsStillImagesFromMedia(t *testing.T) {
	// The stack's stored chapter, cut to 12 s: a thumbnail every 10 s.
	tracks := []assetRestoreTrack{{Index: 0, Type: "video", Codec: "h264", EndMs: 12_219, Packets: 183}, {Index: 1, Type: "video", Codec: "mjpeg", StartMs: 21, EndMs: 10_022, Packets: 2},
		{Index: 2, Type: "video", Codec: "mjpeg", StartMs: 21, EndMs: 22, Packets: 1}, {Index: 3, Type: "audio", Codec: "aac", EndMs: 12_200, Packets: 525}}
	// The stored media is probed without packets.
	stored := []assetRestoreTrack{{Index: 0, Type: "video", Codec: "h264", StartMs: -1, EndMs: -1}, {Index: 1, Type: "audio", Codec: "aac", StartMs: -1, EndMs: -1},
		{Index: 2, Type: "video", Codec: "mjpeg", StartMs: -1, EndMs: -1}, {Index: 3, Type: "video", Codec: "mjpeg", StartMs: -1, EndMs: -1}}
	if err := checkAssetRestoreTracks(tracks, stored, false); err != nil {
		t.Fatalf("refused a source whose only short tracks are still images: %v", err)
	}
	for name, tc := range map[string]struct {
		track assetRestoreTrack
		want  string
	}{
		"motion JPEG video": {assetRestoreTrack{Index: 4, Type: "video", Codec: "mjpeg", StartMs: 0, EndMs: 4_000, Packets: 100}, "video track 4 (mjpeg) ends at 4.000 s"},
		"PCM audio":         {assetRestoreTrack{Index: 4, Type: "audio", Codec: "pcm_s16le", StartMs: 0, EndMs: 4_000, Packets: 200}, "audio track 4 (pcm_s16le) ends at 4.000 s"},
	} {
		withTrack := append(append([]assetRestoreTrack{}, tracks...), tc.track)
		if err := checkAssetRestoreTracks(withTrack, stored, false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
