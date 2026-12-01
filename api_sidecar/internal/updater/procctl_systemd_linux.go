//go:build linux

package updater

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// signalMistProcess sends SIGUSR1 to pid if that is a MistController. The
// descriptor is opened before the check: if the process ends after that, its
// id can be used again, but the signal cannot reach the process that uses it.
// An error means that nothing was signaled.
func signalMistProcess(pid int) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if !isMistController(pid) {
		return fmt.Errorf("main process %d of frameworks-mistserver is not MistController", pid)
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGUSR1, nil, 0); err != nil {
		return fmt.Errorf("send SIGUSR1 to process %d: %w", pid, err)
	}
	return nil
}

func isMistController(pid int) bool {
	comm, err := os.ReadFile(filepath.Join(mainProcessProcRoot, strconv.Itoa(pid), "comm"))
	return err == nil && strings.TrimSpace(string(comm)) == "MistController"
}
