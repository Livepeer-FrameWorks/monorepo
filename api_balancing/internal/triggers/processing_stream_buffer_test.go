package triggers

import (
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A processing+ stream is the internal transcode input of an artifact, not a
// content series: its buffer reports stay out of Periscope, while a live
// stream's still reach it.
func TestProcessingStreamBufferStaysOutOfStreamAnalytics(t *testing.T) {
	state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	capture, client := startDecklogCapture(t)
	p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
	p.decklogClient = client
	const tenant, liveInternal, artifactHash = "tenant-buffer", "stream-buffer", "20261006024432101d684a081632c3"
	p.streamCache.Set(streamContextCacheKey("live+"+liveInternal), streamContext{TenantID: tenant, StreamID: "11111111-1111-4111-8111-000000000020"}, time.Minute)
	p.streamCache.Set(streamContextCacheKey("live+"+artifactHash), streamContext{TenantID: tenant, ArtifactHash: artifactHash}, time.Minute)

	buffer := func(streamName string) {
		t.Helper()
		tenantID := tenant
		trigger := &ipcpb.MistTrigger{
			TriggerType: string(mist.TriggerStreamBuffer),
			NodeId:      "edge-1",
			TenantId:    &tenantID,
			TriggerPayload: &ipcpb.MistTrigger_StreamBuffer{StreamBuffer: &ipcpb.StreamBufferTrigger{
				StreamName: streamName, BufferState: "FULL",
			}},
		}
		if _, _, err := p.handleStreamBuffer(trigger); err != nil {
			t.Fatalf("handleStreamBuffer(%s): %v", streamName, err)
		}
	}
	buffer("live+" + liveInternal)
	buffer("processing+" + artifactHash)

	forwarded := map[string]bool{}
	for _, trigger := range capture.received() {
		if report := trigger.GetStreamBuffer(); report != nil {
			forwarded[report.GetStreamName()] = true
		}
	}
	if !forwarded["live+"+liveInternal] {
		t.Fatalf("the live stream's buffer report did not reach Periscope: %v", forwarded)
	}
	if forwarded["processing+"+artifactHash] {
		t.Fatalf("the processing input's buffer report reached Periscope without content identity: %v", forwarded)
	}
}

// A live buffer whose stream does not resolve (an unknown key, a stream
// deleted mid-session, or resolution unavailable) names no content, so
// Periscope would drop its report; Foghorn does not forward it.
func TestUnresolvedLiveStreamBufferIsNotForwarded(t *testing.T) {
	state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	capture, client := startDecklogCapture(t)
	p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
	p.decklogClient = client
	tenantID := "tenant-buffer-unresolved"
	if _, _, err := p.handleStreamBuffer(&ipcpb.MistTrigger{
		TriggerType: string(mist.TriggerStreamBuffer),
		NodeId:      "edge-1",
		TenantId:    &tenantID,
		TriggerPayload: &ipcpb.MistTrigger_StreamBuffer{StreamBuffer: &ipcpb.StreamBufferTrigger{
			StreamName: "live+unknown-key", BufferState: "EMPTY",
		}},
	}); err != nil {
		t.Fatalf("handleStreamBuffer: %v", err)
	}
	if got := capture.received(); len(got) != 0 {
		t.Fatalf("an unresolved stream's buffer report reached Decklog: %v", got[0].GetStreamBuffer())
	}
}

func TestPlaybackTrackInventorySurvivesTypedTriggers(t *testing.T) {
	sm := resetStateTrigHandlers(t)
	p := minimalProcessorTrigHandlers(t)
	bframes := true
	tracks := []*ipcpb.StreamTrack{
		{TrackName: "video_1", TrackType: "video", Codec: "H264", HasBframes: &bframes},
		{TrackName: "audio_2", TrackType: "audio", Codec: "AAC"},
	}
	for _, event := range []string{"buffer", "track-list"} {
		t.Run(event, func(t *testing.T) {
			stream := "live+" + event
			trigger := &ipcpb.MistTrigger{NodeId: "edge", TriggerUuid: "track-state", TriggerUnixMillis: time.Now().UnixMilli()}
			var err error
			if event == "buffer" {
				trigger.TriggerPayload = &ipcpb.MistTrigger_StreamBuffer{StreamBuffer: &ipcpb.StreamBufferTrigger{
					StreamName: stream, BufferState: "FULL", Tracks: tracks,
				}}
				_, _, err = p.handleStreamBuffer(trigger)
			} else {
				trigger.TriggerPayload = &ipcpb.MistTrigger_TrackList{TrackList: &ipcpb.StreamTrackListTrigger{
					StreamName: stream, Tracks: tracks,
				}}
				_, _, err = p.handleLiveTrackList(trigger)
			}
			if err != nil {
				t.Fatal(err)
			}
			got := sm.GetStreamState(event)
			if got == nil || len(got.Tracks) != 2 || got.Tracks[0].Codec != "H264" || !got.Tracks[0].BFrames || got.Tracks[1].Codec != "AAC" {
				t.Fatalf("missing playback tracks after %s: %+v", event, got)
			}
		})
	}
}
