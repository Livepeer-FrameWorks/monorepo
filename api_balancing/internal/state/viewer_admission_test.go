package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
)

// MistServer keeps a viewer's session token in a cookie and copies it into the
// URLs it generates, so a viewer who opens a second stream on an edge can
// present the first stream's playback session. That viewer is admitted on every
// path and both streams keep their own accounting.
func TestViewerSessionReusedOnAnotherStreamIsAdmitted(t *testing.T) {
	ctx := t.Context()
	newManager := func(t *testing.T) *StreamStateManager {
		sm := NewStreamStateManager()
		t.Cleanup(sm.Shutdown)
		sm.SetNodeInfo("node", "https://edge.test", true, nil, nil, "", "", nil)
		return sm
	}
	requireBothActive := func(t *testing.T, sm *StreamStateManager) {
		t.Helper()
		active := map[string]int{}
		for _, viewer := range sm.GetVirtualViewersForNode("node") {
			if viewer.State == VirtualViewerActive {
				active[viewer.StreamName]++
			}
		}
		if active["first"] != 1 || active["second"] != 1 {
			t.Fatalf("active viewers = %v, want one of each stream", active)
		}
	}

	t.Run("started", func(t *testing.T) {
		sm := newManager(t)
		if _, started, err := sm.StartVirtualViewerByID("session", "node", "first", "203.0.113.1"); err != nil || !started {
			t.Fatalf("first stream: started=%v err=%v", started, err)
		}
		id, started, err := sm.StartVirtualViewerByID("session", "node", "second", "203.0.113.1")
		if err != nil || !started {
			t.Fatalf("second stream refused: started=%v err=%v", started, err)
		}
		again, started, err := sm.StartVirtualViewerByID("session", "node", "second", "203.0.113.1")
		if err != nil || started || again != id {
			t.Fatalf("second stream's next request = %q started=%v err=%v, want viewer %q again", again, started, err, id)
		}
		requireBothActive(t, sm)
		reserved := sm.GetNodeState("node").AddBandwidth
		if held, err := sm.HoldViewerBandwidth(ctx, "session", "node", "second"); err != nil || held != id || sm.GetNodeState("node").AddBandwidth != reserved {
			t.Fatalf("session confirmation held %q (err %v) and reserved %d B/s, want viewer %q and %d B/s", held, err, sm.GetNodeState("node").AddBandwidth, id, reserved)
		}
		if !sm.AttachVirtualViewerSession("session", "node", "second", "203.0.113.1", "mist-2") || sm.ActiveVirtualViewerIDForSession("mist-2", "node", "second") != id {
			t.Fatal("the second stream's Mist session was not attached to its viewer")
		}
	})
	t.Run("prepared", func(t *testing.T) {
		sm := newManager(t)
		for _, stream := range []string{"first", "second", "second"} {
			if err := sm.PrepareViewerBandwidth(ctx, "session", "node", stream); err != nil {
				t.Fatalf("prepare %s: %v", stream, err)
			}
		}
		if got, want := sm.GetNodeState("node").AddBandwidth, 2*sm.EstimateStreamBandwidth("node", "first"); got != want {
			t.Fatalf("reserved %d B/s, want %d for two viewers", got, want)
		}
		sm.ReleasePendingViewer("session", "node", "second")
		if got, want := sm.GetNodeState("node").AddBandwidth, sm.EstimateStreamBandwidth("node", "first"); got != want {
			t.Fatalf("after release %d B/s, want the first stream's %d", got, want)
		}
	})
	t.Run("another replica holds the session", func(t *testing.T) {
		store, _, _ := newRedisStateStore(t)
		a, b := newManager(t), newManager(t)
		a.redisStore, b.redisStore = store, store
		if _, _, err := a.StartVirtualViewerByID("session", "node", "first", "203.0.113.1"); err != nil {
			t.Fatal(err)
		}
		id, started, err := b.StartVirtualViewerByID("session", "node", "second", "203.0.113.1")
		if err != nil || !started {
			t.Fatalf("second stream refused on the other replica: started=%v err=%v", started, err)
		}
		if held, err := a.HoldViewerBandwidth(ctx, "session", "node", "second"); err != nil || held != id {
			t.Fatalf("session confirmation on the first replica = %q, %v; want %q", held, err, id)
		}
	})
}

// A refused viewer reservation says why, so callers never report a node that
// is not connected as one out of capacity.
func TestViewerReservationRefusalsAreDistinct(t *testing.T) {
	ctx := context.Background()
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("full", "https://edge.test", true, nil, nil, "", "", nil)
	if ok, err := sm.ReserveNodeBandwidth(ctx, "load", "full", "other", BandwidthEgress, (capacity.Link{Budget: capacity.DefaultBudget}).Usable()); err != nil || !ok {
		t.Fatalf("fill node: %v %v", ok, err)
	}
	sm.mu.Lock()
	sm.evictedNodes["gone"] = nodeEvictionTombstone{at: time.Now()}
	sm.mu.Unlock()
	for node, want := range map[string]error{"full": ErrNodeEgressCapacityExhausted, "gone": ErrNodeNotConnected} {
		if err := sm.PrepareViewerBandwidth(ctx, "attempt", node, "stream"); !errors.Is(err, want) {
			t.Errorf("prepare on %s = %v, want %v", node, err, want)
		}
		if _, _, err := sm.StartVirtualViewerByID("attempt", node, "stream", "203.0.113.1"); !errors.Is(err, want) {
			t.Errorf("start on %s = %v, want %v", node, err, want)
		}
		if _, err := sm.HoldViewerBandwidth(ctx, "attempt", node, "stream"); !errors.Is(err, want) {
			t.Errorf("hold on %s = %v, want %v", node, err, want)
		}
	}
}
