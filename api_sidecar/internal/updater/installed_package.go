package updater

import (
	"os"
	"path/filepath"
	"strings"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// mistPackageRuns reports whether the Mist package of component is installed
// and runs: the install directory holds only its marker, which every install
// writes after its files and removes before the first one changes, and every
// running controller runs the installed controller file. Such an update would
// replace the files with the same ones and reload Mist for nothing.
func mistPackageRuns(component *ipcpb.DesiredComponent) bool {
	identity := strings.TrimSpace(component.GetChecksum())
	if identity == "" {
		identity = strings.TrimSpace(component.GetArtifactUrl())
	}
	if identity == "" {
		return false
	}
	root := mistInstallRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	want := filepath.Base(componentInstallSentinelPath(root, identity))
	markers := 0
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".installed-") {
			continue
		}
		markers++
		if entry.Name() != want || !entry.Type().IsRegular() {
			return false
		}
	}
	return markers == 1 && mistControllerRunsInstalled(filepath.Join(root, "bin", "MistController"))
}

// runningMistPackageResult is the result of a Mist update whose package runs
// already: its version is recorded and nothing else changes. The caller holds
// componentInstallMu.
func runningMistPackageResult(component *ipcpb.DesiredComponent, version string) (Result, bool) {
	if !mistPackageRuns(component) {
		return Result{}, false
	}
	if err := WriteComponentVersion("mist", version); err != nil {
		return Result{Detail: err.Error()}, true
	}
	return Result{Success: true, Detail: "MistServer package already installed and running; not reloaded"}, true
}

var (
	mistInstallRoot = func() string { return componentInstallDir("mistserver") }
	// mistControllerRunsInstalled reports whether every running MistController
	// runs the file at controllerPath. It is false where that cannot be seen.
	mistControllerRunsInstalled = controllerRunsFile
)

// setMistInstallForTest makes Mist updates use root and runs to see the
// running controller. The returned function undoes it.
func setMistInstallForTest(root string, runs func(controllerPath string) bool) func() {
	previousRoot, previousRuns := mistInstallRoot, mistControllerRunsInstalled
	mistInstallRoot = func() string { return root }
	mistControllerRunsInstalled = runs
	return func() { mistInstallRoot, mistControllerRunsInstalled = previousRoot, previousRuns }
}
