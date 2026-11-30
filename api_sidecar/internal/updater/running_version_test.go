package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Once its program file is replaced, Helmsman has to restart, also when the rest
// of the update fails, and Mist has to wait for that.
func TestReplacedHelmsmanAlwaysNeedsItsRestart(t *testing.T) {
	const program = "new program"
	digest := sha256.Sum256([]byte(program))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(program))
	}))
	defer server.Close()

	for name, breakUpdate := range map[string]func(t *testing.T, home, folder string){
		"version not recorded": func(t *testing.T, home, _ string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(home, ".config"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"install details not written": func(t *testing.T, _, folder string) {
			t.Helper()
			details := componentInstallSentinelPath(folder, "sha256:"+hex.EncodeToString(digest[:]))
			if err := os.MkdirAll(details, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			home, folder := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			if componentVersionPath() != filepath.Join(home, ".config/frameworks/component-versions.env") {
				t.Skip("machine has production component-version dirs; refusing to write there")
			}
			appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
			executable := filepath.Join(folder, "helmsman")
			if err := os.WriteFile(executable, []byte("old program"), 0o755); err != nil {
				t.Fatal(err)
			}
			defer SetHelmsmanExecutableForTest(executable)()
			breakUpdate(t, home, folder)

			result := Apply(t.Context(), &ipcpb.DesiredComponent{
				Component: "helmsman", Version: "v9.9.9", ArtifactUrl: server.URL + "/helmsman",
				Checksum: "sha256:" + hex.EncodeToString(digest[:]),
			})
			if installed, err := os.ReadFile(executable); err != nil || string(installed) != program {
				t.Fatalf("installed program = %q, %v", installed, err)
			}
			if result.Success || result.Detail == "" {
				t.Errorf("result = %+v, want a failure with its reason", result)
			}
			if !result.RestartSelf || !helmsmanRestartPending() {
				t.Errorf("restart asked for: %t, Mist waits for it: %t, want both", result.RestartSelf, helmsmanRestartPending())
			}
		})
	}
}
