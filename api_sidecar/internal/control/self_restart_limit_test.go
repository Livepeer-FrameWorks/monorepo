package control

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/protobuf/proto"
)

func setRestartLimits(t *testing.T, result, store time.Duration) {
	t.Helper()
	previousResult, previousStore, previousStoring := restartResultLimit, restartStoreLimit, storeResultForRestart
	t.Cleanup(func() {
		restartResultLimit, restartStoreLimit, storeResultForRestart = previousResult, previousStore, previousStoring
	})
	restartResultLimit, restartStoreLimit = result, store
}

// A replaced Helmsman restarts in the end, also when its result can be neither
// delivered nor stored, and only once.
func TestSelfRestartDoesNotWaitForeverForItsResult(t *testing.T) {
	settled := func(t *testing.T, restarts func() int) {
		t.Helper()
		waitFor(t, func() bool { return restarts() > 0 }, "the restart")
		time.Sleep(300 * time.Millisecond)
		if got := restarts(); got != 1 {
			t.Errorf("%d restarts, want 1", got)
		}
	}

	t.Run("no connection and a result that cannot be stored", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, 10*time.Millisecond)
		setRestartLimits(t, 300*time.Millisecond, time.Second)
		deliverDesiredStateResult(selfUpdateResult(), true, logging.NewLogger(), sendControlMessage)
		enqueueOutbox(&ipcpb.ControlMessage{})
		if got := restarts(); got != 0 {
			t.Fatalf("%d restarts before the limit", got)
		}
		settled(t, restarts)
	})

	t.Run("the result can be stored at the limit", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 300*time.Millisecond, 5*time.Second)
		result := selfUpdateResult()
		deliverDesiredStateResult(result, true, logging.NewLogger(), sendControlMessage)
		dir := t.TempDir()
		appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", dir)
		settled(t, restarts)
		files, err := filepath.Glob(filepath.Join(dir, "*.pb"))
		if err != nil || len(files) != 1 {
			t.Fatalf("stored files %v, %v; want one", files, err)
		}
		payload, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		var stored ipcpb.ControlMessage
		if err := proto.Unmarshal(payload, &stored); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(stored.GetUpdateApplyResult(), result.GetUpdateApplyResult()) || stored.GetRequestId() != result.GetRequestId() {
			t.Errorf("stored %v, want %v", &stored, result)
		}
	})

	t.Run("storing the result never returns", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 50*time.Millisecond, 300*time.Millisecond)
		release := make(chan struct{})
		storeResultForRestart = func(*ipcpb.ControlMessage) error {
			<-release
			return nil
		}
		t.Cleanup(func() { close(release) })
		deliverDesiredStateResult(selfUpdateResult(), true, logging.NewLogger(), sendControlMessage)
		settled(t, restarts)
	})

	t.Run("the first attempt never returns", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 300*time.Millisecond, time.Second)
		release := make(chan struct{})
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			deliverDesiredStateResult(selfUpdateResult(), true, logging.NewLogger(), func(*ipcpb.ControlMessage) error {
				<-release
				return nil
			})
		}()
		t.Cleanup(func() {
			close(release)
			<-returned
		})
		settled(t, restarts)
	})

	t.Run("sent just before the limit", func(t *testing.T) {
		restarts := withoutDurableOutbox(t, time.Hour)
		setRestartLimits(t, 500*time.Millisecond, time.Second)
		deliverDesiredStateResult(selfUpdateResult(), true, logging.NewLogger(), sendControlMessage)
		time.Sleep(400 * time.Millisecond)
		stream := &restartStream{}
		drainOutbox(newStreamConn(stream, "node-1"))
		settled(t, restarts)
		if got := stream.results.Load(); got != 1 {
			t.Errorf("the result was sent %d times, want 1", got)
		}
	})
}

// A replaced Helmsman exits also when it cannot announce that to Foghorn.
func TestSelfRestartExitsWhenItsAnnouncementDoesNotEnd(t *testing.T) {
	for name, announce := range map[string]func(<-chan struct{}) error{
		"it hangs": func(release <-chan struct{}) error { <-release; return nil },
		"it fails": func(<-chan struct{}) error { return errors.New("not connected") },
		"it works": func(<-chan struct{}) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			previousLimit, previousAnnounce, previousExit := selfRestartAnnounceLimit, announceSelfRestart, exitForSelfRestart
			release, exited, finished := make(chan struct{}), make(chan int, 2), make(chan struct{})
			selfRestartAnnounceLimit = 200 * time.Millisecond
			announceSelfRestart = func(logging.Logger) error { defer close(finished); return announce(release) }
			exitForSelfRestart = func(code int) { exited <- code }
			t.Cleanup(func() {
				// The exit and the announcement end before their hooks are put back.
				close(release)
				<-finished
				if t.Failed() {
					<-exited
				}
				selfRestartAnnounceLimit, announceSelfRestart, exitForSelfRestart = previousLimit, previousAnnounce, previousExit
			})

			scheduleSelfRestart(logging.NewLogger())
			select {
			case code := <-exited:
				if code != 0 {
					t.Errorf("exit code %d, want 0: anything else is a crash to the supervisor", code)
				}
			case <-time.After(5 * time.Second):
				t.Error("Helmsman did not exit")
			}
		})
	}
}

// The main program gets the time to start the update in this process. Without
// it, the process ends, so that the supervisor starts the update.
func TestSelfRestartExitsWhenTheProgramIsNotReplaced(t *testing.T) {
	previousLimit, previousRequested, previousExit := selfRestartHandoffLimit, selfRestartRequested, exitProcess
	t.Cleanup(func() {
		selfRestartHandoffLimit, selfRestartRequested, exitProcess = previousLimit, previousRequested, previousExit
	})
	selfRestartHandoffLimit, selfRestartRequested = 200*time.Millisecond, make(chan struct{})
	exited := make(chan int, 1)
	exitProcess = func(code int) { exited <- code }
	requested := SelfRestartRequested()
	go endForSelfRestart(0)
	<-requested
	select {
	case <-exited:
		t.Fatal("exited before the main program could replace the process")
	case <-time.After(50 * time.Millisecond):
	}
	if code := <-exited; code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
}
