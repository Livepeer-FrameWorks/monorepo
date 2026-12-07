package control

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// blockedOutput stands for log output that nothing reads.
type blockedOutput struct {
	once    sync.Once
	blocked chan struct{}
	release chan struct{}
}

func (o *blockedOutput) Write(p []byte) (int, error) {
	o.once.Do(func() { close(o.blocked) })
	<-o.release
	return len(p), nil
}

func newBlockedLogger() (logging.Logger, *blockedOutput) {
	output := &blockedOutput{blocked: make(chan struct{}), release: make(chan struct{})}
	logger := logging.NewLogger()
	logger.SetOutput(output)
	return logger, output
}

func TestSelfRestartDoesNotWaitForLogOutput(t *testing.T) {
	restartsInTime := func(t *testing.T, restarts func() int) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for restarts() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := restarts(); got != 1 {
			t.Errorf("%d restarts while log output was blocked, want 1", got)
		}
	}

	t.Run("its own log line at the limit", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 300*time.Millisecond, time.Second)
		logger, output := newBlockedLogger()
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			deliverDesiredStateResult(selfUpdateResult(), true, logger, sendControlMessage)
		}()
		await(t, output.blocked, "a blocked log line")
		restartsInTime(t, restarts)
		close(output.release)
		await(t, returned, "the delivery")
		waitFor(t, func() bool { return restarts() > 0 }, "the restart after the output is read again")
	})

	t.Run("the full queue's log line, which is written under its lock", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 500*time.Millisecond, time.Second)
		for range maxOutbox - 1 {
			enqueueOutbox(&ipcpb.ControlMessage{})
		}
		// Not the oldest message, so the next one does not push it out.
		deliverDesiredStateResult(selfUpdateResult(), true, nil, sendControlMessage)
		logger, output := newBlockedLogger()
		previous := pkgLogger
		pkgLogger = logger
		queued := make(chan struct{})
		go func() {
			defer close(queued)
			enqueueOutbox(&ipcpb.ControlMessage{})
		}()
		await(t, output.blocked, "a blocked log line")
		restartsInTime(t, restarts)
		close(output.release)
		await(t, queued, "the queued message")
		waitFor(t, func() bool { return restarts() > 0 }, "the restart after the output is read again")
		pkgLogger = previous
	})
}

// The exit does not wait for log output either.
func TestSelfRestartExitsWhileLogOutputIsBlocked(t *testing.T) {
	for name, announced := range map[string]error{"after a failed announcement": errors.New("not connected"), "after a good one": nil} {
		t.Run(name, func(t *testing.T) {
			previousAnnounce, previousExit := announceSelfRestart, exitForSelfRestart
			exited := make(chan int, 1)
			announceSelfRestart = func(logging.Logger) error { return announced }
			exitForSelfRestart = func(code int) { exited <- code }
			logger, output := newBlockedLogger()
			scheduleSelfRestart(logger)
			await(t, output.blocked, "a blocked log line")
			select {
			case <-exited:
				close(output.release)
			case <-time.After(4 * time.Second):
				t.Error("Helmsman did not exit while log output was blocked")
				close(output.release)
				<-exited
			}
			announceSelfRestart, exitForSelfRestart = previousAnnounce, previousExit
		})
	}
}

// Two results that both wait for a restart ask for one restart, because the
// first one ends this process. The other one is stored first if that works.
func TestTwoWaitingResultsAskForOneRestart(t *testing.T) {
	waiting := func(t *testing.T) {
		t.Helper()
		for _, id := range []string{"first", "second"} {
			result := selfUpdateResult()
			result.RequestId = id
			deliverDesiredStateResult(result, true, nil, sendControlMessage)
		}
	}
	once := func(t *testing.T, restarts func() int) {
		t.Helper()
		waitFor(t, func() bool { return restarts() > 0 }, "the restart")
		time.Sleep(600 * time.Millisecond)
		if got := restarts(); got != 1 {
			t.Errorf("%d restarts were asked for, want 1", got)
		}
	}
	// recordStores makes storing work, except for the result that hangs.
	recordStores := func(t *testing.T, hanging string) (stored func() []string) {
		t.Helper()
		var mu sync.Mutex
		var ids []string
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		storeResultForRestart = func(msg *ipcpb.ControlMessage) error {
			if msg.GetRequestId() == hanging {
				<-release
			}
			mu.Lock()
			defer mu.Unlock()
			ids = append(ids, msg.GetRequestId())
			return nil
		}
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Sorted(slices.Values(ids))
		}
	}

	t.Run("at the limit, both are stored once", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 300*time.Millisecond, time.Second)
		stored := recordStores(t, "")
		waiting(t)
		once(t, restarts)
		if got := stored(); !slices.Equal(got, []string{"first", "second"}) {
			t.Errorf("stored %v, want each result once", got)
		}
	})

	t.Run("at the limit, one store hangs", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 300*time.Millisecond, 300*time.Millisecond)
		stored := recordStores(t, "first")
		waiting(t)
		once(t, restarts)
		if got := stored(); !slices.Equal(got, []string{"second"}) {
			t.Errorf("stored %v, want only the result whose store does not hang", got)
		}
	})

	t.Run("a full queue pushes neither out", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, time.Hour, time.Second)
		stored := recordStores(t, "")
		waiting(t)
		for range maxOutbox * 2 {
			enqueueOutbox(&ipcpb.ControlMessage{})
		}
		time.Sleep(200 * time.Millisecond)
		if got := restarts(); got != 0 {
			t.Errorf("%d restarts, want the restart to wait for both results", got)
		}
		if got := stored(); len(got) != 0 {
			t.Errorf("stored %v before the restart limit, want nothing", got)
		}
	})
}
