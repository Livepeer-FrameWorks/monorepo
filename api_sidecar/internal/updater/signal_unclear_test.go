package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// signalResultController returns one result for every signal, and counts.
type signalResultController struct {
	fakeServiceController
	result            error
	signals, restarts int
}

func (c *signalResultController) SignalMistUSR1(context.Context) error {
	c.signals++
	return c.result
}

func (c *signalResultController) RestartMist(context.Context) error {
	c.restarts++
	return nil
}

// MistServer is only restarted when its reload signal was certainly sent. The
// previous files only come back when it certainly was not. After an unclear
// signal, MistServer and the new files are left alone, and only a MistServer
// that is seen to run them is a success.
func TestMistRecoveryDependsOnTheSignal(t *testing.T) {
	unclear := errors.New("the signal command was killed")
	notSent := errors.Join(errors.New("pkill found no process"), errMistNotSignaled)
	for _, tc := range []struct {
		name        string
		signal      error
		failedCheck bool
		unseen      bool
		installed   string
		checks      int
		restarts    int
		wantErr     error
	}{
		{name: "sent, and the reload works", installed: "new", checks: 1},
		{name: "sent, and the reload fails", failedCheck: true, installed: "new", checks: 2, restarts: 1},
		{name: "unclear, and the reload works", signal: unclear, installed: "new", checks: 1},
		{name: "unclear, and the reload fails", signal: unclear, failedCheck: true, installed: "new", checks: 1, wantErr: unclear},
		{name: "sent, where the program cannot be seen", unseen: true, installed: "new", checks: 1},
		{name: "unclear, where the program cannot be seen", signal: unclear, unseen: true, installed: "new", wantErr: unclear},
		{name: "not sent", signal: notSent, installed: "old", wantErr: errMistNotSignaled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := &signalResultController{result: tc.signal}
			t.Cleanup(SetServiceControllerForTest(controller))
			previous := mistReloadShowsProgram
			t.Cleanup(func() { mistReloadShowsProgram = previous })
			mistReloadShowsProgram = !tc.unseen
			checkErr := errors.New("MistController still runs the previous executable")
			checks := 0
			setVerifyMistReload(t, func(context.Context, string) error {
				checks++
				if tc.failedCheck && checks == 1 {
					return checkErr
				}
				return nil
			})
			folder := t.TempDir()
			program := filepath.Join(folder, "root", "bin", "MistController")
			writeProgram(t, program, "old")
			writeProgram(t, filepath.Join(folder, "staged", "bin", "MistController"), "new")

			detail, err := installMistPayload(t.Context(), filepath.Join(folder, "staged"), filepath.Join(folder, "root"))
			if tc.wantErr == nil && err != nil {
				t.Errorf("error %v, want success", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("error %v with detail %q, want %v", err, detail, tc.wantErr)
			}
			if tc.wantErr != nil && tc.failedCheck && !errors.Is(err, checkErr) {
				t.Errorf("error %v, want also the failed check", err)
			}
			if restarted := strings.Contains(detail, "MistServer restarted"); restarted != (tc.restarts > 0) {
				t.Errorf("detail %q after %d restarts", detail, controller.restarts)
			}
			if controller.signals != 1 || controller.restarts != tc.restarts || checks != tc.checks {
				t.Errorf("%d signals, %d restarts, %d checks; want 1, %d, %d", controller.signals, controller.restarts, checks, tc.restarts, tc.checks)
			}
			if installed, readErr := os.ReadFile(program); readErr != nil || string(installed) != tc.installed {
				t.Errorf("installed %q, %v, want %q", installed, readErr, tc.installed)
			}
		})
	}
}
