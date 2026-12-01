package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Foghorn only sends an update again when the result says that it did not start.
func TestUpdateResultSaysWhenAComponentDidNotStart(t *testing.T) {
	resetUpdateAttempts(t)
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	appconfigtest.Setenv(t, "MISTSERVER_URL", stopped.URL)
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	// Ends the wait for a Mist that does not answer.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var sent []*ipcpb.ControlMessage
	handleDesiredStateUpdate(ctx, logging.NewLogger(), "req-not-started", &ipcpb.DesiredStateUpdate{
		NodeId:        "node-1",
		TargetRelease: "v9.9.9",
		Components: []*ipcpb.DesiredComponent{
			{Component: "mist", Version: "v9.9.9", ArtifactUrl: stopped.URL, Checksum: "sha256:" + strings.Repeat("a", 64)},
			{Component: "mist", Version: "v9.9.9"},
		},
	}, func(msg *ipcpb.ControlMessage) error {
		sent = append(sent, msg)
		return nil
	})
	if len(sent) != 1 || len(sent[0].GetUpdateApplyResult().GetComponents()) != 2 {
		t.Fatalf("sent %v, want one result for both components", sent)
	}
	components := sent[0].GetUpdateApplyResult().GetComponents()
	if components[0].GetSuccess() || !components[0].GetNotStarted() || components[0].GetDetail() == "" {
		t.Errorf("Mist that does not answer: %v, want a reason and not_started", components[0])
	}
	if components[1].GetSuccess() || components[1].GetNotStarted() {
		t.Errorf("invalid update: %v, want a failure", components[1])
	}
}
