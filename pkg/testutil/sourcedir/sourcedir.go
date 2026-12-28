// Package sourcedir gives tests the directory of their own source files, so they can read fixtures and other
// repository files.
//
// Go tests are built with -trimpath (scripts/go-flags.sh), which replaces the paths runtime.Caller reports with
// import paths. `go test` starts every test binary in its package's source directory, with or without the flag.
package sourcedir

import (
	"os"
	"testing"
)

// The directory is read before any test runs, so a test that changes its working directory does not move it.
var packageDir, errPackageDir = os.Getwd()

// Package returns the absolute source directory of the package under test.
func Package(t testing.TB) string {
	t.Helper()
	if errPackageDir != nil {
		t.Fatalf("locate the package source directory: %v", errPackageDir)
	}
	return packageDir
}
