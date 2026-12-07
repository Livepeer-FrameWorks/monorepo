package edgeseed

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/updater"
)

// The seed takes the install lock of each directory it installs into, and
// keeps the lock file while it replaces the whole tree.
func TestSeedInstallTakesTheInstallLock(t *testing.T) {
	owner := ids{uid: os.Getuid(), gid: os.Getgid()}
	dist, opt := t.TempDir(), t.TempDir()
	mist := component{name: "mist", distPath: "mistserver", installDir: "mistserver", probe: filepath.Join("bin", "MistController"), tree: true}
	for path, content := range map[string]string{
		filepath.Join(dist, "mistserver", "bin", "MistController"): "image",
		filepath.Join(opt, "mistserver", "bin", "MistController"):  "installed",
		filepath.Join(opt, "mistserver", "bin", "MistOld"):         "installed",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(opt, "mistserver")
	release, err := updater.LockInstallDir(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- installComponentAt(context.Background(), mist, dist, opt, owner) }()
	select {
	case err := <-done:
		release()
		t.Fatalf("the seed did not wait for the install lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if content, _ := os.ReadFile(filepath.Join(dir, "bin", "MistController")); string(content) != "installed" {
		t.Fatalf("the seed changed files while another installer held the lock: %q", content)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the seed did not install after the lock was released")
	}
	if content, _ := os.ReadFile(filepath.Join(dir, "bin", "MistController")); string(content) != "image" {
		t.Errorf("MistController = %q, want the image's", content)
	}
	if _, err := os.Stat(filepath.Join(dir, "bin", "MistOld")); !os.IsNotExist(err) {
		t.Errorf("a file the image does not have survived the tree install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".install.lock")); err != nil {
		t.Errorf("the lock file did not survive the tree install: %v", err)
	}
}
