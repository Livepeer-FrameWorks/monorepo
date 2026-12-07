package updater

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A Mist update for the package that is installed, and that the controller
// runs, changes nothing: no download, no file change, no signal. Any other
// state installs it as usual.
func TestSecondMistUpdateForTheInstalledPackageDoesNotSignal(t *testing.T) {
	const installed = "sha256:installed"
	for _, tc := range []struct {
		name        string
		checksum    string
		otherMarker bool
		running     bool
		wantSkip    bool
	}{
		{"installed and running", installed, false, true, true},
		{"installed, another package runs", installed, false, false, false},
		{"another package installed", "sha256:other", false, true, false},
		{"marker of another package beside it", installed, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mistURL, _ := serveLoginMist(t, "helmsman-password", false)
			appconfigtest.Setenv(t, "MISTSERVER_URL", mistURL)
			appconfigtest.Setenv(t, "MIST_API_USERNAME", "frameworks")
			appconfigtest.Setenv(t, "MIST_API_PASSWORD", "helmsman-password")
			appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
			t.Setenv("HOME", t.TempDir())

			root := filepath.Join(t.TempDir(), "mistserver")
			writeProgram(t, filepath.Join(root, "bin", "MistController"), "installed")
			if err := writeComponentInstallSentinel(root, &ipcpb.DesiredComponent{Checksum: installed}); err != nil {
				t.Fatal(err)
			}
			if tc.otherMarker {
				if err := writeComponentInstallSentinel(root, &ipcpb.DesiredComponent{Checksum: "sha256:older"}); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(setMistInstallForTest(root, func(controller string) bool {
				return tc.running && controller == filepath.Join(root, "bin", "MistController")
			}))

			var downloads, signals atomic.Int32
			artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				downloads.Add(1)
				w.WriteHeader(http.StatusTeapot)
			}))
			defer artifact.Close()
			defer SetServiceControllerForTest(signalCountingController{calls: &signals})()

			result := Apply(t.Context(), &ipcpb.DesiredComponent{
				Component: "mist", Version: "v2", ArtifactUrl: artifact.URL, Checksum: tc.checksum,
			})
			if tc.wantSkip {
				if !result.Success || downloads.Load() != 0 || signals.Load() != 0 || !strings.Contains(result.Detail, "already") {
					t.Errorf("result %+v, %d downloads, %d signals; want a success without download or signal", result, downloads.Load(), signals.Load())
				}
				if got := ReadComponentVersions()["MIST_VERSION"]; got != "v2" {
					t.Errorf("recorded Mist version %q, want v2", got)
				}
				return
			}
			if downloads.Load() != 1 {
				t.Errorf("result %+v after %d downloads; want the package installed as usual", result, downloads.Load())
			}
		})
	}
}
