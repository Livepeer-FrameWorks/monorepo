package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"frameworks/cli/internal/ux"

	"golang.org/x/sys/unix"
)

const mebibyte = 1 << 20

// localStagingDir is a directory on the operator's machine that a command
// which installs on hosts writes to, with the free space it needs there.
type localStagingDir struct {
	path  string
	bytes uint64
}

// localStagingDirs lists what an install on hosts writes on the operator's
// machine. Hosts download the release archives themselves, so this is only the
// input of the Ansible runs. The sizes are upper bounds: the installed
// collections and roles measure about 50 MiB.
var localStagingDirs = func() ([]localStagingDir, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("locate user cache dir: %w", err)
	}
	ansibleTemp := os.Getenv("ANSIBLE_LOCAL_TEMP")
	if ansibleTemp == "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return nil, fmt.Errorf("locate home dir: %w", homeErr)
		}
		ansibleTemp = filepath.Join(home, ".ansible", "tmp")
	}
	return []localStagingDir{
		// Inventories, variables, SQL files and collection downloads.
		{path: os.TempDir(), bytes: 256 * mebibyte},
		// The embedded playbooks and the Ansible collections and roles.
		{path: filepath.Join(cache, "frameworks"), bytes: 128 * mebibyte},
		// The modules and templates Ansible renders for every host.
		{path: ansibleTemp, bytes: 128 * mebibyte},
	}, nil
}

// localFreeSpaceFn returns the space free to this user on the filesystem of
// dir, and that filesystem's identity. A directory the command has yet to
// create is judged by its nearest existing parent. Tests substitute it.
var localFreeSpaceFn = func(dir string) (free, filesystem uint64, err error) {
	for {
		var stat unix.Stat_t
		err = unix.Stat(dir, &stat)
		if err == nil {
			var fsStat unix.Statfs_t
			if err = unix.Statfs(dir, &fsStat); err != nil {
				return 0, 0, err
			}
			return fsStat.Bavail * uint64(fsStat.Bsize), uint64(stat.Dev), nil
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			return 0, 0, err
		}
		dir = parent
	}
}

// checkLocalSpace refuses a command that installs on hosts when the operator's
// own machine has no room to run it to its end. The command calls it before it
// contacts a host. Directories on one filesystem need their space
// together.
func checkLocalSpace(out io.Writer) error {
	const refusal = "not enough disk space on this machine to run this command, or it could not be checked; nothing was changed"
	dirs, err := localStagingDirs()
	if err != nil {
		return fmt.Errorf("%s: %w", refusal, err)
	}
	type filesystem struct {
		free, need uint64
		paths      []string
	}
	filesystems := map[uint64]*filesystem{}
	var order []*filesystem
	var problems []error
	for _, dir := range dirs {
		free, id, err := localFreeSpaceFn(dir.path)
		if err != nil {
			problems = append(problems, fmt.Errorf("free space of %s could not be read: %w", dir.path, err))
			continue
		}
		disk := filesystems[id]
		if disk == nil {
			disk = &filesystem{free: free}
			filesystems[id] = disk
			order = append(order, disk)
		}
		disk.need += dir.bytes
		disk.paths = append(disk.paths, dir.path)
	}
	for _, disk := range order {
		if disk.free < disk.need {
			problems = append(problems, fmt.Errorf("%d MiB free, %d MiB needed for %s, %d MiB short",
				disk.free/mebibyte, disk.need/mebibyte, strings.Join(disk.paths, " and "), (disk.need-disk.free+mebibyte-1)/mebibyte))
		}
	}
	if err := errors.Join(problems...); err != nil {
		return fmt.Errorf("%s:\n%w", refusal, err)
	}
	ux.Success(out, "Disk space to run this command is free on this machine")
	return nil
}
