package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// An update that ends while Mist has not answered its login check fails. It
// neither downloads anything nor touches Mist.
func TestMistUpdateThatEndsDuringItsLoginCheckFails(t *testing.T) {
	ctx, end := context.WithCancel(t.Context())
	defer end()
	asked := make(chan struct{})
	var requests, downloads, signals atomic.Int32
	mistAPI := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(asked)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(mistAPI.Close)
	artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(artifact.Close)
	appconfigtest.Setenv(t, "MISTSERVER_URL", mistAPI.URL)
	appconfigtest.Setenv(t, "MIST_API_USERNAME", "frameworks")
	appconfigtest.Setenv(t, "MIST_API_PASSWORD", "helmsman-password")
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	t.Cleanup(SetServiceControllerForTest(signalCountingController{calls: &signals}))
	go func() {
		<-asked
		end()
	}()

	result := Apply(ctx, &ipcpb.DesiredComponent{
		Component: "mist", Version: "v9.9.9", ArtifactUrl: artifact.URL,
		Checksum: "sha256:" + strings.Repeat("a", 64),
	})
	if result.Success || result.Detail == "" {
		t.Errorf("result = %+v, want a failure with its reason", result)
	}
	if requests.Load() != 1 || downloads.Load() != 0 || signals.Load() != 0 {
		t.Errorf("%d login requests, %d downloads, %d signals and restarts; want 1, 0 and 0", requests.Load(), downloads.Load(), signals.Load())
	}
}
