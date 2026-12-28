package leases

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// retireBlockCache renames <asset>.blocks to a sibling <asset>.retired-*.blocks, the name relay.IsRetiredBlockCache
// recognises, and returns it, or "" when the directory does not exist.
func retireBlockCache(cacheDir string) (string, error) {
	asset, ok := strings.CutSuffix(filepath.Base(cacheDir), ".blocks")
	if !ok || asset == "" {
		return "", fmt.Errorf("%s is not a block cache directory", cacheDir)
	}
	if _, err := os.Lstat(cacheDir); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	retired, err := os.MkdirTemp(filepath.Dir(cacheDir), asset+".retired-*.blocks")
	if err != nil {
		return "", err
	}
	// os.Rename refuses a directory as its target, so only the unique name is kept.
	if err := os.Remove(retired); err != nil {
		return "", err
	}
	if err := os.Rename(cacheDir, retired); err != nil {
		return "", err
	}
	return retired, nil
}
