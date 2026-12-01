package control

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const newHelmsmanProgram = "new program"

// replaceableHelmsman makes Helmsman updates replace a temporary file, and
// returns its path and the components of an update that does so.
func replaceableHelmsman(t *testing.T) (executable string, component func(name string) *ipcpb.DesiredComponent) {
	t.Helper()
	for _, dir := range []string{"/etc/frameworks", "/usr/local/etc/frameworks"} {
		if _, err := os.Stat(dir); err == nil {
			t.Skipf("%s exists; refusing to write component versions there", dir)
		}
	}
	t.Setenv("HOME", t.TempDir())
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	resetUpdateAttempts(t)
	resetSelfRestart(t)
	executable = filepath.Join(t.TempDir(), "helmsman")
	if err := os.WriteFile(executable, []byte("old program"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(updater.SetHelmsmanExecutableForTest(executable))

	var artifact bytes.Buffer
	compressed := gzip.NewWriter(&artifact)
	archive := tar.NewWriter(compressed)
	if err := archive.WriteHeader(&tar.Header{Name: "helmsman", Mode: 0o755, Size: int64(len(newHelmsmanProgram))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write([]byte(newHelmsmanProgram)); err != nil {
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
	component = func(name string) *ipcpb.DesiredComponent {
		return &ipcpb.DesiredComponent{
			Component: name, Version: "v9.9.9", ArtifactUrl: server.URL,
			Checksum: "sha256:" + hex.EncodeToString(digest[:]),
		}
	}
	return executable, component
}

// A replaced Helmsman has to restart once its result is delivered, also when a
// later component of the update fails, and not again for a repeat of the
// attempt.
func TestUpdateThatReplacesHelmsmanRestartsIt(t *testing.T) {
	executable, component := replaceableHelmsman(t)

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
	if installed, err := os.ReadFile(executable); err != nil || string(installed) != newHelmsmanProgram {
		t.Errorf("installed program %q, %v", installed, err)
	}
}

// The log line of a finished update comes before its result is delivered. When
// log output is blocked, the result still goes out and Helmsman restarts.
func TestUpdateThatReplacesHelmsmanRestartsItWhileLogOutputIsBlocked(t *testing.T) {
	_, component := replaceableHelmsman(t)
	restarts := make(chan struct{}, 2)
	previous := restartHelmsman
	restartHelmsman = func(logging.Logger) { restarts <- struct{}{} }
	sent := make(chan struct{}, 2)
	logger, output := newBlockedLogger()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		handleDesiredStateUpdate(context.Background(), logger, "", &ipcpb.DesiredStateUpdate{
			NodeId: "node-1", TargetRelease: "release-1", Components: []*ipcpb.DesiredComponent{component("helmsman")},
		}, func(*ipcpb.ControlMessage) error {
			sent <- struct{}{}
			return nil
		})
	}()
	await(t, output.blocked, "a blocked log line")
	for what, ch := range map[string]chan struct{}{"result": sent, "restart": restarts} {
		select {
		case <-ch:
		case <-time.After(4 * time.Second):
			t.Errorf("no %s while log output was blocked", what)
		}
	}
	close(output.release)
	await(t, returned, "the update")
	restartHelmsman = previous
}
