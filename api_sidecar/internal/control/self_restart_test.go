package control

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// restartStream fails while failing is set, and counts the update results that
// Foghorn got.
type restartStream struct {
	fakeControlStream
	failing  atomic.Bool
	attempts atomic.Int32
	results  atomic.Int32
}

func (s *restartStream) Send(msg *ipcpb.ControlMessage) error {
	s.attempts.Add(1)
	if s.failing.Load() {
		return errors.New("stream closed")
	}
	if msg.GetUpdateApplyResult() != nil {
		s.results.Add(1)
	}
	return nil
}

// resetSelfRestart makes this test the first one that can ask for a restart.
func resetSelfRestart(t *testing.T) {
	t.Helper()
	reset := func() {
		selfRestartClaimed.Store(false)
		outboxMu.Lock()
		defer outboxMu.Unlock()
		clear(resultsBeforeRestart)
	}
	reset()
	t.Cleanup(reset)
}

// withoutDurableOutbox makes update results unstorable, and counts restarts.
func withoutDurableOutbox(t *testing.T, retry time.Duration) (restarts func() int) {
	t.Helper()
	resetControlState(t)
	resetTestOutbox(t)
	notADirectory := filepath.Join(t.TempDir(), "outbox-file")
	if err := os.WriteFile(notADirectory, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", notADirectory)

	var mu sync.Mutex
	count := 0
	previousRestart, previousRetry := restartHelmsman, restartResultRetry
	restartHelmsman = func(logging.Logger) {
		mu.Lock()
		defer mu.Unlock()
		count++
	}
	restartResultRetry = retry
	resetSelfRestart(t)
	t.Cleanup(func() { restartHelmsman, restartResultRetry = previousRestart, previousRetry })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func selfUpdateResult() *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{RequestId: "self-update", Payload: &ipcpb.ControlMessage_UpdateApplyResult{
		UpdateApplyResult: &ipcpb.UpdateApplyResult{NodeId: "node-1", TargetRelease: "v9.9.9"},
	}}
}

// An update of Helmsman itself only takes effect after a restart, so a restart
// that waits for its result has to follow that result, however it is delivered.
func TestSelfRestartFollowsAnUpdateResultThatWasOnlyInMemory(t *testing.T) {
	t.Run("after a reconnect", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		deliverDesiredStateResult(selfUpdateResult(), true, logging.NewLogger(), sendControlMessage)
		stream := &restartStream{}
		stream.failing.Store(true)
		drainOutbox(newStreamConn(stream, "node-1"))
		if got := restarts(); got != 0 {
			t.Fatalf("%d restarts before the result was delivered", got)
		}
		stream.failing.Store(false)
		drainOutbox(newStreamConn(stream, "node-1"))
		drainOutbox(newStreamConn(stream, "node-1"))
		if stream.results.Load() != 1 || restarts() != 1 {
			t.Fatalf("%d results and %d restarts, want 1 of each", stream.results.Load(), restarts())
		}
	})
	t.Run("on the same connection", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, 10*time.Millisecond)
		stream := &restartStream{}
		stream.failing.Store(true)
		publishConn(newStreamConn(stream, "node-1"))
		deliverDesiredStateResult(selfUpdateResult(), true, logging.NewLogger(), sendControlMessage)
		waitFor(t, func() bool { return stream.attempts.Load() > 1 }, "the result is sent again")
		if got := restarts(); got != 0 {
			t.Fatalf("%d restarts before the result was delivered", got)
		}
		stream.failing.Store(false)
		waitFor(t, func() bool { return restarts() > 0 }, "the restart")
		time.Sleep(50 * time.Millisecond)
		if stream.results.Load() != 1 || restarts() != 1 {
			t.Fatalf("%d results and %d restarts, want 1 of each", stream.results.Load(), restarts())
		}
	})
	t.Run("never pushed out of memory", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		result := selfUpdateResult()
		deliverDesiredStateResult(result, true, logging.NewLogger(), sendControlMessage)
		for range maxOutbox * 2 {
			enqueueOutbox(&ipcpb.ControlMessage{})
		}
		if got := restarts(); got != 0 || !restartWaitsFor(result) {
			t.Fatalf("%d restarts, result still waits %t; want the result kept and the restart waiting for it", got, restartWaitsFor(result))
		}
	})
	t.Run("without a new program", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, 10*time.Millisecond)
		deliverDesiredStateResult(selfUpdateResult(), false, logging.NewLogger(), sendControlMessage)
		stream := &restartStream{}
		drainOutbox(newStreamConn(stream, "node-1"))
		if stream.results.Load() != 1 || restarts() != 0 {
			t.Fatalf("%d results and %d restarts, want 1 and none", stream.results.Load(), restarts())
		}
	})
}
