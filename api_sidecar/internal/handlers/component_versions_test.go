package handlers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/updater"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func reportedHelmsmanVersion() string {
	for _, component := range currentComponentVersions() {
		if component.GetComponent() == "helmsman" {
			return component.GetVersion()
		}
	}
	return ""
}

// Until the process restarts, an installed Helmsman update is not running.
func TestHelmsmanReportsTheRunningVersionUntilItRestarts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, dir := range []string{"/etc/frameworks", "/usr/local/etc/frameworks"} {
		if _, err := os.Stat(dir); err == nil {
			t.Skipf("%s exists; refusing to write component versions there", dir)
		}
	}
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	executable := filepath.Join(t.TempDir(), "helmsman")
	if err := os.WriteFile(executable, []byte("old program"), 0o755); err != nil {
		t.Fatal(err)
	}
	defer updater.SetHelmsmanExecutableForTest(executable)()

	const program = "new program"
	var artifact bytes.Buffer
	compressed := gzip.NewWriter(&artifact)
	archive := tar.NewWriter(compressed)
	if err := archive.WriteHeader(&tar.Header{Name: "helmsman", Mode: 0o755, Size: int64(len(program))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write([]byte(program)); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(artifact.Bytes())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(artifact.Bytes())
	}))
	defer server.Close()

	// The installer may still record a version while this process runs.
	for _, version := range []string{"v0.0.1", "v0.0.2"} {
		if err := updater.WriteComponentVersion("helmsman", version); err != nil {
			t.Fatal(err)
		}
		if got := reportedHelmsmanVersion(); got != version {
			t.Fatalf("reported version = %q, want the recorded %q", got, version)
		}
	}
	// More updates before the restart do not change what is running. Foghorn also
	// sends an update again that is installed but does not run yet: that still has
	// to restart Helmsman.
	for _, version := range []string{"v9.9.8", "v9.9.9", "v9.9.9"} {
		result := updater.Apply(t.Context(), &ipcpb.DesiredComponent{
			Component:   "helmsman",
			Version:     version,
			ArtifactUrl: server.URL + "/helmsman.tar.gz",
			Checksum:    "sha256:" + hex.EncodeToString(digest[:]),
		})
		if !result.Success || !result.RestartSelf {
			t.Fatalf("Apply(%s) = %+v", version, result)
		}
		if installed, err := os.ReadFile(executable); err != nil || string(installed) != program {
			t.Fatalf("installed program = %q, %v", installed, err)
		}
		if got := updater.ReadComponentVersions()["HELMSMAN_VERSION"]; got != version {
			t.Errorf("recorded version = %q, want %q for the next process", got, version)
		}
		if got := reportedHelmsmanVersion(); got != "v0.0.2" {
			t.Errorf("after installing %s, reported version = %q, want the running v0.0.2", version, got)
		}
	}
}
