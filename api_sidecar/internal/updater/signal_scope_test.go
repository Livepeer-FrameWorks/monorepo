package updater

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
)

// On Linux, Mist's reload signal goes only to the controller that the
// supervisor runs, through a process handle. pkill would reach any
// MistController of the same user, so it is never used there: when the
// controller cannot be signaled that way, the update reports that nothing was
// signaled.
func TestSystemdSignalHasNoPkillFallback(t *testing.T) {
	for name, systemctl := range map[string]string{
		"no main process":              noMainProcess,
		"main process cannot be read":  "exit 1",
		"main process is not Mist":     "echo " + strconv.Itoa(os.Getpid()),
		"main process has ended":       "echo 2147483646",
		"systemctl kill would send it": `[ "$1" = show ] && echo 0 && exit 0; exit 0`,
	} {
		t.Run(name, func(t *testing.T) {
			ran := putCommands(t, map[string]string{"systemctl": systemctl, "pkill": "exit 0"})
			err := systemdController{}.SignalMistUSR1(context.Background())
			if !errors.Is(err, errMistNotSignaled) {
				t.Errorf("err = %v, want not signaled", err)
			}
			if got := ran(); got != "systemctl" {
				t.Errorf("ran %q, want only the read of the main process", got)
			}
		})
	}
}

func TestS6SignalHasNoPkillFallback(t *testing.T) {
	ran := putCommands(t, map[string]string{"pkill": "exit 0"})
	err := s6Controller{}.SignalMistUSR1(context.Background())
	if !errors.Is(err, errMistNotSignaled) {
		t.Errorf("err = %v, want not signaled", err)
	}
	if got := ran(); got != "" {
		t.Errorf("ran %q, want no command", got)
	}
}
