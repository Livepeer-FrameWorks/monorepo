//go:build linux

package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// overlapController signals like systemd does, with the commands of the test,
// and only records restarts and whether the leftover process still ran then.
type overlapController struct {
	systemdController
	childFile string
	restarts  int
	leftover  bool
}

func (c *overlapController) RestartMist(context.Context) error {
	c.restarts++
	c.leftover = c.leftover || childRuns(c.childFile)
	return nil
}

func childPID(file string) int {
	content, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		return 0
	}
	return pid
}

func childRuns(file string) bool {
	pid := childPID(file)
	return pid > 1 && processAlive(pid)
}

// A failed reload check may only restart MistServer when the signal was
// certainly sent. A command that succeeded has sent it, also when it leaves a
// process behind. Every command here is a script of the test, and the leftover
// processes only sleep.
func TestFallbackRestartNeedsACertainSignal(t *testing.T) {
	const show = `[ "$1" = show ] && `
	// The child reports its own id, then stands for a command that can still
	// signal. Its output is closed, so it does not keep the parent's open.
	const child = ` /bin/sh -c 'echo $$ >"$CHILD_FILE"; exec /bin/sleep 20' </dev/null >/dev/null 2>&1 & while [ ! -s "$CHILD_FILE" ]; do /bin/sleep 0.05; done; `
	cases := []struct {
		name         string
		scripts      map[string]string
		wantRestarts int
		wantChild    bool
	}{
		{name: "sent, and the command has ended", scripts: map[string]string{"systemctl": show + "echo 0", "pkill": "exit 0"}, wantRestarts: 1},
		{name: "a command hangs", scripts: map[string]string{"systemctl": show + "echo 0", "pkill": hangs}},
		{name: "a command hangs and its child is left", scripts: map[string]string{"systemctl": show + "echo 0", "pkill": child + hangs}, wantChild: true},
		{name: "a command hangs and a child in its own session is left", scripts: map[string]string{"systemctl": show + "echo 0", "pkill": "/usr/bin/setsid" + child + hangs}, wantChild: true},
		{name: "a command succeeds but leaves a child", scripts: map[string]string{"systemctl": show + "echo 0", "pkill": child + "exit 0"}, wantRestarts: 1, wantChild: true},
		{name: "Mist may run: its main process cannot be read, pkill finds nothing and systemctl fails", scripts: map[string]string{"systemctl": "exit 1", "pkill": "exit 1"}},
		{name: "Mist has no main process: pkill finds nothing and systemctl fails", scripts: map[string]string{"systemctl": show + "echo 0 && exit 0; exit 1", "pkill": "exit 1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			childFile := filepath.Join(t.TempDir(), "child")
			t.Setenv("CHILD_FILE", childFile)
			t.Cleanup(func() {
				// Only the sleep that this test started.
				if pid := childPID(childFile); pid > 1 && processAlive(pid) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			putCommands(t, tc.scripts)
			originalTimeout := mistSignalTimeout
			t.Cleanup(func() { mistSignalTimeout = originalTimeout })
			mistSignalTimeout = 2 * time.Second
			controller := &overlapController{childFile: childFile}
			t.Cleanup(SetServiceControllerForTest(controller))
			checks := 0
			setVerifyMistReload(t, func(context.Context, string) error {
				checks++
				if checks == 1 {
					return errors.New("MistController still runs the previous executable")
				}
				return nil
			})

			folder := t.TempDir()
			program := filepath.Join(folder, "root", "bin", "MistController")
			writeProgram(t, program, "old")
			writeProgram(t, filepath.Join(folder, "staged", "bin", "MistController"), "new")
			detail, err := installMistPayload(t.Context(), filepath.Join(folder, "staged"), filepath.Join(folder, "root"))
			if tc.wantChild && !childRuns(childFile) {
				t.Fatal("the leftover process does not run, so this shows nothing")
			}
			if installed, readErr := os.ReadFile(program); readErr != nil || string(installed) != "new" {
				t.Errorf("installed %q, %v, want the new files", installed, readErr)
			}
			if failed := err != nil; failed != (tc.wantRestarts == 0) {
				t.Errorf("detail %q, err %v; want a failure only without a restart", detail, err)
			}
			if controller.restarts != tc.wantRestarts {
				t.Errorf("%d restarts, want %d (a leftover process ran then: %v); detail %q, err %v",
					controller.restarts, tc.wantRestarts, controller.leftover, detail, err)
			}
		})
	}
}
