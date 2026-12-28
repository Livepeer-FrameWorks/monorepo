package leases

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// retiredDVRDirName holds recordings that were taken out of <storage>/dvr and still have to be removed from disk.
// It lies beside the dvr tree, so nothing that scans recordings sees them.
const retiredDVRDirName = ".retired-dvr"

// ErrRetiredDVRRemains reports that a recording left the dvr tree but not all of its files could be removed.
// RemoveRetiredDVRs tries again.
var ErrRetiredDVRRemains = errors.New("retired DVR files remain on disk")

// retireDVRDir moves <storage>/dvr/<stream>/<hash> out of the dvr tree with one rename and returns its new path, or
// "" when the directory does not exist.
func retireDVRDir(dvrDir string) (string, error) {
	dvrRoot := filepath.Dir(filepath.Dir(filepath.Clean(dvrDir)))
	if filepath.Base(dvrRoot) != "dvr" {
		return "", fmt.Errorf("%s is not a recording directory", dvrDir)
	}
	if _, err := os.Lstat(dvrDir); os.IsNotExist(err) {
		return "", nil
	}
	parent := filepath.Join(filepath.Dir(dvrRoot), retiredDVRDirName)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	holder, err := os.MkdirTemp(parent, "")
	if err != nil {
		return "", err
	}
	if err := os.Rename(dvrDir, filepath.Join(holder, filepath.Base(dvrDir))); err != nil {
		_ = os.Remove(holder)
		return "", err
	}
	return holder, nil
}

func removeRetiredDVR(retired string) error {
	if retired == "" {
		return nil
	}
	if err := os.RemoveAll(retired); err != nil {
		return fmt.Errorf("%w: %w", ErrRetiredDVRRemains, err)
	}
	return nil
}

// RemoveRetiredDVRs removes recordings whose removal was interrupted. No lease can hold them: a lease names a path in
// the dvr tree, which they left while they were unleased.
func RemoveRetiredDVRs(storagePath string) error {
	return removeRetiredDVR(filepath.Join(storagePath, retiredDVRDirName))
}
