package updater

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A Mist update that fails before Helmsman changed any installed file or
// signalled anything says so, which lets Foghorn retry it by itself.
func TestFailureBeforeTheInstallIsProvenUnchanged(t *testing.T) {
	t.Run("Mist refuses the login", func(t *testing.T) {
		mistURL, _ := serveLoginMist(t, "another-password", false)
		if result, _, _ := applyMistWithLogin(t, mistURL); result.Success || !result.Unchanged {
			t.Fatalf("result = %+v, want a failure that changed nothing", result)
		}
	})
	t.Run("the download fails", func(t *testing.T) {
		mistURL, _ := serveLoginMist(t, "helmsman-password", false)
		if result, downloads, _ := applyMistWithLogin(t, mistURL); downloads != 1 || result.Success || !result.Unchanged {
			t.Fatalf("downloads %d, result = %+v, want a failed download that changed nothing", downloads, result)
		}
	})
	t.Run("an installed Helmsman waits for its restart", func(t *testing.T) {
		mistURL, _ := serveLoginMist(t, "helmsman-password", false)
		defer replacedHelmsmanVersion.Store(nil)
		keepRunningHelmsmanVersion()
		if result, _, _ := applyMistWithLogin(t, mistURL); result.Success || !result.Unchanged {
			t.Fatalf("result = %+v, want a failure that changed nothing", result)
		}
	})
	t.Run("a field is missing", func(t *testing.T) {
		appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
		if result := Apply(t.Context(), &ipcpb.DesiredComponent{Component: "mist", Version: "v2"}); result.Success || !result.Unchanged {
			t.Fatalf("result = %+v, want a failure that changed nothing", result)
		}
	})
}

// A failure once the install began cannot prove that nothing changed.
func TestFailureDuringTheInstallIsNotProvenUnchanged(t *testing.T) {
	mistURL, _ := serveLoginMist(t, "helmsman-password", false)
	appconfigtest.Setenv(t, "MISTSERVER_URL", mistURL)
	appconfigtest.Setenv(t, "MIST_API_USERNAME", "frameworks")
	appconfigtest.Setenv(t, "MIST_API_PASSWORD", "helmsman-password")
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	defer setMistInstallForTest(t.TempDir(), func(string) bool { return false })()
	var signals atomic.Int32
	defer SetServiceControllerForTest(signalCountingController{calls: &signals})()
	const content = "not a Mist archive"
	artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(content)) }))
	defer artifact.Close()
	result := Apply(t.Context(), &ipcpb.DesiredComponent{
		Component: "mist", Version: "v9.9.9", ArtifactUrl: artifact.URL, Checksum: "sha256:" + sha256Hex([]byte(content)),
	})
	if result.Success || result.Unchanged {
		t.Fatalf("result = %+v, want a failure that does not claim nothing changed", result)
	}
}
