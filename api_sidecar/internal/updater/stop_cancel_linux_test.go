//go:build linux

package updater

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// Evidence for the s6 path: with a context that has already ended, the stop
// must not signal the controller. The process here is a plain sleep that this
// test started, never a MistController.
func TestStopMistControllersDoesNotSignalWhenAlreadyCancelled(t *testing.T) {
	helper := exec.CommandContext(t.Context(), "sleep", "30")
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- helper.Wait() }()
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = helper.Process.Kill()
			<-exited
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := stopMistControllers(ctx, []int{helper.Process.Pid}, func() ([]int, error) { return nil, nil })
	select {
	case waitErr := <-exited:
		stopped = true
		t.Errorf("the process was stopped (%v) although the context had ended; stopMistControllers returned %v", waitErr, err)
	case <-time.After(2 * time.Second):
	}
}
