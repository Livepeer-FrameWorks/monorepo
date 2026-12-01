package control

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
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A replaced Helmsman has to restart once its result is delivered, also when a
// later component of the update fails, and not again for a repeat of the
// attempt.
func TestUpdateThatReplacesHelmsmanRestartsIt(t *testing.T) {
	for _, dir := range []string{"/etc/frameworks", "/usr/local/etc/frameworks"} {
		if _, err := os.Stat(dir); err == nil {
			t.Skipf("%s exists; refusing to write component versions there", dir)
		}
	}
	t.Setenv("HOME", t.TempDir())
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	resetUpdateAttempts(t)
	resetSelfRestart(t)
	executable := filepath.Join(t.TempDir(), "helmsman")
	if err := os.WriteFile(executable, []byte("old program"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(updater.SetHelmsmanExecutableForTest(executable))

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
	t.Cleanup(server.Close)
	component := func(name string) *ipcpb.DesiredComponent {
		return &ipcpb.DesiredComponent{
			Component: name, Version: "v9.9.9", ArtifactUrl: server.URL,
			Checksum: "sha256:" + hex.EncodeToString(digest[:]),
		}
	}

	var events []string
	previous := restartHelmsman
	t.Cleanup(func() { restartHelmsman = previous })
	restartHelmsman = func(logging.Logger) { events = append(events, "restart") }
	for range 2 {
		handleDesiredStateUpdate(t.Context(), logging.NewLogger(), "attempt-1", &ipcpb.DesiredStateUpdate{
			NodeId: "node-1", TargetRelease: "release-1",
			Components: []*ipcpb.DesiredComponent{component("helmsman"), component("test-component")},
		}, func(msg *ipcpb.ControlMessage) error {
			components := msg.GetUpdateApplyResult().GetComponents()
			if len(components) != 2 || !components[0].GetSuccess() || components[1].GetSuccess() {
				t.Errorf("result %v, want a replaced Helmsman and a failed component", components)
			}
			events = append(events, "result")
			return nil
		})
	}
	if got := strings.Join(events, " "); got != "result restart result" {
		t.Errorf("got %q, want one restart, after the first result", got)
	}
	if installed, err := os.ReadFile(executable); err != nil || string(installed) != program {
		t.Errorf("installed program %q, %v", installed, err)
	}
}
