package state

import (
	"testing"
	"time"
)

func TestDoubtViewerUsage(t *testing.T) {
	now := time.Now()
	sm := NewStreamStateManager()
	sm.nodes["edge"] = &NodeState{NodeID: "edge", BWLimit: 1000}
	sm.virtualViewers["v"] = &VirtualViewer{ID: "v", NodeID: "edge", StreamName: "s", MistSessionID: "known", ConnectTime: now.Add(-10 * time.Minute)}
	sm.viewersByNode["edge"] = []string{"v"}
	for _, test := range []struct {
		name, session string
		duration      time.Duration
		bytes         int64
		want          ViewerUsageDoubt
	}{
		{"honest", "known", 10 * time.Minute, 500_000, ""},
		{"longer than the session", "known", time.Hour, 0, ViewerUsageTooLong},
		{"unknown session", "other", time.Hour, 0, ""},
		{"more than the link", "other", time.Minute, 1_000_000, ViewerUsageTooFast},
	} {
		if got, _ := sm.DoubtViewerUsage("edge", "s", test.session, test.duration, test.bytes, now); got != test.want {
			t.Errorf("%s: %q, want %q", test.name, got, test.want)
		}
	}
	if got, doubted := sm.DoubtViewerUsage("unknown-node", "s", "x", time.Hour, 1<<40, now); doubted {
		t.Errorf("unknown node: %q, want none", got)
	}
}
