package updater

import (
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
)

// Updates download at the same time, each into its own file, but only one
// installs at a time. A Helmsman install looks up its program inside the
// install step, so the lookup shows who is there and holds the first one.
func TestUpdatesDownloadTogetherAndInstallOneAtATime(t *testing.T) {
	home, folder, downloads := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", downloads)
	if componentVersionPath() != filepath.Join(home, ".config/frameworks/component-versions.env") {
		t.Skip("machine has production component-version dirs; refusing to write there")
	}
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	executable := filepath.Join(folder, "helmsman")
	t.Cleanup(SetHelmsmanExecutableForTest(executable))
	entered, release := make(chan struct{}, 2), make(chan struct{})
	helmsmanExecutable = func() (string, error) {
		entered <- struct{}{}
		<-release
		return executable, nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("program " + r.URL.Path))
	}))
	t.Cleanup(server.Close)

	results := make(chan Result, 2)
	start := func(path string) {
		sum := sha256.Sum256([]byte("program " + path))
		go func() {
			results <- Apply(t.Context(), &ipcpb.DesiredComponent{
				Component: "helmsman", Version: "v1", ArtifactUrl: server.URL + path,
				Checksum: "sha256:" + hex.EncodeToString(sum[:]),
			})
		}()
	}
	// waitForDownloads waits until exactly these programs are downloaded, each
	// in a folder of its own.
	waitForDownloads := func(want ...string) {
		t.Helper()
		var got map[string]bool
		for range 100 {
			files, err := filepath.Glob(filepath.Join(downloads, "frameworks-update-*", "artifact"))
			if err != nil {
				t.Fatal(err)
			}
			got = map[string]bool{}
			for _, file := range files {
				if content, readErr := os.ReadFile(file); readErr == nil {
					got[string(content)] = true
				}
			}
			matches := len(files) == len(want) && len(got) == len(want)
			for _, path := range want {
				matches = matches && got["program "+path]
			}
			if matches {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("downloaded %v, want %v", got, want)
	}
	waitForInstall := func(what string) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	finishInstall := func(path string) {
		t.Helper()
		release <- struct{}{}
		select {
		case result := <-results:
			if !result.Success {
				t.Errorf("%s: %+v, want success", path, result)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for the result of %s", path)
		}
		if installed, err := os.ReadFile(executable); err != nil || string(installed) != "program "+path {
			t.Errorf("installed %q, %v, want the download of %s", installed, err, path)
		}
	}

	start("/first")
	waitForInstall("the first install")
	start("/second")
	waitForDownloads("/first", "/second")
	select {
	case <-entered:
		close(release)
		t.Fatal("the second install began during the first one")
	case <-time.After(500 * time.Millisecond):
	}
	finishInstall("/first")
	waitForInstall("the second install")
	waitForDownloads("/second")
	finishInstall("/second")
	waitForDownloads()
}
