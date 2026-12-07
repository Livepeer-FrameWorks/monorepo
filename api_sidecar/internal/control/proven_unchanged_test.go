package control

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A component that failed before anything was installed or signalled says so
// in its result, as does one refused for its cordon token.
func TestUpdateResultSaysAFailureBeforeTheInstallChangedNothing(t *testing.T) {
	resetUpdateAttempts(t)
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	appconfigtest.Setenv(t, "MISTSERVER_URL", stopped.URL)
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")

	var sent []*ipcpb.ControlMessage
	handleDesiredStateUpdate(t.Context(), logging.NewLogger(), "req-unchanged", &ipcpb.DesiredStateUpdate{
		NodeId:        "node-1",
		TargetRelease: "v9.9.9",
		Components: []*ipcpb.DesiredComponent{
			{Component: "mist", Version: "v9.9.9", ArtifactUrl: stopped.URL, Checksum: "sha256:" + strings.Repeat("a", 64)},
			{Component: "caddy", Version: "v3", DrainRequired: true},
		},
	}, func(msg *ipcpb.ControlMessage) error {
		sent = append(sent, msg)
		return nil
	})
	if len(sent) != 1 || len(sent[0].GetUpdateApplyResult().GetComponents()) != 2 {
		t.Fatalf("sent %v, want one result for both components", sent)
	}
	for _, component := range sent[0].GetUpdateApplyResult().GetComponents() {
		if component.GetSuccess() || !component.GetProvenUnchanged() {
			t.Errorf("%v, want a failure that changed nothing", component)
		}
	}
}
