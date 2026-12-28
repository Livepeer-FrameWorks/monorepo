package runtimeassets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// bundleLockFile is in every unpacked bundle. Each CLI that uses the bundle
	// holds a shared lock on it until it exits, and a bundle is removed only
	// under an exclusive one.
	bundleLockFile = ".in-use"
	// extractPrefix names a directory that is being unpacked or removed.
	extractPrefix = ".extract-"
)

// extractAnsible materializes the embedded tree under
// <user cache>/frameworks/ansible-bundle/<version>-<content hash>/. The
// directory is written under a temporary name and renamed into place, so an
// existing directory is always complete and is reused as-is; concurrent CLIs
// racing on first use each build a private copy and the loser discards its own.
// Unpacking a bundle removes every other one that no running CLI uses.
func (r *resolver) extractAnsible() (string, error) {
	hash, err := r.contentHash()
	if err != nil {
		return "", err
	}
	cacheRoot, err := r.cacheRoot()
	if err != nil {
		return "", fmt.Errorf("locate user cache dir: %w", err)
	}
	parent := filepath.Join(cacheRoot, "frameworks", "ansible-bundle")
	final := filepath.Join(parent, sanitizeVersion(r.version)+"-"+hash[:16])

	r.bundleMu.Lock()
	defer r.bundleMu.Unlock()
	if r.bundle == final && bundleComplete(final) {
		return final, nil
	}
	if lock, ok := useBundle(final); ok {
		r.holdBundle(final, lock)
		return final, nil
	}
	if mkErr := os.MkdirAll(parent, 0o755); mkErr != nil {
		return "", fmt.Errorf("create %s: %w", parent, mkErr)
	}
	tmp, err := os.MkdirTemp(parent, extractPrefix)
	if err != nil {
		return "", fmt.Errorf("create extract dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	// The lock is taken before the files are written and moves with them.
	lock := lockBundle(tmp, unix.LOCK_SH)
	if writeErr := writeTree(r.ansible, tmp); writeErr != nil {
		closeLock(lock)
		return "", fmt.Errorf("extract embedded ansible tree: %w", writeErr)
	}
	if renameErr := os.Rename(tmp, final); renameErr != nil {
		closeLock(lock)
		other, ok := useBundle(final)
		if !ok {
			return "", fmt.Errorf("install ansible tree at %s: %w", final, renameErr)
		}
		lock = other
	}
	r.holdBundle(final, lock)
	r.removeUnusedBundles(parent, filepath.Base(final))
	return final, nil
}

func (r *resolver) holdBundle(dir string, lock *os.File) {
	closeLock(r.bundleLock)
	r.bundle, r.bundleLock = dir, lock
}

func bundleComplete(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "ansible.cfg"))
	return err == nil
}

// useBundle takes the shared lock of the bundle in dir. ok is false when there
// is no complete bundle, also when another CLI removed it before the lock was
// taken. The lock is nil on a file system where none can be taken, such as a
// read-only one; no CLI removes a bundle there either.
func useBundle(dir string) (lock *os.File, ok bool) {
	if !bundleComplete(dir) {
		return nil, false
	}
	lock = lockBundle(dir, unix.LOCK_SH)
	if !bundleComplete(dir) || (lock != nil && !isLockOf(lock, dir)) {
		closeLock(lock)
		return nil, false
	}
	return lock, true
}

// isLockOf reports whether lock is still the lock file of dir, which a removal
// and a new unpacking replace.
func isLockOf(lock *os.File, dir string) bool {
	held, err := lock.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(filepath.Join(dir, bundleLockFile))
	return err == nil && os.SameFile(held, current)
}

// lockBundle returns the lock file of dir with the lock how on it, or nil.
func lockBundle(dir string, how int) *os.File {
	path := filepath.Join(dir, bundleLockFile)
	lock, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		return nil
	}
	for {
		err = unix.Flock(int(lock.Fd()), how)
		if err == nil {
			return lock
		}
		if !errors.Is(err, unix.EINTR) {
			closeLock(lock)
			return nil
		}
	}
}

func closeLock(lock *os.File) {
	if lock != nil {
		_ = lock.Close()
	}
}

// removeUnusedBundles removes every bundle in parent but keep that no CLI
// uses, and what interrupted runs left. A directory without a lock file belongs
// to a CLI that takes no lock, or to one that is about to, so it goes only when
// no other CLI runs. What cannot be removed stays for the next unpacking: it
// takes space and is no reason to stop the command.
func (r *resolver) removeUnusedBundles(parent, keep string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == keep {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		_, statErr := os.Stat(filepath.Join(dir, bundleLockFile))
		if errors.Is(statErr, os.ErrNotExist) {
			if r.otherCLIRuns() {
				continue
			}
		} else if statErr != nil {
			continue
		}
		lock := lockBundle(dir, unix.LOCK_EX|unix.LOCK_NB)
		if lock == nil {
			continue
		}
		// Renamed first, so that no CLI finds a bundle with files missing.
		if removed, tmpErr := os.MkdirTemp(parent, extractPrefix); tmpErr == nil {
			if os.Rename(dir, filepath.Join(removed, "bundle")) == nil {
				_ = os.RemoveAll(removed)
			} else {
				_ = os.Remove(removed)
			}
		}
		closeLock(lock)
	}
}

// otherCLIRuns looks for another process whose program is named like a CLI
// build: frameworks, the build output name cli, or the name of this one. It is
// true when the processes cannot be listed.
func otherCLIRuns() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	list, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,comm=").Output()
	if err != nil {
		return true
	}
	return listsOtherCLI(string(list), os.Getpid(), filepath.Base(os.Args[0]))
}

func listsOtherCLI(list string, self int, ownName string) bool {
	// Linux cuts the name to 15 characters.
	if len(ownName) > 15 {
		ownName = ownName[:15]
	}
	for line := range strings.SplitSeq(list, "\n") {
		pid, program, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || pid == strconv.Itoa(self) {
			continue
		}
		name := filepath.Base(strings.TrimSpace(program))
		if name == "cli" || strings.HasPrefix(name, "frameworks") || strings.HasPrefix(name, ownName) {
			return true
		}
	}
	return false
}
