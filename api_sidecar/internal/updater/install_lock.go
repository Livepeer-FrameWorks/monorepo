package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// installLockFile is the lock that every installer of a component directory
// holds while it changes the files there: Helmsman, the Ansible roles and the
// edge container's seed. It lives in the directory, which the account that
// installs can always write, and no install removes it.
const installLockFile = ".install.lock"

// InstallLockFile is the name of the install lock in a component directory.
const InstallLockFile = installLockFile

var installLockPoll = 100 * time.Millisecond

// LockInstallDir waits for the install lock of dir until ctx ends. The
// returned function releases it.
func LockInstallDir(ctx context.Context, dir string) (func(), error) {
	return lockInstallDir(ctx, dir)
}

// lockInstallDir waits for the install lock of dir. An update that ends while
// it waits is not installed. The returned function releases the lock.
func lockInstallDir(ctx context.Context, dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, installLockFile)
	// A shared lock file may belong to another account; reading is enough to lock it.
	lock, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open install lock: %w", err)
	}
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = lock.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = lock.Close()
			return nil, fmt.Errorf("take install lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			_ = lock.Close()
			return nil, fmt.Errorf("not installed, its update ended while another installer held %s: %w", path, ctx.Err())
		case <-time.After(installLockPoll):
		}
	}
}
