//go:build linux

package updater

import (
	"os"
	"path/filepath"
	"testing"
)

// The running check compares the program of each controller with the
// installed file, not their names or contents.
func TestControllerRunsFileSeesTheRunningProgram(t *testing.T) {
	previous := mistReloadControllerPIDs
	t.Cleanup(func() { mistReloadControllerPIDs = previous })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "MistController")
	content, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	writeProgram(t, copied, string(content))

	mistReloadControllerPIDs = func() ([]int, error) { return []int{os.Getpid()}, nil }
	if !controllerRunsFile(self) {
		t.Error("the program this process runs was not seen as running")
	}
	if controllerRunsFile(copied) {
		t.Error("a copy of the running program was seen as running")
	}
	mistReloadControllerPIDs = func() ([]int, error) { return nil, nil }
	if controllerRunsFile(self) {
		t.Error("without a running controller the file was seen as running")
	}
}
