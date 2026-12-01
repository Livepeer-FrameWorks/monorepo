package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// An update that ends while it waits for another install must not install
// anything afterwards. The component name is made up, so nothing can be
// installed here: without the check it is refused in the install step.
func TestApplyDoesNotInstallAfterItsUpdateEnded(t *testing.T) {
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	const artifact = "not a program"
	sum := sha256.Sum256([]byte(artifact))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(artifact))
		close(served)
	}))
	t.Cleanup(server.Close)

	componentInstallMu.Lock()
	result := make(chan Result, 1)
	go func() {
		result <- Apply(ctx, &ipcpb.DesiredComponent{
			Component: "test-component", Version: "v1", ArtifactUrl: server.URL,
			Checksum: "sha256:" + hex.EncodeToString(sum[:]),
		})
	}()
	<-served
	// Lets the small download finish, so that Apply waits for the lock.
	time.Sleep(300 * time.Millisecond)
	cancel()
	componentInstallMu.Unlock()

	select {
	case got := <-result:
		if got.Success || got.NotStarted || !strings.Contains(got.Detail, "its update ended first") {
			t.Errorf("result %+v, want a failure because the update ended", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Apply did not return")
	}
}
