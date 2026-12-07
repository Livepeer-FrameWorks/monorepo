package updater

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// mistMainProcessTimeout leaves time for the other ways to signal MistServer.
const mistMainProcessTimeout = 5 * time.Second

// mainProcessProcRoot is replaced in tests.
var mainProcessProcRoot = "/proc"

type systemdController struct{}

// SignalMistUSR1 signals only the unit's main process, through a process
// handle. Anything that matches by name could reach another MistController of
// the same user, so when this way fails, nothing is signaled and the error
// says so. It needs Linux 5.3 or later.
func (systemdController) SignalMistUSR1(ctx context.Context) error {
	if err := signalMistMainProcess(ctx); err != nil {
		return errors.Join(err, errMistNotSignaled)
	}
	return nil
}

// signalMistMainProcess signals the unit's main process directly. Helmsman
// usually has no rights over the unit, but any user may read its main process,
// and it runs as Mist's user. An error means that nothing was signaled.
func signalMistMainProcess(ctx context.Context) error {
	showCtx, cancel := context.WithTimeout(ctx, mistMainProcessTimeout)
	defer cancel()
	cmd := exec.CommandContext(showCtx, "systemctl", "show", "-p", "MainPID", "--value", "frameworks-mistserver")
	cmd.WaitDelay = commandWaitDelay
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read the main process of frameworks-mistserver: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("frameworks-mistserver has no main process: %q", strings.TrimSpace(string(out)))
	}
	return signalMistProcess(pid)
}

func (systemdController) RestartCaddy(ctx context.Context) error {
	return runCommand(ctx, "systemctl", "restart", "frameworks-caddy")
}

// RestartMist prefers the unit restart and falls back to signaling Mist
// directly, which works without unit-management rights because Helmsman runs
// as Mist's user and the unit restarts itself (Restart=always).
func (systemdController) RestartMist(ctx context.Context) error {
	errService := runCommand(ctx, "systemctl", "restart", "frameworks-mistserver")
	if errService == nil {
		return nil
	}
	if errProc := restartMistControllerProcesses(ctx); errProc != nil {
		return errors.Join(errService, errProc)
	}
	return nil
}
