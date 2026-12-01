package control

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Every component has its own time, so a slow one leaves the next one its
// whole limit. A component that needs more than that still fails. The names
// are made up: a finished download is refused at the install step.
func TestEveryComponentOfAnUpdateHasItsOwnLimit(t *testing.T) {
	const artifact = "not a program"
	sum := sha256.Sum256([]byte(artifact))
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	resetUpdateAttempts(t)
	previous := desiredStateComponentApplyTimeout
	t.Cleanup(func() { desiredStateComponentApplyTimeout = previous })
	desiredStateComponentApplyTimeout = 2 * time.Second
	delays := map[string]time.Duration{"/slow": 1200 * time.Millisecond, "/too-slow": 10 * time.Second}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(delays[r.URL.Path]):
			_, _ = w.Write([]byte(artifact))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	component := func(path string) *ipcpb.DesiredComponent {
		return &ipcpb.DesiredComponent{
			Component: "test-component", Version: "v1", ArtifactUrl: server.URL + path,
			Checksum: "sha256:" + hex.EncodeToString(sum[:]),
		}
	}

	var sent []*ipcpb.ControlMessage
	handleDesiredStateUpdate(t.Context(), logging.NewLogger(), "", &ipcpb.DesiredStateUpdate{
		NodeId: "node-1", TargetRelease: "release-1",
		Components: []*ipcpb.DesiredComponent{component("/slow"), component("/slow"), component("/too-slow"), component("/slow")},
	}, func(msg *ipcpb.ControlMessage) error {
		sent = append(sent, msg)
		return nil
	})
	if len(sent) != 1 || len(sent[0].GetUpdateApplyResult().GetComponents()) != 4 {
		t.Fatalf("sent %v, want one result with every component", sent)
	}
	for i, want := range []string{"unsupported component", "unsupported component", "deadline exceeded", "unsupported component"} {
		if got := sent[0].GetUpdateApplyResult().GetComponents()[i]; !strings.Contains(got.GetDetail(), want) || got.GetNotStarted() {
			t.Errorf("component %d: %v, want a failure with %q", i, got, want)
		}
	}
}
