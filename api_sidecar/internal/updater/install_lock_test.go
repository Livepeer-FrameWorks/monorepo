package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"golang.org/x/sys/unix"
)

// holdInstallLock takes the install lock of dir as another process, such as
// an Ansible run or a second Helmsman, does. The returned function releases it.
func holdInstallLock(t *testing.T, dir string) func() {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(dir, ".install.lock"), os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { _ = lock.Close() }
}

// Every installer of a directory takes the same file lock in it, so an
// install never changes files that another process is installing.
func TestInstallWaitsForAnotherProcessLock(t *testing.T) {
	start := func(t *testing.T, ctx context.Context) (program string, results chan Result, release func()) {
		t.Helper()
		home, folder := t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		if componentVersionPath() != filepath.Join(home, ".config/frameworks/component-versions.env") {
			t.Skip("machine has production component-version dirs; refusing to write there")
		}
		appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
		program = filepath.Join(folder, "helmsman")
		writeProgram(t, program, "old")
		t.Cleanup(SetHelmsmanExecutableForTest(program))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("new"))
		}))
		t.Cleanup(server.Close)
		sum := sha256.Sum256([]byte("new"))
		release = holdInstallLock(t, folder)
		t.Cleanup(release)
		results = make(chan Result, 1)
		go func() {
			results <- Apply(ctx, &ipcpb.DesiredComponent{
				Component: "helmsman", Version: "v2", ArtifactUrl: server.URL,
				Checksum: "sha256:" + hex.EncodeToString(sum[:]),
			})
		}()
		select {
		case result := <-results:
			t.Fatalf("the install did not wait for the lock: %+v", result)
		case <-time.After(300 * time.Millisecond):
		}
		if content, _ := os.ReadFile(program); string(content) != "old" {
			t.Fatalf("the program changed while another process held the lock: %q", content)
		}
		return program, results, release
	}

	t.Run("installs once the lock is free", func(t *testing.T) {
		program, results, release := start(t, t.Context())
		release()
		select {
		case result := <-results:
			if !result.Success {
				t.Fatalf("result %+v, want the install", result)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the install did not finish after the lock was released")
		}
		if content, _ := os.ReadFile(program); string(content) != "new" {
			t.Errorf("program = %q, want the new one", content)
		}
	})

	t.Run("an update that ends while it waits changes nothing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		program, results, _ := start(t, ctx)
		cancel()
		select {
		case result := <-results:
			if result.Success {
				t.Errorf("result %+v, want the end of the update", result)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the install kept waiting after its update ended")
		}
		if content, _ := os.ReadFile(program); string(content) != "old" {
			t.Errorf("program = %q, want it unchanged", content)
		}
	})
}
