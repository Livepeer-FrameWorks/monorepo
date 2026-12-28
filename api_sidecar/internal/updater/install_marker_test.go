package updater

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func installMarkers(t *testing.T, dir string) []string {
	t.Helper()
	markers, err := filepath.Glob(filepath.Join(dir, ".installed-*"))
	if err != nil {
		t.Fatal(err)
	}
	return markers
}

// blockMarker makes the write of the marker for checksum fail, as a crash
// right after the file change would leave it.
func blockMarker(t *testing.T, dir, checksum string) {
	t.Helper()
	if err := os.MkdirAll(componentInstallSentinelPath(dir, checksum), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A marker names the installed package, and Ansible skips an install whose
// marker is present. Every old marker goes before the first file changes, so
// an install that stops after that point leaves none of them.
func TestCrashAfterFileSyncLeavesNoMarker(t *testing.T) {
	const oldChecksum, newChecksum = "sha256:old", "sha256:new"

	t.Run("mist", func(t *testing.T) {
		parent := t.TempDir()
		root, staged := filepath.Join(parent, "mistserver"), filepath.Join(parent, "staged")
		writeProgram(t, filepath.Join(root, "lib", "libmist.so"), "old-lib")
		writeProgram(t, filepath.Join(root, "bin", "MistController"), "old")
		if err := writeComponentInstallSentinel(root, &ipcpb.DesiredComponent{Checksum: oldChecksum}); err != nil {
			t.Fatal(err)
		}
		writeProgram(t, filepath.Join(staged, "lib", "libmist.so"), "new-lib")
		writeProgram(t, filepath.Join(staged, "bin", "MistController"), "new")
		// bin cannot be installed, so the sync stops after lib changed.
		if err := syscall.Mkfifo(filepath.Join(staged, "bin", "MistBroken"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeMistManagedMetadata(staged, root, &ipcpb.DesiredComponent{Component: "mist", Version: "v2", Checksum: newChecksum}); err != nil {
			t.Fatal(err)
		}

		if err := syncMistManagedTree(staged, root); err == nil {
			t.Fatal("precondition: the sync did not stop")
		}
		if lib, _ := os.ReadFile(filepath.Join(root, "lib", "libmist.so")); string(lib) != "new-lib" {
			t.Fatalf("precondition: lib = %q, want the new file in place", lib)
		}
		if markers := installMarkers(t, root); len(markers) != 0 {
			t.Errorf("markers after a partial sync = %v, want none", markers)
		}
	})

	t.Run("mist rollback restores the old marker", func(t *testing.T) {
		parent := t.TempDir()
		root, staged := filepath.Join(parent, "mistserver"), filepath.Join(parent, "staged")
		writeProgram(t, filepath.Join(root, "bin", "MistController"), "old")
		if err := writeComponentInstallSentinel(root, &ipcpb.DesiredComponent{Checksum: oldChecksum}); err != nil {
			t.Fatal(err)
		}
		writeProgram(t, filepath.Join(staged, "bin", "MistController"), "new")
		if err := writeMistManagedMetadata(staged, root, &ipcpb.DesiredComponent{Component: "mist", Version: "v2", Checksum: newChecksum}); err != nil {
			t.Fatal(err)
		}
		if err := replaceMistPayloadInPlace(t.Context(), staged, root, func() error { return syscall.EPERM }); err == nil {
			t.Fatal("precondition: the signal did not fail")
		}
		want := componentInstallSentinelPath(root, oldChecksum)
		if markers := installMarkers(t, root); len(markers) != 1 || markers[0] != want {
			t.Errorf("markers after the rollback = %v, want only %s", markers, want)
		}
	})

	for name, install := range map[string]func(t *testing.T, dir, artifact string) error{
		"helmsman": func(t *testing.T, dir, artifact string) error {
			t.Cleanup(SetHelmsmanExecutableForTest(filepath.Join(dir, "helmsman")))
			_, err := applyHelmsman(t.Context(), artifact, &ipcpb.DesiredComponent{Component: "helmsman", Version: "v2", Checksum: newChecksum})
			return err
		},
		"caddy": func(t *testing.T, dir, artifact string) error {
			t.Cleanup(SetServiceControllerForTest(&stepRecordingController{}))
			return applyCaddy(t.Context(), artifact, dir, &ipcpb.DesiredComponent{Component: "caddy", Version: "v2", Checksum: newChecksum})
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, artifact := t.TempDir(), filepath.Join(t.TempDir(), "artifact")
			writeProgram(t, artifact, "new")
			writeProgram(t, filepath.Join(dir, name), "old")
			if err := writeComponentInstallSentinel(dir, &ipcpb.DesiredComponent{Checksum: oldChecksum}); err != nil {
				t.Fatal(err)
			}
			blockMarker(t, dir, newChecksum)

			installErr := install(t, dir, artifact)
			if program, _ := os.ReadFile(filepath.Join(dir, name)); string(program) != "new" {
				t.Fatalf("precondition: %s = %q, want the new file in place", name, program)
			}
			if _, err := os.Stat(componentInstallSentinelPath(dir, oldChecksum)); !os.IsNotExist(err) {
				t.Errorf("the old marker is still there after the file changed (install error %v): %v", installErr, err)
			}
		})
	}
}
