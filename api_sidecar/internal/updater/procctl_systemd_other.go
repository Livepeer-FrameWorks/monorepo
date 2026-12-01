//go:build !linux

package updater

import "errors"

// signalMistProcess is only needed with systemd, which only Linux has.
func signalMistProcess(int) error {
	return errors.New("signaling a main process directly needs Linux")
}
