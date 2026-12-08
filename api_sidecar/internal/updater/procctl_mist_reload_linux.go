//go:build linux

package updater

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

var (
	mistReloadTimeout = 90 * time.Second
	mistReloadPoll    = 250 * time.Millisecond
	// mistReloadControllerPIDs lists the controllers the reload must observe;
	// tests narrow it to their own helper because the host /proc also shows
	// unrelated MistControllers running under the same uid.
	mistReloadControllerPIDs = func() ([]int, error) { return mistControllerParentPIDs(mistProcRoot) }
)

// mistReloadShowsProgram says whether waitMistControllerReload sees that the
// controller runs the installed program. Tests replace it.
var mistReloadShowsProgram = true

// controllerRunsFile reports whether every running MistController runs the
// file at controllerPath.
func controllerRunsFile(controllerPath string) bool {
	target, err := os.Stat(controllerPath)
	if err != nil {
		return false
	}
	running, _ := controllersRun(target)
	return running
}

// controllersRun reports whether at least one MistController runs and every one
// runs target, and otherwise what it saw.
func controllersRun(target os.FileInfo) (bool, string) {
	pids, err := mistReloadControllerPIDs()
	if err != nil {
		return false, err.Error()
	}
	if len(pids) == 0 {
		return false, "controller process not found"
	}
	for _, pid := range pids {
		running, statErr := os.Stat(filepath.Join("/proc", fmt.Sprint(pid), "exe"))
		if statErr != nil {
			return false, fmt.Sprintf("MistController PID %d executable unavailable: %v", pid, statErr)
		}
		if !os.SameFile(target, running) {
			return false, fmt.Sprintf("MistController PID %d still runs the previous executable", pid)
		}
	}
	return true, ""
}

func waitMistControllerReload(ctx context.Context, controllerPath string) error {
	target, err := os.Stat(controllerPath)
	if err != nil {
		return fmt.Errorf("stat replacement MistController: %w", err)
	}
	deadline := time.Now().Add(mistReloadTimeout)
	for {
		allReloaded, lastState := controllersRun(target)
		if allReloaded {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("MistController did not re-exec %s within %s: %s", controllerPath, mistReloadTimeout, lastState)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(mistReloadPoll):
		}
	}
}
