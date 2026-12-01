package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
)

// ServiceController abstracts the supervisor that owns the MistServer and
// Caddy processes: systemd on native Linux, launchd on native macOS, or
// s6-overlay inside the single-image edge container. Component swaps go
// through it so the updater never assumes a particular init system.
type ServiceController interface {
	// RestartCaddy restarts the Caddy process so a swapped binary takes effect.
	RestartCaddy(ctx context.Context) error
	// SignalMistUSR1 delivers SIGUSR1 to MistController for an in-place
	// rolling reload after a binary swap. Its error is errMistNotSignaled only
	// when no MistController can have received the signal.
	SignalMistUSR1(ctx context.Context) error
	// RestartMist replaces the running MistServer with a fresh start. It is
	// the recovery path when a rolling reload leaves no serving controller.
	RestartMist(ctx context.Context) error
}

var (
	serviceControllerMu sync.Mutex
	serviceController   ServiceController
)

func currentServiceController() ServiceController {
	serviceControllerMu.Lock()
	defer serviceControllerMu.Unlock()
	if serviceController == nil {
		serviceController = detectServiceController()
	}
	return serviceController
}

// SetServiceControllerForTest overrides supervisor detection and returns a
// restore function.
func SetServiceControllerForTest(ctrl ServiceController) func() {
	serviceControllerMu.Lock()
	prev := serviceController
	serviceController = ctrl
	serviceControllerMu.Unlock()
	return func() {
		serviceControllerMu.Lock()
		serviceController = prev
		serviceControllerMu.Unlock()
	}
}

func detectServiceController() ServiceController {
	switch strings.ToLower(strings.TrimSpace(appconfig.Runtime().Supervisor)) {
	case "s6":
		return s6Controller{}
	case "systemd":
		return systemdController{}
	case "launchd":
		return launchdController{}
	}
	if s6SupervisionPresent() {
		return s6Controller{}
	}
	if runtime.GOOS == "darwin" {
		return launchdController{}
	}
	return systemdController{}
}

func s6SupervisionPresent() bool {
	for _, path := range []string{"/run/s6/basedir", "/run/service"} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

func firstCommand(ctx context.Context, first ...string) error {
	if len(first)%4 != 0 {
		return fmt.Errorf("invalid command list")
	}
	var errs []error
	for i := 0; i < len(first); i += 4 {
		if err := runCommand(ctx, first[i], first[i+1:i+4]...); err == nil {
			return nil
		} else {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// errMistNotSignaled means that no MistController can have received a signal.
var errMistNotSignaled = errors.New("MistController was not signaled")

// signalMistWith tries the commands in order until one succeeds. It stops at a
// command that did not end by itself: that one may have signaled MistController
// already, and a second signal would disturb the reload. Other failures go on
// to the next command, because launchctl fails for the domain that does not
// hold the service.
func signalMistWith(ctx context.Context, commands ...[]string) error {
	var errs []error
	notSignaled := true
	for _, command := range commands {
		err := runCommand(ctx, command[0], command[1:]...)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
		started, exitCode := commandEnd(err)
		if !started {
			continue
		}
		// pkill exits with 1 when it signaled no process. Any other failure of
		// a command that ran leaves open what it did.
		if command[0] != "pkill" || exitCode != 1 {
			notSignaled = false
		}
		if exitCode < 0 {
			break
		}
	}
	if notSignaled {
		errs = append(errs, errMistNotSignaled)
	}
	return errors.Join(errs...)
}

// commandEnd reports whether the command that failed with err ran, and its exit
// code, which is negative when it did not end by itself.
func commandEnd(err error) (started bool, exitCode int) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return true, exit.ExitCode()
	}
	var lookup *exec.Error
	var start *os.PathError
	if errors.As(err, &lookup) || errors.As(err, &start) {
		return false, -1
	}
	return true, -1
}

// commandWaitDelay bounds the wait for a killed command whose children still
// hold its output open.
const commandWaitDelay = 2 * time.Second

func runCommand(ctx context.Context, name string, args ...string) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.WaitDelay = commandWaitDelay
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
