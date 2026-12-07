package orchestrator

import (
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// unchangedOrch is a failure that Helmsman proved changed nothing.
func unchangedOrch(component string) *ipcpb.ComponentApplyResult {
	return &ipcpb.ComponentApplyResult{Component: component, Version: "v2", Detail: "download artifact: HTTP 503", ProvenUnchanged: true}
}

// waitMistRetry moves the node's Mist retry time into the past, as waiting
// would, and returns how long it was.
func (r *rolloutOrch) waitMistRetry(nodeID string) time.Duration {
	r.t.Helper()
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	retry := r.db.mistRetries[nodeID+" sha256:bb"]
	if retry == nil || retry.next == nil {
		r.t.Fatalf("no Mist retry time saved for %s", nodeID)
	}
	wait := time.Until(*retry.next).Round(time.Minute)
	past := time.Now().Add(-time.Second)
	retry.next = &past
	return wait
}

// A Mist attempt that failed and proved it changed nothing is sent again by
// itself after 1, 2, 4 and 8 minutes, and never after the fifth such failure.
// It is not sent again before its wait.
func TestNotStartedMistRetriesAreBoundedOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 0} {
		r.expectPass("edge-1: mist")
		r.result("edge-1", unchangedOrch("mist"))
		if row := r.db.row("edge-1"); row.phase != "failed" {
			t.Fatalf("failure %d: state = %+v, want failed", i+1, row)
		}
		r.expectPass()
		if got := r.waitMistRetry("edge-1"); got != want {
			t.Fatalf("failure %d: waited %s, want %s", i+1, got, want)
		}
	}
	for range 3 {
		r.expectPass()
	}
}

// A failure that does not prove it changed nothing is never retried by
// itself, also when an earlier attempt's proof would allow it.
func TestMistFailureWithoutProofIsNotRetriedOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
	r.expectPass("edge-1: mist")
	r.result("edge-1", unchangedOrch("mist"))
	r.waitMistRetry("edge-1")
	r.expectPass("edge-1: mist")
	r.result("edge-1", failedOrch("mist"))
	for range 3 {
		r.expectPass()
	}
}
