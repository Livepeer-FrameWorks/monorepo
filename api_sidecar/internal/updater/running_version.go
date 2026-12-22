package updater

import (
	"os"
	"sync/atomic"
)

var helmsmanExecutable = os.Executable

// HelmsmanExecutable returns the path of the program that Helmsman updates
// replace.
func HelmsmanExecutable() (string, error) { return helmsmanExecutable() }

// replacedHelmsmanVersion is the version that was recorded when this process
// installed its first Helmsman update. It is nil until then. The process keeps
// running that version until it restarts.
var replacedHelmsmanVersion atomic.Pointer[string]

// RunningComponentVersions returns the recorded versions, with the Helmsman
// version that runs. The file already has the version of the next process once
// this one has installed an update, and the restart can be delayed or skipped.
func RunningComponentVersions() map[string]string {
	// The file is read first: an update sets the pointer before it writes the
	// file, so a new version in the file always comes with the pointer.
	versions := ReadComponentVersions()
	if running := replacedHelmsmanVersion.Load(); running != nil {
		versions["HELMSMAN_VERSION"] = *running
	}
	return versions
}

// keepRunningHelmsmanVersion is called before the version of an installed
// Helmsman update is recorded.
func keepRunningHelmsmanVersion() {
	recorded := ReadComponentVersions()["HELMSMAN_VERSION"]
	replacedHelmsmanVersion.CompareAndSwap(nil, &recorded)
}

// mistWaitsForHelmsman is the result of a Mist update while an installed
// Helmsman update does not run yet. The next Helmsman runs beside the new Mist,
// and this process cannot tell whether that one can log in to it.
var mistWaitsForHelmsman = Result{
	Detail:    "MistServer not updated: an installed Helmsman update first needs its restart",
	Unchanged: true,
}

func helmsmanRestartPending() bool { return replacedHelmsmanVersion.Load() != nil }

// HelmsmanRestartPendingFor reports whether this process installed a Helmsman
// update that does not run yet and recorded it as version.
func HelmsmanRestartPendingFor(version string) bool {
	return helmsmanRestartPending() && version != "" && ReadComponentVersions()["HELMSMAN_VERSION"] == version
}

// SetHelmsmanExecutableForTest makes Helmsman updates replace path instead of
// the running program. The returned function undoes it, and forgets the updates
// that were installed.
func SetHelmsmanExecutableForTest(path string) func() {
	previous := helmsmanExecutable
	helmsmanExecutable = func() (string, error) { return path, nil }
	return func() {
		helmsmanExecutable = previous
		replacedHelmsmanVersion.Store(nil)
	}
}
