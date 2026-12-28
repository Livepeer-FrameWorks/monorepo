package state

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func track(kind, codec string, kbps int32, fps float64) *ipcpb.StreamTrack {
	return &ipcpb.StreamTrack{TrackName: codec, TrackType: kind, Codec: codec, BitrateKbps: &kbps, Fps: &fps}
}

var (
	sourceTracks = []*ipcpb.StreamTrack{track("video", "H264", 6000, 60), track("audio", "AAC", 128, 0), track("meta", "JSON", 1, 0)}
	// endingTracks are what a copy lists while its upstream is gone: Mist erases
	// idle media tracks one at a time and keeps metadata tracks.
	endingTracks = [][]*ipcpb.StreamTrack{
		{track("audio", "AAC", 128, 0), track("meta", "JSON", 1, 0)},
		{track("meta", "JSON", 1, 0)},
	}
)

func codecsOf(sm *StreamStateManager, stream string) (codecs string) {
	for _, t := range sm.GetStreamState(stream).Tracks {
		codecs += t.Codec + " "
	}
	return codecs
}

// A relay beside the publisher ends track by track. The stream's tracks, and
// what is estimated from them, stay the publisher's throughout.
func TestEndingCopyNeverDescribesThePublishersStream(t *testing.T) {
	sm := NewStreamStateManager()
	sm.UpdateNodeStats("s", "publisher", 0, 1, 0, 0, false)
	sm.UpdateTrackList("s", "publisher", "tenant", "", sourceTracks...)
	want, estimate := codecsOf(sm, "s"), sm.EstimateStreamBandwidth("other", "s")
	require := func(moment string) {
		t.Helper()
		if got := codecsOf(sm, "s"); got != want {
			t.Errorf("%s: stream tracks %q, want the publisher's %q", moment, got, want)
		}
		if got := sm.EstimateStreamBandwidth("other", "s"); got != estimate {
			t.Errorf("%s: viewer estimate %d, want %d", moment, got, estimate)
		}
	}
	sm.UpdateNodeStats("s", "relay", 1, 1, 0, 0, true)
	sm.UpdateTrackList("s", "relay", "tenant", "", sourceTracks...)
	require("relay playing")
	sm.UpdateNodeStats("s", "relay", 0, 0, 0, 0, true)
	for _, tracks := range endingTracks {
		sm.UpdateTrackList("s", "relay", "tenant", "", tracks...)
		require("relay ending")
	}
	sm.SetOffline("s", "relay")
	require("relay gone")
}

// Without the publisher in this cell, a relay describes the stream only while
// it has its upstream, and leaves nothing behind however it goes.
func TestEndedCopyLeavesNoTracksBehind(t *testing.T) {
	for name, end := range map[string]func(*StreamStateManager){
		"upstream ended": func(sm *StreamStateManager) { sm.UpdateNodeStats("s", "relay", 0, 0, 0, 0, true) },
		"stream end":     func(sm *StreamStateManager) { sm.SetOffline("s", "relay") },
		"not in snapshot": func(sm *StreamStateManager) {
			sm.ReconcileNodeStreamPresence("relay", map[string]struct{}{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sm := NewStreamStateManager()
			sm.UpdateNodeStats("s", "relay", 1, 1, 0, 0, true)
			sm.UpdateTrackList("s", "relay", "tenant", "", sourceTracks...)
			if got := codecsOf(sm, "s"); got != "H264 AAC JSON " {
				t.Fatalf("a playing relay lists %q", got)
			}
			end(sm)
			if got := codecsOf(sm, "s"); got != "" {
				t.Fatalf("an ended relay left %q behind", got)
			}
			if got, want := sm.EstimateStreamBandwidth("other", "s"), sm.EstimateStreamBandwidth("other", "never-seen"); got != want {
				t.Fatalf("an ended relay still sets the viewer estimate: %d, want %d", got, want)
			}
		})
	}
}

// Stored state written before instances carried their own tracks: a list an
// ended relay left is ignored, and a publisher's list stays until it reports.
func TestStoredStreamTracksWithoutAnInstanceListAreJudgedByTheirCopy(t *testing.T) {
	for name, tc := range map[string]struct {
		instance StreamInstanceState
		stored   []StreamTrack
		want     string
	}{
		"ended relay":           {StreamInstanceState{NodeID: "n", Status: "offline", Replicated: true}, []StreamTrack{{Codec: "JSON", Type: "meta"}}, ""},
		"dead edge":             {StreamInstanceState{NodeID: "n", Status: "live", Inputs: 1, Replicated: true}, []StreamTrack{{Codec: "AAC", Type: "audio"}}, ""},
		"publisher":             {StreamInstanceState{NodeID: "n", Status: "live", Inputs: 1}, []StreamTrack{{Codec: "H264", Type: "video"}}, "H264 "},
		"overwritten publisher": {StreamInstanceState{NodeID: "n", Status: "live", Inputs: 1}, []StreamTrack{{Codec: "JSON", Type: "meta"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			client := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { _ = client.Close() })
			store := NewRedisStateStore(client, "cell")
			if err := store.SetStream("s", &StreamState{InternalName: "s", Status: "live", Tracks: tc.stored}); err != nil {
				t.Fatal(err)
			}
			if err := store.SetStreamInstance("s", "n", &tc.instance); err != nil {
				t.Fatal(err)
			}
			sm := NewStreamStateManager()
			t.Cleanup(sm.Shutdown)
			if err := sm.EnableRedisSync(context.Background(), store, "replica", logrus.New()); err != nil {
				t.Fatal(err)
			}
			if got := codecsOf(sm, "s"); got != tc.want {
				t.Fatalf("stream tracks %q, want %q", got, tc.want)
			}
		})
	}
}

// Replicas of a cell share the instance's list, so all judge the same copy.
func TestInstanceTracksSurviveTheWireAndAreCopied(t *testing.T) {
	sm := NewStreamStateManager()
	sm.UpdateNodeStats("s", "publisher", 0, 1, 0, 0, false)
	sm.UpdateTrackList("s", "publisher", "tenant", "", sourceTracks...)
	raw, err := json.Marshal(sm.GetStreamInstances("s")["publisher"])
	if err != nil {
		t.Fatal(err)
	}
	var peer StreamInstanceState
	if err := json.Unmarshal(raw, &peer); err != nil || len(peer.Tracks) != len(sourceTracks) || peer.Tracks[0].FPS != 60 {
		t.Fatalf("replicated instance tracks %+v: %v", peer.Tracks, err)
	}
	sm.GetStreamInstances("s")["publisher"].Tracks[0].Codec = "changed"
	if got := codecsOf(sm, "s"); got != "H264 AAC JSON " {
		t.Fatalf("a reader changed the state: %q", got)
	}
}
