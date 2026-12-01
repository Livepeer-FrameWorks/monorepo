package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// cancellingController ends the update while MistServer restarts.
type cancellingController struct {
	fakeServiceController
	cancelUpdate context.CancelFunc
	restarts     int
	restartErr   error
}

func (c *cancellingController) RestartMist(ctx context.Context) error {
	c.restarts++
	c.cancelUpdate()
	c.restartErr = ctx.Err()
	return c.restartErr
}

func setVerifyMistReload(t *testing.T, verify func(context.Context, string) error) {
	t.Helper()
	original := verifyMistReload
	t.Cleanup(func() { verifyMistReload = original })
	verifyMistReload = verify
}

// Once Mist has been signaled, an update that ends is not a failed reload:
// restarting Mist for it drops every session of a reload that works.
func TestCompleteMistReloadDoesNotRestartMistWhenTheUpdateIsCancelled(t *testing.T) {
	restarts := 0
	t.Cleanup(SetServiceControllerForTest(restartCountingController{restarts: &restarts}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setVerifyMistReload(t, func(verifyCtx context.Context, _ string) error {
		cancel()
		return verifyCtx.Err()
	})

	detail, err := completeMistReload(ctx, "/opt/frameworks/mistserver/bin/MistController", nil)
	if restarts != 0 {
		t.Errorf("Mist was restarted %d time(s) because the update was cancelled; detail %q, err %v", restarts, detail, err)
	}
	if err != nil {
		t.Errorf("err = %v, want the check to go on and find the reload working", err)
	}
}

// A check that reaches its own limit is a failed reload while the update is
// still active, also when its error is a deadline.
func TestCompleteMistReloadRestartsWhenOnlyItsCheckTimesOut(t *testing.T) {
	restarts, calls := 0, 0
	t.Cleanup(SetServiceControllerForTest(restartCountingController{restarts: &restarts}))
	setVerifyMistReload(t, func(context.Context, string) error {
		calls++
		if calls == 1 {
			return context.DeadlineExceeded
		}
		return nil
	})

	if _, err := completeMistReload(context.Background(), "/opt/frameworks/mistserver/bin/MistController", nil); err != nil {
		t.Fatalf("completeMistReload: %v", err)
	}
	if restarts != 1 {
		t.Fatalf("restarts = %d, want 1", restarts)
	}
}

// A needed restart finishes, and is checked, after the update ends.
func TestCompleteMistReloadFinishesARestartThatBegan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	controller := &cancellingController{cancelUpdate: cancel}
	t.Cleanup(SetServiceControllerForTest(controller))
	calls := 0
	setVerifyMistReload(t, func(verifyCtx context.Context, _ string) error {
		calls++
		if calls == 1 {
			return errors.New("MistController still runs the previous executable")
		}
		return verifyCtx.Err()
	})

	detail, err := completeMistReload(ctx, "/opt/frameworks/mistserver/bin/MistController", nil)
	if controller.restarts != 1 || controller.restartErr != nil {
		t.Errorf("restarts = %d with context error %v, want one that keeps going", controller.restarts, controller.restartErr)
	}
	if err != nil || detail == "" || calls != 2 {
		t.Errorf("detail %q, err %v after %d checks, want a recovered reload after 2", detail, err, calls)
	}
}

// signalRecordingController ends the update while the signal is delivered.
type signalRecordingController struct {
	fakeServiceController
	cancelUpdate context.CancelFunc
	signals      int
	signalErr    error
}

func (c *signalRecordingController) SignalMistUSR1(ctx context.Context) error {
	c.signals++
	c.cancelUpdate()
	c.signalErr = ctx.Err()
	return c.signalErr
}

// installMistTree replaces an old payload in a temporary install root, with the
// signal step that applyMistServer uses, and returns the controller it leaves.
func installMistTree(t *testing.T, ctx context.Context) (string, error) {
	t.Helper()
	parent := t.TempDir()
	for tree, content := range map[string]string{"root": "old", "staged": "new"} {
		dir := filepath.Join(parent, tree, "bin")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "MistController"), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(parent, "root")
	err := replaceMistPayloadInPlace(ctx, filepath.Join(parent, "staged"), root, func() error {
		_, err := signalMistReload(ctx)
		return err
	})
	installed, readErr := os.ReadFile(filepath.Join(root, "bin", "MistController"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(installed), err
}

// An update that ended before the first change leaves the previous files, and
// Mist is not signaled.
func TestSignalMistReloadIsNotSentAfterTheUpdateEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	controller := &signalRecordingController{cancelUpdate: cancel}
	t.Cleanup(SetServiceControllerForTest(controller))

	installed, err := installMistTree(t, ctx)
	if !errors.Is(err, context.Canceled) || controller.signals != 0 || installed != "old" {
		t.Errorf("err %v after %d signals with %q installed; want the cancellation, no signal and the old files", err, controller.signals, installed)
	}
}

// An update that ends during the signal cannot interrupt it: Mist may already
// have it, and then the new files have to stay.
func TestSignalMistReloadIsNotInterruptedByTheUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	controller := &signalRecordingController{cancelUpdate: cancel}
	t.Cleanup(SetServiceControllerForTest(controller))

	installed, err := installMistTree(t, ctx)
	if err != nil || controller.signals != 1 || controller.signalErr != nil || installed != "new" {
		t.Errorf("err %v after %d signals (context error %v) with %q installed; want one complete signal and the new files",
			err, controller.signals, controller.signalErr, installed)
	}
}

// A reload that fails after its update ended is still recovered.
func TestCompleteMistReloadRecoversAfterTheUpdateEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	controller := &cancellingController{cancelUpdate: cancel}
	t.Cleanup(SetServiceControllerForTest(controller))
	calls := 0
	setVerifyMistReload(t, func(verifyCtx context.Context, _ string) error {
		calls++
		if calls == 1 {
			return errors.New("MistController still runs the previous executable")
		}
		return verifyCtx.Err()
	})

	detail, err := completeMistReload(ctx, "/opt/frameworks/mistserver/bin/MistController", nil)
	if err != nil || detail == "" || calls != 2 || controller.restarts != 1 || controller.restartErr != nil {
		t.Errorf("detail %q, err %v after %d checks and %d restarts (context error %v); want a recovered reload",
			detail, err, calls, controller.restarts, controller.restartErr)
	}
}
